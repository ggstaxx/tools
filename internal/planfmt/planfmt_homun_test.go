package planfmt

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func genTestName() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		prefix := s.Draw(gen.OneOf("Test", "Fuzz", "Example"))
		suffix := s.Draw(gen.StringFrom("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_", 1, 10))
		return prefix + suffix
	})
}

func TestHomunApplyPackagePlanInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		discovered := t.Draw("discovered", gen.UniqueSliceOf(genTestName(), 1, 12))
		scenario := t.Draw("scenario", gen.OneOf(
			"nil_plan",
			"full_plan",
			"shadow_plan",
			"impact_all",
			"impact_build_only",
			"impact_select_valid",
			"impact_missing_pkg",
			"impact_unknown_mode",
			"impact_empty_select",
			"impact_empty_name",
			"impact_duplicate_name",
			"impact_unknown_test",
		))
		t.CoverOneOf("scenario", 3, scenario,
			"nil_plan", "full_plan", "shadow_plan",
			"impact_all", "impact_build_only", "impact_select_valid",
			"impact_missing_pkg", "impact_unknown_mode", "impact_empty_select",
			"impact_empty_name", "impact_duplicate_name", "impact_unknown_test",
		)

		const pkg = "example.com/mod/pkg"
		var plan *Plan
		var expectedSelect []string

		switch scenario {
		case "nil_plan":
			plan = nil
		case "full_plan":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "full", Packages: map[string]PackagePlan{pkg: {Mode: "all"}}}
		case "shadow_plan":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "shadow", Packages: map[string]PackagePlan{pkg: {Mode: "build_only"}}}
		case "impact_all":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "all"}}}
		case "impact_build_only":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "build_only"}}}
		case "impact_select_valid":
			picked := t.Draw("picked", gen.Subsequence(discovered, 1, len(discovered)))
			permuted := t.Draw("permuted", gen.Permutation(picked))
			expectedSelect = slices.Clone(picked)
			slices.Sort(expectedSelect)
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "select", Tests: permuted}}}
		case "impact_missing_pkg":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{"example.com/mod/other": {Mode: "all"}}}
		case "impact_unknown_mode":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "bogus"}}}
		case "impact_empty_select":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "select"}}}
		case "impact_empty_name":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "select", Tests: []string{discovered[0], ""}}}}
		case "impact_duplicate_name":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "select", Tests: []string{discovered[0], discovered[0]}}}}
		case "impact_unknown_test":
			plan = &Plan{SchemaVersion: SchemaVersion, Mode: "impact", Packages: map[string]PackagePlan{pkg: {Mode: "select", Tests: []string{discovered[0], "TestDefinitelyNotPresent"}}}}
		}

		mode, selected, filtered, warn := ApplyPackagePlan(plan, pkg, discovered)

		switch scenario {
		case "nil_plan", "full_plan", "shadow_plan", "impact_all":
			t.Always("unfiltered_all", mode == "all" && !filtered && warn == "" && slices.Equal(selected, discovered),
				"scenario=%s got (%q, %v, %v, %q)", scenario, mode, selected, filtered, warn)
		case "impact_build_only":
			t.Always("build_only_empty", mode == "build_only" && len(selected) == 0 && !filtered && warn == "",
				"got (%q, %v, %v, %q)", mode, selected, filtered, warn)
		case "impact_select_valid":
			t.Always("select_sorted_filtered", mode == "select" && filtered && warn == "" && slices.Equal(selected, expectedSelect),
				"got (%q, %v, %v, %q) want %v", mode, selected, filtered, warn, expectedSelect)
		default:
			t.Always("fail_open_to_all", mode == "all" && !filtered && warn != "" && slices.Equal(selected, discovered),
				"scenario=%s expected fail-open with warning, got (%q, %v, %v, %q)", scenario, mode, selected, filtered, warn)
		}
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunParseTestOutputInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		tests := t.Draw("tests", gen.UniqueSliceOf(genTestName(), 1, 6))
		outcome := t.Draw("outcome", gen.OneOf(
			"all_pass",
			"top_fail",
			"top_fail_with_fatal_log",
			"pass_then_silent_exit",
			"panic_crash",
			"timeout_crash",
			"skip_only",
		))
		t.CoverOneOf("outcome", 5, outcome,
			"all_pass", "top_fail", "top_fail_with_fatal_log",
			"pass_then_silent_exit", "panic_crash", "timeout_crash", "skip_only",
		)

		var b strings.Builder
		var execErr error
		wantTimed := map[string]bool{}
		var sumTimed time.Duration

		for i, name := range tests {
			secs := float64(t.Draw("centis", gen.IntRange(1, 50))) / 100.0
			d := time.Duration(secs * float64(time.Second))
			fmt.Fprintf(&b, "=== RUN   %s\n", name)
			switch outcome {
			case "all_pass":
				fmt.Fprintf(&b, "    --- PASS: %s/sub (0.01s)\n", name)
				fmt.Fprintf(&b, "--- PASS: %s (%.2fs)\n", name, secs)
				wantTimed[name] = true
				sumTimed += d
			case "skip_only":
				fmt.Fprintf(&b, "--- SKIP: %s (%.2fs)\n", name, secs)
			case "top_fail":
				if i == len(tests)-1 {
					fmt.Fprintf(&b, "    --- FAIL: %s/sub (0.01s)\n", name)
					fmt.Fprintf(&b, "--- FAIL: %s (%.2fs)\n", name, secs)
					execErr = errors.New("exit status 1")
				} else {
					fmt.Fprintf(&b, "--- PASS: %s (%.2fs)\n", name, secs)
				}
				wantTimed[name] = true
				sumTimed += d
			case "top_fail_with_fatal_log":
				if i == len(tests)-1 {
					fmt.Fprintf(&b, "    foo_test.go:10: expected fatal error: boom\n")
					fmt.Fprintf(&b, "--- FAIL: %s (%.2fs)\n", name, secs)
					execErr = errors.New("exit status 1")
				} else {
					fmt.Fprintf(&b, "--- PASS: %s (%.2fs)\n", name, secs)
				}
				wantTimed[name] = true
				sumTimed += d
			case "pass_then_silent_exit":
				if i < len(tests)-1 {
					fmt.Fprintf(&b, "--- PASS: %s (%.2fs)\n", name, secs)
					wantTimed[name] = true
					sumTimed += d
				} else {
					fmt.Fprintf(&b, "unexpected os.Exit(1) in %s\n", name)
					execErr = errors.New("exit status 1")
				}
			case "panic_crash":
				if i < len(tests)-1 {
					fmt.Fprintf(&b, "--- PASS: %s (%.2fs)\n", name, secs)
					wantTimed[name] = true
					sumTimed += d
				} else {
					fmt.Fprintf(&b, "panic: runtime boom\n")
					execErr = errors.New("exit status 2")
				}
			case "timeout_crash":
				if i < len(tests)-1 {
					fmt.Fprintf(&b, "--- PASS: %s (%.2fs)\n", name, secs)
					wantTimed[name] = true
					sumTimed += d
				} else {
					fmt.Fprintf(&b, "panic: test timed out after 10m0s\n")
					execErr = errors.New("exit status 2")
				}
			}
		}

		extraWall := time.Duration(t.Draw("extra_ms", gen.IntRange(0, 500))) * time.Millisecond
		wall := sumTimed + extraWall
		times, events := ParseTestOutput("example.com/pkg", b.String(), wall, execErr)

		t.Always("setup_non_negative", times[SetupTimingKey] >= 0, "negative setup: %v", times[SetupTimingKey])
		for name := range wantTimed {
			if _, ok := times[name]; !ok {
				t.Fatalf("missing timing for %s in %v", name, times)
			}
		}
		if outcome == "skip_only" {
			t.Always("skip_not_cached", len(times) == 1, "skipped test polluted timing map: %v", times)
		}

		var hasFail, hasPanic, hasTimeout, hasNoEvent bool
		for _, ev := range events {
			if ev.Test != "" && ev.Parent != TopLevelParent(ev.Test) {
				t.Fatalf("bad parent normalization: %+v", ev)
			}
			switch ev.Status {
			case "fail":
				if ev.Test == ev.Parent {
					hasFail = true
				}
			case "panic":
				hasPanic = true
			case "timeout":
				hasTimeout = true
			case "no_event":
				hasNoEvent = true
			}
		}

		if execErr != nil {
			t.Always("exec_err_emits_failure_event", hasFail || hasPanic || hasTimeout || hasNoEvent,
				"outcome=%s execErr!=nil produced no failure event: %+v", outcome, events)
		}
		if outcome == "top_fail_with_fatal_log" {
			t.Always("indented_fatal_log_no_spurious_panic", hasFail && !hasPanic,
				"indented log triggered spurious panic event: %+v", events)
		}
		if outcome == "pass_then_silent_exit" {
			t.Always("silent_exit_emits_no_event", hasNoEvent,
				"pass then silent exit missed no_event: %+v", events)
		}
		if outcome == "panic_crash" {
			t.Always("panic_emits_panic", hasPanic, "missing panic event: %+v", events)
		}
		if outcome == "timeout_crash" {
			t.Always("timeout_emits_timeout", hasTimeout, "missing timeout event: %+v", events)
		}
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunPlanAndEventsRoundTrip(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		dir := t.TempDir()
		mode := t.Draw("mode", gen.OneOf("impact", "full", "shadow"))
		t.CoverOneOf("mode", 15, mode, "impact", "full", "shadow")

		numPkgs := t.Draw("num_pkgs", gen.IntRange(1, 5))
		pkgs := make(map[string]PackagePlan, numPkgs)
		for i := range numPkgs {
			pmode := t.Draw("pmode", gen.OneOf("all", "select", "build_only"))
			var tests []string
			if pmode == "select" {
				tests = t.Draw("tests", gen.UniqueSliceOf(genTestName(), 1, 5))
			}
			pkgs[fmt.Sprintf("example.com/mod/p%d", i)] = PackagePlan{
				Mode:   pmode,
				Tests:  tests,
				Reason: "generated",
			}
		}
		orig := &Plan{
			SchemaVersion: SchemaVersion,
			Mode:          mode,
			BaseCommit:    "aaaa1111",
			HeadCommit:    "bbbb2222",
			Packages:      pkgs,
		}
		planPath := filepath.Join(dir, "plan.json")
		if err := WritePlan(planPath, orig); err != nil {
			t.Fatalf("WritePlan: %v", err)
		}
		got, err := ReadPlan(planPath)
		if err != nil {
			t.Fatalf("ReadPlan: %v", err)
		}
		if got.Mode != orig.Mode || len(got.Packages) != len(orig.Packages) {
			t.Fatalf("plan round-trip mismatch: got %+v want %+v", got, orig)
		}
		for k, wantPP := range orig.Packages {
			gotPP := got.Packages[k]
			if gotPP.Mode != wantPP.Mode || !slices.Equal(gotPP.Tests, wantPP.Tests) {
				t.Fatalf("pkg %s mismatch: got %+v want %+v", k, gotPP, wantPP)
			}
		}

		// Also verify ParseTestList deduplication and WriteEventsJSONL/ReadEventsJSONL round-trip.
		rawNames := t.Draw("raw_names", gen.SliceOf(genTestName(), 0, 12))
		withNoise := append(slices.Clone(rawNames), "BenchmarkFoo", "ok summary line", "")
		parsed := ParseTestList(strings.Join(withNoise, "\n"))
		seen := make(map[string]struct{}, len(parsed))
		for _, n := range parsed {
			if _, dup := seen[n]; dup {
				t.Fatalf("ParseTestList returned duplicate %q in %v", n, parsed)
			}
			seen[n] = struct{}{}
		}
		for _, n := range rawNames {
			if _, ok := seen[n]; !ok {
				t.Fatalf("ParseTestList lost runnable test %q", n)
			}
		}

		var evs []TestEvent
		for _, n := range parsed {
			evs = append(evs, TestEvent{
				Package:    "example.com/mod/p0",
				Test:       n,
				Parent:     n,
				Status:     "pass",
				DurationMs: 12.5,
			})
		}
		evPath := filepath.Join(dir, "events.jsonl")
		if err := WriteEventsJSONL(evPath, evs); err != nil {
			t.Fatalf("WriteEventsJSONL: %v", err)
		}
		gotEvs, err := ReadEventsJSONL(evPath)
		if err != nil {
			t.Fatalf("ReadEventsJSONL: %v", err)
		}
		if !slices.Equal(gotEvs, evs) {
			t.Fatalf("events round-trip mismatch: got %+v want %+v", gotEvs, evs)
		}
	}, homun.WithChecks(100), homun.WithStrictCoverage())
}

func TestHomunWriteJUnitXMLInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		dir := t.TempDir()
		nEvs := t.Draw("n_evs", gen.IntRange(1, 12))
		events := make([]TestEvent, 0, nEvs)
		var wantTests, wantFailures, wantSkipped int
		hasFlaky := false
		hasPkgFail := false

		for i := range nEvs {
			pkg := fmt.Sprintf("example.com/mod/p%d", t.Draw("pkg_idx", gen.IntRange(0, 2)))
			status := t.Draw("status", gen.OneOf("pass", "fail", "skip", "flaky", "build_fail", "panic", "timeout", "no_event"))
			ev := TestEvent{
				Package:    pkg,
				Status:     status,
				DurationMs: float64(t.Draw("ms", gen.IntRange(0, 2500))),
			}
			switch status {
			case "pass", "fail", "skip", "flaky":
				name := fmt.Sprintf("Test_%d", i)
				ev.Test = name
				ev.Parent = name
				if status == "flaky" {
					hasFlaky = true
					ev.Detail = "passed on retry"
				}
			default:
				hasPkgFail = true
				ev.Detail = status + " detail"
			}
			events = append(events, ev)

			wantTests++
			switch status {
			case "pass", "flaky":
			case "skip":
				wantSkipped++
			default:
				wantFailures++
			}
		}
		t.CoverBool("has_flaky", 20, 10, hasFlaky)
		t.CoverBool("has_pkg_fail", 40, 2, hasPkgFail)

		outPath := filepath.Join(dir, "junit.xml")
		if err := WriteJUnitXML(outPath, events); err != nil {
			t.Fatalf("WriteJUnitXML: %v", err)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("ReadFile junit.xml: %v", err)
		}
		var parsed junitTestSuites
		if err := xml.Unmarshal(data, &parsed); err != nil {
			t.Fatalf("xml.Unmarshal failed: %v\n%s", err, data)
		}
		t.Always("junit_counts_exact", parsed.Tests == wantTests && parsed.Failures == wantFailures && parsed.Skipped == wantSkipped,
			"got (tests=%d fail=%d skip=%d) want (%d %d %d)",
			parsed.Tests, parsed.Failures, parsed.Skipped, wantTests, wantFailures, wantSkipped)
	}, homun.WithChecks(120), homun.WithStrictCoverage())
}

func TestHomunSpotInventory(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		names := t.Draw("names", gen.UniqueSliceOf(genTestName(), 2, 10))
		n := t.Draw("impacted", gen.IntRange(0, len(names)-1))
		pp := PackagePlan{Mode: "select", Tests: names[:n], SpotTests: names[n:]}
		if n == 0 {
			pp.Mode = "build_only"
		}
		p := &Plan{Mode: "spot", Packages: map[string]PackagePlan{"p": pp}}
		got := ApplyPackagePlanV4(p, "p", names)
		if !p.Selective() || !got.Filtered || len(got.Impacted) != n || len(got.Spot) != len(names)-n {
			t.Fatalf("selection %+v", got)
		}
		if r := ApplyPackagePlanV4(p, "p", names[:len(names)-1]); r.Mode != "all" || r.Warning == "" {
			t.Fatal("missing spot test did not widen")
		}
		if mode, _, _, _ := ApplyPackagePlan(p, "p", names); mode != "all" {
			t.Fatal("legacy runner narrowed spot plan")
		}
	}, homun.WithChecks(50))
}
