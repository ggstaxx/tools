// Package runner builds, schedules and executes Go test binaries.
package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/verdict"
	"github.com/ggstaxx/tools/internal/workspace"
	"github.com/ggstaxx/tools/internal/worktree"
)

// Options describes one invocation. PlanPath is used only for diagnostics.
// Set HasPlan even if loading the plan failed.
type Options struct {
	Workspace      *bool
	work           *workspace.Workspace
	Stdout, Stderr io.Writer
	// Env is the child environment. Nil preserves inherited command defaults.
	Env         []string
	Plan        *planfmt.Plan
	HasPlan     bool
	PlanLoadErr error
	MaxDepth    int
	MaxDepthSet bool // distinguishes explicit zero from unlimited for existing callers

	Verdicts       VerdictOptions
	useVerdicts    bool
	filterHasTail  bool
	identity       indexfmt.BuildIdentity
	Jobs           int
	BuildJobs      int
	Part           time.Duration
	PartSet        bool
	Race           bool
	Short          bool
	Count          int
	Tags           string
	Run            string
	Timeout        time.Duration
	Slowest        int
	Summary        string
	Title          string
	PlanPath       string
	EventsPath     string
	JunitPath      string
	CachePath      string
	NoCache        bool
	Failed         bool
	Subtests       bool
	ConfigPath     string
	NoConfig       bool
	NoSplit        string
	StrictWait     bool
	StrictWaitSet  bool
	Retry          int
	RetrySet       bool
	FailFast       bool
	GhaAnnotations bool
}

type FlakyRecord struct {
	Package string
	Test    string
}

type RunResult struct {
	Passed, Failed, Skipped, Flaky int
	Selected, Spot                 int
	Failures                       []planfmt.TestEvent
	EffectiveMode, FallbackReason  string
	CachedHits                     int
	Events                         []planfmt.TestEvent
	Manifest                       planfmt.RunManifest
	Slowest, SubtestSlowest        []TimingRow
	verdictSummary                 string
	VerdictContradictions          []planfmt.TestEvent
	OK                             bool
	Packages                       int
	Parts                          int
	Elapsed                        time.Duration
	Built                          time.Duration
	FailedPkgs                     []string
	FlakyTests                     []FlakyRecord
	Contradictions                 []planfmt.TestEvent

	modPrefix string
}

func (o Options) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = o.Env
	if name == "go" {
		if o.work != nil {
			cmd.Dir = o.work.Root
		}
		o.work.Configure(cmd)
	}
	return cmd
}

func (o Options) goFlags() string {
	const key = "GOFLAGS"
	if o.Env == nil {
		return os.Getenv(key)
	}
	return lookupEnv(o.Env, key, runtime.GOOS == "windows")
}

func (o Options) verdictCacheDisabled() bool {
	const key = "GGSTAXX_NO_VERDICT_CACHE"
	if o.Env == nil {
		return os.Getenv(key) == "1"
	}
	return lookupEnv(o.Env, key, runtime.GOOS == "windows") == "1"
}

func lookupEnv(env []string, key string, caseInsensitive bool) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && (name == key || caseInsensitive && strings.EqualFold(name, key)) {
			return value
		}
	}
	return ""
}

// indexfmt and verdict currently inspect the ambient toolchain. Do not
// authorize a selective run or cache access under a different build.
func (o Options) buildIdentity(ctx context.Context, root string) (indexfmt.BuildIdentity, error) {
	if o.Env != nil {
		read := func(opts Options) (map[string]string, error) {
			cmd := opts.command(ctx, "go", "env", "-json")
			cmd.Dir = root
			data, err := cmd.Output()
			if err != nil {
				return nil, err
			}
			var env map[string]string
			if err := json.Unmarshal(data, &env); err != nil {
				return nil, err
			}
			// Contains a different temporary go-build directory on every query.
			delete(env, "GOGCCFLAGS")
			return env, nil
		}
		inherited, err := read(Options{work: o.work})
		if err != nil {
			return indexfmt.BuildIdentity{}, err
		}
		actual, err := read(o)
		if err != nil || !maps.Equal(inherited, actual) {
			return indexfmt.BuildIdentity{}, errors.New("injected Go environment differs from build identity")
		}
	}
	return indexfmt.CurrentBuildIdentity(ctx, root, o.Tags, o.work.Env(o.Env))
}

func (o *Options) normalize() {
	o.Jobs = max(o.Jobs, 1)
	if o.BuildJobs <= 0 {
		o.BuildJobs = min(o.Jobs, 8)
	}
	o.BuildJobs = max(o.BuildJobs, 1)
	o.Part = max(o.Part, time.Millisecond)
	o.Count = max(o.Count, 1)
	o.Slowest = max(o.Slowest, 0)
	o.Retry = max(o.Retry, 0)
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (w lockedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(data)
}

func (o *Options) writers() {
	var mu sync.Mutex
	for _, w := range []*io.Writer{&o.Stdout, &o.Stderr} {
		if *w == nil {
			*w = io.Discard
		} else {
			*w = lockedWriter{&mu, *w}
		}
	}
}

// Run executes the requested packages. Report renders the final summary separately.
func Run(ctx context.Context, o Options, patterns []string) (RunResult, error) {
	original := o
	o.writers()
	o.HasPlan = o.HasPlan || o.Plan != nil || o.PlanLoadErr != nil

	if o.Subtests && (!o.Failed || o.Run != "") {
		return RunResult{}, errors.New("-subtests requires -failed and cannot be combined with -run")
	}
	if o.Failed && (o.NoCache || o.HasPlan) {
		return RunResult{}, errors.New("-failed cannot be combined with -no-cache or -plan")
	}
	filter, err := ParseRunFilter(o.Run)
	if err != nil {
		return RunResult{}, err
	}
	o.filterHasTail = filter.hasTail
	repoRoot, modRoot := o.discoverRoots(ctx)
	cfg, err := config.LoadForScope(o.ConfigPath, repoRoot, o.NoConfig, o.Workspace, modRoot)
	if err != nil {
		return RunResult{}, err
	}
	o.work, err = cfg.OpenWorkspace(ctx, repoRoot, o.Workspace)
	if err != nil {
		return RunResult{}, err
	}
	defer o.work.Close()
	ctx = workspace.With(ctx, o.work)
	plan := o.Plan
	var fallback string
	if o.HasPlan {
		if o.PlanLoadErr == nil {
			o.PlanLoadErr = planfmt.ValidatePlan(plan)
			if o.PlanLoadErr == nil && o.work == nil && plan.Scope == workspace.Multi {
				return RunResult{}, errors.New("workspace plan requires -workspace")
			}
			if o.PlanLoadErr == nil && !o.work.Matches(plan.Scope, plan.WorkFileRel, plan.WorkspaceModules) {
				o.PlanLoadErr = errors.New("workspace scope mismatch")
			}
		}
		if o.PlanLoadErr != nil {
			fallback = o.PlanLoadErr.Error()
			fmt.Fprintf(o.Stderr, "testfast: invalid plan %s (%v); failing open to full run\n", o.PlanPath, o.PlanLoadErr)
			plan = nil
		}
	}
	if o.work != nil {
		if o.Env != nil {
			if err := o.work.CheckGoFlags(ctx, o.Env); err != nil {
				return RunResult{}, err
			}
		}
		modRoot = o.work.Root
		v := o.Verdicts
		enabled, _ := cfg.VerdictCache()
		if enabled || v.Enabled || v.Explicit || v.Disable || v.Dir != "" || v.In != "" || v.Out != "" || v.Check == "trust" || v.Check == "spot" {
			fmt.Fprintln(o.Stderr, "testfast: verdict cache and traces disabled in workspace mode")
		}
	}
	// Probes must neither import nor publish portable verdicts.
	var vr *verdictRun
	depthLimited := o.MaxDepth > 0 || o.MaxDepthSet && o.MaxDepth == 0
	if depthLimited && o.Plan != nil && o.Plan.Mode == "shadow" {
		return RunResult{}, errors.New("-depth cannot be combined with -mode shadow")
	}
	if o.work == nil && !o.Subtests && !depthLimited {
		o.Verdicts.Disable = o.Verdicts.Disable || o.verdictCacheDisabled()
		if o.Verdicts.Check == "" {
			o.Verdicts.Check = "shadow"
		}
		vr, err = o.Verdicts.start(cfg, modRoot)
		if err != nil {
			return RunResult{}, err
		}
	}
	if !o.PartSet {
		if d, ok := cfg.PartDuration(); ok {
			o.Part = d
		}
	}
	if !o.StrictWaitSet {
		if sw, ok := cfg.StrictWait(); ok {
			o.StrictWait = sw
		}
	}
	if !o.RetrySet {
		if r, ok := cfg.RetryCount(); ok {
			o.Retry = r
		}
	}
	var noSplitRe *regexp.Regexp
	if o.NoSplit != "" {
		re, err := regexp.Compile(o.NoSplit)
		if err != nil {
			return RunResult{}, fmt.Errorf("invalid -no-split regexp: %w", err)
		}
		noSplitRe = re
	}

	began := time.Now()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	pkgs, err := list(ctx, o, patterns)
	if err != nil {
		return RunResult{}, err
	}
	modPrefix := o.modulePath(ctx)
	dir, err := os.MkdirTemp("", "testfast-")
	if err != nil {
		return RunResult{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	binExt := ".test"
	if runtime.GOOS == "windows" {
		binExt = ".test.exe"
	}
	for i, p := range pkgs {
		p.bin = filepath.Join(dir, fmt.Sprintf("pkg_%04d%s", i, binExt))
	}

	if vr != nil || plan.Selective() || !o.NoCache || o.EventsPath != "" {
		o.identity, err = o.buildIdentity(ctx, modRoot)
		if err != nil {
			if o.Failed {
				return RunResult{}, err
			}
			fmt.Fprintln(o.Stderr, "testfast: cannot identify build, disabling cache:", err)
			o.NoCache = true
		}
	}
	if plan.Selective() {
		if reason := o.planMismatch(ctx, repoRoot, modRoot, modPrefix, cfg, plan); reason != "" {
			fallback = reason
			fmt.Fprintf(o.Stderr, "testfast: cannot use plan %s (%s); failing open to full run\n", o.PlanPath, reason)
			plan = nil
		}
	}
	if o.HasPlan && plan == nil {
		o.NoCache = true
	}
	if vr != nil {
		vr.stderr = o.Stderr
		vr.identity, vr.module = o.identity, modPrefix
		o.useVerdicts = o.Timeout == verdict.DefaultTestTimeout && !o.Short && !o.Race && o.Count == 1 && !o.Failed && !filter.hasTail &&
			(!o.HasPlan || plan != nil && plan.Mode == "impact") &&
			o.identity.GOOS != "" && !o.identity.HasUnsafeGoFlags() && o.uninstrumentedBuild(ctx, modRoot)
	}
	// Verify the requested count before normalization clamps it to one.
	o.normalize()
	manifest := planfmt.RunManifest{SchemaVersion: planfmt.SchemaVersion, PlanMode: "full", Count: o.Count, Filtered: o.Run != "" || o.Failed, DiscoveredInventory: make(map[string][]string)}
	if plan != nil {
		manifest.PlanMode, manifest.PlanDigest = plan.Mode, plan.PlanDigest
	}
	manifest.Bind(o.work)
	if o.identity.GOOS != "" {
		manifest.BuildIdentityDigest = o.identity.Digest()
	}
	manifest.Incompatible = o.Short || o.Race || o.identity.HasUnsafeGoFlags() || manifest.BuildIdentityDigest == ""
	if plan != nil && (plan.Mode == "shadow" || plan.Selective()) {
		digest, reason := o.checkoutIdentity(ctx, repoRoot, plan)
		if reason != "" && plan.Selective() {
			// Discovery predates the second snapshot. Start over so newly added
			// packages and changed configuration participate in the full run.
			fmt.Fprintf(o.Stderr, "testfast: cannot use plan %s (%s); failing open to full run\n", o.PlanPath, reason)
			original.Plan, original.HasPlan, original.PlanPath = nil, false, ""
			original.NoCache = true
			original.Verdicts = VerdictOptions{Explicit: true}
			result, err := Run(ctx, original, patterns)
			result.FallbackReason = reason
			return result, err
		}
		manifest.CheckoutDigest = digest
		manifest.Incompatible = manifest.Incompatible || reason != "" || manifest.BuildIdentityDigest != plan.BuildIdentityDigest
	} else if head, err := o.command(ctx, "git", "rev-parse", "HEAD").Output(); err == nil {
		manifest.CheckoutDigest = strings.TrimSpace(string(head))
	}
	hasImpactPlan := plan.Selective()
	if depthLimited {
		if !hasImpactPlan {
			fmt.Fprintln(o.Stderr, "testimpact run: ignoring -depth for full run")
		} else {
			manifest.Preflight = true
			manifest.OmissionReasons = map[string]string{}
			pkgs = slices.DeleteFunc(pkgs, func(p *pkg) bool {
				d := plan.Packages[p.ImportPath].Depth
				if d == nil || *d <= o.MaxDepth {
					return false
				}
				manifest.OmittedPackages = append(manifest.OmittedPackages, p.ImportPath)
				manifest.OmissionReasons[p.ImportPath] = fmt.Sprintf("depth %d exceeds %d", *d, o.MaxDepth)
				return true
			})
			slices.Sort(manifest.OmittedPackages)
			fmt.Fprintf(o.Stdout, "Preflight: complete=false, omitted %d packages\n", len(manifest.OmittedPackages))
			for _, name := range manifest.OmittedPackages {
				fmt.Fprintf(o.Stdout, "  %s (%s)\n", name, manifest.OmissionReasons[name])
			}
		}
	}

	var took timingCache
	var timingPath, failurePath string
	if !o.NoCache {
		failurePath, err = failuresPath(o.CachePath, modPrefix, repoRoot)
		var store FailureStore
		if err == nil {
			store, err = readFailures(ctx, failurePath, o.Failed)
		}
		if err != nil {
			if o.Failed {
				return RunResult{}, fmt.Errorf("-failed: reading failure store: %w", err)
			}
			fmt.Fprintln(o.Stderr, "testfast: failure store disabled:", err)
			failurePath = ""
		} else {
			pkgs = store.selectPackages(pkgs, o)
		}
		timingPath, err = resolveTimesPath(o.CachePath, modPrefix)
		if err == nil {
			took, err = readTimes(ctx, timingPath)
		}
		if err != nil {
			fmt.Fprintln(o.Stderr, "testfast: timing cache disabled:", err)
			timingPath = ""
		}
	}

	orderedPkgs := orderedPackages(pkgs, took, o)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	q := newPartQueue()
	stopWake := context.AfterFunc(runCtx, q.Wake)
	defer stopWake()

	var runErr error
	ok := true
	failedSet := map[string]struct{}{}
	flakySet := map[FlakyRecord]struct{}{}
	var allEvents, contradictions, verdictContradictions []planfmt.TestEvent
	var passes []verdict.PassRow
	var hits, cached, recorded int
	results := map[string]map[string]time.Duration{}
	var totalParts atomic.Int64
	var mu sync.Mutex

	triggerFailFast := func() {
		if o.FailFast {
			cancelRun()
		}
	}

	// Start execution workers immediately so parts run as soon as each package builds.
	var execWg sync.WaitGroup
	for range o.Jobs {
		execWg.Go(func() {
			for {
				p, popped := q.Pop(runCtx)
				if !popped {
					return
				}
				obs, events, out, flakies, execErr := executePartWithRetry(runCtx, p, o)
				if p.probe {
					if err := p.verifySubtests(events, o.Count); err != nil {
						execErr = errors.Join(execErr, err)
						events = append(events, planfmt.TestEvent{Package: p.ImportPath, Status: "no_event", Detail: err.Error()})
					}
				}
				if ctx.Err() != nil {
					return
				}
				if runCtx.Err() != nil && o.FailFast && execErr != nil && (p.match == nil || errors.Is(execErr, context.Canceled)) {
					return
				}
				mu.Lock()
				if m := p.match; m != nil {
					if m.probe.Hit {
						hits++
					}
					if m.probe.Skip {
						cached += len(p.tests)
					}
					if m.pass != nil {
						recorded++
						if vr.Out != "" {
							passes = append(passes, *m.pass)
						}
					}
				}
				for i := range events {
					ev := &events[i]
					// Widening a plan can remove the spot designation without
					// removing the subtest filter. Preserve both facts independently.
					ev.Partial = p.probe || ev.Test != "" && ev.Test == ev.Parent && p.partial[ev.Test]
					if ev.Partial && ev.SpotCheck && ev.Status == "pass" {
						ev.Status = "skip"
						ev.Detail = "unverified (partial spot check)"
					}
				}
				for _, ev := range events {
					if ev.VerdictContradiction {
						verdictContradictions = append(verdictContradictions, ev)
						fmt.Fprintf(o.Stdout, "VERDICT CONTRADICTION: %s %s (%s)\n", ev.Package, cmp.Or(ev.Test, strings.Join(p.tests, ",")), ev.Status)
					} else if ev.Contradiction && ev.Test == ev.Parent {
						contradictions = append(contradictions, ev)
						fmt.Fprintf(o.Stdout, "SOUNDNESS CONTRADICTION (possible TIA miss): %s %s\n", ev.Package, ev.Test)
						fmt.Fprintln(o.Stdout, "  This test was skipped by the TIA plan but failed during spot check.")
						fmt.Fprintln(o.Stdout, "  Check for unconfigured deps.assets, deps.binaries, tests.uncertain, or external state.")
					}
					if ev.SpotCheck && ev.Status == "skip" {
						fmt.Fprintf(o.Stdout, "SPOT unverified (skipped): %s %s\n", ev.Package, ev.Test)
					}
				}
				if execErr != nil {
					ok = false
					failedSet[p.ImportPath] = struct{}{}
					fmt.Fprintf(o.Stdout, "%s\nFAIL\t%s: %v\n", out, p.ImportPath, execErr)
					if o.GhaAnnotations {
						o.emitFailureAnnotations(repoRoot, p.pkg, events, execErr)
					}
					triggerFailFast()
				}
				for _, fl := range flakies {
					flakySet[fl] = struct{}{}
					if o.GhaAnnotations {
						title := "FLAKY"
						if p.spotSet[fl.Test] {
							title = "SPOT FLAKY"
						}
						o.emitGHAAnnotation("warning", "", 0, fmt.Sprintf("%s %s %s", title, fl.Package, fl.Test), "passed after retry")
					}
				}
				allEvents = append(allEvents, events...)
				p.pkg.collect(obs)
				mu.Unlock()
			}
		})
	}

	// Stream package builds into the priority queue.
	eachCtx(runCtx, o.BuildJobs, orderedPkgs, func(p *pkg) {
		if runCtx.Err() != nil {
			return
		}
		var pp planfmt.PackagePlan
		if hasImpactPlan {
			pp = plan.Packages[p.ImportPath]
		}
		cliSingle := noSplitRe != nil && noSplitRe.MatchString(p.ImportPath)
		widenHelpers := cliSingle && pp.HelperNarrowed
		buildOnly := !widenHelpers && hasImpactPlan && pp.Mode == "build_only" && len(pp.SpotTests) == 0
		var matches []*verdictMatch
		if !widenHelpers && o.useVerdicts && (!hasImpactPlan || pp.Mode == "select" && len(pp.SpotTests) == 0) {
			matches = vr.beforeBuild(runCtx, p.ImportPath)
		}
		if err := p.build(runCtx, o, buildOnly); err != nil {
			if ctx.Err() != nil || (o.FailFast && runCtx.Err() != nil) {
				return
			}
			mu.Lock()
			ok = false
			failedSet[p.ImportPath] = struct{}{}
			p.wildcard = true
			allEvents = append(allEvents, planfmt.TestEvent{
				Package: p.ImportPath,
				Status:  "build_fail",
				Partial: p.probe,
				Detail:  err.Error(),
			})
			fmt.Fprintf(o.Stdout, "FAIL\t%s [build failed]\n%v\n", p.ImportPath, err)
			if o.GhaAnnotations {
				o.emitGHAAnnotation("error", "", 0, "Build failed: "+p.ImportPath, err.Error())
			}
			triggerFailFast()
			mu.Unlock()
			return
		}
		p.discovered = slices.Clone(p.tests)
		selection := planfmt.ApplyPackagePlanV4(plan, p.ImportPath, p.tests)
		if widenHelpers {
			selection = planfmt.PlanSelection{Mode: "all", Impacted: p.tests}
		}
		if selection.Warning != "" {
			mu.Lock()
			fmt.Fprintf(o.Stderr, "testfast: %s\n", selection.Warning)
			mu.Unlock()
		}
		if o.Failed {
			mu.Lock()
			selection.Impacted, selection.Filtered = p.selectFailed(o.Stderr)
			if p.probe && len(p.removed) > 0 {
				detail := "unverified: removed test targets: " + strings.Join(p.removedProbeTargets(), ", ")
				ok = false
				failedSet[p.ImportPath] = struct{}{}
				allEvents = append(allEvents, planfmt.TestEvent{Package: p.ImportPath, Status: "no_event", Partial: true, Detail: detail})
				fmt.Fprintf(o.Stdout, "FAIL\t%s: %s\n", p.ImportPath, detail)
				triggerFailFast()
			}
			mu.Unlock()
		}
		p.restricted = selection.Filtered || o.Failed
		selection.Impacted = filter.selectNames(p, selection.Impacted)
		selection.Spot = filter.selectNames(p, selection.Spot)
		p.planMode = selection.Mode
		p.tests = slices.Concat(selection.Impacted, selection.Spot)
		p.filtered = selection.Filtered || o.Run != ""
		if p.probe {
			for _, name := range p.tests {
				p.partial[name] = true
			}
			// Even wildcard selections must render any known leaf filters.
			p.filtered = len(p.tests) > 0
		}
		if len(selection.Spot) > 0 {
			p.spotSet = make(map[string]bool, len(selection.Spot))
			for _, test := range selection.Spot {
				p.spotSet[test] = true
			}
		}

		if p.planMode == "build_only" {
			return
		}
		keepSingle := cliSingle || cfg.IsNoSplitPackage(p.ImportPath, modPrefix)
		if keepSingle {
			if err := p.prepareSingle(o); err != nil {
				mu.Lock()
				runErr = errors.Join(runErr, err)
				ok = false
				triggerFailFast()
				mu.Unlock()
				return
			}
		}
		if hasImpactPlan && p.planMode != "select" {
			matches = nil
		}
		times := took[p.key(o)]
		pkgParts, remaining := p.verdictParts(matches, times, keepSingle)
		if len(pkgParts) == 0 {
			pkgParts = p.schedule(times, o.Part, keepSingle)
		} else if len(remaining) > 0 {
			pkgParts = append(pkgParts, p.scheduleNames(remaining, times, o.Part, true)...)
		}
		for _, item := range pkgParts {
			if !item.allTests && runArgBytes(item.runRegexp()) > planfmt.MaxRunArgBytes {
				mu.Lock()
				runErr = errors.Join(runErr, fmt.Errorf("%s: -run exceeds %d bytes", p.ImportPath, planfmt.MaxRunArgBytes))
				ok = false
				triggerFailFast()
				mu.Unlock()
				return
			}
		}
		if o.FailFast && plan != nil {
			pp := plan.Packages[p.ImportPath]
			if pp.Mode != "build_only" {
				prioritizeDirect(pkgParts, pp.Depth)
			}
		}
		if len(pkgParts) > 0 {
			totalParts.Add(int64(len(pkgParts)))
			q.Push(pkgParts...)
		}
	})
	built := time.Since(began)
	q.Close()
	execWg.Wait()

	manifest.Completed = !manifest.Preflight && !o.Subtests && runCtx.Err() == nil && runErr == nil
	for _, p := range pkgs {
		manifest.DiscoveredInventory[p.ImportPath] = p.discovered
	}
	if plan != nil {
		for name := range plan.Packages {
			if _, built := manifest.DiscoveredInventory[name]; !built {
				// Package patterns omitted a target. Never attest to an empty inventory.
				manifest.DiscoveredInventory[name] = nil
				manifest.Completed = false
			}
		}
	}
	manifest.Status = "run_manifest"
	manifest.SchemaVersion = planfmt.SchemaVersion
	manifest.EventCount = len(allEvents)
	manifest.CachedCount = cached
	if o.EventsPath != "" {
		if err := planfmt.WriteEventsJSONLWithManifest(o.EventsPath, allEvents, manifest); err != nil {
			ok = false
			runErr = errors.Join(runErr, fmt.Errorf("writing events: %w", err))
		}
	}
	if ctx.Err() != nil {
		return RunResult{}, ctx.Err()
	}
	if vr != nil && vr.Out != "" {
		if err := verdict.SavePortable(vr.Out, vr.In, passes); err != nil {
			ok = false
			runErr = errors.Join(runErr, fmt.Errorf("writing -verdicts-out: %w", err))
		}
	}
	for _, p := range pkgs {
		if len(p.setups) > 0 {
			p.samples[planfmt.SetupTimingKey] = timingSample{Duration: medianSetup(p.setups)}
		}
		if len(p.samples) > 0 {
			times := map[string]time.Duration{}
			for name, s := range p.samples {
				times[name] = s.Duration
			}
			results[p.key(o)] = times
		}
	}
	if failurePath != "" {
		if err := writeFailures(ctx, failurePath, pkgs, o); err != nil {
			if o.Failed {
				return RunResult{}, fmt.Errorf("-failed: saving failure store: %w", err)
			}
			fmt.Fprintln(o.Stderr, "testfast: failure store not saved:", err)
		}
	}
	if !o.Subtests && timingPath != "" {
		if err := writeTimes(ctx, timingPath, took, pkgs, o); err != nil {
			fmt.Fprintln(o.Stderr, "testfast: timing cache not saved:", err)
		}
	}

	failedPkgs := slices.Sorted(maps.Keys(failedSet))
	flakyTests := make([]FlakyRecord, 0, len(flakySet))
	for fl := range flakySet {
		flakyTests = append(flakyTests, fl)
	}
	slices.SortFunc(flakyTests, func(a, b FlakyRecord) int {
		return cmp.Or(strings.Compare(a.Package, b.Package), strings.Compare(a.Test, b.Test))
	})

	stats := RunResult{
		EffectiveMode:  "full",
		FallbackReason: fallback,
		Events:         allEvents,
		Manifest:       manifest,
		CachedHits:     cached,
		SubtestSlowest: slowestSubtests(allEvents, o.Slowest),
		Slowest:        slowestRows(results, o.Slowest),
		OK:             ok,
		Packages:       len(pkgs),
		Parts:          int(totalParts.Load()),
		Elapsed:        time.Since(began),
		Built:          built,
		FailedPkgs:     failedPkgs,
		FlakyTests:     flakyTests,
		Contradictions: contradictions,

		modPrefix: modPrefix,
	}
	if vr != nil {
		stats.verdictSummary = fmt.Sprintf("Verdict cache: %d cohort hits, %d cached tests, %d recorded passes", hits, cached, recorded)
		stats.VerdictContradictions = verdictContradictions
	}
	if plan != nil {
		stats.EffectiveMode = plan.Mode
		stats.FallbackReason = plan.FallbackReason
	}
	for _, p := range pkgs {
		stats.Selected += len(p.tests) - len(p.spotSet)
		stats.Spot += len(p.spotSet)
	}
	stats.summarizeEvents(o.goFlags())
	return stats, runErr
}

// Report writes the human summary and optional reports for a completed run.
func Report(o Options, stats RunResult) {
	o.writers()
	if o.JunitPath != "" {
		if err := planfmt.WriteJUnitXML(o.JunitPath, stats.Events); err != nil {
			fmt.Fprintln(o.Stderr, "testfast: writing junit xml:", err)
		}
	}
	if stats.verdictSummary != "" {
		fmt.Fprintln(o.Stdout, stats.verdictSummary)
	}
	report(o, stats.Slowest)
	if len(stats.SubtestSlowest) > 0 {
		fmt.Fprintln(o.Stdout, "Slowest subtests:")
		report(o, stats.SubtestSlowest)
	}
	if o.Subtests && stats.OK && stats.Parts > 0 {
		fmt.Fprintln(o.Stdout, "Partial probe: FailureStore was NOT cleared. Run testfast -failed to verify full top-level tests.")
	}
	for _, fl := range stats.FlakyTests {
		fmt.Fprintf(o.Stdout, "FLAKY\t%s %s (passed on retry)\n", fl.Package, fl.Test)
	}
	verdict := "ok"
	if !stats.OK {
		verdict = "FAIL"
	}
	fmt.Fprintf(o.Stdout, "%s\t%d packages in %d parts, %.1fs (%.1fs build wall)\n", verdict, stats.Packages, stats.Parts, stats.Elapsed.Seconds(), stats.Built.Seconds())
	if o.Summary != "" {
		if err := appendSummary(o.Summary, o, stats); err != nil {
			fmt.Fprintln(o.Stderr, "testfast: writing summary:", err)
		}
	}

}

// planMismatch runs before any package can skip discovery or execution.
func (o Options) planMismatch(ctx context.Context, repoRoot, modRoot, modPath string, cfg *config.Config, plan *planfmt.Plan) string {
	if o.Race || o.Short || o.Count != 1 {
		return "selective execution requires -count=1 without -race or -short"
	}
	if _, reason := o.checkoutIdentity(ctx, repoRoot, plan); reason != "" {
		return reason
	}
	if !o.work.Matches(plan.Scope, plan.WorkFileRel, plan.WorkspaceModules) {
		return "workspace scope mismatch"
	}
	if o.work == nil && modPath == "" || plan.ModulePath != modPath {
		return "missing or mismatched module path"
	}
	if plan.ConfigDigest != cfg.PlanDigest(modPath) {
		return "planning configuration changed"
	}
	id := o.identity
	if id.GOOS == "" {
		return "cannot determine build identity"
	}
	if id.HasUnsafeGoFlags() {
		return "unsafe GOFLAGS"
	}
	if plan.BuildIdentityDigest != id.Digest() {
		return "build identity mismatch"
	}
	if plan.PlanDigest != "" && plan.PlanDigest != planfmt.ComputePlanDigest(plan) {
		return "plan digest mismatch"
	}
	if err := o.checkPlanInputs(ctx, repoRoot, modRoot, modPath, cfg, plan.WorktreeExclude); err != nil {
		return fmt.Sprintf("check plan inputs: %v", err)
	}
	return ""
}

// Resolve patterns again at execution time. Newly ignored matches and
// excluded outputs are invisible to both status and the worktree digest.
func (o Options) checkPlanInputs(ctx context.Context, root, modRoot, modPath string, cfg *config.Config, outputs []string) error {
	root, err := worktree.CheckoutRoot(root)
	if err != nil {
		return err
	}
	packages := o.work.Patterns([]string{"./..."})
	for _, bc := range cfg.BinaryConsumers() {
		bin := config.ResolvePkgSpec(modPath, bc.Binary)
		rel := strings.TrimPrefix(strings.TrimPrefix(bin, modPath), "/")
		if o.work != nil {
			rel = o.work.Dir(bin)
			if rel == "" {
				return fmt.Errorf("binary %q outside workspace", bin)
			}
		}
		if _, err := os.Stat(filepath.Join(modRoot, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			packages = append(packages, bin)
		}
	}
	args := append([]string{"list", "-test", "-deps", "-json=Dir,Standard," + worktree.InputFields}, o.build()...)
	var files []string
	for _, batch := range indexfmt.GoListBatches(packages) {
		cmd := o.command(ctx, "go", append(args, batch...)...)
		cmd.Dir = modRoot
		out, err := indexfmt.GoOutputTo(cmd, o.Stderr)
		if err != nil {
			return err
		}
		for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
			var p struct {
				worktree.Inputs
				Dir      string
				Standard bool
			}
			if err := dec.Decode(&p); err != nil {
				return err
			}
			if p.Standard {
				continue
			}
			if dir := worktree.ResolvedRel(root, p.Dir); dir != "" {
				names, err := p.Check(dir, outputs)
				if err != nil {
					return err
				}
				files = append(files, names...)
			}
		}
	}
	return worktree.CheckPlanInputs(ctx, root, cfg, modPath, outputs, files...)
}

func (o Options) checkoutIdentity(ctx context.Context, repoRoot string, plan *planfmt.Plan) (digest, reason string) {
	if !plan.Selective() && plan.Mode != "shadow" {
		return digest, ""
	}
	if plan.HeadCommit == "" {
		return digest, "missing head commit"
	}
	git := func(args ...string) (string, error) {
		cmd := o.command(ctx, "git", args...)
		cmd.Dir = repoRoot
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil {
		return digest, fmt.Sprintf("cannot resolve HEAD: %v", err)
	}
	digest = head
	if head != plan.HeadCommit {
		return digest, fmt.Sprintf("planned for commit %.12s, HEAD is %.12s", plan.HeadCommit, head)
	}
	if plan.WorktreeTree != "" {
		snap, err := worktree.Take(ctx, repoRoot, plan.WorktreeExclude)
		if err != nil {
			return digest, fmt.Sprintf("cannot snapshot the working tree: %v", err)
		}
		defer snap.Close()
		digest = snap.Tree
		if snap.Tree != plan.WorktreeTree {
			return digest, "the working tree changed since the plan was made"
		}
		return digest, ""
	}
	if len(plan.WorktreeExclude) > 0 {
		return digest, "unexpected worktree exclusions"
	}
	if err := worktree.CheckIgnored(ctx, repoRoot); err != nil {
		return digest, err.Error()
	}
	dirty, err := git("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return digest, fmt.Sprintf("cannot check working tree: %v", err)
	}
	if dirty != "" {
		return digest, "dirty working tree, use testimpact plan -worktree to include changes"
	}
	return digest, ""
}

func (o Options) build() []string {
	var args []string
	if o.Race {
		args = append(args, "-race")
	}
	if o.Tags != "" {
		args = append(args, "-tags", o.Tags)
	}
	return args
}

func (o Options) discoverRoots(ctx context.Context) (repoRoot, modRoot string) {
	if out, err := o.command(ctx, "git", "rev-parse", "--show-toplevel").Output(); err == nil {
		repoRoot = strings.TrimSpace(string(out))
	}
	cmd := o.command(ctx, "go", "env", "GOMOD")

	if out, err := cmd.Output(); err == nil {
		if gomod := strings.TrimSpace(string(out)); gomod != "" && gomod != os.DevNull {
			modRoot = filepath.Dir(gomod)
		}
	}
	if modRoot == "" {
		modRoot = repoRoot
	}
	if repoRoot == "" {
		repoRoot = modRoot
	}
	if repoRoot == "" {
		wd, _ := os.Getwd()
		repoRoot, modRoot = wd, wd
	}
	return repoRoot, modRoot
}

func (o Options) modulePath(ctx context.Context) string {
	if o.work != nil {
		return ""
	}
	cmd := o.command(ctx, "go", "list", "-m")

	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

type TimingRow struct {
	Package string
	Test    string
	Took    time.Duration
}

func slowestRows(results map[string]map[string]time.Duration, limit int) []TimingRow {
	if limit <= 0 {
		return nil
	}
	var all []TimingRow
	for k, times := range results {
		pkgName, _, _ := strings.Cut(k, " ")
		for test, d := range times {
			if test == planfmt.SetupTimingKey {
				continue
			}
			all = append(all, TimingRow{Package: pkgName, Test: test, Took: d})
		}
	}
	slices.SortFunc(all, func(a, b TimingRow) int {
		return cmp.Or(cmp.Compare(b.Took, a.Took), strings.Compare(a.Package, b.Package), strings.Compare(a.Test, b.Test))
	})
	return all[:min(limit, len(all))]
}

func slowestSubtests(events []planfmt.TestEvent, limit int) []TimingRow {
	if limit <= 0 {
		return nil
	}
	rows := map[string]map[string]time.Duration{}
	for _, ev := range events {
		if ev.Test == "" || ev.Test == ev.Parent || ev.DurationMs <= 0 || ev.Cached || ev.Unfinished {
			continue
		}
		if rows[ev.Package] == nil {
			rows[ev.Package] = map[string]time.Duration{}
		}
		rows[ev.Package][ev.Test] = max(rows[ev.Package][ev.Test], time.Duration(ev.DurationMs*float64(time.Millisecond)))
	}
	return slowestRows(rows, limit)
}

func report(o Options, rows []TimingRow) {
	for _, r := range rows {
		fmt.Fprintf(o.Stdout, "%7.2fs %s %s\n", r.Took.Seconds(), r.Package, r.Test)
	}
}

func writeSummary(w io.Writer, o Options, s RunResult) error {
	heading := cmp.Or(strings.TrimSpace(o.Title), "Slowest tests")
	verdict := "ok"
	if !s.OK {
		verdict = "FAIL"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "### %s\n\n", heading)
	fmt.Fprintf(&b, "`%s` — %d packages in %d parts, %.1fs (%.1fs building)\n", verdict, s.Packages, s.Parts, s.Elapsed.Seconds(), s.Built.Seconds())
	if s.verdictSummary != "" {
		fmt.Fprintf(&b, "\n%s\n", s.verdictSummary)
	}
	if len(s.VerdictContradictions) > 0 {
		b.WriteString("\n#### VERDICT CONTRADICTION\n\n")
		for _, ev := range s.VerdictContradictions {
			fmt.Fprintf(&b, "- `%s` `%s` (%s)\n", ev.Package, cmp.Or(ev.Test, "(package)"), ev.Status)
		}
	}
	if len(s.FailedPkgs) > 0 {
		b.WriteString("\nFailed packages:\n")
		for _, fp := range s.FailedPkgs {
			fmt.Fprintf(&b, "- `%s`\n", trimModPrefix(fp, s.modPrefix))
		}
	}
	if len(s.Contradictions) > 0 {
		b.WriteString("\n#### Soundness Contradictions\n\n| Package | Test | Status |\n| --- | --- | --- |\n")
		for _, ev := range s.Contradictions {
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` |\n", ev.Package, ev.Test, ev.Status)
		}
	}
	if len(s.FlakyTests) > 0 {
		b.WriteString("\nFlaky tests (passed on retry):\n")
		for _, fl := range s.FlakyTests {
			fmt.Fprintf(&b, "- `%s` `%s`\n", trimModPrefix(fl.Package, s.modPrefix), fl.Test)
		}
	}
	rows := s.Slowest
	if len(rows) > 0 {
		b.WriteString("\n| Seconds | Package | Test |\n")
		b.WriteString("| ---: | --- | --- |\n")
		for _, r := range rows {
			fmt.Fprintf(&b, "| %.2f | `%s` | `%s` |\n", r.Took.Seconds(), trimModPrefix(r.Package, s.modPrefix), r.Test)
		}
	}
	b.WriteString("\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func trimModPrefix(importPath, modPrefix string) string {
	if modPrefix == "" {
		return importPath
	}
	if importPath == modPrefix {
		return "."
	}
	return strings.TrimPrefix(importPath, modPrefix+"/")
}

func appendSummary(path string, o Options, s RunResult) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeSummary(f, o, s)
}

// summarizeEvents counts each settled parent once, even under -count or retry.
// Package diagnostics belong in failures but do not represent additional tests.
func (r *RunResult) summarizeEvents(flags string) {
	redact := func(s string) string { return indexfmt.RedactGoFlagsWithValue(s, flags) }
	type key struct{ pkg, test string }
	const (
		cached = iota
		skip
		pass
		flaky
		failed
	)
	settled := map[key]int{}
	for _, e := range r.Events {
		k := key{e.Package, e.Test}
		var result int
		switch {
		case e.Contradiction || e.VerdictContradiction:
			result = failed
		case e.Cached:
			result = cached
		case e.Status == "pass":
			result = pass
		case e.Status == "skip":
			result = skip
		case e.Status == "flaky":
			result = flaky
		default:
			result = failed
		}
		if result == failed {
			// Do not expose subprocess output, environment or command line arguments.
			r.Failures = append(r.Failures, planfmt.TestEvent{Package: redact(e.Package), Test: redact(e.Test), Status: redact(e.Status), Contradiction: e.Contradiction, VerdictContradiction: e.VerdictContradiction})
		}
		if e.Test != "" && e.Test == e.Parent {
			settled[k] = max(settled[k], result)
		}
	}
	for _, v := range settled {
		switch v {
		case pass:
			r.Passed++
		case skip:
			r.Skipped++
		case flaky:
			r.Flaky++
		case failed:
			r.Failed++
		}
	}
	slices.SortFunc(r.Failures, func(a, b planfmt.TestEvent) int {
		return cmp.Or(strings.Compare(a.Package, b.Package), strings.Compare(a.Test, b.Test), strings.Compare(a.Status, b.Status))
	})
}
