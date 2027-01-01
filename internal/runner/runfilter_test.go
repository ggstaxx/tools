package runner

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

var differentialFilters = []string{"", "TestA/x", "TestA/x/1|TestA/y/2", "TestA/x|TestB/y", "TestA/x|TestAB/y|^TestA$", "|TestB/y", "TestA/x|", "TestA//2", "TestA/", "TestB/a b", "TestB/a\u00a0b", `TestA/a\+b|TestB/x\|y`, "TestA/x]/1", "TestA/path/leaf", "Test(A|B)/[x/y]/1", `Test[[]/x|TestB/y`, "FuzzSeed/seed#1", "NoMatch", "TestA/x|Missing/[", "TestA/x|TestB/(", "TestA/\\", "TestA/["}

func TestRunFilterDifferential(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/filter\n\ngo 1.25\n",
		"filter_test.go": `package filter
import ("os";"testing")
func tree(t *testing.T){
 for _,n:=range []string{"x","y","extra-x","xylo","a b","a+b","x|y","path/leaf","x]","["} {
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
	for _, expr := range differentialFilters {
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

	for _, expr := range []string{"^TestB$/x|^TestA$/[[]", "^TestB$/x|^TestA$/y|^Test(A|B)$/[[]"} {
		t.Run(expr, func(t *testing.T) {
			want, err := oracle(expr)
			if err != nil {
				t.Fatal(err)
			}
			f, err := ParseRunFilter(expr)
			if err != nil {
				t.Fatal(err)
			}
			for _, single := range []bool{false, true} {
				q := &pkg{ImportPath: p.ImportPath, Dir: dir, bin: p.bin, filtered: true, restricted: true}
				q.tests = f.selectNames(q, inventory)
				if single {
					if err := q.prepareSingle(Options{Run: expr}); err != nil {
						t.Fatal(err)
					}
				}
				parts := q.schedule(nil, time.Hour, single)
				if len(parts) != 1 || len(parts[0].tests) != 2 {
					t.Fatal(parts)
				}
				_, events, out, _, err := executePartWithRetry(t.Context(), parts[0], o)
				if err != nil || !slices.Equal(eventNames(events), want) {
					t.Fatalf("single=%v %q: %v %s want %q", single, parts[0].runRegexp(), err, out, want)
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

func TestWidenedSpotPartial(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/spot\n\ngo 1.25\n",
		"spot_test.go": `package spot
import "testing"
func TestSpot(t *testing.T){t.Run("child",func(t *testing.T){})}`})
	plan := committedPlan(t, dir)
	plan.Mode = "spot"
	plan.Packages[plan.ModulePath] = planfmt.PackagePlan{Mode: "select", Tests: []string{"TestMissing"}, SpotTests: []string{"TestSpot"}}
	plan.PlanDigest = planfmt.ComputePlanDigest(&plan)
	var warnings bytes.Buffer
	o := Options{Count: 1, Plan: &plan, HasPlan: true, Run: "^TestSpot$/child", NoCache: true, EventsPath: filepath.Join(t.TempDir(), "events.jsonl"), Stderr: &warnings}
	result, err := Run(t.Context(), o, nil)
	if err != nil || !result.OK || !strings.Contains(warnings.String(), "missing from inventory") {
		t.Fatal(err, result, warnings.String())
	}
	events, err := planfmt.ReadEventsJSONL(o.EventsPath)
	if err != nil || !slices.ContainsFunc(events, func(ev planfmt.TestEvent) bool {
		return ev.Test == "TestSpot" && ev.Partial && !ev.SpotCheck && ev.Status == "pass"
	}) {
		t.Fatal(err, events)
	}
}

func TestMixedRetryRetainsExplicitSpotFailure(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/spot\n\ngo 1.25\n",
		"spot_test.go": `package spot
import ("os";"testing")
func TestImpacted(t *testing.T){
 t.Run("x",func(t *testing.T){
 if _,err:=os.Stat("once"); err==nil {os.Exit(2)}
 if err:=os.WriteFile("once",nil,0600);err!=nil{t.Fatal(err)}
 t.Fail()
 })
}
func TestSpot(t *testing.T){t.Run("y",func(t *testing.T){t.Fail()})}`})
	plan := committedPlan(t, dir)
	plan.Mode = "spot"
	plan.Packages[plan.ModulePath] = planfmt.PackagePlan{Mode: "select", Tests: []string{"TestImpacted"}, SpotTests: []string{"TestSpot"}}
	plan.PlanDigest = planfmt.ComputePlanDigest(&plan)
	result, err := Run(t.Context(), Options{Count: 1, Plan: &plan, HasPlan: true, Run: "TestImpacted/x|TestSpot/y", NoSplit: ".", Retry: 1, NoCache: true}, nil)
	if err != nil || result.OK || len(result.Contradictions) != 1 || !slices.ContainsFunc(result.Events, func(ev planfmt.TestEvent) bool { return ev.Test == "" && ev.ProcessScope == "mixed" }) {
		t.Fatal(err, result)
	}
	if ev := result.Contradictions[0]; ev.Test != "TestSpot" || !ev.FirstAttemptFailed || ev.Status != "fail" || !ev.Partial {
		t.Fatal(ev)
	}
}

func FuzzSplitRunFilter(f *testing.F) {
	for _, expr := range differentialFilters {
		f.Add(expr)
	}
	f.Add("^TestA$/^a$/^c$|^TestA$/^b$/^d$")
	f.Fuzz(func(t *testing.T, expr string) {
		if len(expr) > 4096 {
			return
		}
		// Build the expected boundaries before parsing. Keep the literal
		// printable so testing's name rewrite cannot introduce new escapes.
		raw := strings.Map(func(r rune) rune {
			if r < '!' || r > '~' {
				return 'x'
			}
			return r
		}, expr)
		literal := strings.ReplaceAll(regexp.QuoteMeta(raw), "/", `\/`)
		want := [][]string{{"^TestA$", literal, `a\/b\|c`}, {"^TestB$", `[/|]`, `(x/y|z)`, ""}}
		generated := strings.Join(want[0], "/") + "|" + strings.Join(want[1], "/")
		got := splitRegexp(generated)
		if !slices.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Fatalf("split %q into %q, want %q", generated, got, want)
		}
		parsed, err := ParseRunFilter(generated)
		if err != nil || len(parsed.branches) != len(want) || !parsed.hasTail {
			t.Fatal(generated, parsed, err)
		}
		p := &pkg{}
		names := parsed.selectNames(p, []string{"TestA", "TestB"})
		if rendered := (part{pkg: p, tests: names}).runRegexp(); rendered != generated {
			t.Fatalf("rendered %q, want %q", rendered, generated)
		}

		seqs := splitRegexp(expr)
		var rebuilt []string
		valid, tail := true, false
		for _, seq := range seqs {
			if len(seq) == 0 {
				t.Fatal("empty branch")
			}
			rebuilt = append(rebuilt, strings.Join(seq, "/"))
			tail = tail || len(seq) > 1
			for _, segment := range seq {
				if _, err := regexp.Compile(rewrite(segment)); err != nil {
					valid = false
				}
			}
		}
		if strings.Join(rebuilt, "|") != expr {
			t.Fatal("split lost input")
		}
		filter, err := ParseRunFilter(expr)
		if valid != (err == nil) {
			t.Fatal(expr, err)
		}
		if !valid {
			return
		}
		if filter.hasTail != tail || len(filter.branches) != len(seqs) {
			t.Fatal(filter)
		}
		for i, b := range filter.branches {
			if b.top.String() != rewrite(seqs[i][0]) || b.tail != strings.TrimPrefix(rebuilt[i], seqs[i][0]) {
				t.Fatal(b)
			}
		}
	})
}

func TestProbeBranches(t *testing.T) {
	p := &pkg{probe: true, filtered: true, tests: []string{"T", "U"}, previous: map[string]FailureEntry{
		"T": {Gen: 1, Subtests: []string{"a/c", "b/d"}},
		"U": {Gen: 2, Subtests: []string{"한//x+y#01/"}},
	}}
	parts := p.schedule(nil, time.Hour, false)
	const first = "^T$/^a$/^c$|^T$/^b$/^d$"
	const second = `^U$/^한$/^$/^x\+y#01$/^$`
	if len(parts) != 2 || parts[0].runRegexp() != first || parts[1].runRegexp() != second {
		t.Fatal(parts)
	}
	if got := p.schedule(nil, time.Hour, true)[0].runRegexp(); got != first+"|"+second {
		t.Fatal(got)
	}
	p.previous["T"] = FailureEntry{Gen: 3, Subtests: []string{strings.Repeat("+", planfmt.MaxRunArgBytes)}}
	if err := p.prepareSingle(Options{Failed: true, Subtests: true}); err == nil {
		t.Fatal("widened oversized probe")
	}
}
