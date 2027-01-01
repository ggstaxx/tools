// Package indexfmt defines the independently versioned coverage index.
package indexfmt

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/workspace"
)

type WorkspaceModule = workspace.Module

const (
	SchemaVersion                 = 5
	CurrentSymbolKeyVersion       = 2
	CurrentAnalysisVersion        = 1
	CurrentCapabilityRulesVersion = capability.CurrentRulesVersion
)

// Cohort is a deterministic, process-level group of tests within one package.
type Cohort struct {
	Tier            capability.Tier `json:"tier"`
	CacheEligible   bool            `json:"cache_eligible"`
	TierReasons     []string        `json:"tier_reasons,omitempty"`
	ID              int             `json:"id"`
	PkgID           int             `json:"pkg_id"`
	Name            string          `json:"name"`
	Tests           []string        `json:"tests"`
	Uncertain       bool            `json:"uncertain,omitempty"`
	UncertainReason string          `json:"uncertain_reason,omitempty"`
}

// Index stores the cohort-level dynamic coverage inverted index.
type Index struct {
	WorkspaceVersion int               `json:"workspace_version"`
	WorkFileRel      string            `json:"work_file_rel,omitempty"`
	WorkspaceModules []WorkspaceModule `json:"workspace_modules,omitempty"`

	Scope                  string              `json:"scope,omitempty"`
	BaseGraph              *GraphSnapshot      `json:"base_graph,omitempty"`
	GraphSnapshotVersion   int                 `json:"graph_snapshot_version,omitempty"`
	ModulePath             string              `json:"module_path"`
	ModuleRel              string              `json:"module_rel,omitempty"`
	SymbolKeyVersion       int                 `json:"symbol_key_version"`
	AnalysisVersion        int                 `json:"analysis_version,omitempty"`
	CapabilityRulesVersion int                 `json:"capability_rules_version,omitempty"`
	CoverMode              string              `json:"cover_mode"`
	MaxCohortTests         int                 `json:"max_cohort_tests"`
	ReuseGen               map[string]int      `json:"reuse_gen,omitempty"`
	SchemaVersion          int                 `json:"schema_version"`
	BuildIdentity          BuildIdentity       `json:"build_identity"`
	ConfigDigest           string              `json:"config_digest,omitempty"`
	CoverPkg               string              `json:"cover_pkg"`
	BaseCommit             string              `json:"base_commit"`
	GeneratedAt            string              `json:"generated_at"`
	Shards                 []string            `json:"shards,omitempty"`
	Packages               []string            `json:"packages"`
	Cohorts                []Cohort            `json:"cohorts"`
	Symbols                map[string][]int    `json:"symbols"`
	PkgAllTests            map[string][]string `json:"pkg_all_tests"`
	UnindexedPackages      []string            `json:"unindexed_packages"`
}

func WriteIndex(path string, idx *Index) error {
	if idx == nil {
		return fmt.Errorf("missing index")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".index-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	gz, err := gzip.NewWriterLevel(f, gzip.BestCompression)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	enc := json.NewEncoder(gz)
	enc.SetEscapeHTML(false)
	payload := *idx
	if payload.Scope == "" {
		payload.Scope = "single"
	}
	if err := enc.Encode(payload); err != nil {
		_ = gz.Close()
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func ReadIndex(path string) (*Index, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer gz.Close()
	return decodeIndex(gz, 256<<20)
}

func decodeIndex(r io.Reader, limit int64) (*Index, error) {
	// Read through EOF so gzip verifies its trailer even after complete JSON.
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read index: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("expanded index exceeds %d bytes", limit)
	}
	var idx Index
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("decode index: %w", err)
	}
	if err := ValidateIndex(&idx, ValidateOptions{}); err != nil {
		return nil, err
	}
	return &idx, nil
}
