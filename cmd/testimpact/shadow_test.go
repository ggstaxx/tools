package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestShadowIncomplete(t *testing.T) {
	p := &planfmt.Plan{SchemaVersion: planfmt.SchemaVersion, Mode: "shadow", Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", Tests: []string{"TestA"}}}}
	p.PlanDigest = planfmt.ComputePlanDigest(p)
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := planfmt.WritePlan(path, p); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"empty", "truncated", "malformed", "zero events", "wrong plan", "filtered", "canceled", "cached", "missing package", "missing test", "subtest only", "repeat", "valid", "build_fail", "panic", "timeout", "no_event"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			log, summary := filepath.Join(dir, "events"), filepath.Join(dir, "summary")
			events := []planfmt.TestEvent{{Package: "p", Test: "TestA", Status: "pass"}}
			m := planfmt.RunManifest{PlanDigest: p.PlanDigest, Completed: true, DiscoveredInventory: map[string][]string{"p": {"TestA"}}}
			valid := false
			var err error
			switch name {
			case "empty", "malformed", "truncated":
				data := map[string]string{"malformed": "{", "truncated": "{\"package\":\"p\",\"test\":\"TestA\",\"status\":\"pass\"}\n"}
				err = os.WriteFile(log, []byte(data[name]), 0600)
			default:
				switch name {
				case "zero events":
					events = nil
				case "wrong plan":
					m.PlanDigest = "wrong"
				case "filtered":
					m.Filtered = true
				case "canceled":
					m.Completed = false
				case "cached":
					events[0].Cached = true
				case "missing package":
					m.DiscoveredInventory = nil
				case "missing test":
					m.DiscoveredInventory["p"] = []string{"TestA", "TestB"}
				case "subtest only":
					events[0].Test = "TestA/sub"
					events[0].Parent = "TestA"
				case "repeat":
					m.Count = 2
				case "valid":
					valid = true
				default:
					events = []planfmt.TestEvent{{Package: "p", Status: name}}
					valid = true
				}
				err = planfmt.WriteEventsJSONLWithManifest(log, events, m)
			}
			if err != nil {
				t.Fatal(err)
			}
			err = runShadowCmd([]string{"-plan", path, "-events", log, "-summary", summary})
			if valid {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "incomplete") {
				t.Fatalf("got %v", err)
			}
			md, err := os.ReadFile(summary)
			if err != nil || !strings.Contains(string(md), "INCOMPLETE") || strings.Contains(string(md), "PASS") {
				t.Fatalf("%v: %s", err, md)
			}
		})
	}
}

func TestShadowSpotAndFlaky(t *testing.T) {
	p := &planfmt.Plan{Mode: "spot", Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", Tests: []string{"TestA"}, SpotTests: []string{"TestB", "TestC", "TestD", "TestE"}}}}
	events := []planfmt.TestEvent{
		{Package: "p", Test: "TestA", Status: "fail"},
		{Package: "p", Test: "TestB", Status: "fail", SpotCheck: true, Contradiction: true},
		{Package: "p", Test: "TestC", Status: "flaky", FirstAttemptFailed: true, SpotCheck: true},
		{Package: "p", Test: "TestD", Status: "skip", SpotCheck: true},
		{Package: "p", Test: "TestE", Status: "pass", SpotCheck: true},
	}
	m := &planfmt.RunManifest{SchemaVersion: planfmt.SchemaVersion, Completed: true, EventCount: len(events), DiscoveredInventory: map[string][]string{"p": {"TestA", "TestB", "TestC", "TestD", "TestE", "TestF"}}}
	if err := validateShadowRun(p, events, m); err != nil {
		t.Fatal(err)
	}
	rep := evaluateShadow(p, events)
	if rep.TotalFailures != 2 || rep.CaughtFailures != 1 || len(rep.MissedFailures) != 1 || len(rep.SpotContradictions) != 1 || len(rep.SpotObservations) != 4 || rep.SpotVerified != 1 || len(rep.FlakyTests) != 1 {
		t.Fatalf("%+v", rep)
	}
	md := formatShadowSummaryMarkdown(p, rep)
	if strings.Contains(md, "PASS") || !strings.Contains(md, "sample only") || !strings.Contains(md, "Flaky: p TestC") || !strings.Contains(md, "Spot contradiction: p TestB") {
		t.Fatal(md)
	}
	p.Mode = "shadow"
	if err := validateShadowRun(p, events, m); err == nil {
		t.Fatal("accepted partial inventory as full")
	}
}
