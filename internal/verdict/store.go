package verdict

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/cachelock"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
)

type Mode uint8

const (
	ModeOff Mode = iota
	ModeRevokeOnly
	ModeReadWrite
)

type Store struct {
	Root string
	Mode Mode
}

func CheckEligibility(cfg *config.Config, modPath, pkg string, c indexfmt.Cohort, flags ExecFlags) (bool, string) {
	switch {
	case !flags.eligible():
		return false, "execution flags"
	case !c.CacheEligible || !c.Tier.Cacheable() || c.Uncertain || len(c.Tests) == 0:
		return false, "ineligible cohort"
	case cfg == nil || modPath == "" || pkg == "":
		return false, "missing configuration or package"
	case cfg.IsAlwaysAllPackage(pkg, modPath):
		return false, "tests.always_all"
	}
	for _, name := range c.Tests {
		if name == "" || cfg.IsUncertainTestName(name) {
			return false, "tests.uncertain"
		}
	}
	matches := func(patterns []string) bool {
		for _, raw := range patterns {
			pat, err := config.ParsePkgPattern(raw)
			if err != nil || pat.Match(pkg, modPath) {
				return true
			}
		}
		return false
	}
	for _, rule := range cfg.Deps.Assets {
		if matches(rule.Packages) {
			return false, "deps.assets"
		}
	}
	for _, consumers := range cfg.Deps.Binaries {
		if matches(consumers) {
			return false, "deps.binaries"
		}
	}
	return true, ""
}

func validDigest(s string) bool {
	if len(s) != 64 || s == strings.Repeat("0", 64) || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func validSet(values []string) bool {
	if len(values) == 0 {
		return false
	}
	for i, s := range values {
		if s == "" || i > 0 && s <= values[i-1] {
			return false
		}
	}
	return true
}

func (t Trace) valid() bool {
	return t.Package != "" && validSet(t.Tests) && validSet(t.CoveredSymbols) && validDigest(t.ConeDigest) && validDigest(t.BuildIdentityDigest) && validDigest(t.ConfigDigest) && t.ExecFlags.eligible() && t.AnalysisVersion >= 0 && t.CapabilityRulesVersion >= 0 && t.Origin != ""
}

func (r PassRow) valid() bool {
	return r.Trace().valid() && validDigest(r.BinaryDigest) && validDigest(r.Key) && r.Key == ComputeVerdictKey(r.Trace(), r.BinaryDigest) && r.RecordedAt != "" && r.DurationMs >= 0
}

func (s *Store) shard(ctx context.Context, key string, fn func(pass, revoked string) error) error {
	if s.Root == "" || !validDigest(key) {
		return fmt.Errorf("invalid verdict root or key")
	}
	return cachelock.WithLock(ctx, filepath.Join(s.Root, "locks", key[:2]), func() error {
		return fn(filepath.Join(s.Root, "pass", key[:2], key+".json"), filepath.Join(s.Root, "revoked", key[:2], key+".revoked"))
	})
}

func tombstone(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("invalid tombstone %s", path)
	}
	_, err = os.ReadFile(path)
	return true, err
}

// lookup invokes decide inside the shard lock, even for a local miss, so
// importing a pass and checking for revocation form one transaction.
func (s *Store) lookup(ctx context.Context, key, binary string, decide func(*PassRow, bool) error) error {
	if s.Mode != ModeReadWrite {
		return nil
	}
	return s.shard(ctx, key, func(pass, rev string) error {
		blocked, err := tombstone(rev)
		if err != nil {
			return err
		}
		if blocked {
			return decide(nil, true)
		}
		data, err := os.ReadFile(pass)
		if errors.Is(err, os.ErrNotExist) {
			return decide(nil, false)
		}
		if err != nil {
			return err
		}
		var row PassRow
		if err = decodeStrict(data, &row); err != nil {
			return err
		}
		if !row.valid() || row.Key != key || row.BinaryDigest != binary {
			return fmt.Errorf("invalid local pass row")
		}
		return decide(&row, false)
	})
}

func (s *Store) Lookup(ctx context.Context, key, expectedBinaryDigest string) (row *PassRow, revoked bool, err error) {
	err = s.lookup(ctx, key, expectedBinaryDigest, func(r *PassRow, b bool) error { row, revoked = r, b; return nil })
	return
}

var ErrRevoked = errors.New("verdict permanently revoked")

func (s *Store) WritePass(ctx context.Context, row PassRow) error {
	if s.Mode != ModeReadWrite {
		return nil
	}
	if !row.valid() {
		return fmt.Errorf("invalid pass row")
	}
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	err = s.shard(ctx, row.Key, func(pass, rev string) error {
		blocked, err := tombstone(rev)
		if err != nil {
			return err
		}
		if blocked {
			return ErrRevoked
		}
		return cachelock.AtomicReplace(pass, data)
	})
	// Amortize directory scans. Pruning is optional and outside the write
	// transaction to avoid acquiring two shard locks at once.
	if err == nil && rand.IntN(256) == 0 {
		s.prune(ctx, 50000)
	}
	return err
}

func (s *Store) prune(ctx context.Context, limit int) {
	root := filepath.Join(s.Root, "pass")
	shards, err := os.ReadDir(root)
	if err != nil {
		return
	}
	var keys []string
	for _, dir := range shards {
		if !dir.IsDir() || len(dir.Name()) != 2 {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(root, dir.Name()))
		if err != nil {
			return
		}
		for _, e := range entries {
			key, ok := strings.CutSuffix(e.Name(), ".json")
			if ok && e.Type().IsRegular() && validDigest(key) && key[:2] == dir.Name() {
				keys = append(keys, key)
			}
		}
	}
	for len(keys) > limit {
		if ctx.Err() != nil {
			return
		}
		i := rand.IntN(len(keys))
		_ = s.shard(ctx, keys[i], func(pass, _ string) error { return os.Remove(pass) })
		keys[i] = keys[len(keys)-1]
		keys = keys[:len(keys)-1]
	}
}

func (s *Store) Revoke(ctx context.Context, key, reason string) error {
	if s.Mode == ModeOff {
		return nil
	}
	return s.shard(ctx, key, func(pass, rev string) error {
		if err := cachelock.AtomicReplace(rev, []byte(reason+"\n")); err != nil {
			return fmt.Errorf("write verdict tombstone: %w", err)
		}
		if err := os.Remove(pass); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
}

func (s *Store) catalog(ctx context.Context, pkg string, tests []string, fn func(string, []Trace) error) error {
	if s.Root == "" || pkg == "" || !validSet(tests) {
		return fmt.Errorf("invalid trace catalog input")
	}
	return readCatalog(ctx, s.tracePath(pkg, tests), pkg, tests, fn)
}

func (s *Store) traceDir(pkg string) string {
	p := start(KeyDomain)
	p.add("package", pkg)
	return filepath.Join(s.Root, "traces", p.hex())
}

func (s *Store) tracePath(pkg string, tests []string) string {
	c := start(KeyDomain)
	c.add("cohort")
	c.list(tests)
	return filepath.Join(s.traceDir(pkg), c.hex()+".json")
}

func readCatalog(ctx context.Context, path, pkg string, tests []string, fn func(string, []Trace) error) error {
	return cachelock.WithLock(ctx, path, func() error {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return fn(path, nil)
		}
		if err != nil {
			return err
		}
		var traces []Trace
		if err = decodeStrict(data, &traces); err != nil {
			return err
		}
		if len(traces) == 0 || len(traces) > MaxTracesPerCohort {
			return fmt.Errorf("invalid trace count")
		}
		if tests == nil {
			tests = traces[0].Tests
		}
		for _, t := range traces {
			if !t.valid() || t.Package != pkg || !slices.Equal(t.Tests, tests) {
				return fmt.Errorf("invalid catalog trace")
			}
		}
		return fn(path, traces)
	})
}

func (s *Store) RecordTrace(ctx context.Context, t Trace) error {
	if s.Mode != ModeReadWrite {
		return nil
	}
	if !t.valid() {
		return fmt.Errorf("invalid trace")
	}
	return s.catalog(ctx, t.Package, t.Tests, func(path string, traces []Trace) error {
		key := ComputeVerdictKey(t, "")
		next := []Trace{t}
		for _, old := range traces {
			if len(next) == MaxTracesPerCohort {
				break
			}
			if ComputeVerdictKey(old, "") != key {
				next = append(next, old)
			}
		}
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		return cachelock.AtomicReplace(path, data)
	})
}

// LoadTraces is also available in revoke-only mode to derive failure keys.
func (s *Store) LoadTraces(ctx context.Context, pkg string, sortedTests []string) ([]Trace, error) {
	if s.Mode == ModeOff {
		return nil, nil
	}
	var out []Trace
	err := s.catalog(ctx, pkg, sortedTests, func(_ string, traces []Trace) error { out = traces; return nil })
	return out, err
}

// StoreDir resolves the shared CLI cache location after flag and environment overrides.
func StoreDir(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ggstaxx-testfast", "verdicts"), nil
}

// PackageTraces reads candidate cohorts before the binary is built. Each
// catalog is locked and validated exactly as for an exact test-set lookup.
func (s *Store) PackageTraces(ctx context.Context, pkg string) ([]Trace, error) {
	if s.Mode == ModeOff {
		return nil, nil
	}
	if s.Root == "" || pkg == "" {
		return nil, fmt.Errorf("invalid trace catalog input")
	}
	dir := s.traceDir(pkg)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Trace
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		err := readCatalog(ctx, filepath.Join(dir, e.Name()), pkg, nil, func(path string, ts []Trace) error {
			if len(ts) > 0 && path != s.tracePath(pkg, ts[0].Tests) {
				return fmt.Errorf("misplaced catalog trace")
			}
			out = append(out, ts...)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
