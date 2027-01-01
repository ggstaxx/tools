package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestExplainTiers(t *testing.T) {
	dir := t.TempDir()
	index, plan := filepath.Join(dir, "idx.gz"), filepath.Join(dir, "plan.json")
	idx := &Index{Scope: "single", ModulePath: "m", BaseCommit: "abc", SchemaVersion: indexfmt.SchemaVersion, SymbolKeyVersion: indexfmt.CurrentSymbolKeyVersion, AnalysisVersion: indexfmt.CurrentAnalysisVersion, CapabilityRulesVersion: indexfmt.CurrentCapabilityRulesVersion, CoverMode: "count", CoverPkg: "./...", MaxCohortTests: 10, Symbols: map[string][]int{}}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(extra ...string) string {
		t.Helper()
		var out strings.Builder
		check(explain(append([]string{"-tiers", "-index", index}, extra...), &out, io.Discard))
		return out.String()
	}
	contains := func(got string, want ...string) {
		t.Helper()
		for _, s := range want {
			if !strings.Contains(got, s) {
				t.Fatalf("missing %q in %s", s, got)
			}
		}
	}
	if explain([]string{"-tiers"}, io.Discard, io.Discard) == nil {
		t.Fatal("missing index accepted")
	}
	check(indexfmt.WriteIndex(index, idx))
	contains(run(), "Total cohorts: 0", "0/0 (0.0%)", "no recorded reasons")
	idx.Packages = []string{"m/a", "m/b", "m/c"}
	idx.PkgAllTests = map[string][]string{"0": {"TestA", "TestB"}, "1": {"TestC"}, "2": {"TestD"}}
	var reasons []string
	for i := range 17 {
		reasons = append(reasons, fmt.Sprintf("reason%02d", i))
	}
	idx.Cohorts = []Cohort{
		{Tests: []string{"TestA"}, Tier: "nondet", TierReasons: reasons},
		{ID: 1, Tests: []string{"TestB"}, Tier: "host_effectful", TierReasons: []string{"reason16", "reason16"}},
		{ID: 2, PkgID: 1, Tests: []string{"TestC"}, Tier: "pure", CacheEligible: true},
		{ID: 3, PkgID: 2, Tests: []string{"TestD"}},
	}
	check(indexfmt.WriteIndex(index, idx))
	got := run()
	contains(got, "scope=single", "Total cohorts: 4", "1 pure, 0 target_pure, 0 sandboxed, 1 nondet, 1 host_effectful, 1 unknown", "Static cache eligibility: 1/4 (25.0%)", "runtime gates", "  2  reason16\n  1  reason00\n  1  reason01", "1  reason13")
	if strings.Count(got, "  reason") != 15 || strings.Contains(got, "reason14") {
		t.Fatal(got)
	}
	contains(run("-pkg", "m/c"), "1 unknown", "no recorded reasons")
	contains(run("-pkg", "missing"), "Total cohorts: 0", "no recorded reasons")
	p := &planfmt.Plan{SchemaVersion: planfmt.SchemaVersion, Scope: "single", ModulePath: "m", IndexCommit: "abc", BuildIdentityDigest: idx.BuildIdentity.Digest(), Mode: "impact", Packages: map[string]planfmt.PackagePlan{"m/a": {Mode: "all"}, "m/b": {Mode: "all"}}}
	check(planfmt.WritePlan(plan, p))
	contains(run("-plan", plan), "Total cohorts: 3", "Plan mode: impact")
	contains(run("-plan", plan, "-pkg", "m/b"), "Total cohorts: 1", "1/1 (100.0%)", "[all] m/b")
	contains(run("-plan", plan, "-pkg", "m/c"), "Total cohorts: 0", "no packages matched")
	p.IndexCommit = "wrong"
	check(planfmt.WritePlan(plan, p))
	if explain([]string{"-tiers", "-index", index, "-plan", plan}, io.Discard, io.Discard) == nil {
		t.Fatal("accepted mismatched plan")
	}
}
