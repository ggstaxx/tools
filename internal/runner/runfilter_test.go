package runner

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func eventNames(events []planfmt.TestEvent) []string {
	var names []string
	for _, ev := range events {
		if ev.Test != "" {
			names = append(names, ev.Test)
		}
	}
	slices.Sort(names)
	return names
}

func TestRunFilterDifferential(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/filter\n\ngo 1.25\n",
		"filter_test.go": `package filter
import ("os";"testing")
func tree(t *testing.T){
 for _,n:=range []string{"x","y","extra-x","xylo","a b","a+b","x|y","path/leaf","x]"} {
 t.Run(n,func(t *testing.T){
 for _,k:=range []string{"1","2"}{
 t.Run(k,func(t *testing.T){
 if marker:=os.Getenv("RETRY_MARKER"); marker!="" && t.Name()=="TestB/y/2" {
 if _,err:=os.Stat(marker); err!=nil {if err:=os.WriteFile(marker,nil,0600);err!=nil{t.Fatal(err)};t.Fail()}
 }
 })
 }
 })
 }
}
func TestA(t *testing.T){tree(t)}
func TestAB(t *testing.T){tree(t)}
func TestB(t *testing.T){tree(t)}
func FuzzSeed(f *testing.F){f.Add("a");f.Add("b");f.Fuzz(func(t *testing.T,s string){})}
`})
	plan := committedPlan(t, dir)
	o := Options{Jobs: 1, Part: time.Hour, Count: 1, Timeout: time.Minute, NoCache: true}
	p := &pkg{ImportPath: plan.ModulePath, Dir: dir, bin: filepath.Join(t.TempDir(), "fixture.exe")}
	if err := p.build(t.Context(), o, false); err != nil {
		t.Fatal(err)
	}
	inventory := slices.Clone(p.tests)
	// Use the harness's RUN lines as an independent oracle for terminal events.
	oracle := func(expr string) ([]string, error) {
		cmd := exec.CommandContext(t.Context(), "go", "test", "-v", "-count=1", "-run", expr, ".")
		out, err := cmd.CombinedOutput()
		var names []string
		for line := range strings.SplitSeq(string(out), "\n") {
			if name, ok := strings.CutPrefix(line, "=== RUN   "); ok {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		if err != nil && !bytes.Contains(out, []byte("invalid regexp")) {
			t.Fatalf("%q: %v\n%s", expr, err, out)
		}
		return names, err
	}
	for _, expr := range []string{"", "TestA/x", "TestA/x/1|TestA/y/2", "TestA/x|TestB/y", "TestA/x|TestAB/y|^TestA$", "|TestB/y", "TestA/x|", "TestA//2", "TestA/", "TestB/a b", "TestB/a\u00a0b", `TestA/a\+b|TestB/x\|y`, "TestA/x]/1", "TestA/path/leaf", "Test(A|B)/[x/y]/1", `Test[[]/x|TestB/y`, "FuzzSeed/seed#1", "NoMatch", "TestA/x|Missing/[", "TestA/x|TestB/(", "TestA/\\", "TestA/["} {
		t.Run(expr, func(t *testing.T) {
			want, refErr := oracle(expr)
			f, err := ParseRunFilter(expr)
			if (err == nil) != (refErr == nil) {
				t.Fatalf("%q: got %v, oracle %v", expr, err, refErr)
			}
			if err != nil {
				return
			}
			for _, single := range []bool{false, true} {
				q := &pkg{ImportPath: p.ImportPath, Dir: dir, bin: p.bin, filtered: expr != ""}
				q.tests = f.selectNames(q, inventory)
				if single {
					if err := q.prepareSingle(Options{Run: expr}); err != nil {
						t.Fatal(err)
					}
				}
				var got []string
				for _, pt := range q.schedule(nil, time.Millisecond, single) {
					if single && expr != "" && pt.runRegexp() != expr {
						t.Fatal(pt.runRegexp())
					}
					obs, events, out, _, err := executePartWithRetry(t.Context(), pt, o)
					if err != nil {
						t.Fatal(err, out)
					}
					for _, name := range pt.tests {
						if q.partial[name] != obs.outcomes[name].partial {
							t.Fatal(name, obs)
						}
						if _, sampled := obs.samples[name]; sampled && q.partial[name] {
							t.Fatal("partial timing", name)
						}
					}
					got = append(got, eventNames(events)...)
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Fatalf("single=%v got %q want %q", single, got, want)
				}
				if expr == "TestA/x/1|TestA/y/2" && (slices.Contains(got, "TestA/x/2") || slices.Contains(got, "TestA/y/1") || !slices.Contains(got, "TestA/y/2")) {
					t.Fatal(got)
				}
			}
		})
	}

	t.Run("select-spot-retry", func(t *testing.T) {
		want, err := oracle("^TestA$/^x$/1|^TestB$/^y$/2")
		if err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"impact", "spot"} {
			for _, single := range []bool{false, true} {
				pp := planfmt.PackagePlan{Mode: "select", Tests: []string{"TestA", "TestB"}}
				if mode == "spot" {
					pp.Tests = pp.Tests[:1]
					pp.SpotTests = []string{"TestB"}
				}
				plan.Mode = mode
				plan.Packages[plan.ModulePath] = pp
				plan.PlanDigest = planfmt.ComputePlanDigest(&plan)
				opts := o
				opts.HasPlan, opts.Plan = true, &plan
				opts.Run = "TestA/^x$/1|TestB/^y$/2"
				if single {
					opts.NoSplit = "."
				}
				opts.Retry = 1
				opts.Env = append(os.Environ(), "RETRY_MARKER="+filepath.Join(t.TempDir(), "once"))
				result, err := Run(t.Context(), opts, nil)
				if err != nil || !result.OK || result.EffectiveMode != mode || len(result.FlakyTests) != 1 || result.FlakyTests[0].Test != "TestB" || !slices.Equal(eventNames(result.Events), want) || len(result.Slowest) > 0 {
					t.Fatalf("%v %+v want %q", err, result, want)
				}
				if mode == "spot" && (!slices.ContainsFunc(result.Events, func(ev planfmt.TestEvent) bool {
					return ev.Test == "TestB" && ev.SpotCheck && ev.FirstAttemptFailed && ev.Status == "flaky"
				}) || (result.Parts == 1) != single) {
					t.Fatal(result)
				}
			}
		}
	})
	t.Run("oversized", func(t *testing.T) {
		opts := o
		opts.NoSplit = "."
		opts.Run = "TestA/" + strings.Repeat("a", planfmt.MaxRunArgBytes)
		if _, err := ParseRunFilter(opts.Run); err != nil {
			t.Fatal(err)
		}
		if result, err := Run(t.Context(), opts, nil); err == nil || !strings.Contains(err.Error(), "exceeds") || result.Parts != 0 {
			t.Fatal(result, err)
		}
	})
}

func TestRunFilterSafety(t *testing.T) {
	for _, o := range []Options{{Plan: &planfmt.Plan{}}, {HasPlan: true}, {PlanLoadErr: errors.New("bad plan")}} {
		o.Failed = true
		if _, err := Run(t.Context(), o, nil); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatal(err)
		}
	}
	f, err := ParseRunFilter("TestA/x|TestB/y|TestC/z|TestC")
	if err != nil {
		t.Fatal(err)
	}
	p := &pkg{filtered: true, restricted: true}
	p.tests = f.selectNames(p, []string{"TestA", "TestB", "TestC"})
	if !p.partial["TestA"] || p.partial["TestC"] {
		t.Fatal(p.partial)
	}
	if got := (part{pkg: p, tests: p.tests[:2]}).runRegexp(); got != "^TestA$/x|^TestB$/y" {
		t.Fatal(got)
	}
	if windowsArgBytes(`a "b"`) != 9 {
		t.Fatal("Windows quoting")
	}
}
