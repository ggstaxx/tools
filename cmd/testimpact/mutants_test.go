package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/planfmt"
)

const mutantLib = `package lib

import (
	_ "embed"
	"ex.test/m/state"
)

//go:embed value.txt
var value string
var initial int
func init() { initial = 1 }

func ChildValue() int {
	return 1
}

func Valid() bool {
	_, implements := any(T{}).(interface{ Marker() })
	return !implements && min(1,2) == 1 && initial == 1 && value == "ok" && state.OK
}
`

const mutantUse = `package use

import (
	"os"
	"testing"
	"ex.test/m/lib"
)

func TestInputs(t *testing.T) {
	data, err := os.ReadFile("testdata/input")
	if err != nil || string(data) != expected() || !lib.Valid() {
		t.Fatal("unexpected input")
	}
}
`

type mutant struct {
	name, pkg, test string
	edit            map[string]string
}

func TestSoundnessMutantGate(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "testfast.exe")
	build := exec.Command("go", "build", "-o", bin, "./cmd/testfast")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build testfast: %v\n%s", err, out)
	}

	files := demoFiles()
	files["third/dep2/dep.go"] = strings.Replace(files["third/dep2/dep.go"], "return 1", "return 2", 1)
	files["child/child_test.go"] = strings.Replace(childTest, "lib.F()", "lib.ChildValue()", 1)
	files["lib/inputs.go"] = mutantLib
	files["lib/value.txt"] = "ok"
	files["state/state.go"] = "package state\nvar OK = true\n"
	files["side/side.go"] = "package side\nimport \"ex.test/m/state\"\nfunc init(){ state.OK = false }\n"
	files["fake/strings.go"] = "package strings\nfunc ToUpper(string) string { return \"X\" }\n"
	files["use/inputs_test.go"] = mutantUse
	files["use/testdata/input"] = "ok"
	files["use/helper_test.go"] = "package use\nfunc expected() string { return \"ok\" }\n"
	files["use/f_test.go"] = strings.Replace(demoUse, "lib.F() != 1", "lib.F() != len(expected())-1", 1)

	// Each F has a dynamic hit in a separate cohort. Without the lexical
	// guard, the order assertion would be skipped even though F is covered.
	files["astra/order.go"] = `package astra
var n int
var A = mark(F)
var B = next()
func next() int { n++; return n }
func mark(_ func() int) int { return next() }
func F() int { return 0 }
`
	files["opus/order.go"] = `package opus
type R interface{ Read() int }
type r struct{}
func (r) Read() int { return B }
func pick(_ func() int, i R) int { return i.Read() }
var i R = r{}
var A = pick(F, i)
var B = f()
//go:noinline
func f() int { return 1 }
func F() int { return 0 }
`
	for pkg, want := range map[string]string{"astra": "1", "opus": "0"} {
		files[pkg+"/order_test.go"] = "package " + pkg + "\nimport \"testing\"\nfunc TestOrder(t *testing.T){if A!=" + want + "{t.Fatal(A)}}"
		files[pkg+"/hit_test.go"] = "package " + pkg + "\nimport \"testing\"\nfunc TestHit(t *testing.T){if F()!=0{t.Fail()}}"
	}
	files["kind/k.go"] = "package kind\nfunc F(x float64) int { return int(x) }"
	files["kind/k_test.go"] = `package kind
import ("testing"; "fmt")
func TestKind(t *testing.T){if fmt.Sprint(F(1.9))!="1"{t.Fail()}}
`

	change := func(file, from, to string) map[string]string {
		return map[string]string{file: strings.Replace(files[file], from, to, 1)}
	}
	moved := change("lib/lib.go", "func F() int {\n\treturn 1\n}\n\n", "")
	moved["lib/other.go"] = demoOther + "\nfunc F() int { return 2 }\n"
	cases := []mutant{
		{"body", "use", "TestF", change("lib/lib.go", "return 1", "return 2")},
		{"child", "child", "TestChild", change("lib/inputs.go", "return 1", "return 2")},
		{"replace", "usedep", "TestV", change("go.mod", "third/dep1", "third/dep2")},
		{"embed", "use", "TestInputs", change("lib/value.txt", "ok", "bad")},
		{"interface", "use", "TestInputs", map[string]string{"lib/lib.go": demoLib + "\nfunc (T) Marker() {}\n"}},
		{"shadow", "use", "TestInputs", map[string]string{"lib/lib.go": demoLib + "\nfunc min(a,b int) int { return b }\n"}},
		{"move", "use", "TestF", moved},
		{"rebind", "use", "TestGH", change("lib/lib.go", `"strings"`, `strings "ex.test/m/fake"`)},
		{"link", "use", "TestInputs", change("lib/other.go", "package lib", "package lib\nimport _ \"ex.test/m/side\"")},
		{"testdata", "use", "TestInputs", change("use/testdata/input", "ok", "bad")},
		{"nested", "usenest", "TestV", change("nested/v/v.go", "return 1", "return 2")},
		{"helper", "use", "TestInputs", change("use/helper_test.go", "ok", "no")},
		{"astra", "astra", "TestOrder", change("astra/order.go", "return 0", "return B - B")},
		{"opus", "opus", "TestOrder", change("opus/order.go", "return 0", "return B - B")},
		{"kind", "kind", "TestKind", change("kind/k.go", "func F(x float64) int { return int(x) }", "type F float64")},
		{"init", "use", "TestInputs", change("lib/inputs.go", "initial = 1", "initial = 2")},
	}
	if testing.Short() {
		cases = cases[:4]
	} else if hasCCompiler(t) {
		files["native/native.go"] = "package native\n// static int one(void) { return 1; }\nimport \"C\"\nfunc One() int { return int(C.one()) }\n"
		files["native/native_test.go"] = "package native\nimport \"testing\"\nfunc TestNative(t *testing.T) { if One()!=1 { t.Fail() } }\n"
		cases = append(cases, mutant{"cgo", "native", "TestNative", change("native/native.go", "return 1", "return 2")})
	}
	// Chdir and the pristine index are shared. Reset before each serial case.
	r := newDemoRepo(t, files)
	for _, m := range cases {
		t.Run(m.name, func(t *testing.T) {
			r.t = t
			r.reset()
			if out, err := exec.Command("go", "test", "-count=1", "./...").CombinedOutput(); err != nil {
				t.Fatalf("baseline: %v\n%s", err, out)
			}
			r.write(m.edit)
			r.commit()
			m.checkFull(t)
			path := filepath.Join(t.TempDir(), "plan.json")
			p := r.plan(func(o *planOptions) { o.outPath = path })
			m.checkPlan(t, p, files["native/native.go"] != "")
			switch m.name {
			case "move", "shadow", "astra", "opus":
				t.Run("relocated", func(t *testing.T) {
					clone := t.TempDir()
					r.git("clone", "-q", r.dir, clone)
					t.Chdir(clone)
					other := filepath.Join(t.TempDir(), "relocated.json")
					assertPlanParity(t, planOptions{indexPath: r.index, baseRef: r.base, headRef: "HEAD", mode: "impact", outPath: other}, 0)
					if string(readPlanBytes(t, path)) != string(readPlanBytes(t, other)) {
						t.Fatal("plan changed on relocation")
					}
				})
			}
			m.checkFast(t, bin, path, p, false)
			if m.name == "body" {
				pkg := "ex.test/m/" + m.pkg
				pp := p.Packages[pkg]
				pp.Mode, pp.Tests, pp.SpotTests = "build_only", nil, nil
				p.Packages[pkg] = pp
				p.PlanDigest = planfmt.ComputePlanDigest(p)
				if err := planfmt.WritePlan(path, p); err != nil {
					t.Fatal(err)
				}
				if _, err := planfmt.ReadPlan(path); err != nil {
					t.Fatal(err)
				}
				m.checkFast(t, bin, path, p, true)
			}
		})
	}
}

func hasCCompiler(t *testing.T) bool {
	out, err := exec.Command("go", "env", "CGO_ENABLED", "CC").Output()
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(out))
	if len(fields) >= 2 && fields[0] == "1" {
		if _, err := exec.LookPath(fields[1]); err == nil {
			return true
		}
	}
	t.Log("skipping native mutant: cgo disabled or CC unavailable")
	return false
}

func (m mutant) checkFull(t *testing.T) {
	t.Helper()
	out, err := exec.Command("go", "test", "-count=1", "-json", "./...").CombinedOutput()
	pkg := "ex.test/m/" + m.pkg
	var failed []string
	for line := range bytes.Lines(out) {
		var e struct{ Action, Package, Test string }
		if json.Unmarshal(line, &e) == nil && e.Action == "fail" {
			failed = append(failed, e.Package+"/"+e.Test)
		}
	}
	want := []string{pkg + "/" + m.test, pkg + "/"}
	if m.test == "TestSub" {
		want = append([]string{pkg + "/TestSub/sub"}, want...)
	}
	if err == nil || !slices.Equal(failed, want) {
		t.Fatalf("expected only %s/%s to fail, got %v (%v)\n%s", pkg, m.test, failed, err, out)
	}
}

func (m mutant) checkPlan(t *testing.T, p *planfmt.Plan, native bool) {
	t.Helper()
	pp := p.Packages["ex.test/m/"+m.pkg]
	if p.Mode != "impact" || !(pp.Mode == "all" || pp.Mode == "select" && slices.Contains(pp.Tests, m.test)) {
		t.Fatalf("expected impact on %s/%s: %s", m.pkg, m.test, modes(p))
	}
	if (m.name == "body" || m.name == "child") && (pp.Mode != "select" || !slices.Equal(pp.Tests, []string{m.test})) {
		t.Fatalf("expected precise selection: %s", modes(p))
	}
	siblings := []string{"usedep", "usenest", "use", "child"}
	if native {
		siblings = append(siblings, "native")
	}
	// Structural and embedded changes in lib can also affect its child client.
	libWide := false
	for path := range m.edit {
		if strings.HasPrefix(path, "lib/") && m.name != "body" {
			libWide = true
		}
	}
	for _, pkg := range siblings {
		if pkg == m.pkg || (pkg == "child" && libWide) {
			continue
		}
		if p.Packages["ex.test/m/"+pkg].Mode != "build_only" {
			t.Fatalf("expected %s build_only: %s", pkg, modes(p))
		}
	}
	t.Log(modes(p))
}

func (m mutant) checkFast(t *testing.T, bin, path string, p *planfmt.Plan, control bool, expected ...string) {
	t.Helper()
	events := filepath.Join(t.TempDir(), "events.jsonl")
	out, err := exec.Command(bin, "-plan", path, "-no-cache", "-retry", "0", "-count", "1", "-events", events).CombinedOutput()
	if bytes.Contains(out, []byte("failing open")) {
		t.Fatalf("unexpected fallback:\n%s", out)
	}
	if control {
		if err != nil {
			t.Fatalf("negative control: %v\n%s", err, out)
		}
		t.Log("negative control SURVIVED")
		return
	}
	evs, readErr := planfmt.ReadEventsJSONL(events)
	var failed, ran []string
	for _, e := range evs {
		ran = append(ran, e.Test)
		if p.Packages[e.Package].Mode == "build_only" {
			t.Fatalf("unexpected execution in %s", e.Package)
		}
		if e.Status != "pass" && e.Status != "skip" {
			failed = append(failed, e.Package+"/"+e.Test+":"+e.Status)
		}
	}
	want := []string{"ex.test/m/" + m.pkg + "/" + m.test + ":fail"}
	if m.test == "TestSub" {
		want = append(want, "ex.test/m/"+m.pkg+"/TestSub/sub:fail")
	}
	slices.Sort(failed)
	slices.Sort(want)
	slices.Sort(ran)
	slices.Sort(expected)
	if len(expected) > 0 && !slices.Equal(ran, expected) {
		t.Fatalf("ran %v want %v: %s", ran, expected, out)
	}
	if err == nil || readErr != nil || !slices.Equal(failed, want) {
		t.Fatalf("unexpected failures %v (%v, %v)\n%s", failed, err, readErr, out)
	}
	t.Log("KILLED", m.test)
}

// Use independent files and real production counters for both cohorts. A
// vacuous or uncertain sibling would mask a selection regression.
func TestHelperMutantGate(t *testing.T) {
	if testing.Short() {
		t.Skip("real testfast gate")
	}
	bin := filepath.Join(t.TempDir(), "testfast.exe")
	build := exec.Command("go", "build", "-o", bin, "./cmd/testfast")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	const direct = "func makeVal() int{return 1}"
	for _, tc := range []struct {
		name, test, decl, expr, mutation string
		all                              bool
	}{
		{"direct", "TestUseHelper", direct, "makeVal()", "return 2", false},
		{"chain", "TestChain", "func h1() int{return h2()}; func h2() int{return 1}", "h1()", "return 2", false},
		{"sub", "TestSub", direct, "makeVal()", "return 2", false},
		{"escape", "TestEscape", direct + "; func apply(f func()int)int{return f()}", "apply(makeVal)", "return 2", true},
		{"initializer", "TestInit", direct + "; var initial=makeVal()", "initial", "return 2", true},
		{"main", "TestInit", direct + "; var initial int; func TestMain(m *testing.M){initial=makeVal();m.Run()}", "initial", "return 2", true},
		{"qualified", "TestX", direct + "; func Bridge()int{return makeVal()}", "p.Bridge()", "return 2", false},
		{"dot", "TestX", direct + "; func Bridge()int{return makeVal()}", "Bridge()", "return 2", false},
		{"added", "TestUseHelper", direct, "makeVal()", "return 2", false},
		{"write", "TestGlobal", direct + "; var sharedFlag int", "makeVal()", "sharedFlag=1;return 1", true},
		{"forward", "TestGlobal", direct + "; var sharedFlag int; func setFlag(){sharedFlag=1}", "makeVal()", "setFlag();return 1", true},
		{"clear", "TestGlobal", direct + "; var globalMap=map[int]int{1:1}", "makeVal()", "clear(globalMap);return 1", true},
		{"typeOrder", "TestHit", `type X struct{}
type Y struct{}
func(Y) M()byte{return 0}
func(X) M()byte{return 3}
var counter byte
func next()byte{counter++; return counter}
var A [len([1]func()byte{Y{}.M})]byte = [1]byte{next()}
var B = next()
var unrelated = X{}.M()`, "(Y{}).M()", "return B-B", true},
		{"promoted", "TestOrder", "type Inner struct{}; type Outer struct{Inner}; func(Outer) N(){}; func(Inner) M()int{return 1}; var i interface{M()int;N()}=Outer{}; var result=i.M()", "result", "return 2", true},
		{"generic", "TestOrder", "type Inner struct{}; func(Inner) M()int{return 1}; func call[T interface{M()int}](v T)int{return v.M()}; var result=call(Inner{})", "result", "return 2", true},
		{"methodValue", "TestOrder", "type Inner struct{};func(Inner) M()int{return 1}; var f=Inner{}.M; var result=f()", "result", "return 2", true},
		{"concrete", "TestClose", "type X struct{}; type Y struct{};func(Y) Close()int{return 1};func(X) Close()int{return 3};var x X;var result=x.Close()", "(Y{}).Close()", "return 2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typed := tc.name == "typeOrder" || tc.test == "TestOrder" || tc.test == "TestClose"
			file := "p/export_test.go"
			if typed {
				file = "p/method.go"
			}
			prefix := "package p\n"
			if tc.name == "main" {
				prefix += "import \"testing\"\n"
			}
			testPrefix := "package p\nimport \"testing\"\n"
			counter := "Count()"
			if tc.name == "dot" || tc.name == "qualified" {
				alias := "."
				if tc.name == "qualified" {
					alias = "p"
					counter = "p.Count()"
				}
				testPrefix = "package p_test\nimport \"testing\"; import " + alias + " \"ex.test/m/p\"\n"
			}
			body := "if " + counter + "!=1 || " + tc.expr + "!=1{t.Fail()}"
			if tc.name == "sub" {
				body = "t.Run(\"sub\",func(t *testing.T){" + body + "})"
			}
			other := "_=Count()"
			sibling, failure := "TestOther", tc.test
			original := "return 1"
			switch tc.name {
			case "write", "forward":
				other += ";if sharedFlag!=0{t.Fail()}"
				failure = sibling
			case "clear":
				other += ";if globalMap[1]!=1{t.Fail()}"
				failure = sibling
			case "typeOrder":
				original = "return 0"
				body = "if Count()!=1 || (Y{}).M()!=0{t.Fail()}"
				other += ";if A[0]!=1{t.Fail()}"
				sibling, failure = "TestOrder", "TestOrder"
			}
			files := map[string]string{"go.mod": "module ex.test/m\n\ngo 1.25\n", "p/p.go": "package p\nfunc Count()int{return 1}", file: prefix + tc.decl,
				"p/a_test.go": testPrefix + "func " + tc.test + "(t *testing.T){" + body + "}",
				"p/z_test.go": "package p\nimport \"testing\"\nfunc " + sibling + "(t *testing.T){" + other + "}"}
			r := newDemoRepo(t, files)
			if out, err := exec.Command("go", "test", "-count=1", "./...").CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			prev := graphIndexOptions(t)
			prev.prevPath = r.index
			if err := buildIndex(t.Context(), prev, []string{"./..."}); err != nil {
				t.Fatal(err)
			}
			if readGraphIndex(t, prev.outPath).ReuseGen["ex.test/m/p"] != 1 {
				t.Fatal("expected actual reuse")
			}
			edit := map[string]string{file: strings.Replace(files[file], original, tc.mutation, 1)}
			tests := []string{tc.test}
			if tc.name == "added" {
				edit["p/a_test.go"] = files["p/a_test.go"] + "\nfunc TestNew(t *testing.T){_=makeVal()}"
				tests = append(tests, "TestNew")
			}
			slices.Sort(tests)
			ran := slices.Clone(tests)
			if tc.all {
				ran = append(ran, sibling)
			}
			if tc.name == "sub" {
				ran = append(ran, "TestSub/sub")
			}
			r.write(edit)
			r.commit()
			m := mutant{tc.name, "p", failure, edit}
			m.checkFull(t)
			for _, index := range []string{r.index, prev.outPath} {
				o := graphPlanOptions(r)
				o.indexPath = index
				checkouts := 0
				if tc.name == "concrete" {
					checkouts = 1
				}
				before := r.git("worktree", "list", "--porcelain")
				assertPlanOperations(t, o, checkouts, checkouts)
				if r.git("worktree", "list", "--porcelain") != before {
					t.Fatal("leaked comparison checkout")
				}
				p, err := planfmt.ReadPlan(o.outPath)
				if err != nil {
					t.Fatal(err)
				}
				pp := p.Packages["ex.test/m/p"]
				if p.Mode != "impact" || pp.HelperNarrowed != (!typed && !tc.all) || tc.all && pp.Mode != "all" || !tc.all && (pp.Mode != "select" || !slices.Equal(pp.Tests, tests)) {
					t.Fatalf("%s %+v", modes(p), pp)
				}
				m.checkFast(t, bin, o.outPath, p, false, ran...)
			}
		})
	}
}
