package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/planfmt"
)

// ShadowReport compares observed failures to the baseline impact selection.
type ShadowReport struct {
	Unattributed       []planfmt.TestEvent `json:"unattributed,omitempty"`
	SampleOnly         bool                `json:"sample_only,omitempty"`
	Incomplete         bool                `json:"incomplete"`
	IncompleteReason   string              `json:"incomplete_reason,omitempty"`
	FlakyTests         []planfmt.TestEvent `json:"flaky_tests,omitempty"`
	SpotObservations   []planfmt.TestEvent `json:"spot_observations,omitempty"`
	SpotContradictions []planfmt.TestEvent `json:"spot_contradictions,omitempty"`
	SpotVerified       int                 `json:"spot_verified"`
	TotalFailures      int                 `json:"total_failures"`
	CaughtFailures     int                 `json:"caught_failures"`
	MissedFailures     []planfmt.TestEvent `json:"missed_failures,omitempty"`
}

func runShadowCmd(args []string) error {
	fs := flag.NewFlagSet("shadow", flag.ContinueOnError)
	planPath := fs.String("plan", "", "path to plan.json")
	eventsPath := fs.String("events", "", "path to testfast -events JSONL")
	summaryPath := fs.String("summary", "", "optional Markdown summary path (e.g. $GITHUB_STEP_SUMMARY)")
	failOnMiss := fs.Bool("fail-on-miss", false, "exit non-zero if any failure was missed by the plan")
	scope := artifactFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	w, err := scope.open(context.Background())
	if err != nil {
		return err
	}
	defer w.Close()
	if *planPath == "" || *eventsPath == "" {
		return fmt.Errorf("shadow requires -plan and -events")
	}

	plan, err := planfmt.ReadPlan(*planPath)
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	if !w.Matches(plan.Scope, plan.WorkFileRel, plan.WorkspaceModules) {
		return fmt.Errorf("plan workspace scope mismatch")
	}
	events, manifest, err := planfmt.ReadEventsAndManifest(*eventsPath)
	rep := evaluateShadow(plan, events)
	if err == nil {
		err = validateShadowRun(plan, events, manifest)
	}
	if err != nil {
		rep.Incomplete = true
		rep.IncompleteReason = err.Error()
	}
	out, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(out))
	if *summaryPath != "" {
		if err := appendShadowSummary(*summaryPath, plan, rep); err != nil {
			fmt.Fprintln(os.Stderr, "testimpact shadow: write summary:", err)
		}
	}
	if rep.Incomplete {
		return fmt.Errorf("incomplete shadow run: %s", rep.IncompleteReason)
	}
	if *failOnMiss && len(rep.MissedFailures) > 0 {
		return fmt.Errorf("shadow evaluation detected %d missed failure(s)", len(rep.MissedFailures))
	}
	return nil
}

func validateShadowRun(plan *planfmt.Plan, events []planfmt.TestEvent, m *planfmt.RunManifest) error {
	switch {
	case m == nil:
		return fmt.Errorf("missing final run_manifest")
	case plan.Scope != m.Scope || plan.WorkspaceVersion != m.WorkspaceVersion || plan.SymbolKeyVersion != m.SymbolKeyVersion || plan.WorkFileRel != m.WorkFileRel || !slices.Equal(plan.WorkspaceModules, m.WorkspaceModules):
		return fmt.Errorf("unsupported plan or manifest scope")
	case m.SchemaVersion != planfmt.SchemaVersion:
		return fmt.Errorf("unsupported manifest schema %d", m.SchemaVersion)
	case plan.PlanDigest != planfmt.ComputePlanDigest(plan) || m.PlanDigest != plan.PlanDigest:
		return fmt.Errorf("plan digest mismatch")
	case m.Incompatible:
		return fmt.Errorf("dirty or incompatible run")
	case m.CheckoutDigest == "" || m.CheckoutDigest != cmp.Or(plan.WorktreeTree, plan.HeadCommit):
		return fmt.Errorf("checkout mismatch")
	case m.BuildIdentityDigest == "" || m.BuildIdentityDigest != plan.BuildIdentityDigest:
		return fmt.Errorf("build identity mismatch")
	case m.PlanMode != plan.Mode:
		return fmt.Errorf("plan mode mismatch")
	case m.Preflight || len(m.OmittedPackages) > 0:
		return fmt.Errorf("preflight or omitted packages")
	case !m.Completed:
		return fmt.Errorf("run did not complete")
	case m.Filtered:
		return fmt.Errorf("filtered run")
	case m.CachedCount != 0:
		return fmt.Errorf("cached results")
	case len(events) == 0 || m.EventCount != len(events):
		return fmt.Errorf("empty or inconsistent event count")
	case m.Count <= 0:
		return fmt.Errorf("invalid run count")
	}
	type key struct{ pkg, test string }
	results := make(map[key]int)
	failed := map[string]bool{}
	for _, ev := range events {
		if ev.Cached {
			return fmt.Errorf("cached result for %s", ev.Package)
		}
		switch ev.Status {
		case "build_fail", "panic", "timeout", "no_event":
			if ev.Test == "" && ev.Parent == "" {
				failed[ev.Package] = true
			}
		case "pass", "fail", "skip", "flaky":
		default:
			return fmt.Errorf("unknown event status %q", ev.Status)
		}
		if ev.Test != "" && (ev.Parent == "" || ev.Test == ev.Parent) {
			results[key{ev.Package, ev.Test}]++
		}
	}
	for pkg := range plan.Packages {
		if _, ok := m.DiscoveredInventory[pkg]; !ok {
			return fmt.Errorf("missing package %s", pkg)
		}
	}
	for _, pkg := range slices.Sorted(maps.Keys(m.DiscoveredInventory)) {
		if failed[pkg] {
			continue
		}
		expected := m.DiscoveredInventory[pkg]
		pp, planned := plan.Packages[pkg]
		if len(expected) == 0 && len(pp.Tests)+len(pp.SpotTests) > 0 {
			return fmt.Errorf("empty inventory for %s", pkg)
		}
		// A spot run intentionally leaves part of the discovered inventory unexecuted.
		if planned && plan.Mode == "spot" && pp.Mode != "all" {
			expected = slices.Concat(pp.Tests, pp.SpotTests)
		}
		for _, test := range expected {
			if results[key{pkg, test}] < planfmt.ExpectedTestRuns(test, m.Count) {
				return fmt.Errorf("missing terminal result for %s %s", pkg, test)
			}
		}
	}
	return nil
}

func evaluateShadow(plan *planfmt.Plan, events []planfmt.TestEvent) ShadowReport {
	rep := ShadowReport{SampleOnly: plan != nil && plan.Mode == "spot"}
	type key struct{ pkg, parent string }
	unclean := map[key]bool{}
	verified := map[key]bool{}
	for _, ev := range events {
		if ev.Status != "pass" || ev.FirstAttemptFailed || ev.Cached {
			unclean[key{ev.Package, planfmt.TopLevelParent(ev.Test)}] = true
		}
	}
	for _, ev := range events {
		if ev.Status == "flaky" {
			rep.FlakyTests = append(rep.FlakyTests, ev)
		}
		if ev.Test != "" && ev.Parent != "" && ev.Test != ev.Parent {
			continue
		}
		spot := rep.SampleOnly && (ev.SpotCheck || ev.Contradiction || slices.Contains(plan.Packages[ev.Package].SpotTests, ev.Test))
		if spot {
			rep.SpotObservations = append(rep.SpotObservations, ev)
			k := key{ev.Package, ev.Test}
			if ev.Test != "" && ev.SpotCheck && !ev.Partial && !unclean[k] && !verified[k] {
				verified[k] = true
				rep.SpotVerified++
			}
		}
		switch ev.Status {
		case "fail", "panic", "timeout", "no_event":
			if spot {
				rep.SpotContradictions = append(rep.SpotContradictions, ev)
			}
		case "build_fail":
		default:
			continue
		}
		rep.TotalFailures++
		if rep.SampleOnly && ev.Test == "" && (ev.ProcessScope == "mixed" || ev.ProcessScope == "spot") {
			rep.Unattributed = append(rep.Unattributed, ev)
		} else if isFailureCoveredByPlan(plan, ev) {
			rep.CaughtFailures++
		} else {
			rep.MissedFailures = append(rep.MissedFailures, ev)
		}
	}
	return rep
}

func isFailureCoveredByPlan(plan *planfmt.Plan, ev planfmt.TestEvent) bool {
	// Spot probes are evidence about skipped tests, never impacted selections.
	if plan == nil || (!plan.Selective() && plan.Mode != "shadow") {
		return true
	}
	pp, ok := plan.Packages[ev.Package]
	if !ok {
		return true
	}
	if plan.Mode == "spot" && ev.Test == "" && ev.ProcessScope == "impacted" {
		return true
	}
	switch pp.Mode {
	case "all":
		return true
	case "build_only":
		return ev.Status == "build_fail"
	case "select":
		if ev.Status == "build_fail" {
			return true
		}
		if ev.Parent != "" {
			return slices.Contains(pp.Tests, ev.Parent)
		}
		return slices.Contains(pp.Tests, ev.Test)
	default:
		return true
	}
}

func formatShadowSummaryMarkdown(plan *planfmt.Plan, rep ShadowReport) string {
	var b strings.Builder
	verdict := "PASS (0 misses)"
	if len(rep.MissedFailures) > 0 {
		verdict = fmt.Sprintf("MISS (%d missed)", len(rep.MissedFailures))
	}
	if len(rep.FlakyTests) > 0 && len(rep.MissedFailures) == 0 {
		verdict = "FLAKY"
	}
	if plan != nil && plan.Mode == "spot" {
		verdict = "SPOT (sample only)"
	}
	if rep.Incomplete {
		verdict = "INCOMPLETE"
	}
	fmt.Fprintf(&b, "### Test Impact Shadow Evaluation — `%s`\n\n", verdict)
	if rep.Incomplete {
		fmt.Fprintf(&b, "- Incomplete run: %s\n", rep.IncompleteReason)
	}
	if plan != nil && plan.Mode == "spot" {
		fmt.Fprintf(&b, "- Spot observations: %d, clean passes: %d, contradictions: %d\n", len(rep.SpotObservations), rep.SpotVerified, len(rep.SpotContradictions))
		for _, ev := range rep.Unattributed {
			fmt.Fprintf(&b, "  - Unattributed process failure: %s (%s)\n", ev.Package, ev.Status)
		}
		for _, ev := range rep.SpotContradictions {
			fmt.Fprintf(&b, "  - Spot contradiction: %s %s (%s)\n", ev.Package, ev.Test, ev.Status)
		}
		b.WriteString("\nBaseline TIA (excluding spot selection)\n\n")
	}
	for _, ev := range rep.FlakyTests {
		fmt.Fprintf(&b, "- Flaky: %s %s\n", ev.Package, ev.Test)
	}
	fmt.Fprintf(&b, "- Failures observed: **%d** (**%d** caught, **%d** missed)\n",
		rep.TotalFailures, rep.CaughtFailures, len(rep.MissedFailures))
	if plan != nil && plan.IndexedTotalTests > 0 {
		skipped := indexedSkipped(plan)
		pct := 100.0 * float64(skipped) / float64(plan.IndexedTotalTests)
		fmt.Fprintf(&b, "- Shadow plan indexed test reduction: **%.1f%%** (%d/%d tests skipped)\n",
			pct, skipped, plan.IndexedTotalTests)
	}
	if len(rep.MissedFailures) > 0 {
		b.WriteString("\n| Package | Test | Status |\n")
		b.WriteString("| --- | --- | --- |\n")
		for _, ev := range rep.MissedFailures {
			testName := ev.Test
			if testName == "" {
				testName = "-"
			}
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` |\n", ev.Package, testName, ev.Status)
		}
	}
	b.WriteString("\n")
	return b.String()
}

func appendShadowSummary(summaryPath string, plan *planfmt.Plan, rep ShadowReport) error {
	f, err := os.OpenFile(summaryPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(formatShadowSummaryMarkdown(plan, rep))
	return err
}
