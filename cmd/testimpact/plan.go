package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/planfmt"
)

type planOptions struct {
	indexPath   string
	configPath  string
	noConfig    bool
	baseRef     string
	headRef     string
	outPath     string
	summaryPath string
	mode        string // "impact" | "shadow"
	tags        string
	baseDir     string
}

func runPlanCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	var o planOptions
	fs.StringVar(&o.indexPath, "index", "", "path to gzipped tia-index.json.gz")
	fs.StringVar(&o.configPath, "config", "", "repository config path (auto-discovers .github/testtools.yaml if omitted)")
	fs.BoolVar(&o.noConfig, "no-config", false, "disable config auto-discovery and use built-in defaults")
	fs.StringVar(&o.baseRef, "base", "HEAD^1", "base git ref (exact match against index.base_commit)")
	fs.StringVar(&o.headRef, "head", "HEAD", "head git ref")
	fs.StringVar(&o.outPath, "out", "plan.json", "output plan JSON path")
	fs.StringVar(&o.summaryPath, "summary", "", "optional Markdown summary path (e.g. $GITHUB_STEP_SUMMARY)")
	fs.StringVar(&o.mode, "mode", "impact", "plan mode: impact or shadow")
	fs.StringVar(&o.tags, "tags", "", "build tags")
	fs.StringVar(&o.baseDir, "base-dir", "", "optional checkout directory of base ref to union base package graph")
	if err := fs.Parse(args); err != nil {
		return err
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	return generatePlan(ctx, o, patterns)
}

func generatePlan(ctx context.Context, o planOptions, patterns []string) error {
	repoRoot, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	modPath, err := modulePath(ctx, repoRoot)
	if err != nil {
		return err
	}
	listDir, err := os.Getwd()
	if err != nil {
		listDir = repoRoot
	}
	targetPkgs, err := listPackagesWithTests(ctx, listDir, o.tags, patterns)
	if err != nil {
		return err
	}
	setTargets := func(pkgs []listedPkg) (map[string]listedPkg, []string) {
		set := make(map[string]listedPkg, len(pkgs))
		order := make([]string, 0, len(pkgs))
		for _, lp := range pkgs {
			set[lp.ImportPath] = lp
			order = append(order, lp.ImportPath)
		}
		slices.Sort(order)
		return set, order
	}
	targetSet, targetOrder := setTargets(targetPkgs)

	writeFallback := func(baseSHA, headSHA, reason string) error {
		p := &planfmt.Plan{
			SchemaVersion:  planfmt.SchemaVersion,
			Mode:           "full",
			BaseCommit:     baseSHA,
			HeadCommit:     headSHA,
			FallbackReason: reason,
			Packages:       make(map[string]planfmt.PackagePlan, len(targetOrder)),
		}
		for _, pkg := range targetOrder {
			p.Packages[pkg] = planfmt.PackagePlan{Mode: "all", Reason: reason}
		}
		if err := planfmt.WritePlan(o.outPath, p); err != nil {
			return err
		}
		if o.summaryPath != "" {
			_ = appendPlanSummary(o.summaryPath, p)
		}
		fmt.Printf("testimpact plan: FALLBACK to full (%s)\n", reason)
		return nil
	}

	cfg, err := config.Load(o.configPath, repoRoot, o.noConfig)
	if err != nil {
		return writeFallback("", "", err.Error())
	}
	if o.mode != "impact" && o.mode != "shadow" {
		return writeFallback("", "", fmt.Sprintf("unknown plan mode %q", o.mode))
	}

	baseSHA, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", o.baseRef+"^{commit}")
	if err != nil {
		return writeFallback("", "", fmt.Sprintf("cannot resolve base ref %q: %v", o.baseRef, err))
	}
	headSHA, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", o.headRef+"^{commit}")
	if err != nil {
		return writeFallback(baseSHA, "", fmt.Sprintf("cannot resolve head ref %q: %v", o.headRef, err))
	}

	if o.indexPath == "" {
		return writeFallback(baseSHA, headSHA, "no index path supplied")
	}
	idx, err := readIndexGzip(o.indexPath)
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("failed to load index: %v", err))
	}

	ident, err := currentBuildIdentity(ctx, repoRoot, o.tags)
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("failed to determine build identity: %v", err))
	}
	if idx.BuildIdentity != ident {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("build identity mismatch (index=%+v current=%+v)", idx.BuildIdentity, ident))
	}
	wantDigest := cfg.IndexDigest(modPath)
	if idx.ConfigDigest != wantDigest {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("config digest mismatch (index=%s current=%s)", shortSHA(idx.ConfigDigest), shortSHA(wantDigest)))
	}
	if idx.BaseCommit != baseSHA {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("exact base commit mismatch (index=%s base=%s)", shortSHA(idx.BaseCommit), shortSHA(baseSHA)))
	}

	diffCmd := exec.CommandContext(ctx, "git", "diff", "-z", "--name-status", "--no-renames", baseSHA, headSHA)
	diffCmd.Dir = repoRoot
	diffBytes, err := diffCmd.Output()
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("git diff failed: %v", err))
	}
	changes, err := parseNameStatusZ(diffBytes)
	if err != nil {
		return writeFallback(baseSHA, headSHA, fmt.Sprintf("parse git diff: %v", err))
	}

	currentHeadSHA, _ := gitOutput(ctx, repoRoot, "rev-parse", "HEAD")
	var graph *pkgGraph
	if currentHeadSHA != "" && headSHA != currentHeadSHA {
		headDir, cleanupHead, err := checkoutWorktree(ctx, repoRoot, headSHA, "testimpact-head-")
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("checkout HEAD worktree: %v", err))
		}
		defer cleanupHead()
		headListDir := headDir
		if relCwd, err := filepath.Rel(repoRoot, listDir); err == nil && relCwd != "." && !strings.HasPrefix(relCwd, "..") {
			candidateDir := filepath.Join(headDir, relCwd)
			if fi, err := os.Stat(candidateDir); err == nil && fi.IsDir() {
				headListDir = candidateDir
			}
		}
		if headPkgs, err := listPackagesWithTests(ctx, headListDir, o.tags, patterns); err == nil {
			targetSet, targetOrder = setTargets(headPkgs)
		}
		graph, err = loadPkgGraph(ctx, headDir, modPath, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load HEAD package graph: %v", err))
		}
	} else {
		graph, err = loadPkgGraph(ctx, repoRoot, modPath, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load HEAD package graph: %v", err))
		}
	}
	if o.baseDir != "" {
		baseGraph, err := loadPkgGraph(ctx, o.baseDir, modPath, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load BASE package graph: %v", err))
		}
		graph.union(baseGraph)
	} else if baseSHA != headSHA {
		baseGraph, err := loadBasePkgGraphViaWorktree(ctx, repoRoot, baseSHA, modPath, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load BASE package graph: %v", err))
		}
		graph.union(baseGraph)
	}

	pkgToCohorts := make(map[string][]Cohort, len(idx.Packages))
	for _, c := range idx.Cohorts {
		if c.PkgID < 0 || c.PkgID >= len(idx.Packages) {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("corrupt index: cohort %d has invalid pkg_id %d", c.ID, c.PkgID))
		}
		pkg := idx.Packages[c.PkgID]
		pkgToCohorts[pkg] = append(pkgToCohorts[pkg], c)
	}
	unindexedSet := make(map[string]struct{}, len(idx.UnindexedPackages))
	for _, up := range idx.UnindexedPackages {
		unindexedSet[up] = struct{}{}
	}

	allReasons := make(map[string]string)
	selectedTests := make(map[string]map[string]struct{})
	selectReasons := make(map[string]string)

	markAll := func(pkg, reason string) {
		if _, exists := allReasons[pkg]; !exists {
			allReasons[pkg] = reason
		}
	}
	addTests := func(pkg string, tests []string, reason string) {
		m := selectedTests[pkg]
		if m == nil {
			m = make(map[string]struct{})
			selectedTests[pkg] = m
		}
		for _, t := range tests {
			m[t] = struct{}{}
		}
		if _, exists := selectReasons[pkg]; !exists {
			selectReasons[pkg] = reason
		}
	}

	knownPkgs := graph.knownPackages()
	var wideClosureSeeds []string
	var touchedPkgs []string
	var isolatedProdPkgs []string

	for _, ch := range changes {
		rel := filepath.ToSlash(ch.Path)
		if cfg.IsGlobalInvalidationFile(rel) {
			return writeFallback(baseSHA, headSHA, "global invalidation file changed: "+rel)
		}

		assetConsumers, matchedAsset := cfg.MatchAssetConsumers(rel, modPath, knownPkgs)
		if matchedAsset {
			wideClosureSeeds = append(wideClosureSeeds, assetConsumers...)
		}

		if owners := graph.embedOwner[rel]; len(owners) > 0 {
			matchedAsset = true
			for owner := range owners {
				wideClosureSeeds = append(wideClosureSeeds, owner)
			}
		}

		if isTestdataPath(rel) {
			if ownerPkg := enclosingTestdataPkg(modPath, rel, graph); ownerPkg != "" {
				touchedPkgs = append(touchedPkgs, ownerPkg)
				markAll(ownerPkg, "testdata changed: "+rel)
				continue
			}
			if matchedAsset {
				continue
			}
			return writeFallback(baseSHA, headSHA, "unowned testdata file changed: "+rel)
		}

		pkgPath := importPathForFile(modPath, rel)
		if pkgPath != "" {
			touchedPkgs = append(touchedPkgs, pkgPath)
		}

		if !strings.HasSuffix(rel, ".go") {
			if matchedAsset {
				continue
			}
			if cfg.IsIgnoredFile(rel) {
				continue
			}
			return writeFallback(baseSHA, headSHA, "unclassified non-Go file changed: "+rel)
		}

		if strings.HasSuffix(rel, ".pb.go") {
			wideClosureSeeds = append(wideClosureSeeds, pkgPath)
			continue
		}

		if ch.Status != "M" {
			if strings.HasSuffix(rel, "_test.go") {
				markAll(pkgPath, fmt.Sprintf("test file %s (%s)", ch.Status, rel))
			} else {
				wideClosureSeeds = append(wideClosureSeeds, pkgPath)
			}
			continue
		}

		baseSrc, err := gitShowFile(ctx, repoRoot, baseSHA, rel)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("git show %s:%s failed: %v", shortSHA(baseSHA), rel, err))
		}
		headSrc, err := gitShowFile(ctx, repoRoot, headSHA, rel)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("git show %s:%s failed: %v", shortSHA(headSHA), rel, err))
		}

		diffRes := classifyGoFileChange(baseSrc, headSrc, rel)
		if !diffRes.Isolated {
			if diffRes.TestOnly {
				markAll(pkgPath, fmt.Sprintf("%s: %s", rel, diffRes.Reason))
			} else {
				wideClosureSeeds = append(wideClosureSeeds, pkgPath)
			}
			continue
		}

		if diffRes.TestOnly {
			if lp, ok := targetSet[pkgPath]; ok && len(diffRes.ChangedFuncs) > 0 {
				sources, err := loadHeadTestSources(ctx, repoRoot, headSHA, lp, modPath)
				if err != nil {
					markAll(pkgPath, fmt.Sprintf("%s: failed to inspect test references (%v)", rel, err))
					continue
				}
				if isTestSymbolReferencedElsewhere(sources, diffRes.ChangedFuncs) {
					markAll(pkgPath, fmt.Sprintf("%s: edited test referenced by another test", rel))
					continue
				}
			}
			for _, tname := range diffRes.ChangedFuncs {
				foundCohort := false
				for _, c := range pkgToCohorts[pkgPath] {
					if slices.Contains(c.Tests, tname) {
						addTests(pkgPath, c.Tests, "modified test in "+rel)
						foundCohort = true
					}
				}
				if !foundCohort {
					markAll(pkgPath, fmt.Sprintf("modified test %s not found in index", tname))
				}
			}
			if len(diffRes.AddedTests) > 0 {
				addTests(pkgPath, diffRes.AddedTests, "added test in "+rel)
			}
			continue
		}

		if len(diffRes.ChangedFuncs) > 0 {
			isolatedProdPkgs = append(isolatedProdPkgs, pkgPath)
		}
		for _, symKey := range diffRes.ChangedFuncs {
			cohortIDs, ok := idx.Symbols[symKey]
			if !ok || len(cohortIDs) == 0 {
				wideClosureSeeds = append(wideClosureSeeds, pkgPath)
				continue
			}
			for _, cid := range cohortIDs {
				if cid < 0 || cid >= len(idx.Cohorts) {
					return writeFallback(baseSHA, headSHA, fmt.Sprintf("corrupt index: symbol %s references cohort %d", symKey, cid))
				}
				c := idx.Cohorts[cid]
				cPkg := idx.Packages[c.PkgID]
				addTests(cPkg, c.Tests, "dynamic hit: "+symKey)
			}
		}
	}

	touchedSet := make(map[string]struct{}, len(touchedPkgs)+len(wideClosureSeeds))
	for _, p := range touchedPkgs {
		touchedSet[p] = struct{}{}
	}
	for _, p := range wideClosureSeeds {
		touchedSet[p] = struct{}{}
	}
	for _, bc := range cfg.BinaryConsumers() {
		binPkg := config.ResolvePkgSpec(modPath, bc.Binary)
		deps := graph.transitiveForwardDeps(binPkg)
		triggered := false
		for dep := range deps {
			if _, hit := touchedSet[dep]; hit {
				triggered = true
				break
			}
		}
		if triggered {
			for _, consumerPkg := range config.ExpandPatterns(modPath, bc.Consumers, knownPkgs) {
				wideClosureSeeds = append(wideClosureSeeds, consumerPkg)
				markAll(consumerPkg, "external test binary input changed: "+bc.Binary)
			}
		}
	}

	for _, pkg := range graph.transitiveReverseClosure(wideClosureSeeds) {
		markAll(pkg, "transitive reverse closure of structural/unindexed change")
	}

	// Any package that transitively depends on an isolated production change
	// must run its uncertain cohorts (Fuzz, property, skipped) even when none of
	// its other cohorts recorded a dynamic hit on the edited symbol.
	for _, pkg := range graph.transitiveReverseClosure(isolatedProdPkgs) {
		for _, c := range pkgToCohorts[pkg] {
			if c.Uncertain {
				addTests(pkg, c.Tests, "uncertain cohort in reverse-dependent package")
			}
		}
	}

	for pkg := range selectedTests {
		for _, c := range pkgToCohorts[pkg] {
			if c.Uncertain {
				addTests(pkg, c.Tests, "uncertain cohort in affected package")
			}
		}
	}

	plan := &planfmt.Plan{
		SchemaVersion: planfmt.SchemaVersion,
		Mode:          o.mode,
		BaseCommit:    baseSHA,
		HeadCommit:    headSHA,
		Packages:      make(map[string]planfmt.PackagePlan, len(targetOrder)),
	}

	var allCount, selectCount, buildOnlyCount int
	var selectedTotalTests, indexedTotalTests int

	for _, pkg := range targetOrder {
		if _, isUnindexed := unindexedSet[pkg]; isUnindexed || cfg.IsAlwaysAllPackage(pkg, modPath) {
			plan.Packages[pkg] = planfmt.PackagePlan{Mode: "all", Reason: "unindexed package"}
			allCount++
			continue
		}
		if reason, isAll := allReasons[pkg]; isAll {
			plan.Packages[pkg] = planfmt.PackagePlan{Mode: "all", Reason: reason}
			allCount++
			continue
		}
		if testsSet := selectedTests[pkg]; len(testsSet) > 0 {
			tests := make([]string, 0, len(testsSet))
			for t := range testsSet {
				tests = append(tests, t)
			}
			slices.Sort(tests)
			plan.Packages[pkg] = planfmt.PackagePlan{
				Mode:   "select",
				Tests:  tests,
				Reason: selectReasons[pkg],
			}
			selectCount++
			selectedTotalTests += len(tests)
			continue
		}
		plan.Packages[pkg] = planfmt.PackagePlan{Mode: "build_only", Reason: "no impacted tests (compile/link barrier kept)"}
		buildOnlyCount++
	}
	for _, ts := range idx.PkgAllTests {
		indexedTotalTests += len(ts)
	}

	if err := planfmt.WritePlan(o.outPath, plan); err != nil {
		return err
	}
	if o.summaryPath != "" {
		if err := appendPlanSummary(o.summaryPath, plan); err != nil {
			fmt.Fprintln(os.Stderr, "testimpact plan: write summary:", err)
		}
	}
	fmt.Printf("testimpact plan[%s]: %d target pkgs -> %d all, %d select (%d tests), %d build_only (indexed total %d tests)\n",
		plan.Mode, len(targetOrder), allCount, selectCount, selectedTotalTests, buildOnlyCount, indexedTotalTests)
	return nil
}

func gitShowFile(ctx context.Context, repoRoot, commit, relPath string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "show", commit+":"+relPath)
	cmd.Dir = repoRoot
	return cmd.Output()
}

func checkoutWorktree(ctx context.Context, repoRoot, sha, prefix string) (string, func(), error) {
	tmpDir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		rm := exec.Command("git", "worktree", "remove", "--force", tmpDir)
		rm.Dir = repoRoot
		_ = rm.Run()
		_ = os.RemoveAll(tmpDir)
	}
	add := exec.CommandContext(ctx, "git", "worktree", "add", "--detach", "--quiet", tmpDir, sha)
	add.Dir = repoRoot
	if out, err := add.CombinedOutput(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("git worktree add %s: %w (%s)", shortSHA(sha), err, strings.TrimSpace(string(out)))
	}
	return tmpDir, cleanup, nil
}

func loadBasePkgGraphViaWorktree(ctx context.Context, repoRoot, baseSHA, modPath, tags string, cfg *config.Config) (*pkgGraph, error) {
	tmpDir, cleanup, err := checkoutWorktree(ctx, repoRoot, baseSHA, "testimpact-base-")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return loadPkgGraph(ctx, tmpDir, modPath, tags, cfg)
}

func loadHeadTestSources(ctx context.Context, repoRoot, headSHA string, lp listedPkg, modPath string) (map[string][]byte, error) {
	pkgRel := strings.TrimPrefix(lp.ImportPath, modPath)
	pkgRel = strings.TrimPrefix(pkgRel, "/")
	out := make(map[string][]byte, len(lp.TestGoFiles)+len(lp.XTestGoFiles))
	for _, name := range append(slices.Clone(lp.TestGoFiles), lp.XTestGoFiles...) {
		rel := name
		if pkgRel != "" {
			rel = path.Join(pkgRel, name)
		}
		src, err := gitShowFile(ctx, repoRoot, headSHA, rel)
		if err != nil {
			return nil, fmt.Errorf("git show %s:%s: %w", shortSHA(headSHA), rel, err)
		}
		out[rel] = src
	}
	return out, nil
}

func importPathForFile(modPath, relPath string) string {
	dir := path.Dir(relPath)
	if dir == "." || dir == "" {
		return modPath
	}
	return modPath + "/" + dir
}

func isTestdataPath(relPath string) bool {
	return strings.HasPrefix(relPath, "testdata/") || strings.Contains(relPath, "/testdata/")
}

// enclosingTestdataPkg returns the owning package import path for a testdata/
// file only when that package exists in the BASE∪HEAD graph and contains tests.
// Otherwise it returns "" so callers fail open to global fallback.
func enclosingTestdataPkg(modPath, relPath string, g *pkgGraph) string {
	var candidate string
	if strings.HasPrefix(relPath, "testdata/") {
		candidate = modPath
	} else if idx := strings.Index(relPath, "/testdata/"); idx >= 0 {
		candidate = modPath + "/" + relPath[:idx]
	} else {
		return ""
	}
	if g == nil {
		return ""
	}
	node := g.nodes[candidate]
	if node == nil || len(node.TestGoFiles)+len(node.XTestGoFiles) == 0 {
		return ""
	}
	return candidate
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func appendPlanSummary(summaryPath string, p *planfmt.Plan) error {
	f, err := os.OpenFile(summaryPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	var b strings.Builder
	fmt.Fprintf(&b, "### Test Impact Plan (`%s`)\n\n", p.Mode)
	if p.FallbackReason != "" {
		fmt.Fprintf(&b, "- **Fallback**: `%s`\n\n", p.FallbackReason)
		_, err = f.WriteString(b.String())
		return err
	}
	var nAll, nSel, nBuild, nTests int
	for _, pp := range p.Packages {
		switch pp.Mode {
		case "all":
			nAll++
		case "select":
			nSel++
			nTests += len(pp.Tests)
		case "build_only":
			nBuild++
		}
	}
	fmt.Fprintf(&b, "- Base `%s` → Head `%s`: **%d all**, **%d select** (%d tests), **%d build_only**\n\n",
		shortSHA(p.BaseCommit), shortSHA(p.HeadCommit), nAll, nSel, nTests, nBuild)
	_, err = f.WriteString(b.String())
	return err
}
