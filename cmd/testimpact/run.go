package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/cachelock"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/runner"
	"github.com/ggstaxx/tools/internal/verdict"
	"github.com/ggstaxx/tools/internal/workspace"
	"github.com/ggstaxx/tools/internal/worktree"
)

type omission struct {
	Package string `json:"package"`
	Reason  string `json:"reason"`
}

type runSummary struct {
	OK                    bool                `json:"ok"`
	Complete              bool                `json:"complete"`
	RequestedMode         string              `json:"requested_mode"`
	EffectiveMode         string              `json:"effective_mode"`
	FallbackReason        string              `json:"fallback_reason"`
	Preflight             bool                `json:"preflight"`
	OmittedPackages       []omission          `json:"omitted_packages"`
	OmittedCount          int                 `json:"omitted_count"`
	IndexAction           string              `json:"index_action"`
	Indexed               int                 `json:"indexed_total_tests"`
	Added                 int                 `json:"added_total_tests"`
	Selected              int                 `json:"selected_total_tests"`
	Spot                  int                 `json:"spot_total_tests"`
	Elapsed               int64               `json:"elapsed_ms"`
	Passed                int                 `json:"passed"`
	Failed                int                 `json:"failed"`
	Skipped               int                 `json:"skipped"`
	Flaky                 int                 `json:"flaky"`
	Cached                int                 `json:"cached"`
	Contradictions        int                 `json:"contradictions"`
	VerdictContradictions int                 `json:"verdict_contradictions"`
	Failures              []planfmt.TestEvent `json:"failures"`
	Error                 string              `json:"error,omitempty"`
}

func runCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	began := time.Now()
	s := runSummary{RequestedMode: "impact", IndexAction: "skipped", OmittedPackages: []omission{}, Failures: []planfmt.TestEvent{}}
	// Recognize JSON even when flag parsing stops before reaching -json.
	jsonMode := slices.ContainsFunc(args, func(a string) bool {
		name, value, set := strings.Cut(a, "=")
		if name != "-json" && name != "--json" {
			return false
		}
		enabled, _ := strconv.ParseBool(value)
		return !set || enabled
	})
	err := s.execute(ctx, args, stdout, stderr, &jsonMode)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		s.Error = indexfmt.RedactGoFlags(err.Error())
		s.OK = false
		s.Complete = false
	}
	s.Elapsed = time.Since(began).Milliseconds()
	if jsonMode {
		if encErr := json.NewEncoder(stdout).Encode(s); encErr != nil {
			return encErr
		}
	}
	if err != nil {
		return err
	}
	if !s.OK {
		return errors.New("tests failed")
	}
	return nil
}

func (s *runSummary) execute(ctx context.Context, args []string, stdout, stderr io.Writer, jsonMode *bool) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	p := planOptions{diagnostics: stderr}
	o := runner.Options{Stdout: stdout, Stderr: stderr}
	workspace.Flag(fs, &o.Workspace)
	fs.StringVar(&p.indexPath, "index", "", "read-only index override unless -refresh")
	refresh := fs.Bool("refresh", false, "authorize refreshing a missing or stale index override")
	fs.StringVar(&p.baseRef, "base", "", "base revision (default HEAD for worktree, HEAD^1 otherwise)")
	fs.StringVar(&p.headRef, "head", "", "current checkout revision")
	fs.BoolVar(&p.worktree, "worktree", false, "include local edits (default without refs)")
	fs.IntVar(&o.MaxDepth, "depth", -1, "local preflight maximum known dependency depth")
	structured := fs.Bool("json", false, "write one JSON result")
	fs.StringVar(&p.mode, "mode", "impact", "impact or spot")
	fs.IntVar(&p.spotPercent, "spot-percent", 0, "percentage of skipped tests to sample")
	fs.BoolVar(&p.noBaseGraph, "no-base-graph", false, "use a BASE checkout")
	fs.StringVar(&o.Tags, "tags", "", "build tags")
	fs.StringVar(&o.ConfigPath, "config", "", "config file")
	fs.BoolVar(&o.NoConfig, "no-config", false, "disable config discovery")
	fs.IntVar(&o.Jobs, "j", max(runtime.NumCPU()/2, 2), "parallel test processes")
	fs.IntVar(&o.BuildJobs, "build-jobs", 0, "parallel builds")
	fs.DurationVar(&o.Part, "part", 8*time.Second, "target part duration")
	fs.IntVar(&o.Retry, "retry", 0, "test retry count")
	fs.BoolVar(&o.FailFast, "failfast", false, "stop after first failure")
	fs.BoolVar(&o.Race, "race", false, "enable race detector")
	fs.BoolVar(&o.Short, "short", false, "enable short tests")
	fs.StringVar(&o.Run, "run", "", "test regexp")
	fs.IntVar(&o.Count, "count", 1, "test repetitions")
	fs.DurationVar(&o.Timeout, "timeout", verdict.DefaultTestTimeout, "test process timeout")
	fs.IntVar(&o.Slowest, "slowest", 10, "timings to display")
	v := &o.Verdicts
	v.Dir = os.Getenv("GGSTAXX_VERDICT_DIR")
	v.Percent = 5
	fs.BoolVar(&v.Enabled, "verdict-cache", false, "enable verdict cache")
	fs.BoolVar(&v.Disable, "no-verdict-cache", false, "only revoke failed verdicts")
	fs.StringVar(&v.Dir, "verdict-dir", v.Dir, "verdict store directory")
	fs.StringVar(&v.In, "verdicts-in", "", "import a trusted verdict bundle")
	fs.StringVar(&v.Out, "verdicts-out", "", "export executed clean passes")
	fs.StringVar(&v.Check, "verdict-check", "shadow", "shadow, spot or trust")
	if err := fs.Parse(args); err != nil {
		return err
	}
	*jsonMode = *structured
	if *structured {
		o.Stdout = stderr
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	p.modeSet, p.spotPercentSet = set["mode"], set["spot-percent"]
	o.PartSet, o.RetrySet, v.Explicit = set["part"], set["retry"], set["verdict-cache"]
	p.workspace = o.Workspace
	p.tags, p.configPath, p.noConfig = o.Tags, o.ConfigPath, o.NoConfig
	s.RequestedMode = p.mode
	if o.MaxDepth < -1 {
		return errors.New("-depth must be at least -1")
	}
	o.MaxDepthSet = o.MaxDepth >= 0
	if o.MaxDepthSet && p.mode == "shadow" {
		return errors.New("-depth is incompatible with -mode shadow")
	}
	if p.mode != "impact" && p.mode != "spot" {
		return errors.New("-mode must be impact or spot")
	}
	if _, _, err := p.resolveMode(0, false); err != nil {
		return err
	}
	if !slices.Contains([]string{"shadow", "spot", "trust"}, v.Check) {
		return errors.New("invalid -verdict-check")
	}
	if _, err := runner.ParseRunFilter(o.Run); err != nil {
		return err
	}
	refs := set["base"] || set["head"]
	if p.worktree && refs {
		return errors.New("-worktree conflicts with -base or -head")
	}
	if !set["worktree"] {
		p.worktree = !refs
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	if set["head"] {
		head, err := resolveRunRef(ctx, p.headRef)
		if err != nil {
			return err
		}
		current, err := resolveRunRef(ctx, "HEAD")
		if err != nil || head != current {
			return errors.New("-head must match the current checkout")
		}
		p.headRef = head
	}
	if o.Race || o.Short || o.Count != 1 {
		return s.full(ctx, o, patterns, "selective execution requires -count=1 without -race or -short")
	}
	layout, err := openLayout(ctx, o.ConfigPath, o.NoConfig, o.Workspace)
	if err != nil {
		return s.full(ctx, o, patterns, err.Error())
	}
	defer layout.work.Close()
	ctx = workspace.With(ctx, layout.work)
	root, mod, rel, cfg, w := layout.root, layout.mod, layout.rel, layout.cfg, layout.work
	id, err := indexfmt.CurrentBuildIdentity(ctx, mod, o.Tags, w.Env(nil))
	if err != nil {
		return s.full(ctx, o, patterns, err.Error())
	}
	if id.HasUnsafeGoFlags() {
		return s.full(ctx, o, patterns, "unsafe GOFLAGS")
	}
	if !set["head"] {
		p.headRef, err = resolveRunRef(ctx, "HEAD")
		if err != nil {
			return s.full(ctx, o, patterns, err.Error())
		}
	}
	if p.worktree {
		p.baseRef = p.headRef
	} else {
		p.baseRef, err = resolveRunRef(ctx, cmp.Or(p.baseRef, p.headRef+"^1"))
		if err != nil {
			return err
		}
	}
	path, err := modulePath(ctx, mod)
	if err != nil {
		return s.full(ctx, o, patterns, err.Error())
	}

	p.maxStaleCommits = defaultMaxStaleCommits
	if n, ok := cfg.MaxStaleCommits(); ok {
		p.maxStaleCommits = max(n, 0)
	}
	mode, _, err := p.resolveMode(cfg.SpotPercent())
	if err != nil {
		return err
	}
	if !p.modeSet {
		s.RequestedMode = mode
	}
	repo := runCheckout{work: w, root: root, mod: mod, rel: rel, path: path, id: id, cfg: cfg}
	p.pinned, s.IndexAction, err = repo.index(ctx, p, o, *refresh)
	if err != nil {
		return s.full(ctx, o, patterns, err.Error())
	}
	p.result = &planfmt.Plan{}
	if err := generatePlan(ctx, p, patterns); err != nil {
		return s.full(ctx, o, patterns, err.Error())
	}
	if !p.result.Selective() {
		return s.full(ctx, o, patterns, p.result.FallbackReason)
	}
	o.Plan, o.HasPlan, o.PlanPath = p.result, true, "(in memory)"
	return s.run(ctx, o, patterns)
}

func resolveRunRef(ctx context.Context, ref string) (string, error) {
	return gitOutput(ctx, "", "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
}

func (s *runSummary) full(ctx context.Context, o runner.Options, patterns []string, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reason = indexfmt.RedactGoFlags(reason)
	s.FallbackReason, _, _ = strings.Cut(reason, "\n")
	fmt.Fprintf(o.Stderr, "testimpact run: falling back to full (%s)\n", reason)
	o.NoCache = true
	o.Verdicts = runner.VerdictOptions{Explicit: true}
	return s.run(ctx, o, patterns)
}

func (s *runSummary) run(ctx context.Context, o runner.Options, patterns []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.EffectiveMode = "full"
	r, err := runner.Run(ctx, o, patterns)
	if r.EffectiveMode == "" {
		return err
	}
	runner.Report(o, r)
	s.EffectiveMode = r.EffectiveMode
	s.FallbackReason = cmp.Or(s.FallbackReason, indexfmt.RedactGoFlags(r.FallbackReason))
	s.Preflight, s.Complete = r.Manifest.Preflight, r.Manifest.Completed
	for _, name := range r.Manifest.OmittedPackages {
		s.OmittedPackages = append(s.OmittedPackages, omission{name, r.Manifest.OmissionReasons[name]})
	}
	s.OmittedCount = len(s.OmittedPackages)
	if o.Plan != nil && r.EffectiveMode != "full" {
		s.Indexed, s.Added = o.Plan.IndexedTotalTests, o.Plan.AddedTotalTests
	}
	s.Selected, s.Spot = r.Selected, r.Spot
	s.Passed, s.Failed, s.Skipped, s.Flaky, s.Cached = r.Passed, r.Failed, r.Skipped, r.Flaky, r.CachedHits
	s.Contradictions, s.VerdictContradictions = len(r.Contradictions), len(r.VerdictContradictions)
	s.Failures = append(s.Failures, r.Failures...)
	s.OK = r.OK && len(s.Failures) == 0
	fmt.Fprintf(o.Stdout, "testimpact run[%s]: index %s, %d selected tests, %d spot checks\n", s.EffectiveMode, s.IndexAction, s.Selected, s.Spot)
	return err
}

type runCheckout struct {
	work                 *workspace.Workspace
	root, mod, rel, path string
	cfg                  *config.Config
	id                   indexfmt.BuildIdentity
}

func (r runCheckout) cachePath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	symbol := indexfmt.CurrentSymbolKeyVersion
	if r.work != nil {
		symbol = workspace.SymbolVersion
	}
	for _, field := range []string{"testimpact-run-v1", r.work.Scope(), r.work.Key(), r.root, r.path, r.rel, r.id.Digest(), r.cfg.IndexDigest(r.path), r.work.CoverPkg(), "count",
		strconv.Itoa(defaultMaxCohortTests), strconv.Itoa(indexfmt.SchemaVersion),
		strconv.Itoa(symbol), strconv.Itoa(indexfmt.CurrentAnalysisVersion),
		strconv.Itoa(indexfmt.CurrentCapabilityRulesVersion), strconv.Itoa(indexfmt.CurrentGraphSnapshotVersion),
	} {
		fmt.Fprintf(h, "%d:%s", len(field), field)
	}
	return filepath.Join(dir, "ggstaxx-testimpact", fmt.Sprintf("%x", h.Sum(nil)), "index.json.gz"), nil
}

func (r runCheckout) matches(idx *Index) bool {
	return idx != nil && r.work.Matches(idx.Scope, idx.WorkFileRel, idx.WorkspaceModules) && idx.ModulePath == r.path && idx.ModuleRel == r.rel && idx.BuildIdentity == r.id && idx.ConfigDigest == r.cfg.IndexDigest(r.path)
}

func (r runCheckout) index(ctx context.Context, p planOptions, o runner.Options, refresh bool) (*Index, string, error) {
	path := p.indexPath
	if path == "" {
		var err error
		path, err = r.cachePath()
		if err != nil {
			return nil, "fallback", err
		}
	}
	read := func() (*Index, error) {
		idx, err := indexfmt.ReadIndex(path)
		if err != nil {
			return nil, err
		}
		if !r.matches(idx) {
			return nil, errors.New("index identity mismatch")
		}
		if err := checkRunInventory(idx); err != nil {
			return nil, err
		}
		_, err = indexStaleness(ctx, r.root, idx.BaseCommit, p.baseRef, p.maxStaleCommits)
		return idx, err
	}
	names := repoRelFiles(r.root, path)
	if err := worktree.CheckPlanInputs(ctx, r.root, r.cfg, r.path, names); err != nil {
		return nil, "fallback", err
	}
	idx, err := read()
	if err == nil {
		return idx, "reused", nil
	}
	if p.indexPath != "" && !refresh || p.baseRef != p.headRef {
		return nil, "fallback", err
	}
	// In-repository overrides must not overwrite source files. Keep their
	// coordination file outside the checkout so it cannot become a plan input.
	lockTarget := path
	if len(names) > 0 {
		if err := worktree.CheckArtifact(ctx, r.root, names[0]); err != nil {
			return nil, "fallback", err
		}
		lockTarget, err = refreshLockTarget(ctx, r.root, names[0])
		if err != nil {
			return nil, "fallback", err
		}
	}
	action := "reused"
	err = cachelock.WithLockTimeout(ctx, lockTarget, 10*time.Minute, func() error {
		prev, err := read()
		if err == nil {
			idx = prev
			return nil
		}
		if err := requireCleanCheckout(ctx, r.root, path); err != nil {
			return err
		}
		// Resolve embeds and other package inputs in the live tree before
		// collecting coverage in the isolated checkout.
		if _, _, err := captureGraph(ctx, o.Stderr, r.root, r.mod, r.path, r.rel, p.headRef, p.tags, r.cfg, names); err != nil {
			return err
		}
		if head, err := resolveRunRef(ctx, "HEAD"); err != nil || head != p.headRef {
			return errors.New("HEAD changed before indexing")
		}
		dir, cleanup, err := checkoutWorktree(ctx, r.root, p.headRef, "testimpact-run-")
		if err != nil {
			return err
		}
		defer cleanup()
		dir, err = filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		opts := indexOptions{diagnostics: o.Stderr, jobs: o.Jobs, timeout: o.Timeout, tags: p.tags, shard: "all", maxReuseGen: 20, coverPkg: "./...", noBaseGraph: p.noBaseGraph}
		if prev != nil {
			if _, ok := ancestorCommitDistance(ctx, r.root, prev.BaseCommit, p.baseRef); ok {
				opts.prevPath = path
			}
		}
		mod := joinModDir(dir, r.rel)
		idx = new(Index)
		fmt.Fprintf(o.Stderr, "testimpact run: collecting coverage at %s\n", shortSHA(p.headRef))
		base, err := r.work.Rebase(ctx, dir)
		if err != nil {
			return err
		}
		defer base.Close()
		if err := buildIndexAt(workspace.With(ctx, base), opts, []string{"./..."}, dir, mod, r.rel, mod, r.cfg, idx); err != nil {
			return err
		}
		if err := checkRunInventory(idx); err != nil {
			return err
		}
		if !r.matches(idx) || idx.BaseCommit != p.headRef {
			return errors.New("isolated checkout identity mismatch")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := indexfmt.WriteIndex(path, idx); err != nil {
			return err
		}
		action = "refreshed"
		return nil
	})
	if err != nil {
		return nil, "fallback", err
	}
	return idx, action, nil
}

func checkRunInventory(idx *Index) error {
	for i, pkg := range idx.Packages {
		if len(idx.PkgAllTests[strconv.Itoa(i)]) == 0 {
			return fmt.Errorf("index package %s reported no tests, verifying with full execution", pkg)
		}
	}
	return nil
}

// cachelock appends .lock. All users of this checkout must agree on its path.
func refreshLockTarget(ctx context.Context, root, name string) (string, error) {
	dir, err := gitOutput(ctx, root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	target := filepath.Join(root, filepath.FromSlash(name))
	return filepath.Join(dir, "ggstaxx-locks", fmt.Sprintf("%x", sha256.Sum256([]byte(target)))), nil
}
