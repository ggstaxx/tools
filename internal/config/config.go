// Package config loads, validates, and evaluates shared YAML/JSON repository
// configuration for testimpact and testfast.
package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-yaml"

	"github.com/ggstaxx/tools/internal/workspace"
)

// CurrentVersion is the supported config schema version.
const CurrentVersion = 1

// DefaultConfigFilenames lists repository-relative paths checked in order when
// -config is omitted and -no-config is not set.
var DefaultConfigFilenames = []string{
	".github/testtools.yaml",
	".github/testtools.yml",
	".testtools.yaml",
	".testtools.yml",
}

// BuiltinIgnorePatterns are merged into files.ignore unless files.default_ignore is false.
var BuiltinIgnorePatterns = []string{
	"README.md",
	"CHANGELOG.md",
	"LICENSE",
	"SECURITY.md",
	"AGENTS.md",
}

// BuiltinUncertainPatterns are merged into tests.uncertain unless tests.default_uncertain is false.
var BuiltinUncertainPatterns = []string{
	"Homun",
}

// Config is the unified schema (version: 1) shared by testimpact and testfast.
type Config struct {
	Workspace *bool       `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Version   int         `yaml:"version,omitempty" json:"version,omitempty"`
	Files     FilesConfig `yaml:"files,omitempty" json:"files,omitempty"`
	Deps      DepsConfig  `yaml:"deps,omitempty" json:"deps,omitempty"`
	Tests     TestsConfig `yaml:"tests,omitempty" json:"tests,omitempty"`

	// Derived / compiled state populated by Decode/Load.
	sourcePath     string
	configRelPath  string
	globalGlobs    []*Glob
	ignoreGlobs    []*Glob
	compiledAssets []compiledAssetRule
	binarySpecs    []BinaryConsumer
	alwaysAllPats  []PkgPattern
	noSplitPats    []PkgPattern
	uncertainRes   []*regexp.Regexp
	uncertainRaw   []string
	partDuration   time.Duration
	hasPart        bool
}

// FilesConfig controls repository-relative file classification using glob patterns.
type FilesConfig struct {
	Global        []string `yaml:"global,omitempty" json:"global,omitempty"`
	Ignore        []string `yaml:"ignore,omitempty" json:"ignore,omitempty"`
	DefaultIgnore *bool    `yaml:"default_ignore,omitempty" json:"default_ignore,omitempty"`
}

// DepsConfig declares implicit dependencies invisible to Go's import graph.
type DepsConfig struct {
	// Binaries maps a binary main package spec to its consuming test package patterns.
	Binaries map[string][]string `yaml:"binaries,omitempty" json:"binaries,omitempty"`
	// Assets maps non-Go file glob patterns to their consuming package patterns.
	Assets []AssetRule `yaml:"assets,omitempty" json:"assets,omitempty"`
}

// AssetRule maps repository-relative file globs to consuming package patterns.
type AssetRule struct {
	Match    []string `yaml:"match" json:"match"`
	Packages []string `yaml:"packages" json:"packages"`
}

// BinaryConsumer is a normalized, sorted entry derived from DepsConfig.Binaries.
type BinaryConsumer struct {
	Binary    string
	Consumers []PkgPattern
}

type compiledAssetRule struct {
	match    []*Glob
	packages []PkgPattern
}

// TestsConfig controls testimpact indexing/uncertainty and testfast execution.
type TestsConfig struct {
	VerdictCache     *bool    `yaml:"verdict_cache,omitempty" json:"verdict_cache,omitempty"`
	AlwaysAll        []string `yaml:"always_all,omitempty" json:"always_all,omitempty"`
	Uncertain        []string `yaml:"uncertain,omitempty" json:"uncertain,omitempty"`
	DefaultUncertain *bool    `yaml:"default_uncertain,omitempty" json:"default_uncertain,omitempty"`
	SpotPercent      *int     `yaml:"spot_percent,omitempty" json:"spot_percent,omitempty"`
	MaxStaleCommits  *int     `yaml:"max_stale_commits,omitempty" json:"max_stale_commits,omitempty"`
	NoSplit          []string `yaml:"no_split,omitempty" json:"no_split,omitempty"`
	Part             string   `yaml:"part,omitempty" json:"part,omitempty"`
	Retry            *int     `yaml:"retry,omitempty" json:"retry,omitempty"`
	StrictWait       *bool    `yaml:"strict_wait,omitempty" json:"strict_wait,omitempty"`
}

// Default returns a compiled Config containing only built-in universal Go defaults.
func Default() *Config {
	cfg := &Config{Version: CurrentVersion}
	if err := cfg.compile(); err != nil {
		panic("config: invalid built-in default: " + err.Error())
	}
	return cfg
}

// Discover searches rootDir for one of DefaultConfigFilenames and returns the
// first existing path, or "" if none exists.
func Discover(rootDir string) string {
	if rootDir == "" {
		return ""
	}
	for _, rel := range DefaultConfigFilenames {
		candidate := filepath.Join(rootDir, filepath.FromSlash(rel))
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate
		}
	}
	return ""
}

// Load reads an explicit config or discovers one with the default scope.
func Load(path, repoRoot string, noConfig bool, extraSearchDirs ...string) (*Config, error) {
	return LoadForScope(path, repoRoot, noConfig, nil, extraSearchDirs...)
}

// LoadForScope determines workspace mode from the repository before looking
// at module-local settings. Explicit -config and -no-config bypass discovery.
func LoadForScope(path, repoRoot string, noConfig bool, override *bool, extraSearchDirs ...string) (*Config, error) {
	if noConfig {
		return Default(), nil
	}
	if path != "" {
		return loadFile(path, repoRoot)
	}
	var root *Config
	if file := Discover(repoRoot); file != "" {
		var err error
		root, err = loadFile(file, repoRoot)
		if err != nil {
			return nil, err
		}
	} else {
		root = Default()
	}
	mode := root.Workspace
	if override != nil {
		mode = override
	}
	if mode != nil && *mode {
		return root, nil
	}
	for _, dir := range extraSearchDirs {
		if dir == "" || filepath.Clean(dir) == filepath.Clean(repoRoot) {
			continue
		}
		if file := Discover(dir); file != "" {
			cfg, err := loadFile(file, repoRoot)
			if err != nil {
				return nil, err
			}
			// A member config cannot enable workspace mode for the checkout.
			cfg.Workspace = mode
			return cfg, nil
		}
	}
	return root, nil
}

func loadFile(path, repoRoot string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := DecodeBytes(data)
	if err != nil {
		return nil, fmt.Errorf("decode config %s: %w", path, err)
	}
	cfg.sourcePath = path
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

// DecodeBytes decodes YAML or JSON bytes into a validated, compiled Config.
func DecodeBytes(data []byte) (*Config, error) {
	if strings.TrimSpace(string(data)) == "" {
		return Default(), nil
	}
	var cfg Config
	if err := unmarshalYAMLStrict(data, &cfg); err != nil {
		return nil, err
	}
	if err := cfg.compile(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// unmarshalYAMLStrict guards against upstream parser panics on malformed YAML
// tags (e.g. an empty custom tag applied to a slice node in goccy/go-yaml).
func unmarshalYAMLStrict(data []byte, dst any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("malformed yaml: %v", r)
		}
	}()
	return yaml.UnmarshalWithOptions(data, dst, yaml.DisallowUnknownField())
}

func (c *Config) compile() error {
	if c.Version == 0 {
		c.Version = CurrentVersion
	}
	if c.Version != CurrentVersion {
		return fmt.Errorf("unsupported config version %d (want %d)", c.Version, CurrentVersion)
	}

	c.globalGlobs = nil
	for i, pat := range c.Files.Global {
		g, err := CompileGlob(pat)
		if err != nil {
			return fmt.Errorf("files.global[%d]: %w", i, err)
		}
		c.globalGlobs = append(c.globalGlobs, g)
	}

	c.ignoreGlobs = nil
	if c.Files.DefaultIgnore == nil || *c.Files.DefaultIgnore {
		for _, pat := range BuiltinIgnorePatterns {
			g, err := CompileGlob(pat)
			if err != nil {
				return err
			}
			c.ignoreGlobs = append(c.ignoreGlobs, g)
		}
	}
	for i, pat := range c.Files.Ignore {
		g, err := CompileGlob(pat)
		if err != nil {
			return fmt.Errorf("files.ignore[%d]: %w", i, err)
		}
		c.ignoreGlobs = append(c.ignoreGlobs, g)
	}

	c.binarySpecs = nil
	if len(c.Deps.Binaries) > 0 {
		binKeys := make([]string, 0, len(c.Deps.Binaries))
		for k := range c.Deps.Binaries {
			binKeys = append(binKeys, k)
		}
		slices.Sort(binKeys)
		for _, binRaw := range binKeys {
			binPat, err := ParsePkgPattern(binRaw)
			if err != nil {
				return fmt.Errorf("deps.binaries[%q]: %w", binRaw, err)
			}
			if binPat.Recursive {
				return fmt.Errorf("deps.binaries[%q]: binary package must be an exact package, not recursive '...'", binRaw)
			}
			consumersRaw := c.Deps.Binaries[binRaw]
			if len(consumersRaw) == 0 {
				return fmt.Errorf("deps.binaries[%q]: missing consumer packages", binRaw)
			}
			consumers := make([]PkgPattern, 0, len(consumersRaw))
			for j, cr := range consumersRaw {
				p, err := ParsePkgPattern(cr)
				if err != nil {
					return fmt.Errorf("deps.binaries[%q][%d]: %w", binRaw, j, err)
				}
				consumers = append(consumers, p)
			}
			c.binarySpecs = append(c.binarySpecs, BinaryConsumer{
				Binary:    binPat.Raw,
				Consumers: consumers,
			})
		}
	}

	c.compiledAssets = nil
	for i, rule := range c.Deps.Assets {
		if len(rule.Match) == 0 {
			return fmt.Errorf("deps.assets[%d]: missing match globs", i)
		}
		if len(rule.Packages) == 0 {
			return fmt.Errorf("deps.assets[%d]: missing packages", i)
		}
		globs := make([]*Glob, 0, len(rule.Match))
		for j, pat := range rule.Match {
			g, err := CompileGlob(pat)
			if err != nil {
				return fmt.Errorf("deps.assets[%d].match[%d]: %w", i, j, err)
			}
			globs = append(globs, g)
		}
		pkgs := make([]PkgPattern, 0, len(rule.Packages))
		for j, spec := range rule.Packages {
			p, err := ParsePkgPattern(spec)
			if err != nil {
				return fmt.Errorf("deps.assets[%d].packages[%d]: %w", i, j, err)
			}
			pkgs = append(pkgs, p)
		}
		c.compiledAssets = append(c.compiledAssets, compiledAssetRule{
			match:    globs,
			packages: pkgs,
		})
	}

	c.alwaysAllPats = nil
	for i, spec := range c.Tests.AlwaysAll {
		p, err := ParsePkgPattern(spec)
		if err != nil {
			return fmt.Errorf("tests.always_all[%d]: %w", i, err)
		}
		c.alwaysAllPats = append(c.alwaysAllPats, p)
	}

	c.noSplitPats = nil
	for i, spec := range c.Tests.NoSplit {
		p, err := ParsePkgPattern(spec)
		if err != nil {
			return fmt.Errorf("tests.no_split[%d]: %w", i, err)
		}
		c.noSplitPats = append(c.noSplitPats, p)
	}

	c.uncertainRes = nil
	c.uncertainRaw = nil
	seenUncertain := make(map[string]struct{})
	addUncertain := func(expr string) error {
		if expr == "" {
			return fmt.Errorf("empty pattern")
		}
		if _, dup := seenUncertain[expr]; dup {
			return nil
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return fmt.Errorf("invalid regexp %q: %w", expr, err)
		}
		seenUncertain[expr] = struct{}{}
		c.uncertainRes = append(c.uncertainRes, re)
		c.uncertainRaw = append(c.uncertainRaw, expr)
		return nil
	}
	if c.Tests.DefaultUncertain == nil || *c.Tests.DefaultUncertain {
		for _, expr := range BuiltinUncertainPatterns {
			if err := addUncertain(expr); err != nil {
				return err
			}
		}
	}
	for i, expr := range c.Tests.Uncertain {
		if err := addUncertain(expr); err != nil {
			return fmt.Errorf("tests.uncertain[%d]: %w", i, err)
		}
	}

	c.hasPart = false
	c.partDuration = 0
	if trimmed := strings.TrimSpace(c.Tests.Part); trimmed != "" {
		d, err := time.ParseDuration(trimmed)
		if err != nil {
			return fmt.Errorf("tests.part: invalid duration %q: %w", trimmed, err)
		}
		if d <= 0 {
			return fmt.Errorf("tests.part: duration must be > 0, got %s", d)
		}
		c.partDuration = d
		c.hasPart = true
	}

	if n, ok := c.SpotPercent(); ok && (n < 0 || n > 100) {
		return fmt.Errorf("tests.spot_percent must be 0..100, got %d", n)
	}
	if c.Tests.MaxStaleCommits != nil && *c.Tests.MaxStaleCommits < 0 {
		return fmt.Errorf("tests.max_stale_commits must be >= 0, got %d", *c.Tests.MaxStaleCommits)
	}
	if c.Tests.Retry != nil && *c.Tests.Retry < 0 {
		return fmt.Errorf("tests.retry must be >= 0, got %d", *c.Tests.Retry)
	}

	return nil
}

// SpotPercent returns the configured sampling percentage, including explicit zero.
func (c *Config) SpotPercent() (int, bool) {
	if c == nil || c.Tests.SpotPercent == nil {
		return 0, false
	}
	return *c.Tests.SpotPercent, true
}

// MaxStaleCommits returns the configured stale-index commit tolerance, if set.
func (c *Config) MaxStaleCommits() (int, bool) {
	if c == nil || c.Tests.MaxStaleCommits == nil {
		return 0, false
	}
	return *c.Tests.MaxStaleCommits, true
}

// RetryCount returns the configured testfast flaky-retry count, if set.
func (c *Config) RetryCount() (int, bool) {
	if c == nil || c.Tests.Retry == nil {
		return 0, false
	}
	return *c.Tests.Retry, true
}

// SourcePath returns the loaded file path, or "" if defaults were used.
func (c *Config) SourcePath() string {
	if c == nil {
		return ""
	}
	return c.sourcePath
}

// ConfigRelPath returns the repo-relative slash path of the loaded config file, if inside rootDir.
func (c *Config) ConfigRelPath() string {
	if c == nil {
		return ""
	}
	return c.configRelPath
}

// PartDuration returns the configured testfast part duration, if set.
func (c *Config) PartDuration() (time.Duration, bool) {
	if c == nil {
		return 0, false
	}
	return c.partDuration, c.hasPart
}

// StrictWait returns the configured testfast strict_wait value, if set.
func (c *Config) StrictWait() (bool, bool) {
	if c == nil || c.Tests.StrictWait == nil {
		return false, false
	}
	return *c.Tests.StrictWait, true
}

// BinaryConsumers returns the deterministic, normalized list of binary consumer rules.
func (c *Config) BinaryConsumers() []BinaryConsumer {
	if c == nil {
		return nil
	}
	return c.binarySpecs
}

// DependencyConsumer reports whether a package consumes any configured
// assets or binaries, independent of which files have changed.
func (c *Config) DependencyConsumer(importPath, modPath string) (assets, binaries bool) {
	if c == nil {
		return
	}
	for _, rule := range c.compiledAssets {
		for _, pat := range rule.packages {
			if pat.Match(importPath, modPath) {
				assets = true
			}
		}
	}
	for _, rule := range c.binarySpecs {
		for _, pat := range rule.Consumers {
			if pat.Match(importPath, modPath) {
				binaries = true
			}
		}
	}
	return
}

// IsAlwaysAllPackage reports whether importPath matches tests.always_all.
func (c *Config) IsAlwaysAllPackage(importPath, modPath string) bool {
	if c == nil {
		return false
	}
	for _, pat := range c.alwaysAllPats {
		if pat.Match(importPath, modPath) {
			return true
		}
	}
	return false
}

// IsNoSplitPackage reports whether importPath matches tests.no_split.
func (c *Config) IsNoSplitPackage(importPath, modPath string) bool {
	if c == nil {
		return false
	}
	for _, pat := range c.noSplitPats {
		if pat.Match(importPath, modPath) {
			return true
		}
	}
	return false
}

// IsGlobalInvalidationFile reports whether repo-relative slash path forces a full run.
func (c *Config) IsGlobalInvalidationFile(relPath string) bool {
	relPath = normalizeRelPath(relPath)
	switch relPath {
	case "go.mod", "go.sum", "go.work", "go.work.sum":
		return true
	}
	switch filepath.Base(relPath) {
	case "go.mod", "go.sum", "go.work", "go.work.sum":
		return true
	}
	if c == nil {
		return false
	}
	if c.configRelPath != "" && relPath == c.configRelPath {
		return true
	}
	return c.MatchesGlobalRule(relPath)
}

// MatchesGlobalRule reports whether relPath matches a configured files.global
// pattern, leaving out the built-in module and config files.
func (c *Config) MatchesGlobalRule(relPath string) bool {
	if c == nil {
		return false
	}
	relPath = normalizeRelPath(relPath)
	for _, g := range c.globalGlobs {
		if g.Match(relPath) {
			return true
		}
	}
	return false
}

// IsIgnoredFile reports whether repo-relative slash path matches files.ignore
// (including built-in ignore defaults unless files.default_ignore is false).
func (c *Config) IsIgnoredFile(relPath string) bool {
	if c == nil {
		return false
	}
	relPath = normalizeRelPath(relPath)
	for _, g := range c.ignoreGlobs {
		if g.Match(relPath) {
			return true
		}
	}
	return false
}

// MatchAssetConsumers returns all consuming package import paths matched by
// deps.assets rules for relPath, expanding recursive `...` patterns against
// knownPkgs. Returns matched=true if any asset rule matched relPath.
func (c *Config) MatchAssetConsumers(relPath, modPath string, knownPkgs []string) (consumers []string, matched bool) {
	if c == nil {
		return nil, false
	}
	relPath = normalizeRelPath(relPath)
	seen := make(map[string]struct{})
	for _, rule := range c.compiledAssets {
		ruleHit := false
		for _, g := range rule.match {
			if g.Match(relPath) {
				ruleHit = true
				break
			}
		}
		if !ruleHit {
			continue
		}
		matched = true
		for _, pkg := range ExpandPatterns(modPath, rule.packages, knownPkgs) {
			if _, ok := seen[pkg]; !ok {
				seen[pkg] = struct{}{}
				consumers = append(consumers, pkg)
			}
		}
	}
	slices.Sort(consumers)
	return consumers, matched
}

// IsUncertainTestName reports whether test name is non-deterministic/uncertain.
// Fuzz* tests are always uncertain regardless of configuration.
func (c *Config) IsUncertainTestName(name string) bool {
	if strings.HasPrefix(name, "Fuzz") {
		return true
	}
	if c == nil {
		return false
	}
	for _, re := range c.uncertainRes {
		if re.MatchString(name) {
			return true
		}
	}
	return false
}

// IndexDigest computes a deterministic SHA-256 hex digest over only the config
// settings that affect testimpact index output (tests.always_all and effective
// tests.uncertain patterns). Edits to files.ignore or testfast options do not
// change the digest.
func (c *Config) IndexDigest(modPath string) string {
	type payload struct {
		Workspace bool     `json:"workspace,omitempty"`
		Version   int      `json:"version"`
		AlwaysAll []string `json:"always_all"`
		Uncertain []string `json:"uncertain"`
	}
	var p payload
	p.Version = CurrentVersion
	if c != nil {
		p.Version = c.Version
		p.Workspace = c.Workspace != nil && *c.Workspace
		for _, pat := range c.alwaysAllPats {
			p.AlwaysAll = append(p.AlwaysAll, pat.Canonical(modPath))
		}
		p.Uncertain = slices.Clone(c.uncertainRaw)
	}
	slices.Sort(p.AlwaysAll)
	p.AlwaysAll = slices.Compact(p.AlwaysAll)
	slices.Sort(p.Uncertain)
	p.Uncertain = slices.Compact(p.Uncertain)

	data, _ := json.Marshal(p)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ValidateAgainstPackages checks that every package pattern referenced in the
// config matches at least one package in knownPkgs. It returns a list of
// human-readable issues (empty if all patterns match).
func (c *Config) ValidateAgainstPackages(modPath string, knownPkgs []string) []string {
	if c == nil {
		return nil
	}
	knownSet := make(map[string]struct{}, len(knownPkgs))
	for _, p := range knownPkgs {
		knownSet[p] = struct{}{}
	}
	matchesAny := func(pat PkgPattern) bool {
		if !pat.Recursive {
			_, ok := knownSet[pat.Resolve(modPath)]
			return ok
		}
		for _, pkg := range knownPkgs {
			if pat.Match(pkg, modPath) {
				return true
			}
		}
		return false
	}

	var issues []string
	for _, pat := range c.alwaysAllPats {
		if !matchesAny(pat) {
			issues = append(issues, fmt.Sprintf("tests.always_all pattern %q matches no package in %s", pat.Raw, modPath))
		}
	}
	for _, pat := range c.noSplitPats {
		if !matchesAny(pat) {
			issues = append(issues, fmt.Sprintf("tests.no_split pattern %q matches no package in %s", pat.Raw, modPath))
		}
	}
	for _, bc := range c.binarySpecs {
		binPkg := ResolvePkgSpec(modPath, bc.Binary)
		if _, ok := knownSet[binPkg]; !ok {
			issues = append(issues, fmt.Sprintf("deps.binaries key %q (%s) matches no package in %s", bc.Binary, binPkg, modPath))
		}
		for _, cp := range bc.Consumers {
			if !matchesAny(cp) {
				issues = append(issues, fmt.Sprintf("deps.binaries[%q] consumer %q matches no package in %s", bc.Binary, cp.Raw, modPath))
			}
		}
	}
	for i, rule := range c.compiledAssets {
		for _, pp := range rule.packages {
			if !matchesAny(pp) {
				issues = append(issues, fmt.Sprintf("deps.assets[%d] package %q matches no package in %s", i, pp.Raw, modPath))
			}
		}
	}
	return issues
}

func normalizeRelPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "./")
	return p
}

// PlanDigest binds the index rules and the additional inputs used by the
// planner. Execution-only choices such as retries do not affect selection.
func (c *Config) PlanDigest(modPath string) string {
	if c == nil {
		c = Default()
	}
	payload := struct {
		Module, Index   string
		NoSplit         []string `json:",omitempty"`
		Global, Ignore  []string
		Deps            DepsConfig
		MaxStaleCommits *int
		SpotPercent     *int `json:",omitempty"`
	}{Module: modPath, Index: c.IndexDigest(modPath), NoSplit: c.Tests.NoSplit, Deps: c.Deps, MaxStaleCommits: c.Tests.MaxStaleCommits, SpotPercent: c.Tests.SpotPercent}
	for _, g := range c.globalGlobs {
		payload.Global = append(payload.Global, g.raw)
	}
	for _, g := range c.ignoreGlobs {
		payload.Ignore = append(payload.Ignore, g.raw)
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// VerdictCache reports the experimental cache setting and whether it was specified.
func (c *Config) VerdictCache() (bool, bool) {
	if c == nil || c.Tests.VerdictCache == nil {
		return false, false
	}
	return *c.Tests.VerdictCache, true
}

// OpenWorkspace applies the effective CLI/config choice before computing
// digests. Workspace callers use an empty module prefix. Normalize relative
// selectors once so every consumer sees the same full import paths.
func (c *Config) OpenWorkspace(ctx context.Context, root string, override *bool) (*workspace.Workspace, error) {
	if override != nil {
		c.Workspace = override
	}
	if c.Workspace == nil || !*c.Workspace {
		return nil, nil
	}
	w, err := workspace.Discover(ctx, root)
	if err != nil {
		return nil, err
	}
	bind := func(pats []PkgPattern) {
		for i := range pats {
			pats[i].work = w
		}
	}
	bind(c.alwaysAllPats)
	bind(c.noSplitPats)
	for _, a := range c.compiledAssets {
		bind(a.packages)
	}
	for i, b := range c.binarySpecs {
		p, _ := ParsePkgPattern(b.Binary)
		p.work = w
		c.binarySpecs[i].Binary = p.Resolve("")
		bind(b.Consumers)
	}
	return w, nil
}
