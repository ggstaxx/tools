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
	if err == nil || !slices.Equal(failed, []string{pkg + "/" + m.test, pkg + "/"}) {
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

func (m mutant) checkFast(t *testing.T, bin, path string, p *planfmt.Plan, control bool) {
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
	var failed []string
	for _, e := range evs {
		if p.Packages[e.Package].Mode == "build_only" {
			t.Fatalf("unexpected execution in %s", e.Package)
		}
		if e.Status != "pass" && e.Status != "skip" {
			failed = append(failed, e.Package+"/"+e.Test+":"+e.Status)
		}
	}
	if err == nil || readErr != nil || !slices.Equal(failed, []string{"ex.test/m/" + m.pkg + "/" + m.test + ":fail"}) {
		t.Fatalf("unexpected failures %v (%v, %v)\n%s", failed, err, readErr, out)
	}
	t.Log("KILLED", m.test)
}
