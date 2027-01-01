package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestSpotThreshold(t *testing.T) {
	// First eight SHA-256 bytes interpreted as a big-endian integer give bucket 43.
	if isSpotSelected("seed", "ex.test/p", "TestA", 43) || !isSpotSelected("seed", "ex.test/p", "TestA", 44) {
		t.Fatal("unexpected spot bucket")
	}
}

func TestSpotMode(t *testing.T) {
	for _, args := range [][]string{{"-mode", "impact", "-spot-percent", "1"}, {"-spot-percent", "-1"}, {"-spot-percent", "101"}, {"-mode", "other"}} {
		if err := runPlanCmd(context.Background(), args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	for _, tc := range []struct {
		o      planOptions
		config int
		mode   string
		n      int
	}{
		{planOptions{mode: "impact", modeSet: true}, 11, "impact", 0},
		{planOptions{mode: "impact"}, 11, "spot", 11},
		{planOptions{mode: "impact", spotPercentSet: true, spotPercent: 7}, 11, "spot", 7},
		{planOptions{mode: "spot"}, -1, "spot", 5},
		{planOptions{mode: "spot"}, 0, "impact", 0},
		{planOptions{mode: "spot", spotPercentSet: true}, 11, "impact", 0},
		{planOptions{mode: "shadow", spotPercentSet: true, spotPercent: 11}, 11, "shadow", 0},
	} {
		mode, n, err := tc.o.resolveMode(tc.config, tc.config >= 0)
		if mode != tc.mode || n != tc.n || err != nil {
			t.Errorf("%+v: %s %d %v", tc, mode, n, err)
		}
	}
}

func TestSpotRemovedTests(t *testing.T) {
	const keep = "package p\nimport \"testing\"\nfunc TestKeep(t *testing.T){F()}\n"
	const inactive = "//go:build ignore\n\n"
	r := newDemoRepo(t, map[string]string{
		"go.mod":          "module ex.test/p\n\ngo 1.25\n",
		"p.go":            "package p\nfunc F()int{return 1}\n",
		"p_test.go":       keep + "func TestGone(t *testing.T){}\n",
		"ignored_test.go": inactive + keep + "func TestOther(t *testing.T){}\n",
	})
	p0 := r.plan(func(o *planOptions) { o.mode = "spot"; o.spotPercentSet = true; o.spotPercent = 100 })
	if p0.SpotSeed != p0.HeadCommit || p0.SpotTotalTests != 2 {
		t.Fatalf("%+v", p0)
	}
	r.write(map[string]string{
		"p_test.go":       keep + "func TestNew(t *testing.T){}\n",
		"ignored_test.go": inactive + "package p\nimport \"testing\"\nfunc TestOther(t *testing.T){}\n",
	})
	spot := func(o *planOptions) { o.mode = "spot"; o.spotPercentSet = true; o.spotPercent = 100; o.worktree = true }
	p := r.plan(spot)
	pp := p.Packages["ex.test/p"]
	if !slices.Equal(pp.SpotTests, []string{"TestKeep"}) || !slices.Equal(pp.Tests, []string{"TestNew"}) || p.SpotTotalTests != 1 || p.SpotSeed == "" || p.SpotSeed != p.WorktreeTree || p.PlanDigest != planfmt.ComputePlanDigest(p) || indexedSkipped(p) != 0 {
		t.Fatalf("%+v", p)
	}
	r.git("rm", "-f", "p_test.go")
	r.write(map[string]string{"other_test.go": keep})
	p = r.plan(spot)
	if p.Packages["ex.test/p"].Mode != "all" || p.SpotTotalTests != 0 {
		t.Fatalf("%+v", p)
	}
}

func TestSpotExplain(t *testing.T) {
	p := &planfmt.Plan{Mode: "spot", SpotSeed: "abc", SpotPercent: 20, SpotTotalTests: 1, IndexedTotalTests: 8, SelectedTotalTests: 4, AddedTotalTests: 1, Packages: map[string]planfmt.PackagePlan{"p": {Mode: "select", Tests: []string{"TestA", "TestNew"}, SpotTests: []string{"TestB"}}, "q": {Mode: "all"}}}
	sel := newSelection(nil)
	lookup := &indexLookup{cohorts: map[string][]Cohort{}}
	for i := 60; i >= 0; i-- {
		name := fmt.Sprintf("N%02d", i)
		sel.uncovered[name] = true
		c := Cohort{Name: name, UncertainReason: "skip; no coverage counters recorded"}
		lookup.cohorts["p"] = append(lookup.cohorts["p"], c, c)
	}
	fillDiagnostics(p, lookup, sel)
	if len(p.UncoveredChangedSymbols) != 50 || len(p.VacuousCohorts) != 50 || p.VacuousCohorts[49] != "p::N49" || p.UncoveredChangedSymbols[0] != "N00" {
		t.Fatalf("%+v", p)
	}
	var b strings.Builder
	if err := writeExplain(&b, p, ""); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"20%", "seed=abc", "[spot:1]", "1 impacted, 1 spot, 2 widened, 4 skipped (of 8)", "Uncovered changed symbols (61 total)", "Zero-coverage (vacuous) cohorts"} {
		if !strings.Contains(b.String(), part) {
			t.Errorf("missing %q: %s", part, b.String())
		}
	}
}

func TestSpotSurvivingExternalTest(t *testing.T) {
	const internal = "package p\nimport \"testing\"\nfunc TestKeep(t *testing.T){}\n"
	const external = "package p_test\nimport \"testing\"\nfunc TestShared(t *testing.T)"
	r := newDemoRepo(t, map[string]string{
		"go.mod":           "module ex.test/p\n\ngo 1.25\n",
		"p.go":             "package p\nfunc F(){}\n",
		"p_test.go":        internal + "func TestShared(t *testing.T){F()}\n",
		"external_test.go": external + "{}\n",
	})
	r.write(map[string]string{"p_test.go": internal, "external_test.go": external + "{t.Fatal(\"survived\")}\n"})
	p := r.plan(func(o *planOptions) { o.mode = "spot"; o.spotPercentSet = true; o.spotPercent = 100; o.worktree = true })
	if pp := p.Packages["ex.test/p"]; pp.Mode != "all" || len(pp.SpotTests) != 0 {
		t.Fatalf("%+v", p)
	}
}

func TestSpotTierWeight(t *testing.T) {
	const pkg = "ex.test/p"
	for _, tier := range []capability.Tier{capability.TierPure, capability.TierTargetPure, capability.TierSandboxed, capability.TierUnknown, capability.TierNonDet, capability.TierHostEffectful} {
		for _, version := range []int{0, 1} {
			lookup := newIndexLookup(&Index{AnalysisVersion: version, Packages: []string{pkg}, PkgAllTests: map[string][]string{"0": {"TestA"}}, Cohorts: []Cohort{{Tests: []string{"TestA"}, Tier: tier}}})
			plan := &planfmt.Plan{Mode: "spot", Packages: map[string]planfmt.PackagePlan{pkg: {Mode: "build_only"}}}
			for n := 0; n <= 100; n++ {
				sampleSpot(plan, lookup, &selection{}, n, "seed")
				threshold := 44
				if version == 1 && !tier.Cacheable() {
					threshold = 15
				}
				if (plan.SpotTotalTests == 1) != (n >= threshold) {
					t.Fatalf("version %d tier %q at %d%%: %+v", version, tier, n, plan)
				}
			}
		}
	}
}
