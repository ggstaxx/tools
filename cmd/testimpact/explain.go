package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

func runExplainCmd(args []string) error {
	fs := flag.NewFlagSet("explain", flag.ContinueOnError)
	indexPath := fs.String("index", "", "optional coverage index for cohort tier summary")
	planPath := fs.String("plan", "", "path to plan.json")
	pkgFilter := fs.String("pkg", "", "optional package import path or substring filter")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *planPath == "" {
		return fmt.Errorf("explain requires -plan")
	}
	plan, err := planfmt.ReadPlan(*planPath)
	if err != nil {
		return err
	}
	if *indexPath != "" {
		idx, err := indexfmt.ReadIndex(*indexPath)
		if err != nil {
			return err
		}
		if idx.ModulePath != plan.ModulePath || idx.BaseCommit != plan.IndexCommit || idx.BuildIdentity.Digest() != plan.BuildIdentityDigest {
			return fmt.Errorf("index does not match plan")
		}
		var cohorts []Cohort
		for _, c := range idx.Cohorts {
			pkg := idx.Packages[c.PkgID]
			if _, ok := plan.Packages[pkg]; ok && strings.Contains(pkg, *pkgFilter) {
				cohorts = append(cohorts, c)
			}
		}
		fmt.Println(tierSummary(cohorts))
	}
	return writeExplain(os.Stdout, plan, *pkgFilter)
}

func indexedSkipped(p *planfmt.Plan) int {
	return max(p.IndexedTotalTests-p.SelectedTotalTests+p.AddedTotalTests-p.SpotTotalTests, 0)
}

func writeExplain(w io.Writer, p *planfmt.Plan, pkgFilter string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan mode: %s (base=%s head=%s)\n", p.Mode, shortSHA(p.BaseCommit), shortSHA(p.HeadCommit))
	if p.StaleCommits > 0 && p.IndexCommit != "" {
		fmt.Fprintf(&b, "Stale index bridged: index=%s (%d commits behind base)\n", shortSHA(p.IndexCommit), p.StaleCommits)
	}
	if p.FallbackReason != "" {
		fmt.Fprintf(&b, "Fallback reason: %s\n", p.FallbackReason)
	}

	var nAll, nSel, nBuild, nSelTests int
	pkgNames := make([]string, 0, len(p.Packages))
	for name, pp := range p.Packages {
		pkgNames = append(pkgNames, name)
		switch pp.Mode {
		case "all":
			nAll++
		case "select":
			nSel++
			nSelTests += len(pp.Tests)
		case "build_only":
			nBuild++
		}
	}
	slices.Sort(pkgNames)

	fmt.Fprintf(&b, "Summary: %d packages (%d all, %d select [%d tests], %d build_only)\n",
		len(p.Packages), nAll, nSel, nSelTests, nBuild)
	if p.Mode == "spot" {
		fmt.Fprintf(&b, "Spot: %d%% (seed=%s, %d tests)\n", p.SpotPercent, p.SpotSeed, p.SpotTotalTests)
	}
	if p.IndexedTotalTests > 0 {
		fmt.Fprintf(&b, "Indexed tests: %d impacted, %d spot, %d widened, %d skipped (of %d)\n", nSelTests-p.AddedTotalTests, p.SpotTotalTests, p.SelectedTotalTests-nSelTests, indexedSkipped(p), p.IndexedTotalTests)
		skipped := indexedSkipped(p)
		pct := 100.0 * float64(skipped) / float64(p.IndexedTotalTests)
		fmt.Fprintf(&b, "Estimated indexed test reduction: %.1f%% (%d/%d tests skipped)\n",
			pct, skipped, p.IndexedTotalTests)
	}
	if len(p.UncoveredChangedSymbols) > 0 {
		fmt.Fprintf(&b, "\nUncovered changed symbols (%d total):\n", p.UncoveredChangedTotal)
		for _, sym := range p.UncoveredChangedSymbols {
			fmt.Fprintf(&b, "  - %s\n", sym)
		}
	}
	if len(p.VacuousCohorts) > 0 {
		b.WriteString("\nZero-coverage (vacuous) cohorts:\n")
		for _, c := range p.VacuousCohorts {
			fmt.Fprintf(&b, "  - %s\n", c)
		}
	}
	if len(p.WideningCauses) > 0 {
		b.WriteString("\nTop widening causes:\n")
		for _, wc := range p.WideningCauses {
			fmt.Fprintf(&b, "  - %s (%d pkgs): %s\n", wc.Source, wc.AffectedPackages, wc.Reason)
		}
	}

	b.WriteString("\nPackages:\n")
	matchedAny := false
	for _, name := range pkgNames {
		if pkgFilter != "" && !strings.Contains(name, pkgFilter) {
			continue
		}
		matchedAny = true
		pp := p.Packages[name]
		reasons := pp.Reasons
		if len(reasons) == 0 && pp.Reason != "" {
			reasons = []string{pp.Reason}
		}
		spot := ""
		if len(pp.SpotTests) > 0 {
			spot = fmt.Sprintf(" [spot:%d]", len(pp.SpotTests))
		}
		switch pp.Mode {
		case "select":
			fmt.Fprintf(&b, "  [select:%d]%s %s\n", len(pp.Tests), spot, name)
			if pkgFilter != "" {
				fmt.Fprintf(&b, "    tests: %s\n", strings.Join(pp.Tests, ", "))
			}
		default:
			fmt.Fprintf(&b, "  [%s]%s %s\n", pp.Mode, spot, name)
		}
		if pp.Depth != nil {
			fmt.Fprintf(&b, "    depth: %d\n", *pp.Depth)
		}
		if len(pp.SpotTests) > 0 {
			fmt.Fprintf(&b, "    spot tests: %s\n", strings.Join(pp.SpotTests, ", "))
		}
		for _, r := range reasons {
			fmt.Fprintf(&b, "    reason: %s\n", r)
		}
	}
	if pkgFilter != "" && !matchedAny {
		fmt.Fprintf(&b, "  (no packages matched filter %q)\n", pkgFilter)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
