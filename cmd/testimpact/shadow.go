package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"slices"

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
	if plan == nil || plan.Mode == "full" {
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
