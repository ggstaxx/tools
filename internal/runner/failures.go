package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/cachelock"
	"github.com/ggstaxx/tools/internal/planfmt"
)

type FailureEntry struct {
	Gen      uint64   `json:"gen"`
	Subtests []string `json:"subtests,omitempty"`
}
type FailureStore struct {
	SchemaVersion int                                `json:"schema_version"`
	NextGen       uint64                             `json:"next_gen"`
	UpdatedAt     string                             `json:"updated_at"`
	Packages      map[string]map[string]FailureEntry `json:"packages"`
}

func failuresPath(custom, mod, root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))[:8]
	if custom != "" {
		return custom + "." + hash + ".failures.json", nil
	}
	times, err := resolveTimesPath("", mod)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(times, "-times.json") + "-" + hash + "-failures.json", nil
}

func (p *pkg) variantKey(o Options) string {
	prefix := ""
	if o.work != nil {
		prefix = o.work.Key() + " "
	}
	return prefix + fmt.Sprintf("%s %s/%s goflags=%s race=%t short=%t tags=%s", p.ImportPath, o.identity.GOOS, o.identity.GOARCH, o.identity.GoFlagsDigest, o.Race, o.Short, o.Tags)
}

func loadFailures(path string, required bool) (FailureStore, error) {
	var store FailureStore
	data, err := os.ReadFile(path)
	if !required && errors.Is(err, os.ErrNotExist) {
		return FailureStore{SchemaVersion: 1, Packages: map[string]map[string]FailureEntry{}}, nil
	}
	if err != nil {
		return store, err
	}
	if err = json.Unmarshal(data, &store); err != nil {
		return store, err
	}
	invalid := errors.New("invalid failure store")
	if store.SchemaVersion != 1 || store.Packages == nil {
		return store, invalid
	}
	for key, entries := range store.Packages {
		if key == "" || entries == nil {
			return store, invalid
		}
		for name, e := range entries {
			if name == "" || e.Gen == 0 || e.Gen > store.NextGen {
				return store, invalid
			}
			for i, path := range e.Subtests {
				if path == "" || i > 0 && path <= e.Subtests[i-1] {
					return store, invalid
				}
			}
		}
	}
	return store, nil
}

func readFailures(ctx context.Context, path string, required bool) (FailureStore, error) {
	var store FailureStore
	err := cachelock.WithLock(ctx, path, func() error {
		var err error
		store, err = loadFailures(path, required)
		return err
	})
	return store, err
}

// Bind the immutable pre-run generations to packages after positional filtering.
func (s FailureStore) selectPackages(pkgs []*pkg, o Options) []*pkg {
	var selected []*pkg
	other := false
	for _, p := range pkgs {
		p.probe = o.Subtests
		p.previous = s.Packages[p.variantKey(o)]
		if !o.Failed || len(p.previous) > 0 {
			selected = append(selected, p)
			continue
		}
		for key, entries := range s.Packages {
			if strings.HasPrefix(key, p.ImportPath+" ") && len(entries) > 0 {
				other = true
				break
			}
		}
	}
	if o.Failed && len(selected) == 0 {
		msg := "testfast: no recorded failures for selected packages and current variant"
		if other {
			msg += " (failures exist under other race/short/tags or platform variants)"
		}
		fmt.Fprintln(o.Stdout, msg)
	}
	return selected
}

func (p *pkg) selectFailed(stderr io.Writer) ([]string, bool) {
	_, all := p.previous["*"]
	missing := maps.Clone(p.previous)
	delete(missing, "*")
	var selected []string
	for _, name := range p.discovered {
		if _, ok := missing[name]; ok {
			selected = append(selected, name)
			delete(missing, name)
		}
	}
	p.removed = slices.Sorted(maps.Keys(missing))
	for _, name := range p.removed {
		fmt.Fprintf(stderr, "testfast: %s: removed test %s\n", p.ImportPath, name)
	}
	if all {
		return p.discovered, false
	}
	if len(selected) == 0 {
		fmt.Fprintf(stderr, "testfast: %s: rechecking entire package after test removal\n", p.ImportPath)
		return p.discovered, false
	}
	return selected, true
}

// Removed parents never reach a scheduled part. Report their targets once
// per package, even when discovery falls back to running unrelated tests.
func (p *pkg) removedProbeTargets() []string {
	var missing []string
	for _, name := range p.removed {
		paths := p.previous[name].Subtests
		if len(paths) == 0 {
			missing = append(missing, name)
		}
		for _, path := range paths {
			missing = append(missing, name+"/"+path)
		}
	}
	return missing
}

// A failed child makes every ancestor fail too. Search for the slash
// prefix explicitly because names like "a+" may sort between "a" and "a/b".
func failingLeaves(paths []string) []string {
	slices.Sort(paths)
	paths = slices.Compact(paths)
	var leaves []string
	for _, path := range paths {
		prefix := path + "/"
		i, _ := slices.BinarySearch(paths, prefix)
		if i == len(paths) || !strings.HasPrefix(paths[i], prefix) {
			leaves = append(leaves, path)
		}
	}
	return leaves
}

func (s *FailureStore) apply(p *pkg, o Options) error {
	key := p.variantKey(o)
	entries := s.Packages[key]
	// A partial run cannot retire any generation, including removed names
	// even when discovery or the build failed before scheduling any tests.
	partial := o.Subtests || slices.ContainsFunc(p.tests, func(n string) bool { return p.partial[n] || p.outcomes[n].partial }) || o.filterHasTail && len(p.tests) == 0
	record := func(name string) error {
		if s.NextGen == math.MaxUint64 {
			return errors.New("failure generation overflow")
		}
		s.NextGen++
		if entries == nil {
			entries = map[string]FailureEntry{}
			s.Packages[key] = entries
		}
		v := p.outcomes[name]
		paths := v.subtests
		// Merge against the generation read under the write lock. An incomplete
		// run or stale writer cannot establish that other siblings were fixed.
		if old := entries[name]; partial || p.wildcard || v.unclean || old.Gen > p.previous[name].Gen {
			paths = slices.Concat(paths, old.Subtests)
		}
		entries[name] = FailureEntry{Gen: s.NextGen, Subtests: failingLeaves(paths)}
		return nil
	}
	clearOld := func(name string) {
		if e, ok := entries[name]; !partial && !p.wildcard && ok && e.Gen <= p.previous[name].Gen {
			delete(entries, name)
		}
	}
	_, wild := entries["*"]
	if p.wildcard || wild && slices.ContainsFunc(p.tests, func(name string) bool { return p.outcomes[name].failed }) {
		if err := record("*"); err != nil {
			return err
		}
	}

	complete := !partial && !p.wildcard && o.Run == "" && !p.filtered && p.planMode == "all" && (len(p.tests) > 0 || p.emptyVerified)
	for _, name := range p.tests {
		v := p.outcomes[name]
		switch {
		case v.failed:
			if (wild || p.wildcard) && len(v.subtests) == 0 && entries[name].Gen == 0 {
				complete = false
				continue
			}
			if err := record(name); err != nil {
				return err
			}
			complete = false
		case v.unclean || v.passes != planfmt.ExpectedTestRuns(name, o.Count) || v.partial:
			complete = false
		default:
			clearOld(name)
		}
	}
	if complete {
		clearOld("*")
	}
	if complete || (len(p.removed) < len(p.previous) && p.filtered) {
		for _, name := range p.removed {
			clearOld(name)
		}
	}
	if !partial && len(entries) == 0 {
		delete(s.Packages, key)
	}
	return nil
}

func writeFailures(ctx context.Context, path string, pkgs []*pkg, o Options) error {
	return cachelock.WithLock(ctx, path, func() error {
		store, err := loadFailures(path, o.Failed)
		if err != nil {
			return err
		}
		for _, p := range pkgs {
			if err := store.apply(p, o); err != nil {
				return err
			}
		}
		store.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		data, err := json.Marshal(store)
		if err != nil {
			return err
		}
		return cachelock.AtomicReplace(path, data)
	})
}
