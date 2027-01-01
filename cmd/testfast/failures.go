package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	Gen uint64 `json:"gen"`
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

func (p *pkg) variantKey(o options) string {
	return fmt.Sprintf("%s %s/%s goflags=%s race=%t short=%t tags=%s", p.ImportPath, o.identity.GOOS, o.identity.GOARCH, o.identity.GoFlagsDigest, o.race, o.short, o.tags)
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
func (s FailureStore) selectPackages(pkgs []*pkg, o options) []*pkg {
	var selected []*pkg
	other := false
	for _, p := range pkgs {
		p.previous = s.Packages[p.variantKey(o)]
		if !o.failed || len(p.previous) > 0 {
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
	if o.failed && len(selected) == 0 {
		msg := "testfast: no recorded failures for selected packages and current variant"
		if other {
			msg += " (failures exist under other race/short/tags or platform variants)"
		}
		fmt.Println(msg)
	}
	return selected
}

func (p *pkg) selectFailed() ([]string, bool) {
	if _, all := p.previous["*"]; all {
		return p.discovered, false
	}
	missing := maps.Clone(p.previous)
	var selected []string
	for _, name := range p.discovered {
		if _, ok := missing[name]; ok {
			selected = append(selected, name)
			delete(missing, name)
		}
	}
	p.removed = slices.Sorted(maps.Keys(missing))
	for _, name := range p.removed {
		fmt.Fprintf(os.Stderr, "testfast: %s: dropping removed test %s\n", p.ImportPath, name)
	}
	if len(selected) == 0 {
		fmt.Fprintf(os.Stderr, "testfast: %s: rechecking entire package after test removal\n", p.ImportPath)
		return p.discovered, false
	}
	return selected, true
}

func (s *FailureStore) apply(p *pkg, o options) error {
	key := p.variantKey(o)
	entries := s.Packages[key]
	record := func(name string) error {
		if s.NextGen == math.MaxUint64 {
			return errors.New("failure generation overflow")
		}
		s.NextGen++
		if entries == nil || name == "*" {
			entries = map[string]FailureEntry{}
			s.Packages[key] = entries
		}
		entries[name] = FailureEntry{Gen: s.NextGen}
		return nil
	}
	clearOld := func(name string) {
		if e, ok := entries[name]; ok && e.Gen <= p.previous[name].Gen {
			delete(entries, name)
		}
	}
	if p.wildcard {
		return record("*")
	}
	_, wild := entries["*"]
	slash, _ := runSeparators(o.run)
	complete := o.run == "" && !p.filtered && p.planMode == "all" && (len(p.tests) > 0 || p.emptyVerified)
	for _, name := range p.tests {
		v := p.outcomes[name]
		switch {
		case v.failed:
			if wild {
				return record("*")
			}
			if err := record(name); err != nil {
				return err
			}
			complete = false
		case v.unclean || v.passes != planfmt.ExpectedTestRuns(name, o.count) || slash >= 0:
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
	if len(entries) == 0 {
		delete(s.Packages, key)
	}
	return nil
}

func writeFailures(ctx context.Context, path string, pkgs []*pkg, o options) error {
	return cachelock.WithLock(ctx, path, func() error {
		store, err := loadFailures(path, o.failed)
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
