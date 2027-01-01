package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/planfmt"
)

// ShadowReport summarizes miss detection between actual full test results and a TIA plan.
type ShadowReport struct {
	TotalFailures  int                 `json:"total_failures"`
	CaughtFailures int                 `json:"caught_failures"`
	MissedFailures []planfmt.TestEvent `json:"missed_failures,omitempty"`
}

func runShadowCmd(args []string) error {
	fs := flag.NewFlagSet("shadow", flag.ContinueOnError)
	planPath := fs.String("plan", "", "path to plan.json")
	eventsPath := fs.String("events", "", "path to testfast -events JSONL")
	summaryPath := fs.String("summary", "", "optional Markdown summary path (e.g. $GITHUB_STEP_SUMMARY)")
	failOnMiss := fs.Bool("fail-on-miss", false, "exit non-zero if any failure was missed by the plan")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *planPath == "" || *eventsPath == "" {
		return fmt.Errorf("shadow requires -plan and -events")
	}

	plan, err := planfmt.ReadPlan(*planPath)
	if err != nil {
		return fmt.Errorf("read plan: %w", err)
	}
	events, err := planfmt.ReadEventsJSONL(*eventsPath)
	if err != nil {
		return fmt.Errorf("read events: %w", err)
	}
	rep := evaluateShadow(plan, events)
	out, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(out))
	if *summaryPath != "" {
		if err := appendShadowSummary(*summaryPath, plan, rep); err != nil {
			fmt.Fprintln(os.Stderr, "testimpact shadow: write summary:", err)
		}
	}
	if *failOnMiss && len(rep.MissedFailures) > 0 {
		return fmt.Errorf("shadow evaluation detected %d missed failure(s)", len(rep.MissedFailures))
	}
	return nil
}

func evaluateShadow(plan *planfmt.Plan, events []planfmt.TestEvent) ShadowReport {
	var rep ShadowReport
	for _, ev := range events {
		switch ev.Status {
		case "fail", "build_fail", "panic", "timeout", "no_event":
		default:
			continue
		}
		if ev.Status == "fail" && ev.Test != "" && ev.Parent != "" && ev.Test != ev.Parent {
			continue
		}
		rep.TotalFailures++
		if isFailureCoveredByPlan(plan, ev) {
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
		return false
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
	fmt.Fprintf(&b, "### Test Impact Shadow Evaluation — `%s`\n\n", verdict)
	fmt.Fprintf(&b, "- Failures observed: **%d** (**%d** caught, **%d** missed)\n",
		rep.TotalFailures, rep.CaughtFailures, len(rep.MissedFailures))
	if plan != nil && plan.IndexedTotalTests > 0 {
		skipped := max(plan.IndexedTotalTests-plan.SelectedTotalTests, 0)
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
