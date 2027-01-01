package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/verdict"
)

type VerdictOptions struct {
	Enabled, Explicit, Disable bool
	Dir, In, Out, Check, Seed  string
	Percent                    int
}

type verdictRun struct {
	stderr io.Writer
	VerdictOptions
	store        verdict.Store
	bundle       *verdict.PortableBundle
	imported     map[string][]verdict.Trace
	cfg          *config.Config
	root, module string
	identity     indexfmt.BuildIdentity
}

func (v VerdictOptions) start(cfg *config.Config, root string) (*verdictRun, error) {
	if !v.Explicit {
		v.Enabled, _ = cfg.VerdictCache()
	}

	if !v.Enabled && !v.Disable && v.In == "" && v.Out == "" {
		return nil, nil
	}
	dir, err := verdict.StoreDir(v.Dir)
	if err != nil {
		return nil, err
	}
	r := &verdictRun{VerdictOptions: v, store: verdict.Store{Root: dir, Mode: verdict.ModeReadWrite}, cfg: cfg, root: root}
	if v.Disable {
		r.store.Mode = verdict.ModeRevokeOnly
	}
	if v.In != "" {
		r.bundle, err = verdict.LoadPortable(v.In)
		if err != nil {
			return nil, fmt.Errorf("loading -verdicts-in: %w", err)
		}
		if v.Out != "" {
			a, err := os.Stat(v.In)
			if err != nil {
				return nil, err
			}
			if b, err := os.Stat(v.Out); err == nil && os.SameFile(a, b) {
				return nil, errors.New("bundle input aliases output")
			}
		}
		r.imported = map[string][]verdict.Trace{}
		for _, row := range r.bundle.Rows {
			r.imported[row.Package] = append(r.imported[row.Package], row.Trace())
		}
	}
	return r, nil
}

type verdictMatch struct {
	run    *verdictRun
	trace  verdict.Trace
	input  verdict.ConeInput
	binary string
	probe  verdict.ProbeResult
	pass   *verdict.PassRow
}

func (r *verdictRun) beforeBuild(ctx context.Context, pkg string) []*verdictMatch {
	traces, err := r.store.PackageTraces(ctx, pkg)
	if err != nil {
		fmt.Fprintf(r.stderr, "testfast: verdict catalog %s: %v\n", pkg, err)
		// Keep independent imports for revocation, without changing the
		// shared run used by other package workers.
		fallback := *r
		fallback.Disable = true
		fallback.store.Mode = verdict.ModeRevokeOnly
		r = &fallback
		traces = nil
	}
	traces = append(traces, r.imported[pkg]...)
	if len(traces) == 0 {
		return nil
	}
	id, cfg := r.identity.Digest(), r.cfg.IndexDigest(r.module)
	var analyzer *capability.Analyzer
	var matches []*verdictMatch
	seen := map[string]bool{}
	for _, t := range traces {
		if t.BuildIdentityDigest != id || t.ConfigDigest != cfg || t.AnalysisVersion != indexfmt.CurrentAnalysisVersion || t.CapabilityRulesVersion != indexfmt.CurrentCapabilityRulesVersion {
			continue
		}
		key := verdict.ComputeVerdictKey(t, "")
		if seen[key] {
			continue
		}
		seen[key] = true
		input := verdict.ConeInput{
			ModRoot:                r.root,
			Package:                pkg,
			CoveredSymbols:         t.CoveredSymbols,
			BuildIdentity:          r.identity,
			ConfigDigest:           cfg,
			AnalysisVersion:        t.AnalysisVersion,
			CapabilityRulesVersion: t.CapabilityRulesVersion,
		}
		cone, err := verdict.ComputeConeDigest(ctx, input)
		if err != nil || cone != t.ConeDigest {
			continue
		}
		if analyzer == nil {
			analyzer, err = capability.Load(ctx, capability.PackageInput{ModuleDir: r.root, ImportPath: pkg, Tags: r.identity.BuildTags})
			if err != nil {
				return nil
			}
		}
		// As in testimpact, init roots are already analyzed by the package loader.
		symbols := slices.DeleteFunc(slices.Clone(t.CoveredSymbols), func(s string) bool { return strings.HasSuffix(s, "::#pkginit") || strings.Contains(s, "::init#") })
		result := analyzer.Analyze(capability.CohortInput{CoveredSymbols: symbols})
		cohort := indexfmt.Cohort{Tests: t.Tests, Tier: result.Tier, CacheEligible: result.CacheEligible}
		if ok, _ := verdict.CheckEligibility(r.cfg, r.module, pkg, cohort, t.ExecFlags); !ok {
			continue
		}
		matches = append(matches, &verdictMatch{run: r, trace: t, input: input})
	}
	return matches
}

// Match whole cohorts only. The remaining inventory is scheduled normally,
// with an explicit filter so a residual part can never rerun a matched test.
func (p *pkg) verdictParts(matches []*verdictMatch, took map[string]time.Duration, single bool) ([]part, []string) {
	if len(matches) == 0 {
		return nil, p.tests
	}
	digest, err := verdict.HashBinary(p.bin)
	if err != nil {
		return nil, p.tests
	}
	available := make(map[string]bool, len(p.tests))
	for _, name := range p.tests {
		available[name] = true
	}
	var parts []part
	for _, m := range matches {
		names := m.trace.Tests
		if single && len(names) != len(p.tests) || slices.ContainsFunc(names, func(n string) bool { return !available[n] || p.partial[n] }) {
			continue
		}
		item := part{pkg: p, tests: names, match: m, original: p.original}
		if runArgBytes(item.runRegexp()) > planfmt.MaxRunArgBytes {
			continue
		}
		m.binary = digest
		for _, n := range names {
			delete(available, n)
			item.cost = addCost(item.cost, cmp.Or(took[n], newTest))
			if p.previous[n].Gen != 0 || p.previous["*"].Gen != 0 {
				item.priority = 2
			}
		}
		parts = append(parts, item)
	}
	remaining := slices.DeleteFunc(slices.Clone(p.tests), func(n string) bool { return !available[n] || p.partial[n] })
	return parts, remaining
}

func (m *verdictMatch) probeHit(ctx context.Context) []planfmt.TestEvent {
	r := m.run
	probe, err := verdict.Probe(ctx, &r.store, r.bundle, verdict.CheckMode(r.Check), r.Percent, cmp.Or(r.Seed, r.identity.Digest()), m.trace, m.binary)
	m.probe = probe
	if err != nil {
		m.probe.Revoked = true // Do not publish a pass if the tombstone check failed.
		fmt.Fprintf(r.stderr, "testfast: verdict probe: %v\n", err)
		return nil
	}
	if !probe.Skip {
		return nil
	}
	var events []planfmt.TestEvent
	for _, name := range m.trace.Tests {
		events = append(events, planfmt.TestEvent{Package: m.trace.Package, Test: name, Parent: name, Status: "pass", Cached: true})
	}
	return events
}

// Finish the first attempt before any retry can erase evidence of failure.
func (m *verdictMatch) finish(ctx context.Context, events []planfmt.TestEvent, elapsed time.Duration, runErr error) error {
	if runErr != nil {
		err := m.run.store.Revoke(context.WithoutCancel(ctx), m.probe.Key, runErr.Error())
		if m.probe.Hit && m.probe.Verify {
			for i := range events {
				e := &events[i]
				if failedEvent(*e) && e.Test == e.Parent {
					e.Contradiction = true
					e.VerdictContradiction = true
				}
			}
			return errors.Join(errors.New("verdict contradiction"), err)
		}
		if err != nil {
			return fmt.Errorf("revoke verdict: %w", err)
		}
		return nil
	}
	if m.run.Disable && slices.ContainsFunc(events, func(e planfmt.TestEvent) bool { return e.Status == "skip" }) {
		return m.run.store.Revoke(context.WithoutCancel(ctx), m.probe.Key, "skipped test in revoke-only mode")
	}
	if m.run.Disable || m.probe.Revoked || ctx.Err() != nil {
		return nil
	}
	var passed []string
	for _, e := range events {
		if e.Status != "pass" || e.Cached || e.FirstAttemptFailed {
			return nil
		}
		if e.Test == e.Parent {
			passed = append(passed, e.Test)
		}
	}
	slices.Sort(passed)
	t := m.trace
	if !slices.Equal(passed, t.Tests) {
		return nil
	}
	cone, err := verdict.ComputeConeDigest(ctx, m.input)
	if err != nil || cone != t.ConeDigest {
		return nil
	}
	row := verdict.PassRow{
		Key:                    m.probe.Key,
		Package:                t.Package,
		Tests:                  t.Tests,
		CoveredSymbols:         t.CoveredSymbols,
		ConeDigest:             cone,
		BinaryDigest:           m.binary,
		BuildIdentityDigest:    t.BuildIdentityDigest,
		ConfigDigest:           t.ConfigDigest,
		AnalysisVersion:        t.AnalysisVersion,
		CapabilityRulesVersion: t.CapabilityRulesVersion,
		ExecFlags:              t.ExecFlags,
		Origin:                 "executed",
		RecordedAt:             time.Now().UTC().Format(time.RFC3339Nano),
		DurationMs:             float64(elapsed) / float64(time.Millisecond),
	}
	if err := m.run.store.WritePass(ctx, row); err != nil {
		if errors.Is(err, verdict.ErrRevoked) {
			return nil
		}
		return fmt.Errorf("write verdict pass: %w", err)
	}
	m.pass = &row
	return nil
}
