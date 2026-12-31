package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/planfmt"
)

const defaultMaxStaleCommits = 20

type planOptions struct {
	indexPath       string
	configPath      string
	noConfig        bool
	baseRef         string
	headRef         string
	outPath         string
	summaryPath     string
	mode            string // "impact" | "shadow"
	tags            string
	baseDir         string
	maxStaleCommits int
	maxStaleSet     bool
}

func runPlanCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	var o planOptions
	fs.StringVar(&o.indexPath, "index", "", "path to gzipped tia-index.json.gz")
	fs.StringVar(&o.configPath, "config", "", "repository config path (auto-discovers .github/testtools.yaml if omitted)")
	fs.BoolVar(&o.noConfig, "no-config", false, "disable config auto-discovery and use built-in defaults")
	fs.StringVar(&o.baseRef, "base", "HEAD^1", "base git ref")
	fs.StringVar(&o.headRef, "head", "HEAD", "head git ref")
	fs.StringVar(&o.outPath, "out", "plan.json", "output plan JSON path")
	fs.StringVar(&o.summaryPath, "summary", "", "optional Markdown summary path (e.g. $GITHUB_STEP_SUMMARY)")
	fs.StringVar(&o.mode, "mode", "impact", "plan mode: impact or shadow")
	fs.StringVar(&o.tags, "tags", "", "build tags")
	fs.StringVar(&o.baseDir, "base-dir", "", "optional checkout directory of base ref to union base package graph")
	fs.IntVar(&o.maxStaleCommits, "max-stale-commits", defaultMaxStaleCommits, "allow reusing an ancestor index up to N commits behind -base (0 requires exact match)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "max-stale-commits" {
			o.maxStaleSet = true
		}
	})
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	return generatePlan(ctx, o, patterns)
}

func generatePlan(ctx context.Context, o planOptions, patterns []string) error {
	repoRoot, modRoot, modRel, err := resolveModuleLayout(ctx)
	if err != nil {
		return err
	}
	modPath, err := modulePath(ctx, modRoot)
	if err != nil {
		return err
	}
	listDir, err := os.Getwd()
	if err != nil {
		listDir = modRoot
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
			p.Packages[pkg] = planfmt.PackagePlan{Mode: "all", Reason: reason, Reasons: []string{reason}}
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

	cfg, err := config.Load(o.configPath, repoRoot, o.noConfig, modRoot)
	if err != nil {
		return writeFallback("", "", err.Error())
	}
	if !o.maxStaleSet {
		if cfgStale, ok := cfg.MaxStaleCommits(); ok {
			o.maxStaleCommits = cfgStale
		}
	}
	if o.maxStaleCommits < 0 {
		o.maxStaleCommits = 0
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

	ident, err := currentBuildIdentity(ctx, modRoot, o.tags)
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

	diffBaseSHA := baseSHA
	staleCommits := 0
	if idx.BaseCommit != baseSHA {
		if o.maxStaleCommits == 0 {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("exact base commit mismatch (index=%s base=%s)", shortSHA(idx.BaseCommit), shortSHA(baseSHA)))
		}
		dist, ok := ancestorCommitDistance(ctx, repoRoot, idx.BaseCommit, baseSHA)
		if !ok {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("index commit %s is not an ancestor of base %s", shortSHA(idx.BaseCommit), shortSHA(baseSHA)))
		}
		if dist > o.maxStaleCommits {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("stale index %s is %d commits behind base %s (max %d)", shortSHA(idx.BaseCommit), dist, shortSHA(baseSHA), o.maxStaleCommits))
		}
		diffBaseSHA = idx.BaseCommit
		staleCommits = dist
	}

	diffCmd := exec.CommandContext(ctx, "git", "diff", "-z", "--name-status", "--no-renames", diffBaseSHA, headSHA)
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
		headModDir := joinModDir(headDir, modRel)
		headListDir := headModDir
		if relCwd, err := filepath.Rel(modRoot, listDir); err == nil && relCwd != "." && !strings.HasPrefix(relCwd, "..") {
			candidateDir := filepath.Join(headModDir, relCwd)
			if fi, err := os.Stat(candidateDir); err == nil && fi.IsDir() {
				headListDir = candidateDir
			}
		}
		if headPkgs, err := listPackagesWithTests(ctx, headListDir, o.tags, patterns); err == nil {
			targetSet, targetOrder = setTargets(headPkgs)
		}
		graph, err = loadPkgGraph(ctx, headModDir, modPath, modRel, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load HEAD package graph: %v", err))
		}
	} else {
		graph, err = loadPkgGraph(ctx, modRoot, modPath, modRel, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load HEAD package graph: %v", err))
		}
	}
	if o.baseDir != "" && staleCommits == 0 {
		baseGraph, err := loadPkgGraph(ctx, joinModDir(o.baseDir, modRel), modPath, modRel, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load BASE package graph: %v", err))
		}
		graph.union(baseGraph)
	} else if diffBaseSHA != headSHA {
		baseGraph, err := loadBasePkgGraphViaWorktree(ctx, repoRoot, diffBaseSHA, modPath, modRel, o.tags, cfg)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("load BASE package graph: %v", err))
		}
		graph.union(baseGraph)
	}

	pkgToCohorts := make(map[string][]Cohort, len(idx.Packages))
	pkgTestCount := make(map[string]int, len(idx.Packages))
	for pid, pkgPath := range idx.Packages {
		pkgTestCount[pkgPath] = len(idx.PkgAllTests[strconv.Itoa(pid)])
	}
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

	allReasons := make(map[string][]string)
	selectedTests := make(map[string]map[string]struct{})
	selectReasons := make(map[string][]string)

	type causeKey struct {
		source string
		reason string
	}
	causeAffected := make(map[causeKey]map[string]struct{})
	recordCause := func(source, reason, pkg string) {
		if _, isTarget := targetSet[pkg]; !isTarget {
			return
		}
		ck := causeKey{source: source, reason: reason}
		m := causeAffected[ck]
		if m == nil {
			m = make(map[string]struct{})
			causeAffected[ck] = m
		}
		m[pkg] = struct{}{}
	}

	appendUnique := func(dst map[string][]string, pkg, reason string) {
		if reason == "" {
			return
		}
		if !slices.Contains(dst[pkg], reason) {
			dst[pkg] = append(dst[pkg], reason)
		}
	}
	markAll := func(pkg, source, reason string) {
		appendUnique(allReasons, pkg, reason)
		if source != "" {
			recordCause(source, reason, pkg)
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
		appendUnique(selectReasons, pkg, reason)
	}

	type wideSeed struct {
		pkg    string
		source string
		reason string
	}
	knownPkgs := graph.knownPackages()
	var wideSeeds []wideSeed
	var touchedPkgs []string
	var isolatedProdPkgs []string

	addWide := func(pkg, source, reason string) {
		if pkg == "" {
			return
		}
		wideSeeds = append(wideSeeds, wideSeed{pkg: pkg, source: source, reason: reason})
	}

	for _, ch := range changes {
		repoRel := filepath.ToSlash(ch.Path)
		if cfg.IsGlobalInvalidationFile(repoRel) {
			return writeFallback(baseSHA, headSHA, "global invalidation file changed: "+repoRel)
		}

		assetConsumers, matchedAsset := cfg.MatchAssetConsumers(repoRel, modPath, knownPkgs)
		if matchedAsset {
			for _, consumer := range assetConsumers {
				addWide(consumer, repoRel, "non-import asset changed: "+repoRel)
			}
		}

		if owners := graph.embedOwner[repoRel]; len(owners) > 0 {
			matchedAsset = true
			for owner := range owners {
				addWide(owner, repoRel, "embedded file changed: "+repoRel)
			}
		}

		modRelPath, insideMod := toModuleRelPath(repoRel, modRel)
		if !insideMod {
			if matchedAsset || cfg.IsIgnoredFile(repoRel) {
				continue
			}
			return writeFallback(baseSHA, headSHA, "unclassified file outside module changed: "+repoRel)
		}

		if isTestdataPath(modRelPath) {
			if ownerPkg := enclosingTestdataPkg(modPath, modRelPath, graph); ownerPkg != "" {
				touchedPkgs = append(touchedPkgs, ownerPkg)
				markAll(ownerPkg, repoRel, "testdata changed: "+repoRel)
				continue
			}
			if matchedAsset {
				continue
			}
			return writeFallback(baseSHA, headSHA, "unowned testdata file changed: "+repoRel)
		}

		pkgPath := importPathForFile(modPath, modRelPath)
		if pkgPath != "" {
			touchedPkgs = append(touchedPkgs, pkgPath)
		}

		if isPackageNativeSource(modRelPath) {
			if graph.nodes[pkgPath] != nil {
				addWide(pkgPath, repoRel, "native source changed: "+repoRel)
				continue
			}
			if matchedAsset {
				continue
			}
			return writeFallback(baseSHA, headSHA, "unclassified native source changed: "+repoRel)
		}

		if !strings.HasSuffix(modRelPath, ".go") {
			if matchedAsset || cfg.IsIgnoredFile(repoRel) {
				continue
			}
			return writeFallback(baseSHA, headSHA, "unclassified non-Go file changed: "+repoRel)
		}

		if strings.HasSuffix(modRelPath, ".pb.go") {
			addWide(pkgPath, repoRel, "generated protobuf changed: "+repoRel)
			continue
		}

		if ch.Status != "M" {
			if strings.HasSuffix(modRelPath, "_test.go") {
				markAll(pkgPath, repoRel, fmt.Sprintf("test file %s (%s)", ch.Status, repoRel))
			} else {
				addWide(pkgPath, repoRel, fmt.Sprintf("go file %s (%s)", ch.Status, repoRel))
			}
			continue
		}

		baseSrc, err := gitShowFile(ctx, repoRoot, diffBaseSHA, repoRel)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("git show %s:%s failed: %v", shortSHA(diffBaseSHA), repoRel, err))
		}
		headSrc, err := gitShowFile(ctx, repoRoot, headSHA, repoRel)
		if err != nil {
			return writeFallback(baseSHA, headSHA, fmt.Sprintf("git show %s:%s failed: %v", shortSHA(headSHA), repoRel, err))
		}

		diffRes := classifyGoFileChange(baseSrc, headSrc, modRelPath)
		if !diffRes.Isolated {
			if diffRes.TestOnly {
				markAll(pkgPath, repoRel, fmt.Sprintf("%s: %s", repoRel, diffRes.Reason))
			} else {
				addWide(pkgPath, repoRel, fmt.Sprintf("%s: %s", repoRel, diffRes.Reason))
			}
			continue
		}

		if diffRes.TestOnly {
			if lp, ok := targetSet[pkgPath]; ok && len(diffRes.ChangedFuncs) > 0 {
				sources, err := loadHeadTestSources(ctx, repoRoot, headSHA, lp, modPath, modRel)
				if err != nil {
					markAll(pkgPath, repoRel, fmt.Sprintf("%s: failed to inspect test references (%v)", repoRel, err))
					continue
				}
				if isTestSymbolReferencedElsewhere(sources, diffRes.ChangedFuncs) {
					markAll(pkgPath, repoRel, fmt.Sprintf("%s: edited test referenced by another test", repoRel))
					continue
				}
			}
			for _, tname := range diffRes.ChangedFuncs {
				foundCohort := false
				for _, c := range pkgToCohorts[pkgPath] {
					if slices.Contains(c.Tests, tname) {
						addTests(pkgPath, c.Tests, "modified test in "+repoRel)
						foundCohort = true
					}
				}
				if !foundCohort {
					markAll(pkgPath, repoRel, fmt.Sprintf("modified test %s not found in index", tname))
				}
			}
			if len(diffRes.AddedTests) > 0 {
				addTests(pkgPath, diffRes.AddedTests, "added test in "+repoRel)
			}
			// Standalone test deletions (diffRes.RemovedTests) need only the
			// compile/link barrier (build_only) if no other test was modified.
			continue
		}

		if len(diffRes.ChangedFuncs) > 0 {
			isolatedProdPkgs = append(isolatedProdPkgs, pkgPath)
		}
		for _, symKey := range diffRes.ChangedFuncs {
			cohortIDs, ok := idx.Symbols[symKey]
			if !ok || len(cohortIDs) == 0 {
				addWide(pkgPath, repoRel, "uncovered symbol changed: "+symKey)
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

	touchedSet := make(map[string]struct{}, len(touchedPkgs)+len(wideSeeds))
	for _, p := range touchedPkgs {
		touchedSet[p] = struct{}{}
	}
	for _, ws := range wideSeeds {
		touchedSet[ws.pkg] = struct{}{}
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
			reason := "external test binary input changed: " + bc.Binary
			for _, consumerPkg := range config.ExpandPatterns(modPath, bc.Consumers, knownPkgs) {
				addWide(consumerPkg, bc.Binary, reason)
			}
		}
	}

	// Group wide seeds by (source, reason) to compute both transitive reverse
	// closure and exact widening cause attribution.
	seedsByCause := make(map[causeKey][]string)
	var causeOrder []causeKey
	for _, ws := range wideSeeds {
		ck := causeKey{source: ws.source, reason: ws.reason}
		if _, exists := seedsByCause[ck]; !exists {
			causeOrder = append(causeOrder, ck)
		}
		seedsByCause[ck] = append(seedsByCause[ck], ws.pkg)
	}
	for _, ck := range causeOrder {
		for _, pkg := range graph.transitiveReverseClosure(seedsByCause[ck]) {
			markAll(pkg, ck.source, ck.reason)
		}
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

	wideningCauses := make([]planfmt.WideningCause, 0, len(causeAffected))
	for ck, pkgs := range causeAffected {
		if len(pkgs) == 0 {
			continue
		}
		wideningCauses = append(wideningCauses, planfmt.WideningCause{
			Source:           ck.source,
			Reason:           ck.reason,
			AffectedPackages: len(pkgs),
		})
	}
	slices.SortFunc(wideningCauses, func(a, b planfmt.WideningCause) int {
		return cmp.Or(
			cmp.Compare(b.AffectedPackages, a.AffectedPackages),
			strings.Compare(a.Source, b.Source),
			strings.Compare(a.Reason, b.Reason),
		)
	})
	if len(wideningCauses) > 10 {
		wideningCauses = wideningCauses[:10]
	}

	plan := &planfmt.Plan{
		SchemaVersion:  planfmt.SchemaVersion,
		Mode:           o.mode,
		BaseCommit:     baseSHA,
		HeadCommit:     headSHA,
		IndexCommit:    idx.BaseCommit,
		StaleCommits:   staleCommits,
		WideningCauses: wideningCauses,
		Packages:       make(map[string]planfmt.PackagePlan, len(targetOrder)),
	}

	var allCount, selectCount, buildOnlyCount int
	var selectedTotalTests, indexedTotalTests, estimatedRunTests int

	for _, pkg := range targetOrder {
		pkgTests := pkgTestCount[pkg]
		indexedTotalTests += pkgTests

		if _, isUnindexed := unindexedSet[pkg]; isUnindexed || cfg.IsAlwaysAllPackage(pkg, modPath) {
			plan.Packages[pkg] = planfmt.PackagePlan{
				Mode:    "all",
				Reason:  "unindexed package",
				Reasons: []string{"unindexed package"},
			}
			allCount++
			estimatedRunTests += pkgTests
			continue
		}
		if reasons := allReasons[pkg]; len(reasons) > 0 {
			plan.Packages[pkg] = planfmt.PackagePlan{
				Mode:    "all",
				Reason:  reasons[0],
				Reasons: reasons,
			}
			allCount++
			estimatedRunTests += pkgTests
			continue
		}
		if testsSet := selectedTests[pkg]; len(testsSet) > 0 {
			tests := make([]string, 0, len(testsSet))
			for t := range testsSet {
				tests = append(tests, t)
			}
			slices.Sort(tests)
			reasons := selectReasons[pkg]
			primary := ""
			if len(reasons) > 0 {
				primary = reasons[0]
			}
			plan.Packages[pkg] = planfmt.PackagePlan{
				Mode:    "select",
				Tests:   tests,
				Reason:  primary,
				Reasons: reasons,
			}
			selectCount++
			selectedTotalTests += len(tests)
			estimatedRunTests += len(tests)
			continue
		}
		plan.Packages[pkg] = planfmt.PackagePlan{
			Mode:    "build_only",
			Reason:  "no impacted tests (compile/link barrier kept)",
			Reasons: []string{"no impacted tests (compile/link barrier kept)"},
		}
		buildOnlyCount++
	}
	plan.IndexedTotalTests = indexedTotalTests
	plan.SelectedTotalTests = estimatedRunTests

	if err := planfmt.WritePlan(o.outPath, plan); err != nil {
		return err
	}
	if o.summaryPath != "" {
		if err := appendPlanSummary(o.summaryPath, plan); err != nil {
			fmt.Fprintln(os.Stderr, "testimpact plan: write summary:", err)
		}
	}
	staleNote := ""
	if staleCommits > 0 {
		staleNote = fmt.Sprintf(" [stale index %s, %d commits behind]", shortSHA(idx.BaseCommit), staleCommits)
	}
	fmt.Printf("testimpact plan[%s]: %d target pkgs -> %d all, %d select (%d tests), %d build_only (indexed total %d tests)%s\n",
		plan.Mode, len(targetOrder), allCount, selectCount, selectedTotalTests, buildOnlyCount, indexedTotalTests, staleNote)
	return nil
}

func ancestorCommitDistance(ctx context.Context, repoRoot, ancestorSHA, targetSHA string) (int, bool) {
	check := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", ancestorSHA, targetSHA)
	check.Dir = repoRoot
	if err := check.Run(); err != nil {
		return 0, false
	}
	countStr, err := gitOutput(ctx, repoRoot, "rev-list", "--count", ancestorSHA+".."+targetSHA)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(countStr)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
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

func loadBasePkgGraphViaWorktree(ctx context.Context, repoRoot, baseSHA, modPath, modRel, tags string, cfg *config.Config) (*pkgGraph, error) {
	tmpDir, cleanup, err := checkoutWorktree(ctx, repoRoot, baseSHA, "testimpact-base-")
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return loadPkgGraph(ctx, joinModDir(tmpDir, modRel), modPath, modRel, tags, cfg)
}

func loadHeadTestSources(ctx context.Context, repoRoot, headSHA string, lp listedPkg, modPath, modRel string) (map[string][]byte, error) {
	pkgRel := strings.TrimPrefix(lp.ImportPath, modPath)
	pkgRel = strings.TrimPrefix(pkgRel, "/")
	out := make(map[string][]byte, len(lp.TestGoFiles)+len(lp.XTestGoFiles))
	for _, name := range append(slices.Clone(lp.TestGoFiles), lp.XTestGoFiles...) {
		modFileRel := name
		if pkgRel != "" {
			modFileRel = path.Join(pkgRel, name)
		}
		repoRel := repoRelFromMod(modRel, modFileRel)
		src, err := gitShowFile(ctx, repoRoot, headSHA, repoRel)
		if err != nil {
			return nil, fmt.Errorf("git show %s:%s: %w", shortSHA(headSHA), repoRel, err)
		}
		out[modFileRel] = src
	}
	return out, nil
}

func importPathForFile(modPath, modRelPath string) string {
	dir := path.Dir(modRelPath)
	if dir == "." || dir == "" {
		return modPath
	}
	return modPath + "/" + dir
}

func isTestdataPath(relPath string) bool {
	return strings.HasPrefix(relPath, "testdata/") || strings.Contains(relPath, "/testdata/")
}

func isPackageNativeSource(relPath string) bool {
	switch path.Ext(relPath) {
	case ".s", ".S", ".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".m", ".mm", ".syso":
		return true
	default:
		return false
	}
}

// enclosingTestdataPkg returns the owning package import path for a testdata/
// file only when that package exists in the BASE∪HEAD graph and contains tests.
// Otherwise it returns "" so callers fail open to global fallback.
func enclosingTestdataPkg(modPath, modRelPath string, g *pkgGraph) string {
	var candidate string
	if strings.HasPrefix(modRelPath, "testdata/") {
		candidate = modPath
	} else if idx := strings.Index(modRelPath, "/testdata/"); idx >= 0 {
		candidate = modPath + "/" + modRelPath[:idx]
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

func formatPlanSummaryMarkdown(p *planfmt.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### Test Impact Plan (`%s`)\n\n", p.Mode)
	if p.FallbackReason != "" {
		fmt.Fprintf(&b, "- **Fallback**: `%s`\n\n", p.FallbackReason)
		return b.String()
	}
	var nAll, nSel, nBuild, nSelTests int
	for _, pp := range p.Packages {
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
	stalePart := ""
	if p.StaleCommits > 0 && p.IndexCommit != "" {
		stalePart = fmt.Sprintf(" (bridged from index `%s`, %d commit(s) behind)", shortSHA(p.IndexCommit), p.StaleCommits)
	}
	fmt.Fprintf(&b, "- Base `%s` → Head `%s`%s: **%d all**, **%d select** (%d tests), **%d build_only**\n",
		shortSHA(p.BaseCommit), shortSHA(p.HeadCommit), stalePart, nAll, nSel, nSelTests, nBuild)
	if p.IndexedTotalTests > 0 {
		skipped := max(p.IndexedTotalTests-p.SelectedTotalTests, 0)
		pct := 100.0 * float64(skipped) / float64(p.IndexedTotalTests)
		fmt.Fprintf(&b, "- Estimated indexed test reduction: **%.1f%%** (%d/%d tests skipped)\n",
			pct, skipped, p.IndexedTotalTests)
	}
	if len(p.WideningCauses) > 0 {
		b.WriteString("\n| Top Widening Source | Affected Pkgs | Reason |\n")
		b.WriteString("| --- | ---: | --- |\n")
		for _, wc := range p.WideningCauses[:min(len(p.WideningCauses), 5)] {
			fmt.Fprintf(&b, "| `%s` | %d | %s |\n", wc.Source, wc.AffectedPackages, wc.Reason)
		}
	}
	b.WriteString("\n")
	return b.String()
}

func appendPlanSummary(summaryPath string, p *planfmt.Plan) error {
	f, err := os.OpenFile(summaryPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(formatPlanSummaryMarkdown(p))
	return err
}
