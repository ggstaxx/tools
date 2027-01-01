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
	if len(r.Reasons) <= 8 || !slices.Equal(r.Reasons, r.AllReasons) || !slices.IsSorted(r.Reasons) || len(slices.Compact(slices.Clone(r.Reasons))) != len(r.Reasons) || len(r.AuditFindings) != 5 {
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

func TestAuditedCalls(t *testing.T) {
	src := `package m
import ("math";"time";"net/netip";"errors";"context";"maps";"io";"encoding/json";"fmt";"slices";"bufio";"compress/gzip")
type Problem int
func (Problem) Error() string {return "e"}
func (*Problem) Is(error) bool {return false}
func (*Problem) As(any) bool {return false}
func (*Problem) Unwrap() error {return nil}
type M map[int]int
func (m *M) reset(d M){*m=d}
func resetDirect(d M){m:=M{};m.reset(d);maps.Copy(m,M{1:1})}
func resetParen(d M){m:=M{};(m.reset)(d);maps.Copy(m,M{1:1})}
func copyGeneric[K comparable](src map[K]int){maps.Copy(map[K]int{},src)}
type Key = struct{N int}
type Dynamic struct {A [1]any}
type Addr = netip.Addr
type Wrapper struct{Addr}
func args()(error,error){return nil,nil}
func generic[T comparable](k T){context.WithValue(context.TODO(),k,1)}
func compare[T comparable](m map[int]T){maps.Equal(m,m)}
func escape()map[int]int {return maps.Clone(map[int]int{})}
func alias()map[int]int {m:=maps.Clone(map[int]int{});return m}
func parameter(m map[int]int){maps.Copy(m,map[int]int{})}
`
	cases := []struct {
		name, body string
		pure       bool
	}{
		{"Duration", `d,_:=time.ParseDuration("1s");d.Hours();d.Minutes();d.Seconds();d.Milliseconds();d.Microseconds();d.Nanoseconds();d.Round(1).Truncate(1).Abs().String()`, true},
		{"Date", `a:=time.Date(2000,1,1,0,0,0,0,time.UTC);b:=time.Unix(0,0).UTC();a.Add(1).Sub(b);a.Before(b);a.After(b);a.Equal(b);a.Compare(b);a.Unix();a.UnixMilli();a.UnixMicro();a.UnixNano();a.IsZero();a.Round(1).Truncate(1).Format(time.RFC3339);a.String();time.UnixMilli(1).UTC();time.UnixMicro(1).UTC()`, true},
		{"Parse", `time.Parse("","")`, false},
		{"ParseLocation", `time.ParseInLocation("","",nil)`, false},
		{"Shadow", `var UTC *time.Location;time.Date(1,1,1,0,0,0,0,UTC)`, false},
		{"Bare", `time.Unix(0,0)`, false},
		{"Later", `v:=time.UnixMicro(0);v.UTC()`, false},
		{"Method", `time.Time.UTC(time.UnixMilli(0))`, false},
		{"In", `time.Time{}.In(nil)`, false},
		{"Now", `time.Now().UTC()`, false},
		{"Tick", `time.Tick(1)`, false},
		{"JSON", `json.Unmarshal(nil,new(time.Time))`, false},
		{"Embedded", `json.Unmarshal(nil,new(struct{time.Time}))`, false},
		{"Nested", `json.Unmarshal(nil,new(struct{X []*time.Time}))`, false},
		{"Map", `json.Unmarshal(nil,new(map[string]time.Time))`, false},
		{"Text", `new(time.Time).UnmarshalText(nil)`, false},
		{"IP", `var a Addr=netip.MustParseAddr("::1");netip.ParseAddr("");netip.AddrFrom4([4]byte{});netip.AddrFrom16([16]byte{});netip.AddrFromSlice(nil);a.IsValid();a.Is4();a.Is6();a.Is4In6();a.IsLoopback();a.IsPrivate();a.IsGlobalUnicast();a.IsMulticast();a.IsUnspecified();a.IsLinkLocalUnicast();a.IsLinkLocalMulticast();a.IsInterfaceLocalMulticast();a.BitLen();a.Zone();a.WithZone("").Unmap().As4();a.As16();a.AsSlice();a.Next().Prev().Compare(a);a.Less(a);a.String();a.AppendTo(nil);a.Prefix(1)`, true},
		{"Prefix", `a:=netip.Addr{};p:=netip.PrefixFrom(a,1);netip.ParsePrefix("");netip.MustParsePrefix("::/0");p.Addr();p.Bits();p.Masked().Contains(a);p.Overlaps(p);p.IsSingleIP();p.String();netip.ParseAddrPort("");netip.MustParseAddrPort("[::]:0");ap:=netip.AddrPortFrom(a,0);ap.Addr();ap.Port();ap.String()`, true},
		{"Unlisted", `netip.Addr{}.MarshalBinary()`, false},
		{"Promoted", `Wrapper{}.String()`, false},
		{"Expression", `Addr.String(Addr{})`, false},
		{"Bound", `f:=Addr{}.String;_=f`, false},
		{"Callback", `slices.SortFunc([]Addr{},Addr.Compare)`, false},
		{"Errors", `e:=errors.Join(new(Problem),io.EOF);errors.Is(e,io.ErrUnexpectedEOF);errors.Unwrap(e);var p *Problem;errors.As(e,&p);target:=new(Problem);errors.As(e,target)`, true},
		{"Sentinels", `_=[]error{io.ErrShortWrite,io.ErrShortBuffer,context.Canceled,context.DeadlineExceeded}`, true},
		{"Indirect", `f:=errors.Is;_=f`, false},
		{"Tuple", `errors.Is(args())`, false},
		{"Spread", `errors.Join([]error{}...)`, false},
		{"Context", `c:=context.WithValue(context.TODO(),Key{},1);context.WithValue(c,1,2);context.WithValue(context.Background(),"x",3)`, true},
		{"Nil", `context.WithValue(context.TODO(),nil,1)`, false},
		{"Interface", `context.WithValue(context.TODO(),any(1),1)`, false},
		{"Struct", `context.WithValue(context.TODO(),Dynamic{},1)`, false},
		{"Slice", `context.WithValue(context.TODO(),[]int{},1)`, false},
		{"Generic", `generic(1)`, false},
		{"Value", `context.Background().Value(1)`, false},
		{"Timeout", `_,cancel:=context.WithTimeout(context.TODO(),1);defer cancel()`, false},
		{"Format", `fmt.Sprint(context.Background())`, false},
		{"Maps", `m:=map[Key]int{};d:=make(map[Key]int);maps.Copy(d,m);c:=maps.Clone(d);maps.Equal(c,m)`, true},
		{"CopyClone", `m:=maps.Clone(map[int]int{});maps.Copy(m,map[int]int{1:1})`, true},
		{"CopySelf", `m:=map[int]int{};maps.Copy(m,(m))`, false},
		{"CopyAlias", `m:=make(map[int]int);s:=m;maps.Copy(m,s)`, false},
		{"CopyNaNSelf", `m:=map[float64]int{math.NaN():1};maps.Copy(m,m);_=len(m)`, false},
		{"CopyNaNAlias", `m:=map[float64]int{math.NaN():1};s:=m;maps.Copy(m,s);_=len(m)`, false},
		{"CopyNaNStruct", `type K struct{f float64};maps.Copy(map[K]int{},map[K]int{{math.NaN()}:1})`, false},
		{"CopyComplex", `type K = [1]complex64;maps.Copy(map[K]int{},map[K]int{})`, false},
		{"CopyDynamic", `maps.Copy(map[any]int{},map[any]int{math.NaN():1})`, false},
		{"CopyGeneric", `copyGeneric(map[int]int{})`, false},
		{"ResetDirect", `resetDirect(M{})`, false},
		{"ResetParen", `resetParen(M{})`, false},
		{"DiscardClone", `_=maps.Clone(map[int]int{})`, true},
		{"Rebound", `m:=make(map[int]int);m=map[int]int{};maps.Copy(m,m)`, false},
		{"Escape", `escape()`, false},
		{"Alias", `alias()`, false},
		{"Parameter", `parameter(map[int]int{})`, false},
		{"Any", `m:=map[int]any{};maps.Equal(m,m)`, false},
		{"NestedKey", `m:=map[Dynamic]int{};maps.Equal(m,m)`, false},
		{"GenericMap", `compare(map[int]int{})`, false},
		{"EqualFunc", `m:=map[int]int{};maps.EqualFunc(m,m,func(a,b int)bool{return true})`, false},
		{"Buffered", `bufio.NewReader(nil)`, false},
		{"Compressed", `gzip.NewWriter(nil)`, false},
		{"Streaming", `json.NewDecoder(nil)`, false},
	}
	for _, tc := range cases {
		src += "func " + tc.name + "(){" + tc.body + "}\n"
	}
	in := fixture(t, map[string]string{"p.go": src})
	for _, zone := range []string{"UTC", "Asia/Seoul"} {
		t.Setenv("TZ", zone)
		a := load(t, in)
		for _, tc := range cases {
			r := a.Analyze(CohortInput{CoveredSymbols: []string{"p.go::" + tc.name}})
			if r.CacheEligible != tc.pure || tc.pure && r.Tier != TierPure {
				t.Errorf("%s %s: %+v", zone, tc.name, r)
			}
		}
	}
}

func TestGlobalPointerReceiver(t *testing.T) {
	const declarations = `
type C struct{n int}
var G C
func(c *C) Inc(){c.n++}
func(c *C) M(int) bool {c.n++;return true}
func(c *C) Generic[T any](){c.n++}
`
	for _, tc := range []struct{ name, src string }{
		{"Direct", "func F(){G.Inc()}"},
		{"Paren", "func F(){(G.Inc)()}"},
		{"Bound", `import "slices";func F(){slices.IndexFunc([]int{1},G.M)}`},
		{"Generic", "func F(){G.Generic[int]()}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "package m;" + tc.src + declarations
			a := load(t, fixture(t, map[string]string{"p.go": src}))
			r := a.Analyze(CohortInput{CoveredSymbols: []string{"p.go::F"}})
			if r.CacheEligible || !slices.Contains(r.AllReasons, "global-write:G") {
				t.Fatal(r)
			}
		})
	}
}

func TestAuditedGlobals(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		pure      bool
	}{
		{"Local", `import "time";func F(){time.Date(1,1,1,0,0,0,0,time.Local)}`, false},
		{"Discard", `import "io";func F(){_=io.Discard}`, false},
		{"GlobalTarget", `import "errors";var G error;func F(){errors.As(nil,&G)}`, false},
		{"GlobalMap", `import "maps";var G=map[int]int{};func F(){maps.Copy(G,map[int]int{})}`, false},
		{"AliasTarget", `import "errors";var G error;func F(){p:=&G;errors.As(nil,p)}`, false},
		{"Sentinel", `import "errors";const msg="x";var ErrX=errors.New(msg);func F()error{return ErrX}`, true},
		{"NonConst", `import "errors";var msg="x";var ErrX=errors.New(msg);func F()error{return ErrX}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := load(t, fixture(t, map[string]string{"p.go": "package m;" + tc.src}))
			if r := a.Analyze(CohortInput{CoveredSymbols: []string{"p.go::F"}}); r.CacheEligible != tc.pure {
				t.Fatal(r)
			}
		})
	}
}

func TestLinkedProofs(t *testing.T) {
	for _, tc := range []struct{ name, extra string }{
		{"Immutable", ""},
		{"Reassigned", `import "example.org/m/dep";func unused(){dep.ErrX=nil}`},
		{"Address", `import "example.org/m/dep";func unused(){_=&dep.ErrX}`},
		{"EOFWrite", `import "io";func unused(){io.EOF=nil}`},
		{"EOFAddress", `import "io";func unused(){_=&io.EOF}`},
		{"UTCWrite", `import "time";func unused(){time.UTC=nil}`},
		{"UTCAddress", `import "time";func unused(){_=&time.UTC}`},
		{"UTCAlias", `import "time";func unused(){p:=time.UTC;_=p}`},
		{"Error", `import "os";type E int;func(E)Error()string{return os.Getenv("X")}`},
		{"Is", `import "os";type E int;func(*E)Is(error)bool{return os.Getenv("X")==""}`},
		{"As", `import "os";type E int;func(E)As(any)bool{return os.Getenv("X")==""}`},
		{"Unwrap", `import "os";type E int;func(*E)Unwrap()error{return os.Chdir(".")}`},
		{"Embedded", `type E struct{error}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := load(t, fixture(t, map[string]string{
				"dep/p.go": `package dep;import "errors";var ErrX=errors.New("x")`,
				"p.go": `package m;import("example.org/m/dep";"io";"time";"errors";_ "example.org/m/other")
func F(){errors.Is(dep.ErrX,io.EOF);time.Date(1,1,1,0,0,0,0,time.UTC)}`,
				"other/p.go": "package other;" + tc.extra,
			}))
			if r := a.Analyze(CohortInput{CoveredSymbols: []string{"p.go::F"}}); r.CacheEligible != (tc.extra == "") {
				t.Fatal(r)
			}
		})
	}
}
