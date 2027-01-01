package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestSplitColdWarmSinglePartAndArgLimit(t *testing.T) {
	t.Parallel()

	t.Run("zero_tests", func(t *testing.T) {
		p := &pkg{ImportPath: "example.com/empty"}
		if parts := p.split(nil, 8*time.Second, false); len(parts) != 0 {
			t.Fatalf("got %d parts for 0 tests, want 0", len(parts))
		}
	})

	t.Run("single_part_unfiltered_sets_allTests", func(t *testing.T) {
		p := &pkg{
			ImportPath: "example.com/small",
			tests:      []string{"TestA", "TestB", "TestC"},
		}
		parts := p.split(nil, 8*time.Second, false)
		if len(parts) != 1 || !parts[0].allTests {
			t.Fatalf("expected 1 part with allTests=true, got %+v", parts)
		}
	})

	t.Run("single_part_filtered_keeps_explicit_filter", func(t *testing.T) {
		p := &pkg{
			ImportPath: "example.com/small",
			tests:      []string{"TestA", "TestB"},
		}
		parts := p.split(nil, 8*time.Second, true)
		if len(parts) != 1 || parts[0].allTests {
			t.Fatalf("expected 1 part with allTests=false, got %+v", parts)
		}
	})

	t.Run("no_split_keeps_large_package_together_unfiltered", func(t *testing.T) {
		tests := make([]string, 60)
		for i := range tests {
			tests[i] = fmt.Sprintf("TestCase%03d", i)
		}
		p := &pkg{ImportPath: "example.com/gpu", tests: tests}
		parts := p.singlePart(nil, false)
		if len(parts) != 1 || !parts[0].allTests || len(parts[0].tests) != 60 {
			t.Fatalf("unexpected singlePart: %+v", parts)
		}
	})

	t.Run("caps_run_arg_bytes", func(t *testing.T) {
		tests := make([]string, 2000)
		for i := range tests {
			tests[i] = fmt.Sprintf("TestVeryLongDescriptiveNameForArgLimit_%04d", i)
		}
		p := &pkg{ImportPath: "example.com/huge", tests: tests}
		took := make(map[string]time.Duration, len(tests))
		for _, name := range tests {
			took[name] = time.Millisecond
		}
		f, _ := ParseRunFilter("/sub_case")
		f.selectNames(p, tests)
		parts := p.split(took, 10*time.Second, true)
		if len(parts) < 3 {
			t.Fatalf("expected >= 3 parts to satisfy MaxRunArgBytes, got %d", len(parts))
		}
		var seen []string
		for i, pt := range parts {
			re := pt.runRegexp()
			if n := len(re); n > planfmt.MaxRunArgBytes {
				t.Fatalf("part %d runRegexp length %d exceeds cap %d", i, n, planfmt.MaxRunArgBytes)
			}
			if !strings.HasSuffix(re, "/sub_case") {
				t.Fatalf("part %d runRegexp missing subtest suffix: %q", i, re)
			}
			seen = append(seen, pt.tests...)
		}
		slices.Sort(seen)
		slices.Sort(tests)
		if !slices.Equal(seen, tests) {
			t.Fatalf("byte-capped split lost or duplicated tests")
		}
	})
}

func TestWriteAndAppendSummary(t *testing.T) {
	t.Parallel()

	o := Options{Slowest: 2, Title: "test-core"}
	stats := RunResult{
		OK:         false,
		Packages:   5,
		Parts:      10,
		Elapsed:    12500 * time.Millisecond,
		Built:      2100 * time.Millisecond,
		FailedPkgs: []string{"example.com/mod/pkg/a", "example.com/mod"},
		modPrefix:  "example.com/mod",
		Slowest: slowestRows(map[string]map[string]time.Duration{
			"example.com/mod/pkg/a": {
				planfmt.SetupTimingKey: 200 * time.Millisecond,
				"TestSlow":             9500 * time.Millisecond,
				"TestFast":             100 * time.Millisecond,
				"TestMid":              3200 * time.Millisecond,
			},
		}, o.Slowest),
	}

	var buf bytes.Buffer
	if err := writeSummary(&buf, o, stats); err != nil {
		t.Fatalf("writeSummary: %v", err)
	}
	got := buf.String()
	for _, want := range []string{
		"### test-core",
		"`FAIL` — 5 packages in 10 parts, 12.5s (2.1s building)",
		"- `pkg/a`",
		"- `.`",
		"| 9.50 | `pkg/a` | `TestSlow` |",
		"| 3.20 | `pkg/a` | `TestMid` |",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "TestFast") {
		t.Fatalf("summary exceeded slowest=2 limit:\n%s", got)
	}

	path := filepath.Join(t.TempDir(), "summary.md")
	if err := appendSummary(path, o, stats); err != nil {
		t.Fatalf("appendSummary: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "### test-core") {
		t.Fatalf("appendSummary output invalid: err=%v data=%q", err, data)
	}
}

func TestRunSubtestFilterAndPlanIntersection(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod", "module example.com/subfilter\n\ngo 1.25\n")
	write("pkg/p_test.go", `package pkg

import "testing"

func TestAlpha(t *testing.T) {
	t.Run("want", func(t *testing.T) {})
	t.Run("forbidden", func(t *testing.T) {
		t.Fatal("forbidden subtest should not run")
	})
}

func TestBeta(t *testing.T) {
	t.Fatal("TestBeta should not run")
}
`)

	t.Chdir(dir)

	// 1. -run with subtest filter must execute only TestAlpha/want.
	ev1 := filepath.Join(t.TempDir(), "events1.jsonl")
	ok, err := run(context.Background(), Options{
		Jobs:       2,
		Part:       8 * time.Second,
		Count:      1,
		Timeout:    time.Minute,
		Run:        "TestAlpha/want",
		NoCache:    true,
		EventsPath: ev1,
	}, []string{"./..."})
	if err != nil || !ok {
		t.Fatalf("run(-run TestAlpha/want): ok=%v err=%v", ok, err)
	}
	events1, m, err := planfmt.ReadEventsAndManifest(ev1)
	if m == nil || !m.Completed || !m.Filtered || m.Count != 1 || m.EventCount != len(events1) || m.BuildIdentityDigest == "" || !slices.Equal(m.DiscoveredInventory["example.com/subfilter/pkg"], []string{"TestAlpha", "TestBeta"}) {
		t.Fatalf("filtered inventory: %+v %v", m, err)
	}
	if err != nil {
		t.Fatalf("ReadEventsJSONL(ev1): %v", err)
	}
	var ran1 []string
	for _, ev := range events1 {
		ran1 = append(ran1, ev.Test)
	}
	if !slices.Contains(ran1, "TestAlpha/want") || slices.Contains(ran1, "TestAlpha/forbidden") || slices.Contains(ran1, "TestBeta") {
		t.Fatalf("unexpected subtests executed: %v", ran1)
	}

	// 2. -plan select + -run must intersect without falsely widening to TestBeta.
	planPath := filepath.Join(t.TempDir(), "plan.json")
	plan := committedPlan(t, dir)
	plan.Packages["example.com/subfilter/pkg"] = planfmt.PackagePlan{Mode: "select", Tests: []string{"TestAlpha", "TestBeta"}}
	if err := planfmt.WritePlan(planPath, &plan); err != nil {
		t.Fatal(err)
	}
	ev2 := filepath.Join(t.TempDir(), "events2.jsonl")
	ok, err = run(context.Background(), Options{
		Jobs:       2,
		Part:       8 * time.Second,
		Count:      1,
		Timeout:    time.Minute,
		Run:        "TestAlpha/want",
		PlanPath:   planPath,
		NoCache:    true,
		EventsPath: ev2,
	}, []string{"./..."})
	if err != nil || !ok {
		t.Fatalf("run(-plan + -run): ok=%v err=%v", ok, err)
	}
	events2, err := planfmt.ReadEventsJSONL(ev2)
	if err != nil {
		t.Fatalf("ReadEventsJSONL(ev2): %v", err)
	}
	for _, ev := range events2 {
		if ev.Test == "TestBeta" || ev.Test == "TestAlpha/forbidden" {
			t.Fatalf("-plan + -run ran unexpected test: %+v", ev)
		}
	}
}

func TestConfigAutoDiscoveryNoSplitAndOverrides(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("go.mod", "module example.com/cfgdemo\n\ngo 1.25\n")
	write(".github/testtools.yaml", `version: 1
tests:
  no_split:
    - pkg/...
  part: 1ms
`)
	// Package has 4 tests whose cold cost is 4*300ms = 1.2s >> 1ms,
	// so without tests.no_split it would split into 4 parts; with tests.no_split it stays 1 part.
	write("pkg/sub/s_test.go", `package sub

import "testing"

func TestOne(t *testing.T)   {}
func TestTwo(t *testing.T)   {}
func TestThree(t *testing.T) {}
func TestFour(t *testing.T)  {}
`)

	t.Chdir(dir)

	// 1. Auto-discovered .github/testtools.yaml applies tests.no_split -> 1 part.
	sum1 := filepath.Join(t.TempDir(), "sum1.md")
	ok, err := run(context.Background(), Options{
		Jobs:    2,
		Part:    8 * time.Second,
		Count:   1,
		Timeout: time.Minute,
		NoCache: true,
		Summary: sum1,
	}, []string{"./..."})
	if err != nil || !ok {
		t.Fatalf("run(auto-config): ok=%v err=%v", ok, err)
	}
	data1, err := os.ReadFile(sum1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data1), "1 packages in 1 parts") {
		t.Fatalf("expected tests.no_split to keep pkg/sub in 1 part, got summary:\n%s", data1)
	}

	// 2. -no-config ignores tests.no_split, so -part=1ms splits into 4 parts.
	sum2 := filepath.Join(t.TempDir(), "sum2.md")
	ok, err = run(context.Background(), Options{
		Jobs:     2,
		Part:     time.Millisecond,
		PartSet:  true,
		Count:    1,
		Timeout:  time.Minute,
		NoCache:  true,
		NoConfig: true,
		Summary:  sum2,
	}, []string{"./..."})
	if err != nil || !ok {
		t.Fatalf("run(-no-config): ok=%v err=%v", ok, err)
	}
	data2, err := os.ReadFile(sum2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data2), "1 packages in 4 parts") {
		t.Fatalf("expected -no-config with -part=1ms to split into 4 parts, got summary:\n%s", data2)
	}
}

func TestRetryFlakyJUnitAndFailFast(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	markerPath := filepath.Join(dir, "flaky_once.marker")
	write("go.mod", "module example.com/retrydemo\n\ngo 1.25\n")
	write("pkg/flaky_test.go", fmt.Sprintf(`package pkg

import (
	"os"
	"testing"
)

func TestStable(t *testing.T) {}

func TestFlakyOnce(t *testing.T) {
	marker := %q
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		_ = os.WriteFile(marker, []byte("1"), 0o644)
		t.Fatal("first attempt fails")
	}
}
`, markerPath))

	t.Chdir(dir)

	evPath := filepath.Join(t.TempDir(), "events.jsonl")
	junitPath := filepath.Join(t.TempDir(), "junit.xml")
	sumPath := filepath.Join(t.TempDir(), "summary.md")

	ok, err := run(context.Background(), Options{
		Jobs:       2,
		BuildJobs:  2,
		Part:       8 * time.Second,
		Count:      1,
		Timeout:    time.Minute,
		NoCache:    true,
		NoConfig:   true,
		Retry:      1,
		RetrySet:   true,
		EventsPath: evPath,
		JunitPath:  junitPath,
		Summary:    sumPath,
	}, []string{"./..."})
	if err != nil || !ok {
		t.Fatalf("run(-retry 1): ok=%v err=%v", ok, err)
	}

	events, err := planfmt.ReadEventsJSONL(evPath)
	if err != nil {
		t.Fatalf("ReadEventsJSONL: %v", err)
	}
	foundFlaky := false
	for _, ev := range events {
		if ev.Test == "TestFlakyOnce" && ev.Status == "flaky" {
			foundFlaky = true
		}
	}
	if !foundFlaky {
		t.Fatalf("expected flaky event for TestFlakyOnce, got %+v", events)
	}
	junitData, err := os.ReadFile(junitPath)
	if err != nil || !strings.Contains(string(junitData), `name="TestFlakyOnce"`) || !strings.Contains(string(junitData), `failures="0"`) {
		t.Fatalf("unexpected junit xml: err=%v\n%s", err, junitData)
	}
	sumData, err := os.ReadFile(sumPath)
	if err != nil || !strings.Contains(string(sumData), "Flaky tests (passed on retry):") || !strings.Contains(string(sumData), "TestFlakyOnce") {
		t.Fatalf("unexpected summary:\n%s", sumData)
	}

	// Verify -failfast returns ok=false cleanly on persistent failure.
	write("pkg/always_fail_test.go", `package pkg
import "testing"
func TestAlwaysFail(t *testing.T) { t.Fatal("boom") }
`)
	ok, err = run(context.Background(), Options{
		Jobs:     2,
		Part:     8 * time.Second,
		Count:    1,
		Timeout:  time.Minute,
		NoCache:  true,
		NoConfig: true,
		FailFast: true,
	}, []string{"./..."})
	if err != nil || ok {
		t.Fatalf("run(-failfast): expected ok=false err=nil, got ok=%v err=%v", ok, err)
	}
}

func committedPlan(t *testing.T, dir string) planfmt.Plan {
	t.Helper()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "baseline")
	mod := (Options{}).modulePath(t.Context())
	cfg, err := config.Load("", dir, false, dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := indexfmt.CurrentBuildIdentity(t.Context(), dir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return planfmt.Plan{
		Scope: "single", SymbolKeyVersion: 2, SchemaVersion: planfmt.SchemaVersion, Mode: "impact",
		HeadCommit: gitIn(t, dir, "rev-parse", "HEAD"),
		ModulePath: mod, ConfigDigest: cfg.PlanDigest(mod), BuildIdentityDigest: id.Digest(),
		Packages: make(map[string]planfmt.PackagePlan),
	}
}

func TestVerifyBeforeBuildOnly(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod":     "module example.com/check\n\ngo 1.25\n",
		"x_test.go":  "package check\nimport \"testing\"\nfunc TestMustRun(t *testing.T) { t.Fail() }\n",
		"tracked":    "baseline",
		".gitignore": "generated_test.go\n",
	})
	base := committedPlan(t, dir)
	base.Packages[base.ModulePath] = planfmt.PackagePlan{Mode: "build_only"}
	for _, name := range []string{"valid", "ignored", "spot", "missing head", "wrong head", "tracked", "untracked", "module", "tags", "identity", "config", "digest", "race", "short", "count"} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			o := Options{
				Count: 1, Timeout: time.Minute,
				PlanPath:   filepath.Join(tmp, "plan.json"),
				EventsPath: filepath.Join(tmp, "events.jsonl"),
				CachePath:  filepath.Join(tmp, "cache.json"),
			}
			p := base
			switch name {
			case "spot":
				p.Mode = "spot"
			case "ignored":
				writeFiles(t, dir, map[string]string{"generated_test.go": "package check\nimport \"testing\"\nfunc TestGenerated(t *testing.T){t.Fail()}\n"})
				t.Cleanup(func() { os.Remove("generated_test.go") })
			case "missing head":
				p.HeadCommit = ""
			case "wrong head":
				p.HeadCommit = "other"
			case "tracked", "untracked":
				writeFiles(t, dir, map[string]string{name: "dirty"})
				t.Cleanup(func() {
					if name == "tracked" {
						gitIn(t, dir, "restore", "tracked")
					} else if err := os.Remove("untracked"); err != nil {
						t.Fatal(err)
					}
				})
			case "module":
				p.ModulePath = ""
			case "tags":
				o.Tags = "extra"
			case "identity":
				p.BuildIdentityDigest = "other"
			case "config":
				writeFiles(t, tmp, map[string]string{"other.yaml": "version: 1\ntests:\n  always_all: [./...]\n"})
				o.ConfigPath = filepath.Join(tmp, "other.yaml")
			case "race":
				id, err := indexfmt.CurrentBuildIdentity(t.Context(), dir, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				if id.CGOEnabled != "1" {
					t.Skip("race builds require cgo")
				}
				o.Race = true
			case "short":
				o.Short = true
			case "count":
				o.Count = 2
			}
			p.PlanDigest = planfmt.ComputePlanDigest(&p)
			if name == "digest" {
				p.PlanDigest = "other"
			}
			if err := planfmt.WritePlan(o.PlanPath, &p); err != nil {
				t.Fatal(err)
			}
			ok, err := run(t.Context(), o, []string{"."})
			if err != nil || ok != (name == "valid" || name == "spot") {
				t.Fatalf("ok=%v err=%v", ok, err)
			}
			if ok {
				_, m, err := planfmt.ReadEventsAndManifest(o.EventsPath)
				if err != nil || m == nil || m.PlanDigest != p.PlanDigest || m.CheckoutDigest != p.HeadCommit || !slices.Equal(m.DiscoveredInventory[p.ModulePath], []string{"TestMustRun"}) {
					t.Fatalf("build_only inventory: %+v %v", m, err)
				}
				return
			}
			events, err := planfmt.ReadEventsJSONL(o.EventsPath)
			if err != nil {
				t.Fatal(err)
			}
			if name == "ignored" && !slices.ContainsFunc(events, func(e planfmt.TestEvent) bool { return e.Test == "TestGenerated" && e.Status == "fail" }) {
				t.Fatalf("ignored failure missing: %+v", events)
			}
			if !slices.ContainsFunc(events, func(e planfmt.TestEvent) bool { return e.Test == "TestMustRun" && e.Status == "fail" }) {
				t.Fatalf("expected TestMustRun failure, got %+v", events)
			}
			if _, err := os.Stat(o.CachePath); !os.IsNotExist(err) {
				t.Fatalf("unexpected cache status: %v", err)
			}
		})
	}
}

func TestLookupEnv(t *testing.T) {
	const key = "GGSTAXX_NO_VERDICT_CACHE"
	env := []string{key + "=0", "ggstaxx_no_verdict_cache=1"}
	if lookupEnv(env, key, true) != "1" || lookupEnv(env, key, false) != "0" {
		t.Fatal("wrong case matching or precedence")
	}
	if got := lookupEnv(append(env, key+"="), key, true); got != "" {
		t.Fatalf("empty override ignored: %q", got)
	}
}

func TestGoFlagsDiagnostics(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod":    "module example.com/flags\n\ngo 1.25\n",
		"p_test.go": "package flags\nimport \"testing\"\nfunc TestA(t *testing.T){}\n",
	})
	const flags = "-ldflags=-secretCompilerValue"
	for _, source := range []string{"child", "ambient"} {
		t.Run(source, func(t *testing.T) {
			tmp := t.TempDir()
			var logs bytes.Buffer
			o := Options{EventsPath: filepath.Join(tmp, "events.jsonl"), JunitPath: filepath.Join(tmp, "junit.xml"), NoCache: true, Stdout: &logs, Stderr: &logs}
			if source == "child" {
				o.Env = append(os.Environ(), "GOFLAGS="+flags)
			} else {
				t.Setenv("GOFLAGS", flags)
			}
			ok, err := run(t.Context(), o, []string{"."})
			if err != nil || ok {
				t.Fatalf("expected build failure: %v %v", ok, err)
			}
			events, err := planfmt.ReadEventsJSONL(o.EventsPath)
			if err != nil || len(events) != 1 || events[0].Status != "build_fail" || !strings.Contains(events[0].Detail, "[REDACTED_GOFLAGS]") {
				t.Fatalf("diagnostics: %+v %v", events, err)
			}
			for _, path := range []string{o.EventsPath, o.JunitPath} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				logs.Write(data)
			}
			if strings.Contains(logs.String(), "secretCompilerValue") {
				t.Fatal("GOFLAGS leaked")
			}
		})
	}
}

func TestShadowManifestCompatibility(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{"go.mod": "module example.com/shadow\n\ngo 1.25\n", "p_test.go": "package p\nimport \"testing\"\nfunc TestA(t *testing.T){}\n"})
	p := committedPlan(t, dir)
	p.Mode = "shadow"
	p.Packages[p.ModulePath] = planfmt.PackagePlan{Mode: "all"}
	p.PlanDigest = planfmt.ComputePlanDigest(&p)
	o := Options{NoCache: true, PlanPath: filepath.Join(tmp, "plan"), EventsPath: filepath.Join(tmp, "events"), Count: 1, Timeout: time.Minute}
	if err := planfmt.WritePlan(o.PlanPath, &p); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"clean", "short", "race", "dirty"} {
		t.Run(name, func(t *testing.T) {
			o.Short, o.Race = name == "short", name == "race"
			if o.Race {
				id, err := indexfmt.CurrentBuildIdentity(t.Context(), dir, "", nil)
				if err != nil {
					t.Fatal(err)
				}
				if id.CGOEnabled != "1" {
					t.Skip("race needs cgo")
				}
			}
			if name == "dirty" {
				writeFiles(t, dir, map[string]string{"dirty": "x"})
			}
			if ok, err := run(t.Context(), o, nil); err != nil || !ok {
				t.Fatal(ok, err)
			}
			_, m, err := planfmt.ReadEventsAndManifest(o.EventsPath)
			if err != nil || m == nil || m.Incompatible != (name != "clean") || m.BuildIdentityDigest != p.BuildIdentityDigest || m.CheckoutDigest != p.HeadCommit {
				t.Fatal(m, err)
			}
		})
	}
}

func run(ctx context.Context, o Options, patterns []string) (bool, error) {
	if o.PlanPath != "" {
		o.HasPlan = true
		o.Plan, o.PlanLoadErr = planfmt.ReadPlan(o.PlanPath)
	}
	result, err := Run(ctx, o, patterns)
	if result.EffectiveMode != "" {
		Report(o, result)
	}
	return result.OK, err
}

func TestNoSplitWidensHelperPlanBeforeBuild(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod":    "module example.com/helpers\n\ngo 1.25\n",
		"x_test.go": "package helpers\nimport \"testing\"\nfunc TestOne(t *testing.T){}\nfunc TestTwo(t *testing.T){}",
	})
	p := committedPlan(t, dir)
	for _, pp := range []planfmt.PackagePlan{
		{Mode: "build_only", HelperNarrowed: true},
		{Mode: "select", Tests: []string{"TestOne"}, HelperNarrowed: true},
		{Mode: "select", Tests: []string{"TestOne"}},
	} {
		p.Packages[p.ModulePath] = pp
		plan := filepath.Join(t.TempDir(), "plan.json")
		if err := planfmt.WritePlan(plan, &p); err != nil {
			t.Fatal(err)
		}
		events := filepath.Join(t.TempDir(), "events.jsonl")
		ok, err := run(t.Context(), Options{Jobs: 1, Count: 1, Timeout: time.Minute, Part: time.Second, PlanPath: plan, NoSplit: "helpers$", NoCache: true, EventsPath: events}, []string{"./..."})
		if err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		got, err := planfmt.ReadEventsJSONL(events)
		want := 1
		if pp.HelperNarrowed {
			want = 2
		}
		if err != nil || len(got) != want {
			t.Fatalf("%+v: %v %v", pp, got, err)
		}
	}
}

func TestSettledSummary(t *testing.T) {
	r := RunResult{Events: []planfmt.TestEvent{
		{Package: "z", Test: "TestParent/child", Parent: "TestParent", Status: "fail", Output: "secret"},
		{Package: "z", Test: "TestParent", Parent: "TestParent", Status: "fail", Detail: "secret"},
		{Package: "z", Test: "TestPass", Parent: "TestPass", Status: "pass"},
		{Package: "z", Test: "TestPass", Parent: "TestPass", Status: "pass"},
		{Package: "z", Test: "TestSkip", Parent: "TestSkip", Status: "skip"},
		{Package: "z", Test: "TestRetry", Parent: "TestRetry", Status: "flaky"},
		{Package: "z", Test: "TestCache", Parent: "TestCache", Status: "pass", Cached: true},
		{Package: "z", Test: "TestSpot", Parent: "TestSpot", Status: "fail", Contradiction: true},
		{Package: "z", Status: "no_event", VerdictContradiction: true},
		{Package: "c", Status: "timeout"},
		{Package: "b", Status: "panic"},
		{Package: "a", Status: "build_fail"},
	}}
	r.summarizeEvents("")
	if r.Passed != 1 || r.Skipped != 1 || r.Flaky != 1 || r.Failed != 2 || len(r.Failures) != 7 || r.Failures[0].Package != "a" || strings.Contains(fmt.Sprint(r.Failures), "secret") {
		t.Fatalf("%+v", r)
	}
}

func TestPreflightDoesNotWriteVerdicts(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{"go.mod": "module example.com/preflight\n\ngo 1.25\n", "p_test.go": "package p\nimport \"testing\"\nfunc TestMustNotRun(t *testing.T){t.Fail()}\n"})
	plan := committedPlan(t, dir)
	depth := 1
	plan.Packages[plan.ModulePath] = planfmt.PackagePlan{Mode: "all", Depth: &depth}
	plan.PlanDigest = planfmt.ComputePlanDigest(&plan)
	tmp := t.TempDir()
	o := Options{Plan: &plan, HasPlan: true, MaxDepthSet: true, Count: 1, NoCache: true, EventsPath: filepath.Join(tmp, "events.jsonl"), Verdicts: VerdictOptions{Enabled: true, Explicit: true, Out: filepath.Join(tmp, "verdicts")}}
	r, err := Run(t.Context(), o, nil)
	if err != nil || !r.OK || !r.Manifest.Preflight || r.Manifest.Completed || r.Packages != 0 || len(plan.Packages) != 1 || !slices.Equal(r.Manifest.OmittedPackages, []string{plan.ModulePath}) {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := os.Stat(o.Verdicts.Out); !os.IsNotExist(err) {
		t.Fatal("preflight exported verdicts")
	}
}
