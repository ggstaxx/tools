package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Config holds repository-specific rules for testimpact index and plan.
// All fields are optional; omitting -config uses universal Go defaults.
type Config struct {
	// UnindexedPackages are package suffixes (or "." for the root package, or
	// full import paths) that inspect repository-wide invariants or run external
	// end-to-end suites and must always execute in full.
	UnindexedPackages []string `json:"unindexed_packages,omitempty"`

	// ExecutableConsumers maps external binaries built via `go build` inside
	// tests (no Go import edge) to their consuming test packages.
	ExecutableConsumers []ExecutableConsumer `json:"executable_consumers,omitempty"`

	// NonImportAssets maps non-Go files read directly from disk in tests to
	// their consuming packages.
	NonImportAssets []NonImportAssetRule `json:"non_import_assets,omitempty"`

	// GlobalInvalidationExact and GlobalInvalidationPrefixes force a full run
	// whenever matching repository-relative paths change (in addition to
	// go.mod, go.sum, go.work, go.work.sum, and the config file itself).
	GlobalInvalidationExact    []string `json:"global_invalidation_exact,omitempty"`
	GlobalInvalidationPrefixes []string `json:"global_invalidation_prefixes,omitempty"`

	// DocOnlyExact and DocOnlyPrefixes list non-Go documentation paths that do
	// not trigger global fallback unless also matched by NonImportAssets.
	DocOnlyExact    []string `json:"doc_only_exact,omitempty"`
	DocOnlyPrefixes []string `json:"doc_only_prefixes,omitempty"`

	// UncertainTestSubstrings marks cohorts containing matching test names
	// (e.g., randomized property tests such as "Homun") as uncertain so they
	// always run whenever their package is impacted. Fuzz* tests are always
	// treated as uncertain regardless of this setting.
	UncertainTestSubstrings []string `json:"uncertain_test_substrings,omitempty"`

	// configRelPath is populated at load time when -config resides inside the repo.
	configRelPath string
}

// ExecutableConsumer declares an external Go binary built via `go build` inside
// tests where no Go import edge exists between consumer and binary.
type ExecutableConsumer struct {
	Binary    string   `json:"binary"`
	Consumers []string `json:"consumers"`
}

// NonImportAssetRule maps non-Go repository files read directly in tests to
// their consuming packages.
type NonImportAssetRule struct {
	Exact     string   `json:"exact,omitempty"`
	Prefix    string   `json:"prefix,omitempty"`
	Consumers []string `json:"consumers"`
}

func defaultConfig() *Config {
	return &Config{
		DocOnlyExact: []string{
			"README.md",
			"CHANGELOG.md",
			"LICENSE",
			"SECURITY.md",
			"AGENTS.md",
		},
		UncertainTestSubstrings: []string{"Homun"},
	}
}

func loadConfig(path, repoRoot string) (*Config, error) {
	if path == "" {
		return defaultConfig(), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg := defaultConfig()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}
	if repoRoot != "" {
		if absCfg, err := filepath.Abs(path); err == nil {
			if absRoot, err := filepath.Abs(repoRoot); err == nil {
				if rel, err := filepath.Rel(absRoot, absCfg); err == nil && !strings.HasPrefix(rel, "..") {
					cfg.configRelPath = filepath.ToSlash(rel)
				}
			}
		}
	}
	return cfg, nil
}

func resolvePkgSpec(modPath, spec string) string {
	s := strings.TrimSpace(spec)
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimSuffix(s, "/")
	if s == "" || s == "." {
		return modPath
	}
	if s == modPath || strings.HasPrefix(s, modPath+"/") {
		return s
	}
	return modPath + "/" + s
}

func (c *Config) isUnindexedPackage(importPath, modPath string) bool {
	if c == nil {
		return false
	}
	for _, spec := range c.UnindexedPackages {
		if resolvePkgSpec(modPath, spec) == importPath {
			return true
		}
	}
	return false
}

func (c *Config) isGlobalInvalidationFile(relPath string) bool {
	switch relPath {
	case "go.mod", "go.sum", "go.work", "go.work.sum":
		return true
	}
	if c == nil {
		return false
	}
	if c.configRelPath != "" && relPath == c.configRelPath {
		return true
	}
	if slices.Contains(c.GlobalInvalidationExact, relPath) {
		return true
	}
	for _, prefix := range c.GlobalInvalidationPrefixes {
		if prefix != "" && strings.HasPrefix(relPath, prefix) {
			return true
		}
	}
	return false
}

func (c *Config) isDocOnlyPath(relPath string) bool {
	if c == nil {
		return false
	}
	if slices.Contains(c.DocOnlyExact, relPath) {
		return true
	}
	for _, prefix := range c.DocOnlyPrefixes {
		if prefix != "" && strings.HasPrefix(relPath, prefix) {
			return true
		}
	}
	return false
}

func (c *Config) isUncertainTestName(name string) bool {
	if strings.HasPrefix(name, "Fuzz") {
		return true
	}
	if c == nil {
		return false
	}
	for _, sub := range c.UncertainTestSubstrings {
		if sub != "" && strings.Contains(name, sub) {
			return true
		}
	}
	return false
}
