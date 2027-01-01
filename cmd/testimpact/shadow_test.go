package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestShadowIncomplete(t *testing.T) {
	p := &planfmt.Plan{HeadCommit: "head", BuildIdentityDigest: "build", SchemaVersion: planfmt.SchemaVersion, Mode: "shadow", Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", Tests: []string{"TestA"}}}}
	p.PlanDigest = planfmt.ComputePlanDigest(p)
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := planfmt.WritePlan(path, p); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"preflight", "omitted", "wrong mode", "zero count", "checkout", "identity", "incompatible", "empty inventory", "empty", "truncated", "malformed", "zero events", "wrong plan", "filtered", "canceled", "cached", "missing package", "missing test", "subtest only", "repeat", "valid", "build_fail", "panic", "timeout", "no_event"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			log, summary := filepath.Join(dir, "events"), filepath.Join(dir, "summary")
			events := []planfmt.TestEvent{{Package: "p", Test: "TestA", Status: "pass"}}
			m := planfmt.RunManifest{PlanMode: p.Mode, Count: 1, CheckoutDigest: "head", BuildIdentityDigest: "build", PlanDigest: p.PlanDigest, Completed: true, DiscoveredInventory: map[string][]string{"p": {"TestA"}}}
			valid := false
			var err error
			switch name {
			case "empty", "malformed", "truncated":
				data := map[string]string{"malformed": "{", "truncated": "{\"package\":\"p\",\"test\":\"TestA\",\"status\":\"pass\"}\n"}
				err = os.WriteFile(log, []byte(data[name]), 0600)
			default:
				switch name {
				case "preflight":
					m.Preflight = true
				case "omitted":
					m.OmittedPackages = []string{"q"}
				case "wrong mode":
					m.PlanMode = ""
				case "zero count":
					m.Count = 0
				case "checkout":
					m.CheckoutDigest = "other"
				case "identity":
					m.BuildIdentityDigest = "other"
				case "incompatible":
					m.Incompatible = true
				case "empty inventory":
					m.DiscoveredInventory["p"] = nil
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

func TestShadowRequiresFullSpotPass(t *testing.T) {
	p := &planfmt.Plan{Mode: "spot", Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", SpotTests: []string{"TestSpot"}}}}
	for _, ev := range []planfmt.TestEvent{
		{Package: "p", Test: "TestSpot", Parent: "TestSpot", Status: "pass", Partial: true},
		{Package: "p", Test: "TestSpot", Parent: "TestSpot", Status: "pass"},
		{Package: "p", Test: "TestSpot", Parent: "TestSpot", Status: "pass", SpotCheck: true, Partial: true},
	} {
		if rep := evaluateShadow(p, []planfmt.TestEvent{ev}); rep.SpotVerified != 0 {
			t.Fatalf("credited %+v", ev)
		}
	}
}

func TestShadowSpotAndFlaky(t *testing.T) {
	p := &planfmt.Plan{HeadCommit: "head", BuildIdentityDigest: "build", Mode: "spot", Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", Tests: []string{"TestA"}, SpotTests: []string{"TestB", "TestC", "TestD", "TestE"}}}}
	events := []planfmt.TestEvent{
		{Package: "p", Test: "TestA", Status: "fail"},
		{Package: "p", Test: "TestB", Status: "fail", SpotCheck: true, Contradiction: true},
		{Package: "p", Test: "TestC", Status: "flaky", FirstAttemptFailed: true, SpotCheck: true},
		{Package: "p", Test: "TestD", Status: "skip", SpotCheck: true},
		{Package: "p", Test: "TestE", Status: "pass", SpotCheck: true},
	}
	p.PlanDigest = planfmt.ComputePlanDigest(p)
	m := &planfmt.RunManifest{PlanMode: p.Mode, Count: 1, PlanDigest: p.PlanDigest, CheckoutDigest: "head", BuildIdentityDigest: "build", SchemaVersion: planfmt.SchemaVersion, Completed: true, EventCount: len(events), DiscoveredInventory: map[string][]string{"p": {"TestA", "TestB", "TestC", "TestD", "TestE", "TestF"}}}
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
	p.PlanDigest = planfmt.ComputePlanDigest(p)
	m.PlanDigest, m.PlanMode = p.PlanDigest, p.Mode
	if err := validateShadowRun(p, events, m); err == nil {
		t.Fatal("accepted partial inventory as full")
	}
}

func TestShadowPlanBindingAndExamples(t *testing.T) {
	p := &planfmt.Plan{Mode: "shadow", HeadCommit: "base", WorktreeTree: "tree", BuildIdentityDigest: "build", Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", Tests: []string{"ExampleFoo"}}}}
	p.PlanDigest = planfmt.ComputePlanDigest(p)
	events := []planfmt.TestEvent{{Package: "p", Test: "ExampleFoo", Status: "pass"}}
	m := &planfmt.RunManifest{SchemaVersion: planfmt.SchemaVersion, PlanDigest: p.PlanDigest, PlanMode: p.Mode, Count: 2, CheckoutDigest: "tree", BuildIdentityDigest: "build", Completed: true, EventCount: 1, DiscoveredInventory: map[string][]string{"p": {"ExampleFoo"}}}
	if err := validateShadowRun(p, events, m); err != nil {
		t.Fatal(err)
	}
	m.CheckoutDigest = "base"
	if validateShadowRun(p, events, m) == nil {
		t.Fatal("accepted HEAD instead of tree")
	}
	m.CheckoutDigest = "tree"
	p.Packages["p"] = planfmt.PackagePlan{Mode: "all"}
	if validateShadowRun(p, events, m) == nil {
		t.Fatal("accepted modified plan")
	}
}

func TestSpotDescendantsAndProcessFailures(t *testing.T) {
	p := &planfmt.Plan{Mode: "spot", Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", Tests: []string{"TestHit"}, SpotTests: []string{"TestSpot"}}}}
	for _, status := range []string{"skip", "fail", "flaky"} {
		events := []planfmt.TestEvent{
			{Package: "p", Test: "TestSpot", Parent: "TestSpot", Status: "pass"},
			{Package: "p", Test: "TestSpot/child", Parent: "TestSpot", Status: status},
			{Package: "p", Status: "panic", ProcessScope: "impacted"},
			{Package: "p", Status: "timeout", ProcessScope: "mixed"},
			{Package: "p", Status: "no_event", ProcessScope: "spot"},
		}
		r := evaluateShadow(p, events)
		if r.SpotVerified != 0 || r.CaughtFailures != 1 || len(r.Unattributed) != 2 || len(r.MissedFailures) != 0 {
			t.Fatalf("%s: %+v", status, r)
		}
	}
}
