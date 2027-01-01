package planfmt

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestApplyPackagePlan(t *testing.T) {
	t.Parallel()

	discovered := []string{"TestAlpha", "TestBeta", "TestGamma"}

	t.Run("nil_or_non_impact_runs_all", func(t *testing.T) {
		mode, sel, filtered, warn := ApplyPackagePlan(nil, "pkg/a", discovered)
		if mode != "all" || filtered || warn != "" || !slices.Equal(sel, discovered) {
			t.Fatalf("got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
		shadow := &Plan{SchemaVersion: SchemaVersion, Mode: "shadow"}
		mode, sel, filtered, warn = ApplyPackagePlan(shadow, "pkg/a", discovered)
		if mode != "all" || filtered || warn != "" || !slices.Equal(sel, discovered) {
			t.Fatalf("shadow got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
	})

	t.Run("select_valid_sets_filtered_true", func(t *testing.T) {
		plan := &Plan{
			SchemaVersion: SchemaVersion,
			Mode:          "impact",
			Packages: map[string]PackagePlan{
				"pkg/a": {Mode: "select", Tests: []string{"TestGamma", "TestAlpha"}},
			},
		}
		mode, sel, filtered, warn := ApplyPackagePlan(plan, "pkg/a", discovered)
		if mode != "select" || !filtered || warn != "" {
			t.Fatalf("got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
		want := []string{"TestAlpha", "TestGamma"}
		if !slices.Equal(sel, want) {
			t.Fatalf("selected = %v, want %v", sel, want)
		}
	})

	t.Run("build_only_runs_zero_tests", func(t *testing.T) {
		plan := &Plan{
			SchemaVersion: SchemaVersion,
			Mode:          "impact",
			Packages: map[string]PackagePlan{
				"pkg/a": {Mode: "build_only"},
			},
		}
		mode, sel, filtered, warn := ApplyPackagePlan(plan, "pkg/a", discovered)
		if mode != "build_only" || len(sel) != 0 || filtered || warn != "" {
			t.Fatalf("got (%q, %v, %v, %q)", mode, sel, filtered, warn)
		}
	})

	wideningCases := []struct {
		name string
		pkgs map[string]PackagePlan
	}{
		{"missing_package", map[string]PackagePlan{"pkg/other": {Mode: "all"}}},
		{"unknown_mode", map[string]PackagePlan{"pkg/a": {Mode: "skip"}}},
		{"empty_select", map[string]PackagePlan{"pkg/a": {Mode: "select"}}},
		{"empty_name", map[string]PackagePlan{"pkg/a": {Mode: "select", Tests: []string{""}}}},
		{"duplicate_name", map[string]PackagePlan{"pkg/a": {Mode: "select", Tests: []string{"TestAlpha", "TestAlpha"}}}},
		{"unknown_test", map[string]PackagePlan{"pkg/a": {Mode: "select", Tests: []string{"TestAlpha", "TestMissing"}}}},
	}
	for _, tc := range wideningCases {
		t.Run("widen_"+tc.name, func(t *testing.T) {
			plan := &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: tc.pkgs}
			mode, sel, filtered, warn := ApplyPackagePlan(plan, "pkg/a", discovered)
			if mode != "all" || filtered || warn == "" || !slices.Equal(sel, discovered) {
				t.Fatalf("%s: expected fail-open to all with warning, got (%q, %v, %v, %q)", tc.name, mode, sel, filtered, warn)
			}
		})
	}
}

func TestReadWritePlan(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "plan.json")
	orig := &Plan{
		SchemaVersion: SchemaVersion,
		Mode:          "impact",
		Packages:      map[string]PackagePlan{"pkg/a": {Mode: "select", Tests: []string{"TestA"}}},
	}
	if err := WritePlan(path, orig); err != nil {
		t.Fatalf("WritePlan: %v", err)
	}
	got, err := ReadPlan(path)
	if err != nil {
		t.Fatalf("ReadPlan: %v", err)
	}
	if got.Mode != orig.Mode || !slices.Equal(got.Packages["pkg/a"].Tests, []string{"TestA"}) {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, body := range map[string]string{
		"bad_json":    `{`,
		"bad_version": `{"schema_version":2,"mode":"full"}`,
		"bad_mode":    `{"schema_version":5,"scope":"single","symbol_key_version":2,"mode":"bogus"}`,
		"empty_pkgs":  `{"schema_version":5,"scope":"single","symbol_key_version":2,"mode":"impact","packages":{}}`,
	} {
		if _, err := ReadPlan(write(name+".json", body)); err == nil {
			t.Fatalf("ReadPlan(%s) unexpectedly succeeded", name)
		}
	}
}

func TestParseTestOutputEvents(t *testing.T) {
	t.Parallel()

	hugeLog := strings.Repeat("x", 128*1024)
	out := strings.Join([]string{
		"=== RUN   TestOne",
		hugeLog,
		"    --- SKIP: TestOne/sub_skip (0.01s)",
		"    --- FAIL: TestOne/sub_fail (0.05s)",
		"--- FAIL: TestOne (0.20s)",
		"--- SKIP: TestSkipped (0.00s)",
		"--- PASS: TestOk (0.30s)",
	}, "\n")

	times, events := ParseTestOutput("example.com/pkg", out, time.Second, errors.New("exit status 1"))
	if times["TestOne"] != 200*time.Millisecond || times["TestOk"] != 300*time.Millisecond {
		t.Fatalf("unexpected times: %v", times)
	}
	if _, ok := times["TestSkipped"]; ok {
		t.Fatalf("skipped test should not pollute timing cache: %v", times)
	}
	if len(events) != 5 {
		t.Fatalf("got %d events, want 5: %+v", len(events), events)
	}
	if events[0].Parent != "TestOne" || events[0].Status != "skip" {
		t.Fatalf("unexpected subtest skip event: %+v", events[0])
	}

	_, timeoutEvents := ParseTestOutput("example.com/pkg", "panic: test timed out after 10m0s\n", time.Second, errors.New("exit status 2"))
	if len(timeoutEvents) != 1 || timeoutEvents[0].Status != "timeout" {
		t.Fatalf("expected timeout event, got %+v", timeoutEvents)
	}
	_, panicEvents := ParseTestOutput("example.com/pkg", "panic: boom\n", time.Second, errors.New("exit status 2"))
	if len(panicEvents) != 1 || panicEvents[0].Status != "panic" {
		t.Fatalf("expected panic event, got %+v", panicEvents)
	}
	_, noEvents := ParseTestOutput("example.com/pkg", "fatal startup failure\n", time.Second, errors.New("exit status 1"))
	if len(noEvents) != 1 || noEvents[0].Status != "no_event" {
		t.Fatalf("expected no_event, got %+v", noEvents)
	}
}

func FuzzParseTestOutput(f *testing.F) {
	f.Add("--- PASS: TestFoo (0.01s)\n    --- SKIP: TestFoo/bar (0.00s)\n")
	f.Add("panic: test timed out after 1s\n")
	f.Add("random noise\n--- FAIL: TestX (1.23s)\n")
	f.Add("--- SKIP: / (0.00s)\n")
	f.Add("\x16=== RUN   TestA\nx\x16--- FAIL: TestA (0.00s)\n\x0f    a.go:1: e\x0e\n")
	f.Add("\x16=== RUN   \x16--- PASS: TestA/ (9.0s)\n\x1b\x16")
	f.Fuzz(func(t *testing.T, out string) {
		times, events := ParseTestOutput("example.com/fuzz", out, 500*time.Millisecond, nil)
		if times[SetupTimingKey] < 0 {
			t.Fatalf("negative setup duration: %v", times[SetupTimingKey])
		}
		for _, ev := range events {
			if ev.Package != "example.com/fuzz" || ev.Status == "" {
				t.Fatalf("invalid event: %+v", ev)
			}
			if ev.Test != "" && ev.Parent == "" {
				t.Fatalf("missing parent for test event: %+v", ev)
			}
		}
	})
}

func TestV4PlanStructure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.json")
	for _, body := range []string{
		`{"mode":"all","tests":["A"]}`, `{"mode":"all","spot_tests":["A"]}`,
		`{"mode":"build_only","tests":["A"]}`, `{"mode":"select"}`, `{"mode":"run"}`,
		`{"mode":"select","tests":["A"],"spot_tests":["A"]}`,
	} {
		if err := os.WriteFile(path, []byte(`{"schema_version":5,"scope":"single","symbol_key_version":2,"mode":"spot","packages":{"p":`+body+`}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPlan(path); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
	zero := 0
	p := &Plan{SchemaVersion: SchemaVersion, Mode: "spot", Packages: map[string]PackagePlan{"p": {Mode: "build_only", SpotTests: []string{"TestA"}, Depth: &zero}}}
	p.PlanDigest = ComputePlanDigest(p)
	if err := WritePlan(path, p); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPlan(path)
	if err != nil || got.Packages["p"].Depth == nil || ComputePlanDigest(got) != p.PlanDigest {
		t.Fatalf("roundtrip %+v %v", got, err)
	}
	p.Mode = "impact"
	if err := WritePlan(path, p); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPlan(path); err == nil {
		t.Fatal("accepted impact with spot tests")
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":5,"scope":"single","symbol_key_version":2,"mode":"full"} {}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPlan(path); err == nil {
		t.Fatal("accepted trailing JSON")
	}
}

func TestEventsManifestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	events := []TestEvent{{Package: "p", Test: "TestA", Status: "pass", Cached: true}}
	m := RunManifest{PlanDigest: "digest", Completed: true, DiscoveredInventory: map[string][]string{"p": {"TestA", "TestB"}}}
	if err := WriteEventsJSONLWithManifest(path, events, m); err != nil {
		t.Fatal(err)
	}
	got, meta, err := ReadEventsAndManifest(path)
	if err != nil || !slices.Equal(got, events) || meta == nil || meta.Status != "run_manifest" || meta.SchemaVersion != SchemaVersion || meta.EventCount != 1 || meta.CachedCount != 1 || !meta.Completed || meta.PlanDigest != m.PlanDigest || !slices.Equal(meta.DiscoveredInventory["p"], m.DiscoveredInventory["p"]) {
		t.Fatalf("%+v %+v %v", got, meta, err)
	}
	if legacy, err := ReadEventsJSONL(path); err != nil || !slices.Equal(legacy, events) {
		t.Fatalf("legacy reader: %+v %v", legacy, err)
	}
	if err := WriteEventsJSONL(path, events); err != nil {
		t.Fatal(err)
	}
	if _, meta, err := ReadEventsAndManifest(path); err != nil || meta != nil {
		t.Fatalf("legacy file: %+v %v", meta, err)
	}
}

func TestJUnitContradictionOverridesStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "junit.xml")
	var events []TestEvent
	for _, status := range []string{"pass", "flaky", "skip", "fail"} {
		events = append(events, TestEvent{Package: "p", Test: "TestA/" + status, Parent: "TestA", Status: status, Contradiction: true})
	}
	if err := WriteJUnitXML(path, events); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Count(string(data), `type="soundness_contradiction"`) != len(events) {
		t.Fatalf("%s %v", data, err)
	}
}

func FuzzReadPlan(f *testing.F) {
	f.Add([]byte(`{"schema_version":5,"scope":"single","symbol_key_version":2,"mode":"full"}`))
	f.Add([]byte(`{"schema_version":5,"scope":"single","symbol_key_version":2,"mode":"spot","packages":{"p":{"mode":"select","tests":["TestA"],"spot_tests":["TestB"]}}}`))
	f.Add([]byte(`{"schema_version":5,"scope":"single","symbol_key_version":2,"mode":"impact","packages":{}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		path := filepath.Join(t.TempDir(), "plan")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		p, err := ReadPlan(path)
		if err != nil {
			return
		}
		if err := WritePlan(path, p); err != nil {
			t.Fatal(err)
		}
		q, err := ReadPlan(path)
		if err != nil {
			t.Fatal(err)
		}
		if ComputePlanDigest(p) != ComputePlanDigest(q) || p.PlanDigest != q.PlanDigest {
			t.Fatal("plan changed on round trip")
		}
	})
}

func TestSingleScope(t *testing.T) {
	p := &Plan{SchemaVersion: SchemaVersion, Mode: "full"}
	path := filepath.Join(t.TempDir(), "plan")
	if err := WritePlan(path, p); err != nil {
		t.Fatal(err)
	}
	got, err := ReadPlan(path)
	if err != nil || got.Scope != "single" || ComputePlanDigest(got) != ComputePlanDigest(p) {
		t.Fatal(got, err)
	}
	p.Scope = "workspace"
	if ValidatePlan(p) == nil || ComputePlanDigest(got) == ComputePlanDigest(p) {
		t.Fatal("workspace accepted or not bound to digest")
	}
	if err := WriteEventsJSONLWithManifest(path, nil, RunManifest{}); err != nil {
		t.Fatal(err)
	}
	_, m, err := ReadEventsAndManifest(path)
	if err != nil || m.Scope != "single" {
		t.Fatal(m, err)
	}
	if err := WriteEventsJSONLWithManifest(path, nil, RunManifest{Scope: "workspace"}); err == nil {
		t.Fatal("workspace accepted")
	}
}

func TestLegacyFullArtifact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(`{"schema_version":4,"mode":"full"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPlan(path); err == nil {
		t.Fatal("legacy plan accepted for execution")
	}
}

func TestPreflightManifestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	m := RunManifest{Preflight: true, OmittedPackages: []string{"a", "b"}, OmissionReasons: map[string]string{"a": "depth 2 exceeds 1", "b": "depth 3 exceeds 1"}}
	if err := WriteEventsJSONLWithManifest(path, nil, m); err != nil {
		t.Fatal(err)
	}
	_, got, err := ReadEventsAndManifest(path)
	if err != nil || got == nil || !got.Preflight || got.Completed || !slices.Equal(got.OmittedPackages, m.OmittedPackages) || got.OmissionReasons["b"] != m.OmissionReasons["b"] {
		t.Fatalf("%+v %v", got, err)
	}
}
