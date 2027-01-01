package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/verdict"
	"github.com/ggstaxx/tools/internal/workspace"
	"github.com/ggstaxx/tools/internal/worktree"
)

type indexOptions struct {
	fullCoverage   bool
	workspace      *bool
	diagnostics    io.Writer
	counts         *comparisonCounts
	noBaseGraph    bool
	recordTraces   bool
	verdictDir     string
	maxReuseGen    int
	outPath        string
	prevPath       string
	configPath     string
	noConfig       bool
	shard          string
	jobs           int
	maxCohortTests int
	tags           string
	timeout        time.Duration
	coverPkg       string
}

type listedPkg struct {
	GoFiles, CgoFiles []string
	ImportPath        string   `json:"ImportPath"`
	Dir               string   `json:"Dir"`
	TestGoFiles       []string `json:"TestGoFiles"`
	XTestGoFiles      []string `json:"XTestGoFiles"`
}

type builtPkg struct {
	linkedMain []string
	preSnap    string
	pkgID      int
	info       listedPkg
	bin        string
	allTests   []string
	cohorts    []CohortSpec
}

type cohortJob struct {
	jobIdx   int
	cohortID int
	pkg      *builtPkg
	spec     CohortSpec
}

type cohortResult struct {
	cohort  Cohort
	symbols []string
	runDur  time.Duration
	decDur  time.Duration
	err     error
}

func runIndexCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("index", flag.ContinueOnError)
	var o indexOptions
	workspace.Flag(fs, &o.workspace)
	fs.BoolVar(&o.noBaseGraph, "no-base-graph", false, "use a BASE checkout instead of the index graph")
	fs.BoolVar(&o.recordTraces, "record-traces", false, "record experimental verdict traces for eligible cohorts")
	fs.StringVar(&o.verdictDir, "verdict-dir", os.Getenv("GGSTAXX_VERDICT_DIR"), "verdict store directory (enables trace recording)")
	fs.StringVar(&o.outPath, "out", "tia-index.json.gz", "output path for gzipped JSON index")
	fs.IntVar(&o.maxReuseGen, "max-reuse-gen", 20, "maximum consecutive reuses per package (0 disables the cap)")
	fs.StringVar(&o.prevPath, "prev", "", "optional previous index.json.gz for sound incremental re-indexing")
	fs.StringVar(&o.configPath, "config", "", "repository config path (auto-discovers .github/testtools.yaml if omitted)")
	fs.BoolVar(&o.noConfig, "no-config", false, "disable config auto-discovery and use built-in defaults")
	fs.StringVar(&o.shard, "shard", "all", "shard label recorded in index metadata")
	fs.IntVar(&o.jobs, "j", max(runtime.NumCPU()/2, 2), "concurrent cohort processes")
	fs.IntVar(&o.maxCohortTests, "max-cohort-tests", defaultMaxCohortTests, "maximum tests per deterministic cohort")
	fs.StringVar(&o.tags, "tags", "", "build tags")
	fs.DurationVar(&o.timeout, "timeout", verdict.DefaultTestTimeout, "per-cohort test timeout")
	fs.StringVar(&o.coverPkg, "coverpkg", "./...", "packages to instrument with -coverpkg")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if o.maxReuseGen < 0 {
		return fmt.Errorf("-max-reuse-gen cannot be negative")
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	return buildIndex(ctx, o, patterns)
}

type prevReuseState struct {
	prev             *Index
	pkgIndex         map[string]int      // importPath -> old pkgID
	pkgCohorts       map[int][]Cohort    // old pkgID -> cohorts
	cohortSymbols    map[int][]string    // old cohortID -> symbols hit by that cohort
	dirtyPkgs        map[string]struct{} // packages that must be re-indexed
	reusable         bool
	invalidationNote string
}

func preparePrevReuse(ctx context.Context, o indexOptions, repoRoot, modRoot, modRel, modPath, headCommit string, ident BuildIdentity, cfg *config.Config, cfgDigest string) *prevReuseState {
	if o.prevPath == "" {
		return nil
	}
	fail := func(reason string) *prevReuseState {
		fmt.Fprintf(cmp.Or(o.diagnostics, io.Writer(os.Stderr)), "testimpact index: cannot reuse -prev %s (%s); performing full index\n", o.prevPath, reason)
		return &prevReuseState{invalidationNote: reason}
	}
	prev, err := indexfmt.ReadIndex(o.prevPath)
	if err != nil {
		return fail(fmt.Sprintf("load failed: %v", err))
	}
	if prev.BuildIdentity != ident {
		return fail("build identity mismatch")
	}
	if prev.ConfigDigest != cfgDigest {
		return fail("config digest mismatch")
	}
	if ident.HasUnsafeGoFlags() {
		return fail("unsafe GOFLAGS")
	}
	if !workspace.From(ctx).Matches(prev.Scope, prev.WorkFileRel, prev.WorkspaceModules) {
		return fail("workspace mismatch")
	}
	if prev.ModulePath != modPath || prev.ModuleRel != modRel {
		return fail("module mismatch")
	}
	if err := indexfmt.ValidateIndex(prev, indexfmt.ValidateOptions{CoverPkg: o.coverPkg, CoverMode: "count", MaxCohortTests: o.maxCohortTests}); err != nil {
		return fail(err.Error())
	}
	if _, err := gitOutput(ctx, repoRoot, "rev-parse", "--verify", prev.BaseCommit+"^{commit}"); err != nil {
		return fail(fmt.Sprintf("previous commit %s not found in git history", shortSHA(prev.BaseCommit)))
	}

	dirtyPkgs := make(map[string]struct{})
	if prev.BaseCommit != headCommit {
		c, err := openComparison(ctx, comparisonOptions{
			diagnostics: o.diagnostics,
			cfg:         cfg, repoRoot: repoRoot, modPath: modPath, modRel: modRel, tags: o.tags,
			counts: o.counts, noBaseGraph: o.noBaseGraph, baseGraph: prev.BaseGraph, baseRev: prev.BaseCommit, headRev: headCommit, headInPlace: true,
		})
		if err != nil {
			return fail(err.Error())
		}
		defer c.close()
		cs, err := c.classify(ctx)
		if err != nil {
			return fail(err.Error())
		}
		var wide, edited []string
		for _, w := range cs.wide {
			wide = append(wide, w.pkg)
		}
		for _, l := range cs.local {
			dirtyPkgs[l.pkg] = struct{}{}
		}
		for _, e := range cs.edits {
			dirtyPkgs[e.pkg] = struct{}{}
			if e.result.TestOnly {
				continue
			}
			edited = append(edited, e.pkg)
			for _, sym := range e.result.ChangedFuncs {
				// Custom coverage may have omitted this package entirely.
				// Zero hits then tell us nothing about its callers.
				if !o.fullCoverage && len(prev.Symbols[sym]) == 0 {
					wide = append(wide, e.pkg)
					break
				}
				for _, cid := range prev.Symbols[sym] {
					dirtyPkgs[prev.Packages[prev.Cohorts[cid].PkgID]] = struct{}{}
				}
			}
		}
		for pkg := range c.graph.reverseDistances(wide) {
			if c.graph.nodes[pkg] == nil {
				continue
			}
			dirtyPkgs[pkg] = struct{}{}
		}
		possible := c.graph.reverseDistances(edited)
		for _, cohort := range prev.Cohorts {
			pkg := prev.Packages[cohort.PkgID]
			if _, ok := possible[pkg]; ok && cohort.Uncertain {
				dirtyPkgs[pkg] = struct{}{}
			}
		}
	}
	for pkg, gen := range prev.ReuseGen {
		if o.maxReuseGen > 0 && gen >= o.maxReuseGen {
			dirtyPkgs[pkg] = struct{}{}
		}
	}

	pkgIndex := make(map[string]int, len(prev.Packages))
	for pid, p := range prev.Packages {
		pkgIndex[p] = pid
	}
	pkgCohorts := make(map[int][]Cohort, len(prev.Packages))
	for _, c := range prev.Cohorts {
		pkgCohorts[c.PkgID] = append(pkgCohorts[c.PkgID], c)
	}
	cohortSymbols := make(map[int][]string, len(prev.Cohorts))
	for sym, cids := range prev.Symbols {
		for _, cid := range cids {
			cohortSymbols[cid] = append(cohortSymbols[cid], sym)
		}
	}
	return &prevReuseState{
		prev:          prev,
		pkgIndex:      pkgIndex,
		pkgCohorts:    pkgCohorts,
		cohortSymbols: cohortSymbols,
		dirtyPkgs:     dirtyPkgs,
		reusable:      true,
	}
}

func buildIndex(ctx context.Context, o indexOptions, patterns []string) error {
	layout, err := openLayout(ctx, o.configPath, o.noConfig, o.workspace)
	if err != nil {
		return err
	}
	defer layout.work.Close()
	ctx = workspace.With(ctx, layout.work)
	return buildIndexAt(ctx, o, patterns, layout.root, layout.mod, layout.rel, layout.listDir, layout.cfg, nil)
}

// buildIndexAt collects in the supplied checkout without changing the process
// directory. With result set the caller validates identity before publication.
func buildIndexAt(ctx context.Context, o indexOptions, patterns []string, repoRoot, modRoot, modRel, listDir string, cfg *config.Config, result *Index) error {
	began := time.Now()
	o.jobs = max(o.jobs, 1)
	w := workspace.From(ctx)
	if w != nil {
		if o.coverPkg != "./..." && o.coverPkg != w.CoverPkg() {
			return fmt.Errorf("workspace requires full -coverpkg=%s", w.CoverPkg())
		}
		o.coverPkg = w.CoverPkg()
		if len(o.coverPkg) > 16<<10 {
			return fmt.Errorf("workspace -coverpkg exceeds portable argument limit")
		}
		if o.recordTraces || o.verdictDir != "" {
			fmt.Fprintln(cmp.Or(o.diagnostics, io.Writer(os.Stderr)), "testimpact index: verdict traces disabled in workspace mode")
		}
	}
	o.fullCoverage = o.coverPkg == w.CoverPkg()
	if o.diagnostics == nil {
		o.diagnostics = os.Stderr
	}
	baseCommit, err := gitOutput(ctx, repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("resolve HEAD commit: %w", err)
	}
	if err := requireCleanCheckout(ctx, repoRoot, o.outPath, o.prevPath); err != nil {
		return err
	}
	if o.maxCohortTests <= 0 {
		o.maxCohortTests = defaultMaxCohortTests
	}
	modPath, err := modulePath(ctx, modRoot)
	if err != nil {
		return err
	}
	ident, err := indexfmt.CurrentBuildIdentity(ctx, modRoot, o.tags, w.Env(nil))
	if err != nil {
		return err
	}
	cfgDigest := cfg.IndexDigest(modPath)

	pkgs, err := listPackagesWithTests(ctx, o.diagnostics, listDir, o.tags, patterns)
	if err != nil {
		return err
	}
	slices.SortFunc(pkgs, func(a, b listedPkg) int { return strings.Compare(a.ImportPath, b.ImportPath) })

	if err := screenLineDirectives(modRoot); err != nil {
		return err
	}
	snapshot, mutable, err := captureGraph(ctx, o.diagnostics, repoRoot, modRoot, modPath, modRel, baseCommit, o.tags, cfg, repoRelFiles(repoRoot, o.outPath, o.prevPath))
	if err != nil {
		return err
	}
	var reuse *prevReuseState
	if !mutable {
		reuse = preparePrevReuse(ctx, o, repoRoot, modRoot, modRel, modPath, baseCommit, ident, cfg, cfgDigest)
	}

	workDir, err := os.MkdirTemp("", "testimpact-index-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	binExt := ".test"
	if runtime.GOOS == "windows" {
		binExt = ".test.exe"
	}

	var indexedPkgs []string
	var unindexedPkgs []string
	var toBuild []*builtPkg

	var cohorts []Cohort
	pkgAllTests := make(map[string][]string)
	symbolSets := make(map[string]map[int]struct{})
	reuseGen := map[string]int{}
	var reusedPkgCount int
	var uncertainCount int

	addSymbolHit := func(sym string, cid int) {
		m := symbolSets[sym]
		if m == nil {
			m = make(map[int]struct{})
			symbolSets[sym] = m
		}
		m[cid] = struct{}{}
	}

	for _, lp := range pkgs {
		if cfg.IsAlwaysAllPackage(lp.ImportPath, modPath) {
			unindexedPkgs = append(unindexedPkgs, lp.ImportPath)
			continue
		}
		pkgID := len(indexedPkgs)
		indexedPkgs = append(indexedPkgs, lp.ImportPath)

		if reuse != nil && reuse.reusable {
			if _, dirty := reuse.dirtyPkgs[lp.ImportPath]; !dirty {
				if oldPkgID, ok := reuse.pkgIndex[lp.ImportPath]; ok {
					pkgAllTests[strconv.Itoa(pkgID)] = slices.Clone(reuse.prev.PkgAllTests[strconv.Itoa(oldPkgID)])
					for _, oldC := range reuse.pkgCohorts[oldPkgID] {
						newCID := len(cohorts)
						c := oldC
						c.ID, c.PkgID = newCID, pkgID
						cohorts = append(cohorts, c)
						if oldC.Uncertain {
							uncertainCount++
						}
						for _, sym := range reuse.cohortSymbols[oldC.ID] {
							addSymbolHit(sym, newCID)
						}
					}
					reuseGen[lp.ImportPath] = reuse.prev.ReuseGen[lp.ImportPath] + 1
					reusedPkgCount++
					continue
				}
			}
		}

		binPath := filepath.Join(workDir, fmt.Sprintf("pkg_%04d%s", pkgID, binExt))
		toBuild = append(toBuild, &builtPkg{
			pkgID: pkgID,
			info:  lp,
			bin:   binPath,
		})
	}

	var store *verdict.Store
	// Partial instrumentation cannot establish a complete verifying trace.
	if w == nil && o.fullCoverage && o.timeout == verdict.DefaultTestTimeout && (o.recordTraces || o.verdictDir != "") && len(toBuild) > 0 {
		dir, err := verdict.StoreDir(o.verdictDir)
		if err != nil {
			return err
		}
		store = &verdict.Store{Root: dir, Mode: verdict.ModeReadWrite}
	}
	if (store != nil || w != nil) && len(toBuild) > 0 {
		var names []string
		for _, bp := range toBuild {
			names = append(names, bp.info.ImportPath)
		}
		graph, err := listDepGraph(ctx, o.diagnostics, repoRoot, modRoot, o.tags, names)
		if err != nil {
			return err
		}
		for _, bp := range toBuild {
			bp.linkedMain = graph.linkedMainPackages(bp.info.ImportPath)
			if w != nil && len(bp.info.GoFiles)+len(bp.info.CgoFiles) == 0 {
				bp.linkedMain = slices.DeleteFunc(bp.linkedMain, func(p string) bool { return p == bp.info.ImportPath })
			}
		}
	}
	buildBegan := time.Now()
	var buildErr error
	var buildMu sync.Mutex
	runPool(min(o.jobs, 4), toBuild, func(bp *builtPkg) {
		if store != nil {
			snap, err := verdict.SnapshotModuleFiles(ctx, modRoot, bp.linkedMain, o.tags)
			if err != nil {
				buildMu.Lock()
				fmt.Fprintf(o.diagnostics, "testimpact index: cannot snapshot %s: %v\n", bp.info.ImportPath, err)
				buildMu.Unlock()
			}
			bp.preSnap = snap
		}
		if err := buildCoveredBinary(ctx, modRoot, o, bp); err != nil {
			buildMu.Lock()
			if buildErr == nil {
				buildErr = err
			}
			buildMu.Unlock()
		}
	})
	if buildErr != nil {
		return buildErr
	}
	buildElapsed := time.Since(buildBegan)

	var jobs []cohortJob
	baseCohortID := len(cohorts)
	for _, bp := range toBuild {
		pkgAllTests[strconv.Itoa(bp.pkgID)] = bp.allTests
		for _, spec := range bp.cohorts {
			jobs = append(jobs, cohortJob{
				jobIdx:   len(jobs),
				cohortID: baseCohortID + len(jobs),
				pkg:      bp,
				spec:     spec,
			})
		}
	}

	var runWall, totalRunCPU, totalDecCPU time.Duration
	if len(jobs) > 0 {
		covdataBin, err := resolveCovdataBin(ctx, modRoot)
		if err != nil {
			return err
		}

		spans := newASTSpanIndex(modRoot)
		spans.work = w
		results := make([]cohortResult, len(jobs))
		runBegan := time.Now()
		runPool(o.jobs, jobs, func(job cohortJob) {
			results[job.jobIdx] = executeAndDecodeCohort(ctx, workDir, modPath, covdataBin, cfg, o, spans, job)
		})
		runWall = time.Since(runBegan)

		for i, res := range results {
			if res.err != nil {
				return fmt.Errorf("cohort %s (%s): %w", jobs[i].pkg.info.ImportPath, jobs[i].spec.Name, res.err)
			}
			cohorts = append(cohorts, res.cohort)
			if res.cohort.Uncertain {
				uncertainCount++
			}
			totalRunCPU += res.runDur
			totalDecCPU += res.decDur
			for _, sym := range res.symbols {
				addSymbolHit(sym, res.cohort.ID)
			}
		}
	}

	symbols := make(map[string][]int, len(symbolSets))
	for sym, set := range symbolSets {
		ids := make([]int, 0, len(set))
		for id := range set {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		symbols[sym] = ids
	}

	idx := &Index{
		Scope:                  "single",
		SchemaVersion:          indexfmt.SchemaVersion,
		ModulePath:             modPath,
		ModuleRel:              modRel,
		ReuseGen:               reuseGen,
		SymbolKeyVersion:       indexfmt.CurrentSymbolKeyVersion,
		AnalysisVersion:        indexfmt.CurrentAnalysisVersion,
		CapabilityRulesVersion: indexfmt.CurrentCapabilityRulesVersion,
		CoverMode:              "count",
		MaxCohortTests:         o.maxCohortTests,
		BuildIdentity:          ident,
		ConfigDigest:           cfgDigest,
		CoverPkg:               o.coverPkg,
		BaseCommit:             baseCommit,
		GeneratedAt:            time.Now().UTC().Format(time.RFC3339),
		Shards:                 []string{o.shard},
		Packages:               indexedPkgs,
		Cohorts:                cohorts,
		Symbols:                symbols,
		PkgAllTests:            pkgAllTests,
		UnindexedPackages:      unindexedPkgs,
	}
	if w != nil {
		idx.Scope, idx.WorkspaceVersion, idx.SymbolKeyVersion = workspace.Multi, workspace.Version, workspace.SymbolVersion
		idx.WorkFileRel, idx.WorkspaceModules = w.WorkFileRel, w.Modules
	}
	if snapshot != nil {
		idx.BaseGraph = snapshot
		idx.GraphSnapshotVersion = indexfmt.CurrentGraphSnapshotVersion
	}
	sameCommit := reuse != nil && reuse.reusable && reuse.prev.BaseCommit == baseCommit
	if err := analyzeIndexTo(ctx, idx, cfg, repoRoot, modRoot, o.tags, sameCommit, o.jobs, o.diagnostics); err != nil {
		return err
	}
	if err := indexfmt.ValidateIndex(idx, indexfmt.ValidateOptions{}); err != nil {
		return err
	}
	if err := requireCleanCheckout(ctx, repoRoot, o.outPath, o.prevPath); err != nil {
		return err
	}
	if head, err := gitOutput(ctx, repoRoot, "rev-parse", "HEAD"); err != nil || head != baseCommit {
		return fmt.Errorf("HEAD changed while indexing")
	}
	if store != nil {
		if err := recordFreshTraces(ctx, o.diagnostics, store, modRoot, cfg, idx, jobs, o.tags); err != nil {
			return err
		}
	}
	if result != nil {
		*result = *idx
		return nil
	}
	if err := indexfmt.WriteIndex(o.outPath, idx); err != nil {
		return fmt.Errorf("write index: %w", err)
	}
	fi, _ := os.Stat(o.outPath)
	var sizeBytes int64
	if fi != nil {
		sizeBytes = fi.Size()
	}

	reuseNote := ""
	if reusedPkgCount > 0 {
		reuseNote = fmt.Sprintf(", %d reused", reusedPkgCount)
	}
	fmt.Printf("testimpact index[%s]: %d pkgs (%d unindexed%s), %d cohorts (%d uncertain), %d symbols, %.1f KiB gzip | total %.1fs (build %.1fs, run+decode wall %.1fs, sum run %.1fs, sum decode %.1fs)\n",
		o.shard, len(indexedPkgs), len(unindexedPkgs), reuseNote, len(cohorts), uncertainCount, len(symbols),
		float64(sizeBytes)/1024.0, time.Since(began).Seconds(), buildElapsed.Seconds(),
		runWall.Seconds(), totalRunCPU.Seconds(), totalDecCPU.Seconds(),
	)
	fmt.Println(tierSummary(idx.Cohorts))
	return nil
}

func buildCoveredBinary(ctx context.Context, modRoot string, o indexOptions, bp *builtPkg) error {
	args := []string{
		"test", "-c",
		"-cover",
		"-covermode=count",
		"-coverpkg=" + o.coverPkg,
		"-o", bp.bin,
	}
	if o.tags != "" {
		args = append(args, "-tags", o.tags)
	}
	args = append(args, bp.info.ImportPath)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = modRoot
	workspace.From(ctx).Configure(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		if workspace.From(ctx) == nil {
			err = workspace.Hint(modRoot, err)
		}
		return fmt.Errorf("build covered test binary %s: %w\n%s", bp.info.ImportPath, err, indexfmt.RedactGoFlags(string(out)))
	}

	listCmd := exec.CommandContext(ctx, bp.bin, "-test.list", ".")
	listCmd.Dir = bp.info.Dir
	workspace.From(ctx).Configure(listCmd)
	listOut, err := listCmd.Output()
	if err != nil {
		return fmt.Errorf("list tests in %s: %w", bp.info.ImportPath, err)
	}
	bp.allTests = planfmt.ParseTestList(string(listOut))
	cohorts, err := buildStableCohorts(bp.info.Dir, bp.info.TestGoFiles, bp.info.XTestGoFiles, bp.allTests, o.maxCohortTests)
	if err != nil {
		return err
	}
	bp.cohorts = cohorts
	return nil
}

func executeAndDecodeCohort(ctx context.Context, workDir, modPath, covdataBin string, cfg *config.Config, o indexOptions, spans *astSpanIndex, job cohortJob) cohortResult {
	covDir := filepath.Join(workDir, fmt.Sprintf("cov_%05d", job.cohortID))
	if err := os.MkdirAll(covDir, 0o755); err != nil {
		return cohortResult{err: err}
	}
	defer func() { _ = os.RemoveAll(covDir) }()

	// Child processes built with coverage (the test binary running itself, or
	// binaries a test builds with -cover) write to their own GOCOVERDIR, so a
	// child in another counter mode cannot spoil the parent's profile.
	childCovDir := filepath.Join(workDir, fmt.Sprintf("child_%05d", job.cohortID))
	if err := os.MkdirAll(childCovDir, 0o755); err != nil {
		return cohortResult{err: err}
	}
	defer func() { _ = os.RemoveAll(childCovDir) }()

	args := []string{
		planfmt.VerboseFlag,
		"-test.count=1",
		"-test.timeout", o.timeout.String(),
		"-test.run", planfmt.AnchoredRunRegexp(job.spec.Tests),
		"-test.gocoverdir", covDir,
	}
	cmd := exec.CommandContext(ctx, job.pkg.bin, args...)
	cmd.Dir = job.pkg.info.Dir
	w := workspace.From(ctx)
	cmd.Env = setEnvVar(w.Env(nil), "GOCOVERDIR", childCovDir)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second

	runStart := time.Now()
	err := cmd.Run()
	runDur := time.Since(runStart)
	if err != nil {
		if errors.Is(err, exec.ErrWaitDelay) {
			return cohortResult{err: fmt.Errorf("test left stdio open past WaitDelay (strict collection failure): %w", err)}
		}
		return cohortResult{err: fmt.Errorf("cohort test failed: %w\n%s", err, tailString(planfmt.DisplayTestOutput(indexfmt.RedactGoFlags(out.String())), 4000))}
	}

	observed := make(map[string]struct{}, len(job.spec.Tests))
	hasSkip := false
	_, events := planfmt.ParseTestOutput(job.pkg.info.ImportPath, out.String(), runDur, nil)
	for _, ev := range events {
		if ev.Status != "pass" && ev.Status != "skip" {
			return cohortResult{err: fmt.Errorf("unexpected %s result for %s", ev.Status, ev.Test)}
		}
		if ev.Status == "skip" {
			hasSkip = true
		}
		if ev.Test == ev.Parent {
			observed[ev.Test] = struct{}{}
		}
	}
	for _, planned := range job.spec.Tests {
		if _, ok := observed[planned]; !ok {
			return cohortResult{err: fmt.Errorf("planned test %q produced no top-level result event", planned)}
		}
	}

	_, hasCounters, err := coverDirContents(covDir)
	if err != nil {
		return cohortResult{err: err}
	}

	decStart := time.Now()
	var syms, uncertainReasons []string
	if w != nil && len(job.pkg.linkedMain) > 0 {
		verify := exec.CommandContext(ctx, covdataBin, "pkglist", "-i="+covDir)
		w.Configure(verify)
		out, err := verify.Output()
		if err != nil {
			return cohortResult{err: fmt.Errorf("check workspace instrumentation: %w", err)}
		}
		covered := strings.Fields(string(out))
		for _, pkg := range job.pkg.linkedMain {
			if !slices.Contains(covered, pkg) {
				return cohortResult{err: fmt.Errorf("missing workspace coverage for linked package %s", pkg)}
			}
		}
	}
	if hasCounters {
		syms, uncertainReasons, err = decodeCoverDir(ctx, covdataBin, covDir, modPath, spans)
		if err != nil {
			return cohortResult{err: err}
		}
	} else {
		// Every test reported a result, yet no instrumented function ran, as in
		// packages without any code of their own.
		uncertainReasons = append(uncertainReasons, "no coverage counters recorded")
	}
	if hasMeta, hasCounters, err := coverDirContents(childCovDir); err != nil {
		return cohortResult{err: err}
	} else if hasMeta || hasCounters {
		childSyms, childUncertain, err := decodeCoverDir(ctx, covdataBin, childCovDir, modPath, spans)
		if err != nil || !hasCounters {
			uncertainReasons = append(uncertainReasons, "incomplete child process coverage")
		}
		syms = append(syms, childSyms...)
		uncertainReasons = append(uncertainReasons, childUncertain...)
	}
	decDur := time.Since(decStart)
	if hasSkip {
		uncertainReasons = append(uncertainReasons, "contains skipped test or subtest")
	}
	for _, tname := range job.spec.Tests {
		if cfg.IsUncertainTestName(tname) {
			uncertainReasons = append(uncertainReasons, "contains fuzz or non-deterministic test")
			break
		}
	}

	cohort := Cohort{
		ID:    job.cohortID,
		PkgID: job.pkg.pkgID,
		Name:  job.spec.Name,
		Tests: job.spec.Tests,
	}
	if len(uncertainReasons) > 0 {
		cohort.Uncertain = true
		cohort.UncertainReason = strings.Join(uncertainReasons, "; ")
	}
	return cohortResult{
		cohort:  cohort,
		symbols: syms,
		runDur:  runDur,
		decDur:  decDur,
	}
}

func resolveModuleLayout(ctx context.Context) (repoRoot, modRoot, modRel string, err error) {
	repoRoot, err = gitOutput(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", "", fmt.Errorf("resolve repo root: %w", err)
	}
	if workspace.From(ctx) != nil {
		return repoRoot, repoRoot, "", nil
	}
	cmd := exec.CommandContext(ctx, "go", "env", "GOMOD")
	workspace.From(ctx).Configure(cmd)

	if out, goErr := cmd.Output(); goErr == nil {
		gomod := strings.TrimSpace(string(out))
		if gomod != "" && gomod != os.DevNull {
			modRoot = filepath.Dir(gomod)
		}
	}

	if modRoot == "" {
		modRoot = repoRoot
	}
	absRepo, err1 := filepath.Abs(repoRoot)
	absMod, err2 := filepath.Abs(modRoot)
	if err1 == nil && err2 == nil {
		if evalRepo, err := filepath.EvalSymlinks(absRepo); err == nil {
			absRepo = evalRepo
		}
		if evalMod, err := filepath.EvalSymlinks(absMod); err == nil {
			absMod = evalMod
		}
		repoRoot = absRepo
		modRoot = absMod
		if rel, err := filepath.Rel(absRepo, absMod); err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			modRel = filepath.ToSlash(rel)
		}
	}
	return repoRoot, modRoot, modRel, nil
}

func joinModDir(root, modRel string) string {
	if modRel == "" {
		return root
	}
	return filepath.Join(root, filepath.FromSlash(modRel))
}

func toModuleRelPath(repoRel, modRel string) (string, bool) {
	if modRel == "" {
		return repoRel, true
	}
	prefix := modRel + "/"
	if strings.HasPrefix(repoRel, prefix) {
		return strings.TrimPrefix(repoRel, prefix), true
	}
	return "", false
}

func repoRelFromMod(modRel, modRelPath string) string {
	if modRel == "" {
		return modRelPath
	}
	return path.Join(modRel, modRelPath)
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

func resolveCovdataBin(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "tool", "-n", "covdata")
	cmd.Dir = dir
	workspace.From(ctx).Configure(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve go tool covdata: %w", err)
	}
	bin := strings.TrimSpace(string(out))
	if bin == "" {
		return "", fmt.Errorf("go tool -n covdata returned empty path")
	}
	return bin, nil
}

// decodeCoverDir converts a coverage directory into the symbols it hit.
func decodeCoverDir(ctx context.Context, covdataBin, dir, modPath string, spans *astSpanIndex) (syms, uncertainReasons []string, err error) {
	profPath := filepath.Join(dir, "profile.txt")
	cmd := exec.CommandContext(ctx, covdataBin, "textfmt", "-i="+dir, "-o="+profPath)
	workspace.From(ctx).Configure(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("covdata textfmt: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	pf, err := os.Open(profPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open profile: %w", err)
	}
	defer pf.Close()
	syms, uncertainReasons, err = parseTextfmtProfile(pf, modPath, spans)
	if err != nil {
		return nil, nil, fmt.Errorf("parse textfmt profile: %w", err)
	}
	if warn := strings.TrimSpace(stderr.String()); warn != "" {
		uncertainReasons = append(uncertainReasons, "covdata warning: "+warn)
	}
	return syms, uncertainReasons, nil
}

func coverDirContents(dir string) (hasMeta, hasCounters bool, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, false, fmt.Errorf("read cover dir: %w", err)
	}
	for _, e := range entries {
		hasMeta = hasMeta || strings.HasPrefix(e.Name(), "covmeta.")
		hasCounters = hasCounters || strings.HasPrefix(e.Name(), "covcounters.")
	}
	return hasMeta, hasCounters, nil
}

func listPackagesWithTests(ctx context.Context, diagnostics io.Writer, dir, tags string, patterns []string) ([]listedPkg, error) {
	args := []string{"list", "-json=ImportPath,Dir,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	var pkgs []listedPkg
	seen := map[string]bool{}
	w := workspace.From(ctx)
	for _, batch := range indexfmt.GoListBatches(w.Patterns(patterns)) {
		args := append(args, batch...)
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = dir
		w.Configure(cmd)
		out, err := indexfmt.GoOutputTo(cmd, diagnostics)
		if err != nil {
			return nil, fmt.Errorf("go list: %w", err)
		}
		for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
			var lp listedPkg
			if err := dec.Decode(&lp); err != nil {
				return nil, err
			}
			if err := w.CheckPackage(lp.ImportPath, lp.Dir); err != nil {
				return nil, err
			}
			if !seen[lp.ImportPath] && len(lp.TestGoFiles)+len(lp.XTestGoFiles) > 0 {
				seen[lp.ImportPath] = true
				pkgs = append(pkgs, lp)
			}
		}
	}
	return pkgs, nil
}

func modulePath(ctx context.Context, dir string) (string, error) {
	if workspace.From(ctx) != nil {
		return "", nil
	}
	cmd := exec.CommandContext(ctx, "go", "list", "-m")
	cmd.Dir = dir
	workspace.From(ctx).Configure(cmd)

	out, err := cmd.Output()
	if err != nil {
		return "", workspace.Hint(dir, fmt.Errorf("go list -m: %w", err))
	}
	return strings.TrimSpace(string(out)), nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func runPool[T any](workers int, items []T, fn func(T)) {
	if len(items) == 0 {
		return
	}
	ch := make(chan T)
	var wg sync.WaitGroup
	for range min(max(workers, 1), len(items)) {
		wg.Go(func() {
			for item := range ch {
				fn(item)
			}
		})
	}
	for _, item := range items {
		ch <- item
	}
	close(ch)
	wg.Wait()
}

func tailString(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	return s[len(s)-maxChars:]
}

// Only exact untracked index artifacts may be excluded. Tracked edits,
// directories, symlinks and source files must never disappear via -prev.
func requireCleanCheckout(ctx context.Context, root string, outputs ...string) error {
	if err := worktree.CheckIgnored(ctx, root); err != nil {
		return err
	}
	allowed := repoRelFiles(root, outputs...)
	for _, name := range allowed {
		if err := worktree.CheckArtifact(ctx, root, name); err != nil {
			return fmt.Errorf("dirty checkout: %w", err)
		}
		full := filepath.Join(root, name)
		if _, err := os.Lstat(full); !errors.Is(err, os.ErrNotExist) {
			if _, err := indexfmt.ReadIndex(full); err != nil {
				return fmt.Errorf("dirty checkout: invalid index %q: %w", name, err)
			}
		}
	}
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	cmd.Dir = root
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("check clean checkout: %w", err)
	}
	for record := range strings.SplitSeq(string(data), "\x00") {
		if record == "" {
			continue
		}
		if path, ok := strings.CutPrefix(record, "?? "); ok && slices.Contains(allowed, path) {
			continue
		}
		return fmt.Errorf("dirty checkout: %q (requires clean tracked and untracked inputs)", record)
	}
	return nil
}

// coveredSymbols keeps the module-relative paths used by the analyzer.
// Package initializers are already unconditional roots.
func coveredSymbols(idx *Index) [][]string {
	out := make([][]string, len(idx.Cohorts))
	for sym, ids := range idx.Symbols {
		if strings.HasSuffix(sym, "::#pkginit") || strings.Contains(sym, "::init#") {
			continue
		}
		for _, id := range ids {
			out[id] = append(out[id], sym)
		}
	}
	return out
}

func analyzeIndex(ctx context.Context, idx *Index, cfg *config.Config, root, modDir, tags string, jobs int, sameCommit bool) error {
	return analyzeIndexTo(ctx, idx, cfg, root, modDir, tags, sameCommit, jobs, os.Stderr)
}

func analyzeIndexTo(ctx context.Context, idx *Index, cfg *config.Config, root, modDir, tags string, sameCommit bool, jobs int, diagnostics io.Writer) error {
	var mu sync.Mutex
	groups := make(map[string][]int)
	for i, c := range idx.Cohorts {
		pkg := idx.Packages[c.PkgID]
		// Coverage reuse does not prove that linked code is unchanged. Refresh
		// across commits. Even at the same commit consumer rules can change outside
		// IndexDigest, so revisit current consumers and possible former consumers.
		if sameCommit && idx.ReuseGen[pkg] > 0 {
			assets, binaries := cfg.DependencyConsumer(pkg, idx.ModulePath)
			if !assets && !binaries && c.Tier != capability.TierHostEffectful && c.Tier != capability.TierUnknown {
				continue
			}
		}
		groups[pkg] = append(groups[pkg], i)
	}
	if len(groups) == 0 {
		return nil
	}
	pkgs := slices.Sorted(maps.Keys(groups))
	graph, err := listDepGraph(ctx, diagnostics, root, modDir, tags, pkgs)
	if err != nil {
		return err
	}
	hits := coveredSymbols(idx)
	runPool(min(jobs, 4), pkgs, func(pkg string) {
		a, err := capability.Load(ctx, capability.PackageInput{ModuleDir: modDir, Root: root, ImportPath: pkg, Tags: tags, LinkedPackages: graph.linkedPackages(pkg)})
		if err != nil {
			mu.Lock()
			fmt.Fprintf(diagnostics, "testimpact index: %s capability unknown: %v\n", pkg, err)
			mu.Unlock()
		}
		assets, binaries := cfg.DependencyConsumer(pkg, idx.ModulePath)
		for _, i := range groups[pkg] {
			c := &idx.Cohorts[i]
			result := a.Analyze(capability.CohortInput{CoveredSymbols: hits[i], Uncertain: c.Uncertain, AssetOrBinaryConsumer: assets || binaries, AlwaysAll: cfg.IsAlwaysAllPackage(pkg, idx.ModulePath)})
			c.Tier, c.CacheEligible, c.TierReasons = result.Tier, result.CacheEligible && idx.Scope != workspace.Multi, result.Reasons
		}
	})
	return ctx.Err()
}

func tierSummary(cohorts []Cohort) string {
	counts := map[capability.Tier]int{}
	eligible := 0
	for _, c := range cohorts {
		counts[c.Tier]++
		if c.CacheEligible {
			eligible++
		}
	}
	return fmt.Sprintf("tiers: %d pure, %d target_pure, %d sandboxed, %d nondet, %d host_effectful, %d unknown (%d cache-eligible)", counts[capability.TierPure], counts[capability.TierTargetPure], counts[capability.TierSandboxed], counts[capability.TierNonDet], counts[capability.TierHostEffectful], counts[capability.TierUnknown], eligible)
}

// Only jobs that actually ran under coverage have a pre-build snapshot.
// Reused cohorts in idx are deliberately unreachable from this loop.
func recordFreshTraces(ctx context.Context, diagnostics io.Writer, store *verdict.Store, root string, cfg *config.Config, idx *Index, jobs []cohortJob, tags string) error {
	hits := make([][]string, len(idx.Cohorts))
	for sym, ids := range idx.Symbols {
		for _, id := range ids {
			hits[id] = append(hits[id], sym)
		}
	}
	flags := verdict.ExecFlags{Count: 1, TimeoutMs: verdict.DefaultTestTimeout.Milliseconds()}
	stable := map[*builtPkg]bool{}
	for _, job := range jobs {
		bp := job.pkg
		pkg := bp.info.ImportPath
		c := idx.Cohorts[job.cohortID]
		if ok, _ := verdict.CheckEligibility(cfg, idx.ModulePath, pkg, c, flags); !ok || bp.preSnap == "" || len(hits[c.ID]) == 0 {
			continue
		}
		if _, checked := stable[bp]; !checked {
			post, err := verdict.SnapshotModuleFiles(ctx, root, bp.linkedMain, tags)
			stable[bp] = err == nil && post == bp.preSnap
			if !stable[bp] {
				fmt.Fprintf(diagnostics, "testimpact index: skipping traces for %s (unstable or unreadable inputs)\n", pkg)
			}
		}
		if !stable[bp] {
			continue
		}
		syms := hits[c.ID]
		slices.Sort(syms)
		cone, err := verdict.ComputeConeDigest(ctx, verdict.ConeInput{
			ModRoot:                root,
			Package:                pkg,
			CoveredSymbols:         syms,
			BuildIdentity:          idx.BuildIdentity,
			ConfigDigest:           idx.ConfigDigest,
			AnalysisVersion:        idx.AnalysisVersion,
			CapabilityRulesVersion: idx.CapabilityRulesVersion,
		})
		if err != nil {
			fmt.Fprintf(diagnostics, "testimpact index: skipping trace for %s: %v\n", pkg, err)
			continue
		}
		trace := verdict.Trace{
			Package:                pkg,
			Tests:                  c.Tests,
			CoveredSymbols:         syms,
			ConeDigest:             cone,
			BuildIdentityDigest:    idx.BuildIdentity.Digest(),
			ConfigDigest:           idx.ConfigDigest,
			AnalysisVersion:        idx.AnalysisVersion,
			CapabilityRulesVersion: idx.CapabilityRulesVersion,
			ExecFlags:              flags,
			Origin:                 "index",
		}
		if err := store.RecordTrace(ctx, trace); err != nil {
			return fmt.Errorf("record trace for %s: %w", pkg, err)
		}
	}
	return ctx.Err()
}

// captureGraph is independent of the shard's target patterns and any reuse.
// Run it inside the clean-checkout window, before trusting previous hits.
func captureGraph(ctx context.Context, diagnostics io.Writer, root, modDir, modPath, modRel, rev, tags string, cfg *config.Config, outputs []string) (*indexfmt.GraphSnapshot, bool, error) {
	v := &treeView{repoRoot: root, rev: rev, modRel: modRel}
	if err := v.inspectTree(ctx, modPath, cfg, nil); err != nil {
		if errors.Is(err, errAmbiguousBinary) {
			return nil, true, nil
		}
		return nil, false, err
	}
	pg, err := listPkgGraph(ctx, diagnostics, root, modDir, modPath, modRel, tags, v.binaries)
	if err != nil {
		return nil, false, err
	}
	dg, err := loadDepGraph(ctx, diagnostics, root, modDir, tags, v.binaries)
	if err != nil {
		return nil, false, err
	}
	if err := dg.checkInputs(ctx, root, outputs); err != nil {
		return nil, false, err
	}
	if dg.outside != "" || dg.locationDependent {
		return nil, true, nil
	}
	cmd := exec.CommandContext(ctx, "go", "env", "GOMODCACHE")
	cmd.Dir = modDir
	workspace.From(ctx).Configure(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, false, err
	}
	cache := strings.TrimSpace(string(out))
	// A new module cache need not exist yet. Resolve its closest existing parent.
	for cache != "" {
		if _, err := filepath.EvalSymlinks(cache); err == nil {
			if worktree.ResolvedRel(root, cache) != "" {
				return nil, false, nil
			}
			break
		} else if !os.IsNotExist(err) || filepath.Dir(cache) == cache {
			return nil, false, nil
		}
		cache = filepath.Dir(cache)
	}
	if len(pg.nodes) == 0 {
		return nil, false, nil
	}
	return snapshotGraph(pg, dg, v.binaries), false, nil
}
