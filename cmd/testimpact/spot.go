package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/planfmt"
)

const spotSampleDomain = "ggstaxx.tools.spot.v1"

func (o planOptions) resolveMode(configPercent int, configured bool) (string, int, error) {
	if o.spotPercent < 0 || o.spotPercent > 100 {
		return "", 0, fmt.Errorf("-spot-percent must be 0..100")
	}
	n := o.spotPercent
	if !o.spotPercentSet {
		n = configPercent
		if o.mode == "spot" && !configured {
			n = 5
		}
	}
	switch o.mode {
	case "shadow":
		return "shadow", 0, nil
	case "impact":
		if o.modeSet {
			if o.spotPercentSet && n > 0 {
				return "", 0, fmt.Errorf("-mode impact conflicts with positive -spot-percent")
			}
			return "impact", 0, nil
		}
	case "spot":
	default:
		return "", 0, fmt.Errorf("unknown plan mode %q", o.mode)
	}
	if n == 0 {
		return "impact", 0, nil
	}
	return "spot", n, nil
}

func isSpotSelected(seed, pkg, test string, percent int) bool {
	if percent <= 0 {
		return false
	}
	if percent >= 100 {
		return true
	}
	sum := sha256.Sum256([]byte(spotSampleDomain + "\x00" + seed + "\x00" + pkg + "\x00" + test))
	return binary.BigEndian.Uint64(sum[:8])%100 < uint64(percent)
}

func sampleSpot(plan *planfmt.Plan, lookup *indexLookup, sel *selection, percent int, seed string) {
	if plan.Mode != "spot" {
		return
	}
	if seed == "" {
		seed = plan.WorktreeTree
	}
	if seed == "" {
		seed = plan.HeadCommit
	}
	plan.SpotPercent, plan.SpotSeed = percent, seed
	plan.SpotTotalTests = 0
	for pkg, pp := range plan.Packages {
		if pp.Mode != "select" && pp.Mode != "build_only" {
			continue
		}
		pp.SpotTests = nil
		elevated := map[string]bool{}
		if lookup.idx != nil && lookup.idx.AnalysisVersion >= 1 {
			for _, c := range lookup.cohorts[pkg] {
				switch c.Tier {
				case capability.TierNonDet, capability.TierHostEffectful, capability.TierUnknown:
					for _, name := range c.Tests {
						elevated[name] = true
					}
				}
			}
		}
		for _, name := range lookup.tests[pkg] {
			// fillPlan sorts impacted names.
			if _, impacted := slices.BinarySearch(pp.Tests, name); impacted || sel.removed[pkg][name] {
				continue
			}
			rate := percent
			if elevated[name] {
				rate = min(percent*3, 100)
			}
			if isSpotSelected(seed, pkg, name, rate) {
				pp.SpotTests = append(pp.SpotTests, name)
			}
		}
		slices.Sort(pp.SpotTests)
		plan.SpotTotalTests += len(pp.SpotTests)
		plan.Packages[pkg] = pp
	}
}

func fillDiagnostics(plan *planfmt.Plan, lookup *indexLookup, sel *selection) {
	const limit = 50
	plan.UncoveredChangedTotal = len(sel.uncovered)
	plan.UncoveredChangedSymbols = slices.Sorted(maps.Keys(sel.uncovered))[:min(limit, len(sel.uncovered))]
	vacuous := map[string]bool{}
	for pkg := range plan.Packages {
		for _, c := range lookup.cohorts[pkg] {
			if strings.Contains(c.UncertainReason, "no coverage counters recorded") {
				vacuous[pkg+"::"+c.Name] = true
			}
		}
	}
	plan.VacuousCohorts = slices.Sorted(maps.Keys(vacuous))[:min(limit, len(vacuous))]
}
