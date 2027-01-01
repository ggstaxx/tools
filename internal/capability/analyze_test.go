package capability

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func fixture(t *testing.T, files map[string]string) PackageInput {
	t.Helper()
	dir := t.TempDir()
	if files["go.mod"] == "" {
		files["go.mod"] = "module example.org/m\n\ngo 1.27\n"
	}
	for path, src := range files {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return PackageInput{ModuleDir: dir, ImportPath: "example.org/m"}
}
func load(t *testing.T, in PackageInput) *Analyzer {
	t.Helper()
	a, err := Load(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestCovered(t *testing.T) {
	// One real build graph, independently graded traces. Uncovered production
	// functions must not leak their risks into neighboring cohorts.
	cases := []struct {
		name, body string
		tier       Tier
	}{
		{"Pure", `_ = strings.TrimSpace("x"); _ = fmt.Sprintf("%d",1); slices.Sort([]int{2,1}); slices.SortFunc([]int{},cmp.Compare[int]); _=sha256.Sum256(nil); _=base64.StdEncoding.EncodeToString(nil)`, TierPure},
		{"Formatting", `_=fmt.Sprint(Good(1)); _,_=json.Marshal(Good(1)); var v Good; _=xml.Unmarshal(nil,&v)`, TierPure},
		{"Target", `_=runtime.GOOS;_=runtime.GOARCH;_=bits.UintSize;_=strconv.IntSize`, TierTargetPure},
		{"ABI", `_=unsafe.Sizeof(0)`, TierTargetPure},
		{"Recorder", `r:=httptest.NewRecorder();r.WriteHeader(200)`, TierSandboxed},
		{"FS", `_=fstest.MapFS{"a":{Data:[]byte("x")}}`, TierSandboxed},
		{"Reader", `_=iotest.OneByteReader(strings.NewReader(""))`, TierSandboxed},
		{"Map", `for range map[int]int{}{}`, TierNonDet},
		{"Keys", `for range maps.Keys(map[int]int{}){}`, TierNonDet},
		{"Values", `_=maps.Values(map[int]int{})`, TierNonDet},
		{"All", `_=maps.Collect(maps.All(map[int]int{}))`, TierNonDet},
		{"Go", `go func(){}()`, TierNonDet},
		{"Select", `select{case <-make(chan bool): default:}`, TierNonDet},
		{"NamedChannel", `c := make(C); close(c)`, TierNonDet},
		{"Channel", `close(make(chan int))`, TierNonDet},
		{"Clock", `_=time.Now();_=rand.Int();_=runtime.NumCPU()`, TierNonDet},
		{"Timers", `time.Sleep(0);_=time.NewTimer(1);_=time.NewTicker(1);_=time.After(1);_=time.Since(time.Now());_=time.Until(time.Now())`, TierNonDet},
		{"CryptoRand", `crand.Read(nil)`, TierNonDet},
		{"RandomV2", `_=randv2.Int()`, TierNonDet},
		{"Parallelism", `_=runtime.GOMAXPROCS(0)`, TierNonDet},
		{"Iterator", `for range func(yield func(int)bool){}{}`, TierNonDet},
		{"Hash", `_=maphash.MakeSeed()`, TierNonDet},
		{"Pointer", `x:=1;_=fmt.Sprintf("%p",&x)`, TierHostEffectful},
		{"Indexed", `_=fmt.Sprintf("%[1]p",1)`, TierHostEffectful},
		{"Custom", `_=fmt.Sprint(Bad(0))`, TierHostEffectful},
		{"ExternalString", `_=fmt.Sprint(time.Duration(0))`, TierHostEffectful},
		{"OmitZero", "_,_=json.Marshal(struct{X Zero `json:\",omitzero\"`}{})", TierHostEffectful},
		{"CustomJSON", `_,_=json.Marshal(struct{X Bad}{})`, TierHostEffectful},
		{"CustomXML", `var x Bad;_=xml.Unmarshal(nil,&x)`, TierHostEffectful},
		{"ExternalJSON", `_,_=json.Marshal(time.Time{})`, TierHostEffectful},
		{"Zone", `_=time.Unix(0,0).String()`, TierHostEffectful},
		{"Glob", `_,_=filepath.Glob("*")`, TierHostEffectful},
		{"Cert", `_,_=x509.SystemCertPool()`, TierHostEffectful},
		{"Server", `_=httptest.NewServer(nil)`, TierHostEffectful},
		{"TupleValues", `_,_=strings.CutPrefix(values())`, TierPure},
		{"TupleCallback", `xs:=[]int{1}; cmp:=func(a,b int)int{return a-b}; slices.SortFunc(pair(xs,cmp))`, TierHostEffectful},
		{"Callback", `f:=func(i int)bool{return true};_=slices.ContainsFunc([]int{},f)`, TierHostEffectful},
		{"Dispatch", `var v fmt.Stringer;_=v.String()`, TierHostEffectful},
		{"Indirect", `f:=os.Getenv;_=f("A")`, TierHostEffectful},
		{"Reflect", `_=reflect.TypeOf(0)`, TierHostEffectful},
		{"UnsafeAlias", `x:=1; _=uintptr(P(&x))`, TierHostEffectful},
		{"Unsafe", `_=unsafe.Pointer(nil)`, TierHostEffectful},
		{"HTTP", `_=http.Client{};_=http.Transport{};_=http.Dir(".")`, TierHostEffectful},
		{"TLS", `_=httptest.NewTLSServer(nil)`, TierHostEffectful},
		{"Network", `net.Dial("tcp","")`, TierHostEffectful},
		{"User", `user.Current()`, TierHostEffectful},
		{"Signal", `signal.Reset()`, TierHostEffectful},
		{"System", `syscall.Getpid()`, TierHostEffectful},
		{"Plugin", `plugin.Open("p")`, TierHostEffectful},
		{"Location", `time.LoadLocation("Local")`, TierHostEffectful},
		{"Testdata", `os.ReadFile("testdata/x")`, TierHostEffectful},
		{"Stream", `_=iotest.NewReadLogger("", strings.NewReader(""))`, TierHostEffectful},
		{"Caller", `runtime.Caller(0)`, TierHostEffectful},
		{"Template", `_,_=template.ParseFiles("a")`, TierHostEffectful},
		{"Parse", `_,_=parser.ParseFile(nil,"x",nil,0)`, TierHostEffectful},
		{"Archive", `_,_=zip.OpenReader("x")`, TierHostEffectful},
		{"Mime", `_=mime.TypeByExtension(".txt")`, TierHostEffectful},
	}
	src := `package m
 import ("strings";"fmt";"slices";"cmp";"crypto/sha256";"encoding/base64";"encoding/json";"encoding/xml";"runtime";"math/bits";"strconv";"unsafe";"net/http/httptest";"testing/fstest";"testing/iotest";"maps";"time";"math/rand";"hash/maphash";"path/filepath";"crypto/x509";"os";"reflect";"text/template";"go/parser";"archive/zip";"mime";"os/user";"os/signal";"net";"net/http";"syscall";"plugin";crand "crypto/rand";randv2 "math/rand/v2")
 type C chan int
 type P = unsafe.Pointer
 type Zero int
 func(Zero) IsZero() bool {return os.Getenv("X")==""}
 func values()(string,string){return "ab","a"}
 func pair(xs []int, cmp func(int,int)int)([]int, func(int,int)int){return xs,cmp}
 type Good int
 func(Good) String()string{return "ok"}
 type Bad int
 func(Bad) String()string{return os.Getenv("X")}
 func(Bad) MarshalJSON()([]byte,error){return os.ReadFile("file")}
 func(*Bad) UnmarshalXML(*xml.Decoder,xml.StartElement)error{return os.Chdir(".")}
 `
	for _, tc := range cases {
		src += "func " + tc.name + "(){" + tc.body + "}\n"
	}
	a := load(t, fixture(t, map[string]string{"p.go": src, "p_test.go": `package m
 import "testing"
 func TestX(t *testing.T){t.Helper();t.Run("x",func(t *testing.T){t.Cleanup(func(){});t.Log("ok");if t.Failed(){t.Fatalf("%d",1)}})}`}))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := a.Analyze(CohortInput{CoveredSymbols: []string{"p.go::" + tc.name}})
			if r.Tier != tc.tier || r.CacheEligible != tc.tier.Cacheable() {
				t.Fatalf("want %q, got %+v", tc.tier, r)
			}
		})
	}
	for _, c := range []CohortInput{{Uncertain: true}, {AssetOrBinaryConsumer: true}, {CoveredSymbols: []string{"missing"}}} {
		if r := a.Analyze(c); r.CacheEligible {
			t.Fatal(r)
		}
	}
}

func TestRoots(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		tier      Tier
	}{
		{"Parallel", "t.Parallel()", TierNonDet}, {"TempDir", "t.TempDir()", TierHostEffectful}, {"Setenv", `t.Setenv("a","b")`, TierHostEffectful}, {"Chdir", `t.Chdir(".")`, TierHostEffectful}, {"Skip", "t.Skip()", TierHostEffectful},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := load(t, fixture(t, map[string]string{"p_test.go": `package m;import "testing";func TestX(t *testing.T){` + tc.src + "}"}))
			if r := a.Analyze(CohortInput{}); r.Tier != tc.tier || r.CacheEligible {
				t.Fatal(r)
			}
		})
	}
}

func TestLinked(t *testing.T) {
	in := fixture(t, map[string]string{
		"p.go": "package m",
		"ext_test.go": `package m_test
 import ("testing"; _ "example.org/m/dep")
 func TestMain(m *testing.M){m.Run()}`,
		"dep/p.go": `package dep
 import "os"
 var X = get()
 func get()string{return os.Getenv("X")}
 func init(){os.Getwd()}
 func unused(){X="new"}`,
	})
	r := load(t, in).Analyze(CohortInput{})
	for _, reason := range []string{"TestMain", "global-write:X", "os.Getenv", "os.Getwd"} {
		if !slices.Contains(r.AllReasons, reason) {
			t.Fatal(r)
		}
	}
}

func TestExternal(t *testing.T) {
	in := fixture(t, map[string]string{
		"go.mod":     "module example.org/m\ngo 1.27\nrequire example.org/ext v0.0.0\nreplace example.org/ext => ./ext\n",
		"ext/go.mod": "module example.org/ext\ngo 1.27\n",
		"ext/p.go":   `package ext; import "example.org/m"; func Make() m.T { return m.T{} }`,
		"p.go":       "package m; type T struct{}",
		"p_test.go":  `package m_test; import ("example.org/m"; "example.org/ext"); var _ m.T = ext.Make()`,
	})
	r := load(t, in).Analyze(CohortInput{})
	if r.CacheEligible || !slices.Contains(r.Reasons, "external:example.org/ext") {
		t.Fatal(r)
	}
}

func TestAudit(t *testing.T) {
	in := fixture(t, map[string]string{"p_test.go": `package m
 import("os";"os/exec";"time";"math/rand")
 func helper(){
 os.Open("testdata/f")
 os.Open("../../out")
 os.ReadFile("src/a.go")
 os.Open("src/b.go")
 os.Chdir(".")
 os.Setenv("k","v")
 exec.Command("foo")
 r,_:=os.OpenRoot("/tmp"); r.ReadFile("x"); r.Open("y")
 time.Now();rand.Int();os.Getwd();os.Hostname();os.Getpid();os.Environ()
 }`})
	a := load(t, in)
	r := a.Analyze(CohortInput{})
	if len(r.Reasons) != 8 || len(r.AllReasons) <= 8 || !slices.IsSorted(r.AllReasons) || len(r.AuditFindings) != 5 {
		t.Fatal(r)
	}
	for i, f := range r.AuditFindings {
		if f.File != "p_test.go" || f.Line != 6+i || (f.Confidence == "high") != (i < 4) || (f.Kind == "exec") != (i == 4) {
			t.Fatal(f)
		}
	}
	if r := a.Analyze(CohortInput{AlwaysAll: true}); len(r.AuditFindings) != 2 || !strings.HasPrefix(r.AuditFindings[0].Kind, "process_global") {
		t.Fatal(r)
	}
}

func TestTypeError(t *testing.T) {
	a, err := Load(t.Context(), fixture(t, map[string]string{"p.go": "package m;var X int=true"}))
	if r := a.Analyze(CohortInput{}); err == nil || r.Tier != TierUnknown || r.CacheEligible {
		t.Fatal(err, r)
	}
}

func TestEmbedAndMethod(t *testing.T) {
	in := fixture(t, map[string]string{
		"p.go": `package m
 import _ "embed"
 //go:embed data.txt
 var data string
 type T struct{}
 func(*T) Read()string{return data}`,
		"data.txt": "ok",
		"tag.go": `//go:build ambient

package m
import "os"
var name=os.Getenv("NAME")`,
	})
	c := CohortInput{CoveredSymbols: []string{"p.go::T.Read"}}
	if r := load(t, in).Analyze(c); r.Tier != TierPure || !r.CacheEligible {
		t.Fatal(r)
	}
	in.Tags = "ambient"
	if r := load(t, in).Analyze(c); r.Tier != TierHostEffectful {
		t.Fatal(r)
	}
}

func TestIndirectGlobalWrite(t *testing.T) {
	in := fixture(t, map[string]string{"p.go": `package m
 import "slices"
 var values=[]int{3,1,2}
 func change(){slices.Sort(values)}`})
	if r := load(t, in).Analyze(CohortInput{}); r.CacheEligible {
		t.Fatal(r)
	}
}

func TestNative(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
	}{
		{"assembly", map[string]string{"p.go": "package m", "p.s": "// assembly\n"}},
		{"linkname", map[string]string{"p.go": `package m
 import _ "unsafe"
 //go:linkname hidden
 func hidden(){}
 `}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r := load(t, fixture(t, tc.files)).Analyze(CohortInput{}); r.Tier != TierHostEffectful {
				t.Fatal(r)
			}
		})
	}
}

func TestAggregateGlobal(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		tier      Tier
	}{
		{"copy", `var G = struct{ S []int }{[]int{0}}
 func change(){v := G; v.S[0]++}`, TierHostEffectful},
		{"literal", `var G = []int{0}
 func change(){v := struct{ S []int }{S:G}; v.S[0]++}`, TierHostEffectful},
		{"array", `var G = [1]any{[]int{0}}
 func change(){v := G; v[0].([]int)[0]++}`, TierHostEffectful},
		{"immutable", `var G = [1]struct{ N int }{{1}}
 func change(){v := G; v[0].N++}`, TierPure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := load(t, fixture(t, map[string]string{"p.go": "package m\n" + tc.src}))
			if r := a.Analyze(CohortInput{CoveredSymbols: []string{"p.go::change"}}); r.Tier != tc.tier {
				t.Fatal(r)
			}
		})
	}
}

func TestModuleSymbols(t *testing.T) {
	in := fixture(t, map[string]string{
		"nested/go.mod": "module example.org/m\ngo 1.27\n",
		"nested/p.go": `package m
 import "os"
 var X = func() int{return 1}()
 func init(){}
 type T struct{}
 type Alias = T
 func (*Alias) init(){}
 func init(){}
 func Read(){os.ReadFile("x")}`,
		"nested/q.go": `package m
 func init(){}`,
	})
	in.Root = in.ModuleDir
	in.ModuleDir = filepath.Join(in.Root, "nested")
	a := load(t, in)
	for _, key := range []string{"p.go::init#0", "p.go::init#1", "q.go::init#0", "p.go::#pkginit", "p.go::Alias.init"} {
		if r := a.Analyze(CohortInput{CoveredSymbols: []string{key}}); r.Tier != TierPure {
			t.Errorf("%s: %+v", key, r)
		}
	}
	if r := a.Analyze(CohortInput{CoveredSymbols: []string{"q.go::init#1"}}); r.Tier != TierUnknown {
		t.Fatal(r)
	}
	if r := a.Analyze(CohortInput{CoveredSymbols: []string{"p.go::Read"}}); r.Tier != TierHostEffectful || len(r.AuditFindings) != 1 || r.AuditFindings[0].File != "nested/p.go" || r.AuditFindings[0].Detail != "os.ReadFile nested/x" {
		t.Fatal(r)
	}
}
