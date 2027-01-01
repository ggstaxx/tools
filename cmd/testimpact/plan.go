package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/workspace"
	"github.com/ggstaxx/tools/internal/worktree"
)

const defaultMaxStaleCommits = 20

type planOptions struct {
	workspace               *bool
	diagnostics             io.Writer
	pinned                  *Index
	result                  *planfmt.Plan
	counts                  *comparisonCounts
	noBaseGraph             bool
	indexPath               string
	configPath              string
	noConfig                bool
	baseRef                 string
	headRef                 string
	outPath                 string
	summaryPath             string
	mode                    string
	modeSet, spotPercentSet bool
	spotPercent             int
	spotSeed                string
	tags                    string
	baseDir                 string
	maxStaleCommits         int
	maxStaleSet             bool
	worktree                bool
}

func runPlanCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	var o planOptions
	workspace.Flag(fs, &o.workspace)
	fs.BoolVar(&o.noBaseGraph, "no-base-graph", false, "use a BASE checkout instead of the index graph")
	fs.StringVar(&o.indexPath, "index", "", "path to gzipped tia-index.json.gz")
	fs.StringVar(&o.configPath, "config", "", "repository config path (auto-discovers .github/testtools.yaml if omitted)")
	fs.BoolVar(&o.noConfig, "no-config", false, "disable config auto-discovery and use built-in defaults")
	fs.StringVar(&o.baseRef, "base", "HEAD^1", "base git ref")
	fs.StringVar(&o.headRef, "head", "HEAD", "head git ref")
	fs.StringVar(&o.outPath, "out", "plan.json", "output plan JSON path")
	fs.StringVar(&o.summaryPath, "summary", "", "optional Markdown summary path (e.g. $GITHUB_STEP_SUMMARY)")
	fs.StringVar(&o.mode, "mode", "impact", "plan mode: impact, spot or shadow")
	fs.IntVar(&o.spotPercent, "spot-percent", 0, "percentage of skipped tests to sample (0..100)")
	fs.StringVar(&o.spotSeed, "spot-seed", "", "sampling seed (default worktree tree or head commit)")
	fs.StringVar(&o.tags, "tags", "", "build tags")
	fs.StringVar(&o.baseDir, "base-dir", "", "optional checkout directory of base ref to union base package graph")
	fs.BoolVar(&o.worktree, "worktree", false, "plan for the working tree, including uncommitted and untracked files (-base then defaults to HEAD)")
	fs.IntVar(&o.maxStaleCommits, "max-stale-commits", defaultMaxStaleCommits, "allow reusing an ancestor index up to N commits behind -base (0 requires exact match)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	baseSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "mode":
			o.modeSet = true
		case "spot-percent":
			o.spotPercentSet = true
		case "max-stale-commits":
			o.maxStaleSet = true
		case "base":
			baseSet = true
		}
	})
	if o.worktree && !baseSet {
		o.baseRef = "HEAD"
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	return generatePlan(ctx, o, patterns)
}

func generatePlan(ctx context.Context, o planOptions, patterns []string) error {
	if o.diagnostics == nil {
		o.diagnostics = os.Stderr
	}
	// Reject invalid flags before any operational fallback can mask them.
	if _, _, err := o.resolveMode(0, false); err != nil {
		return err
	}
	layout, err := openLayout(ctx, o.configPath, o.noConfig, o.workspace)
	if err != nil {
		return err
	}
	defer layout.work.Close()
	ctx = workspace.With(ctx, layout.work)
	repoRoot, modRoot, modRel, cfg := layout.root, layout.mod, layout.rel, layout.cfg
	listDir, w := layout.listDir, layout.work
	var targets map[string]listedPkg
	if o.worktree {
		for _, name := range repoRelFiles(repoRoot, o.outPath) {
			if err := worktree.CheckExclusion(ctx, repoRoot, name); err != nil {
				return err
			}
		}
	}
	// Whatever goes wrong from here on, the answer is a plan that runs all.
	plan := &planfmt.Plan{SchemaVersion: planfmt.SchemaVersion, Mode: o.mode}
	plan.Bind(w)
	fallback := func(reason string) error {
		if w != nil && targets == nil {
			return fmt.Errorf("cannot enumerate workspace targets: %s", reason)
		}
		plan.Mode = "full"
		plan.FallbackReason = reason
		plan.Packages = make(map[string]planfmt.PackagePlan, len(targets))
		for pkg := range targets {
			plan.Packages[pkg] = planfmt.PackagePlan{Mode: "all", Reason: reason, Reasons: []string{reason}}
		}
		plan.PlanDigest = planfmt.ComputePlanDigest(plan)
		if o.result != nil {
			*o.result = *plan
			return nil
		}
		if err := planfmt.WritePlan(o.outPath, plan); err != nil {
			return err
		}
		if o.worktree {
			for _, name := range repoRelFiles(repoRoot, o.summaryPath) {
				if err := worktree.CheckExclusion(ctx, repoRoot, name); err != nil {
					o.summaryPath = ""
				}
			}
		}
		if o.summaryPath != "" {
			_ = appendPlanSummary(o.summaryPath, plan)
		}
		fmt.Printf("testimpact plan: FALLBACK to full (%s)\n", reason)
		return nil
	}

	ident, err := indexfmt.CurrentBuildIdentity(ctx, modRoot, o.tags, w.Env(nil))
	if err != nil {
		return fallback(err.Error())
	}
	plan.BuildIdentityDigest = ident.Digest()
	if ident.HasUnsafeGoFlags() {
		return fallback("unsafe GOFLAGS")
	}
	modPath, err := modulePath(ctx, modRoot)
	if err != nil {
		return fallback(err.Error())
	}
	plan.ModulePath = modPath

	mode, percent, err := o.resolveMode(cfg.SpotPercent())
	if err != nil {
		return err
	}
	plan.Mode = mode
	plan.ConfigDigest = cfg.PlanDigest(modPath)
	targets, err = listTargets(ctx, o.diagnostics, listDir, o.tags, patterns)
	if err != nil {
		return fallback(err.Error())
	}

	if plan.Selective() && len(targets) == 0 {
		return fallback("no target packages")
	}
	if !o.maxStaleSet {
		if cfgStale, ok := cfg.MaxStaleCommits(); ok {
			o.maxStaleCommits = cfgStale
		}
	}
	o.maxStaleCommits = max(o.maxStaleCommits, 0)

	baseSHA, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", o.baseRef+"^{commit}")
	if err != nil {
		return fallback(fmt.Sprintf("cannot resolve base ref %q: %v", o.baseRef, err))
	}
	plan.BaseCommit = baseSHA
	headSHA, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", o.headRef+"^{commit}")
	if err != nil {
		return fallback(fmt.Sprintf("cannot resolve head ref %q: %v", o.headRef, err))
	}
	plan.HeadCommit = headSHA
	currentSHA, err := gitOutput(ctx, repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return fallback(fmt.Sprintf("cannot resolve HEAD: %v", err))
	}

	idx := o.pinned
	if idx == nil {
		if o.indexPath == "" {
			return fallback("no index path supplied")
		}
		idx, err = indexfmt.ReadIndex(o.indexPath)
		if err != nil {
			return fallback(fmt.Sprintf("failed to load index: %v", err))
		}
	}
	lookup := newIndexLookup(idx)
	if !w.Matches(idx.Scope, idx.WorkFileRel, idx.WorkspaceModules) {
		return fallback("index workspace scope mismatch")
	}
	if idx.ModulePath != modPath || idx.ModuleRel != modRel {
		return fallback("index module mismatch")
	}
	if idx.BuildIdentity != ident {
		return fallback(fmt.Sprintf("build identity mismatch (%s)", idx.BuildIdentity.Diff(ident)))
	}
	if want := cfg.IndexDigest(modPath); idx.ConfigDigest != want {
		return fallback(fmt.Sprintf("config digest mismatch (index=%s current=%s)", shortSHA(idx.ConfigDigest), shortSHA(want)))
	}
	staleCommits, err := indexStaleness(ctx, repoRoot, idx.BaseCommit, baseSHA, o.maxStaleCommits)
	if err != nil {
		return fallback(err.Error())
	}
	plan.IndexCommit = idx.BaseCommit
	plan.StaleCommits = staleCommits

	if staleCommits == 0 && o.baseDir != "" {
		if sha, err := gitOutput(ctx, o.baseDir, "rev-parse", "HEAD"); err != nil || sha != baseSHA {
			return fallback("-base-dir does not match base commit")
		}
		if prefix, err := gitOutput(ctx, o.baseDir, "rev-parse", "--show-prefix"); err != nil || prefix != "" {
			return fallback("-base-dir must be a checkout root")
		}
		if err := requireCleanCheckout(ctx, o.baseDir); err != nil {
			return fallback("-base-dir: " + err.Error())
		}
	}
	// Changes are judged from the commit the index describes.
	copts := comparisonOptions{
		diagnostics: o.diagnostics,
		outputs:     repoRelFiles(repoRoot, o.outPath, o.indexPath, o.summaryPath),
		cfg:         cfg, repoRoot: repoRoot, modPath: modPath, modRel: modRel, tags: o.tags,
		counts: o.counts, noBaseGraph: o.noBaseGraph, baseGraph: idx.BaseGraph, baseRev: idx.BaseCommit, headRev: headSHA,
		headInPlace: headSHA == currentSHA && (o.worktree || requireCleanCheckout(ctx, repoRoot) == nil),
	}
	if err := worktree.CheckOutputs(cfg, modPath, copts.outputs); err != nil {
		return fallback(err.Error())
	}
	if staleCommits == 0 {
		copts.baseDir = o.baseDir
	}
	if o.worktree {
		if headSHA != currentSHA {
			return fallback("-worktree needs -head to be the checked out commit")
		}
		exclude := copts.outputs
		snap, err := worktree.Take(ctx, repoRoot, exclude)
		if err != nil {
			return fallback(fmt.Sprintf("snapshot working tree: %v", err))
		}
		defer snap.Close()
		copts.headRev, copts.gitEnv = snap.Tree, snap.Env
		plan.WorktreeTree, plan.WorktreeExclude = snap.Tree, exclude
	}
	c, err := openComparison(ctx, copts)
	if err != nil {
		return fallback(err.Error())
	}
	defer c.close()
	if !copts.headInPlace {
		headListDir := c.head.modDir
		if rel, err := filepath.Rel(modRoot, listDir); err == nil && filepath.IsLocal(rel) {
			if fi, err := os.Stat(filepath.Join(c.head.modDir, rel)); err == nil && fi.IsDir() {
				headListDir = filepath.Join(c.head.modDir, rel)
			}
		}
		if targets, err = listTargets(workspace.With(ctx, c.head.work), o.diagnostics, headListDir, o.tags, patterns); err != nil {
			return fallback(fmt.Sprintf("list packages at head: %v", err))
		}
	}

	sel := newSelection(targets)
	if err := selectImpacted(ctx, c, lookup, sel); err != nil {
		return fallback(err.Error())
	}
	stats := fillPlan(plan, sel, lookup, func(pkg string) bool { return cfg.IsAlwaysAllPackage(pkg, modPath) })

	sampleSpot(plan, lookup, sel, percent, o.spotSeed)
	fillDiagnostics(plan, lookup, sel)
	plan.PlanDigest = planfmt.ComputePlanDigest(plan)
	if o.result != nil {
		*o.result = *plan
		return nil
	}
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
		plan.Mode, len(targets), stats.all, stats.sel, stats.selTests, stats.buildOnly, plan.IndexedTotalTests, staleNote)
	return nil
}

func listTargets(ctx context.Context, diagnostics io.Writer, dir, tags string, patterns []string) (map[string]listedPkg, error) {
	pkgs, err := listPackagesWithTests(ctx, diagnostics, dir, tags, patterns)
	if err != nil {
		return nil, err
	}
	set := make(map[string]listedPkg, len(pkgs))
	for _, lp := range pkgs {
		set[lp.ImportPath] = lp
	}
	return set, nil
}

// indexStaleness returns how many commits the index is behind base, or an
// error when it cannot stand in for base.
func indexStaleness(ctx context.Context, repoRoot, indexSHA, baseSHA string, maxStale int) (int, error) {
	if indexSHA == baseSHA {
		return 0, nil
	}
	if maxStale == 0 {
		return 0, fmt.Errorf("exact base commit mismatch (index=%s base=%s)", shortSHA(indexSHA), shortSHA(baseSHA))
	}
	dist, ok := ancestorCommitDistance(ctx, repoRoot, indexSHA, baseSHA)
	if !ok {
		return 0, fmt.Errorf("index commit %s is not an ancestor of base %s", shortSHA(indexSHA), shortSHA(baseSHA))
	}
	if dist > maxStale {
		return 0, fmt.Errorf("stale index %s is %d commits behind base %s (max %d)", shortSHA(indexSHA), dist, shortSHA(baseSHA), maxStale)
	}
	return dist, nil
}

// repoRelFiles returns the repository-relative slash paths of files, dropping
// those outside the repository.
func repoRelFiles(repoRoot string, files ...string) []string {
	var out []string
	for _, f := range files {
		if f == "" {
			continue
		}
		abs, err := filepath.Abs(f)
		if err != nil {
			continue
		}
		// Resolve aliases of the repository root (e.g. /var on macOS)
		// without erasing symlink components inside the repository.
		if rel, err := filepath.Rel(repoRoot, abs); err != nil || !filepath.IsLocal(rel) {
			for dir := filepath.Dir(abs); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
				if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved == repoRoot {
					suffix, _ := filepath.Rel(dir, abs)
					abs = filepath.Join(repoRoot, suffix)
					break
				}
			}
		}
		if rel, err := filepath.Rel(repoRoot, abs); err == nil && filepath.IsLocal(rel) {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// indexLookup answers per-package questions about an index.
type indexLookup struct {
	idx     *Index
	cohorts map[string][]Cohort // package -> its cohorts
	tests   map[string][]string
}

func newIndexLookup(idx *Index) *indexLookup {
	l := &indexLookup{
		idx:     idx,
		cohorts: make(map[string][]Cohort, len(idx.Packages)),
		tests:   make(map[string][]string, len(idx.Packages)),
	}
	for pid, pkg := range idx.Packages {
		l.tests[pkg] = idx.PkgAllTests[strconv.Itoa(pid)]
	}
	for _, c := range idx.Cohorts {
		pkg := idx.Packages[c.PkgID]
		l.cohorts[pkg] = append(l.cohorts[pkg], c)
	}
	return l
}

// selection accumulates which tests of which packages must run, and why.
type selection struct {
	helperNarrowed map[string]bool
	depth          map[string]int
	removed, added map[string]map[string]bool
	uncovered      map[string]bool
	targets        map[string]listedPkg
	all            map[string][]string            // package -> reasons to run everything
	tests          map[string]map[string]struct{} // package -> selected tests
	reasons        map[string][]string            // package -> reasons for the selected tests
	causes         map[causeKey]map[string]struct{}
}

type causeKey struct{ source, reason string }

func newSelection(targets map[string]listedPkg) *selection {
	return &selection{
		helperNarrowed: map[string]bool{},
		depth:          map[string]int{},
		removed:        make(map[string]map[string]bool),
		added:          make(map[string]map[string]bool),
		uncovered:      make(map[string]bool),
		targets:        targets,
		all:            make(map[string][]string),
		tests:          make(map[string]map[string]struct{}),
		reasons:        make(map[string][]string),
		causes:         make(map[causeKey]map[string]struct{}),
	}
}

func appendReason(dst map[string][]string, pkg, reason string) {
	if !slices.Contains(dst[pkg], reason) {
		dst[pkg] = append(dst[pkg], reason)
	}
}

func (s *selection) addAll(pkg, source, reason string) {
	if _, ok := s.targets[pkg]; !ok {
		return
	}
	appendReason(s.all, pkg, reason)
	key := causeKey{source, reason}
	if s.causes[key] == nil {
		s.causes[key] = make(map[string]struct{})
	}
	s.causes[key][pkg] = struct{}{}
}

func (s *selection) addTests(pkg string, tests []string, reason string) {
	if s.tests[pkg] == nil {
		s.tests[pkg] = make(map[string]struct{})
	}
	for _, t := range tests {
		s.tests[pkg][t] = struct{}{}
	}
	appendReason(s.reasons, pkg, reason)
}

// topCauses lists the changes that forced the most packages to run fully.
func (s *selection) topCauses(limit int) []planfmt.WideningCause {
	out := make([]planfmt.WideningCause, 0, len(s.causes))
	for key, pkgs := range s.causes {
		out = append(out, planfmt.WideningCause{Source: key.source, Reason: key.reason, AffectedPackages: len(pkgs)})
	}
	slices.SortFunc(out, func(a, b planfmt.WideningCause) int {
		return cmp.Or(
			cmp.Compare(b.AffectedPackages, a.AffectedPackages),
			strings.Compare(a.Source, b.Source),
			strings.Compare(a.Reason, b.Reason),
		)
	})
	return out[:min(len(out), limit)]
}

// selectImpacted fills sel with everything the compared changes can affect.
func selectImpacted(ctx context.Context, c *comparison, lookup *indexLookup, sel *selection) error {
	cs, err := c.classify(ctx)
	if err != nil {
		return err
	}
	for _, l := range cs.local {
		sel.near(l.pkg, sourceDepth(l.source))
		sel.addAll(l.pkg, l.source, l.reason)
	}
	wide := cs.wide
	addWide := func(e goFileEdit, reason string) {
		wide = append(wide, cause{e.pkg, e.repoRel, reason})
	}

	var editedPkgs []string
	for _, e := range cs.edits {
		res := e.result
		if res.TestOnly {
			sel.near(e.pkg, 0)
			selectEditedTests(ctx, c, lookup, sel, e, res)
			if len(res.AddedDecls)+len(res.AddedFuncs) > 0 {
				selectUncertain(sel, lookup, e.pkg, "uncertain cohort in package with added test declarations")
			}
			continue
		}
		editedPkgs = append(editedPkgs, e.pkg)
		for _, sym := range res.ChangedFuncs {
			cohorts := lookup.idx.Symbols[sym]
			if len(cohorts) == 0 {
				sel.uncovered[sym] = true
				addWide(e, "uncovered symbol changed: "+sym)
			}
			for _, cid := range cohorts {
				cohort := lookup.idx.Cohorts[cid]
				sel.near(lookup.idx.Packages[cohort.PkgID], 1)
				sel.addTests(lookup.idx.Packages[cohort.PkgID], cohort.Tests, "dynamic hit: "+sym)
			}
		}
	}
	// Check helper callers after collecting additions across every edited file.
	for _, e := range cs.edits {
		if len(e.result.ChangedHelpers) == 0 {
			continue
		}
		sel.helperNarrowed[e.pkg] = true
		for _, name := range e.helperTests {
			if sel.added[e.pkg][name] {
				continue
			}
			if !slices.ContainsFunc(lookup.cohorts[e.pkg], func(cohort Cohort) bool { return slices.Contains(cohort.Tests, name) }) {
				sel.addAll(e.pkg, e.repoRel, "helper caller missing from index: "+name)
				continue
			}
			sel.addTests(e.pkg, []string{name}, "shared test helper changed in "+e.repoRel)
		}
		selectUncertain(sel, lookup, e.pkg, "uncertain cohort in package with edited helper")
	}
	// Group by cause to compute each reverse closure once and attribute it.
	seeds := make(map[causeKey][]string)
	var order []causeKey
	for _, w := range wide {
		key := causeKey{w.source, w.reason}
		if _, seen := seeds[key]; !seen {
			order = append(order, key)
		}
		seeds[key] = append(seeds[key], w.pkg)
	}
	for _, key := range order {
		for pkg, hops := range c.graph.reverseDistances(seeds[key]) {
			sel.near(pkg, hops+1)
			if hops == 0 {
				sel.near(pkg, sourceDepth(key.source))
			}
			sel.addAll(pkg, key.source, key.reason)
		}
	}

	// Coverage of uncertain cohorts (Fuzz, property, skipped) proves nothing,
	// so they run whenever a package they depend on was edited at all.
	for pkg, hops := range c.graph.reverseDistances(editedPkgs) {
		sel.near(pkg, hops+1)
		selectUncertain(sel, lookup, pkg, "uncertain cohort in reverse-dependent package")
	}
	for _, pkg := range slices.Collect(maps.Keys(sel.tests)) {
		selectUncertain(sel, lookup, pkg, "uncertain cohort in affected package")
	}
	return nil
}

func selectUncertain(sel *selection, lookup *indexLookup, pkg, reason string) {
	for _, cohort := range lookup.cohorts[pkg] {
		if cohort.Uncertain {
			sel.addTests(pkg, cohort.Tests, reason)
		}
	}
}

// selectEditedTests selects the cohorts of edited tests and any added tests.
// Deleted tests need only the compile barrier of build_only.
func selectEditedTests(ctx context.Context, c *comparison, lookup *indexLookup, sel *selection, e goFileEdit, res GoDiffResult) {
	// Deleted files already force all. Isolated edits can remove individual tests.
	if sel.removed[e.pkg] == nil {
		sel.removed[e.pkg] = map[string]bool{}
		sel.added[e.pkg] = map[string]bool{}
	}
	// An inactive platform file may declare the same name as an active test.
	lp := sel.targets[e.pkg]
	file := path.Base(e.modRelPath)
	active := slices.Contains(lp.TestGoFiles, file) || slices.Contains(lp.XTestGoFiles, file)
	for _, name := range res.AddedTests {
		sel.added[e.pkg][name] = true
	}
	if _, ok := sel.targets[e.pkg]; ok && (len(res.ChangedFuncs) > 0 || active && len(res.RemovedTests) > 0) {
		sources, err := loadHeadTestSources(ctx, c, lp)
		if err != nil {
			sel.addAll(e.pkg, e.repoRel, fmt.Sprintf("%s: failed to inspect test references (%v)", e.repoRel, err))
			return
		}
		// Internal and external tests share one name in the index. Only
		// publish a removal to fillPlan and sampleSpot after checking both.
		if active && len(res.RemovedTests) > 0 {
			for _, path := range slices.Sorted(maps.Keys(sources)) {
				src := sources[path]
				f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
				if err != nil {
					sel.addAll(e.pkg, e.repoRel, "cannot inspect test declarations in "+path)
					return
				}
				for _, d := range f.Decls {
					if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && slices.Contains(res.RemovedTests, fn.Name.Name) {
						sel.addAll(e.pkg, e.repoRel, "removed test name still declared in "+path)
						return
					}
				}
			}
			for _, name := range res.RemovedTests {
				sel.removed[e.pkg][name] = true
			}
		}
		if isTestSymbolReferencedElsewhere(sources, res.ChangedFuncs) {
			sel.addAll(e.pkg, e.repoRel, fmt.Sprintf("%s: edited test referenced by another test", e.repoRel))
			return
		}
	}
	for _, name := range res.ChangedFuncs {
		found := false
		for _, cohort := range lookup.cohorts[e.pkg] {
			if slices.Contains(cohort.Tests, name) {
				sel.addTests(e.pkg, cohort.Tests, "modified test in "+e.repoRel)
				found = true
			}
		}
		if !found {
			sel.addAll(e.pkg, e.repoRel, fmt.Sprintf("modified test %s not found in index", name))
		}
	}
	if len(res.AddedTests) > 0 {
		sel.addTests(e.pkg, res.AddedTests, "added test in "+e.repoRel)
	}
}

type planStats struct{ all, sel, selTests, buildOnly int }

// fillPlan turns a selection into per-package plans. A package only gets less
// than "all" when the index knows its tests.
func fillPlan(plan *planfmt.Plan, sel *selection, lookup *indexLookup, alwaysAll func(pkg string) bool) planStats {
	var stats planStats
	plan.Packages = make(map[string]planfmt.PackagePlan, len(sel.targets))
	plan.WideningCauses = sel.topCauses(10)
	for pkg := range sel.targets {
		inventory, indexed := lookup.tests[pkg]
		count := len(inventory)
		// Keep moved tests, even when the deletion was visited after the addition.
		for name := range sel.removed[pkg] {
			if !sel.added[pkg][name] {
				delete(sel.tests[pkg], name)
				if slices.Contains(inventory, name) {
					count--
				}
			}
		}
		plan.IndexedTotalTests += count
		var pp planfmt.PackagePlan
		switch {
		case slices.Contains(lookup.idx.UnindexedPackages, pkg) || alwaysAll(pkg):
			pp = planfmt.PackagePlan{Mode: "all", Reasons: []string{"unindexed package"}}
		case len(sel.all[pkg]) > 0:
			pp = planfmt.PackagePlan{Mode: "all", Reasons: sel.all[pkg]}
		case !indexed:
			pp = planfmt.PackagePlan{Mode: "all", Reasons: []string{"package missing from index"}}
		case len(sel.tests[pkg]) > 0:
			pp = planfmt.PackagePlan{Mode: "select", Tests: slices.Sorted(maps.Keys(sel.tests[pkg])), Reasons: sel.reasons[pkg]}
		default:
			pp = planfmt.PackagePlan{Mode: "build_only", Reasons: []string{"no impacted tests (compile/link barrier kept)"}}
		}
		if depth, ok := sel.depth[pkg]; ok && indexed && pp.Mode != "build_only" && !alwaysAll(pkg) && !slices.Contains(lookup.idx.UnindexedPackages, pkg) {
			pp.Depth = &depth
		}
		pp.HelperNarrowed = sel.helperNarrowed[pkg] && pp.Mode != "all"
		pp.Reason = pp.Reasons[0]
		plan.Packages[pkg] = pp
		switch pp.Mode {
		case "all":
			stats.all++
			plan.SelectedTotalTests += count
		case "select":
			stats.sel++
			stats.selTests += len(pp.Tests)
			plan.SelectedTotalTests += len(pp.Tests)
			for name := range sel.added[pkg] {
				if !slices.Contains(inventory, name) {
					plan.AddedTotalTests++
				}
			}
		case "build_only":
			stats.buildOnly++
		}
	}
	return stats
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

func loadHeadTestSources(ctx context.Context, c *comparison, lp listedPkg) (map[string][]byte, error) {
	pkgRel := strings.TrimPrefix(strings.TrimPrefix(lp.ImportPath, c.modPath), "/")
	if w := workspace.From(ctx); w != nil {
		pkgRel = w.Dir(lp.ImportPath)
	}
	out := make(map[string][]byte, len(lp.TestGoFiles)+len(lp.XTestGoFiles))
	for _, name := range slices.Concat(lp.TestGoFiles, lp.XTestGoFiles) {
		modFileRel := path.Join(pkgRel, name)
		src, err := c.head.show(ctx, repoRelFromMod(c.modRel, modFileRel))
		if err != nil {
			return nil, err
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
		skipped := indexedSkipped(p)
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

func sourceDepth(source string) int {
	if strings.HasSuffix(source, "_test.go") && !isTestdataPath(source) {
		return 0
	}
	return 1
}

func (s *selection) near(pkg string, d int) {
	if old, ok := s.depth[pkg]; !ok || d < old {
		s.depth[pkg] = d
	}
}
