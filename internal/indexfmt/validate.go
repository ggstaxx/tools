package indexfmt

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/workspace"
)

// ValidateOptions optionally binds a shard or previous index to a collection policy.
type ValidateOptions struct {
	CoverPkg, CoverMode string
	MaxCohortTests      int
}

func ValidateIndex(idx *Index, opts ValidateOptions) error {
	if idx == nil {
		return fmt.Errorf("missing index")
	}
	if idx.SchemaVersion != SchemaVersion || idx.AnalysisVersion != CurrentAnalysisVersion || idx.CapabilityRulesVersion != CurrentCapabilityRulesVersion {
		return fmt.Errorf("unsupported index versions (schema=%d symbol=%d analysis=%d capability=%d)", idx.SchemaVersion, idx.SymbolKeyVersion, idx.AnalysisVersion, idx.CapabilityRulesVersion)
	}
	if err := workspace.Validate(idx.Scope, idx.WorkFileRel, idx.WorkspaceModules, idx.WorkspaceVersion, idx.SymbolKeyVersion); err != nil {
		return err
	}
	var w *workspace.Workspace
	if idx.Scope == workspace.Multi {
		w = &workspace.Workspace{Modules: idx.WorkspaceModules}
		if idx.ModulePath != "" || idx.ModuleRel != "" || idx.CoverPkg != w.CoverPkg() {
			return fmt.Errorf("invalid workspace collection policy")
		}
	}
	if err := validateGraph(idx); err != nil {
		return fmt.Errorf("invalid base graph: %w", err)
	}
	if w != nil && idx.BaseGraph != nil {
		g := idx.BaseGraph
		for _, node := range g.PkgNodes {
			pkg := g.Paths[node.ImportPath-1]
			if w.Dir(pkg) != node.RelDir {
				return fmt.Errorf("workspace graph directory mismatch for %s", pkg)
			}
		}
	}
	if strings.TrimSpace(idx.BaseCommit) == "" || w == nil && strings.TrimSpace(idx.ModulePath) == "" || idx.Symbols == nil {
		return fmt.Errorf("index requires base_commit, module_path and symbols")
	}
	if strings.TrimSpace(idx.CoverPkg) == "" || idx.CoverMode != "count" || idx.MaxCohortTests <= 0 ||
		opts.CoverPkg != "" && idx.CoverPkg != opts.CoverPkg || opts.CoverMode != "" && idx.CoverMode != opts.CoverMode || opts.MaxCohortTests != 0 && idx.MaxCohortTests != opts.MaxCohortTests {
		return fmt.Errorf("invalid or incompatible index collection policy")
	}
	shards := map[string]bool{}
	for _, name := range idx.Shards {
		if name == "" || shards[name] {
			return fmt.Errorf("empty or duplicate shard %q", name)
		}
		shards[name] = true
	}
	pkgs := map[string]bool{}
	for _, group := range [][]string{idx.Packages, idx.UnindexedPackages} {
		for _, pkg := range group {
			if pkg == "" || pkgs[pkg] || w != nil && w.Dir(pkg) == "" {
				return fmt.Errorf("empty or duplicate package %q", pkg)
			}
			pkgs[pkg] = true
		}
	}
	if len(idx.PkgAllTests) != len(idx.Packages) {
		return fmt.Errorf("pkg_all_tests count differs from indexed packages")
	}
	remaining := make([]map[string]bool, len(idx.Packages))
	for pid, pkg := range idx.Packages {
		names, ok := idx.PkgAllTests[strconv.Itoa(pid)]
		if !ok {
			return fmt.Errorf("missing pkg_all_tests for %s", pkg)
		}
		remaining[pid] = make(map[string]bool, len(names))
		for _, name := range names {
			if name == "" || remaining[pid][name] {
				return fmt.Errorf("empty or duplicate test %q for %s", name, pkg)
			}
			remaining[pid][name] = true
		}
	}
	for i, c := range idx.Cohorts {
		if c.ID != i || c.PkgID < 0 || c.PkgID >= len(remaining) || len(c.Tests) == 0 {
			return fmt.Errorf("invalid cohort %d", i)
		}
		if !c.Tier.Valid() || c.CacheEligible && (w != nil || !c.Tier.Cacheable() || c.Uncertain) {
			return fmt.Errorf("invalid capability metadata for cohort %d", i)
		}
		for _, name := range c.Tests {
			if !remaining[c.PkgID][name] {
				return fmt.Errorf("unknown or repeated test %q in cohort %d", name, i)
			}
			delete(remaining[c.PkgID], name)
		}
	}
	for pid, names := range remaining {
		if len(names) > 0 {
			return fmt.Errorf("incomplete cohort partition for %s", idx.Packages[pid])
		}
	}
	for _, sym := range slices.Sorted(maps.Keys(idx.Symbols)) {
		if w != nil {
			file, name, ok := strings.Cut(sym, "::")
			if _, found := w.ModuleForFile(file); !found || !ok || name == "" || !strings.HasSuffix(file, ".go") {
				return fmt.Errorf("invalid workspace symbol %q", sym)
			}
		}
		ids := idx.Symbols[sym]
		prev := -1
		for _, id := range ids {
			if id <= prev || id >= len(idx.Cohorts) {
				return fmt.Errorf("invalid cohort IDs for symbol %q", sym)
			}
			prev = id
		}
	}
	return nil
}
