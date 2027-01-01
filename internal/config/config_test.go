package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadDiscoverAndValidate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".github", "testtools.yaml")
	writeConfigFile(t, cfgPath, `version: 1

files:
  global:
    - toolchain.env
    - .github/actions/**
  ignore:
    - docs/**
    - "**/*.txt"

deps:
  binaries:
    cmd/helper:
      - pkg/consumer/...
  assets:
    - match:
        - docs/guide.md
        - testdata/shared/**
      packages:
        - pkg/docs
        - pkg/parser/...

tests:
  always_all:
    - .
    - e2e/...
  uncertain:
    - "^TestProperty"
  no_split:
    - internal/gpu/...
  part: 12s
  strict_wait: true
`)

	// Auto-discovery should pick up .github/testtools.yaml when path == "".
	cfg, err := Load("", dir, false)
	if err != nil {
		t.Fatalf("Load(auto-discover): %v", err)
	}
	if cfg.SourcePath() != cfgPath {
		t.Fatalf("SourcePath = %q, want %q", cfg.SourcePath(), cfgPath)
	}
	if cfg.ConfigRelPath() != ".github/testtools.yaml" {
		t.Fatalf("ConfigRelPath = %q", cfg.ConfigRelPath())
	}

	const mod = "example.com/m"
	if !cfg.IsAlwaysAllPackage(mod, mod) ||
		!cfg.IsAlwaysAllPackage(mod+"/e2e", mod) ||
		!cfg.IsAlwaysAllPackage(mod+"/e2e/core", mod) ||
		cfg.IsAlwaysAllPackage(mod+"/e2e2/core", mod) {
		t.Fatal("unexpected IsAlwaysAllPackage results")
	}
	if !cfg.IsNoSplitPackage(mod+"/internal/gpu/gl", mod) || cfg.IsNoSplitPackage(mod+"/internal/gpu2", mod) {
		t.Fatal("unexpected IsNoSplitPackage results")
	}
	if !cfg.IsGlobalInvalidationFile(".github/testtools.yaml") ||
		!cfg.IsGlobalInvalidationFile("go.mod") ||
		!cfg.IsGlobalInvalidationFile("toolchain.env") ||
		!cfg.IsGlobalInvalidationFile(".github/actions/go/action.yml") {
		t.Fatal("expected global invalidation rules to match")
	}
	// Built-in ignores should be merged by default alongside user ignores.
	if !cfg.IsIgnoredFile("README.md") ||
		!cfg.IsIgnoredFile("docs/a/b.md") ||
		!cfg.IsIgnoredFile("notes.txt") ||
		!cfg.IsIgnoredFile("deep/dir/notes.txt") {
		t.Fatal("expected merged ignore globs to match")
	}
	// Built-in uncertain ("Homun") + Fuzz* + custom regex should all match.
	if !cfg.IsUncertainTestName("FuzzParser") ||
		!cfg.IsUncertainTestName("TestHomunWidget") ||
		!cfg.IsUncertainTestName("TestPropertySort") ||
		cfg.IsUncertainTestName("TestNormal") {
		t.Fatal("unexpected IsUncertainTestName results")
	}
	if d, ok := cfg.PartDuration(); !ok || d != 12*time.Second {
		t.Fatalf("PartDuration = (%v, %v), want (12s, true)", d, ok)
	}
	if sw, ok := cfg.StrictWait(); !ok || !sw {
		t.Fatalf("StrictWait = (%v, %v), want (true, true)", sw, ok)
	}

	known := []string{
		mod,
		mod + "/cmd/helper",
		mod + "/e2e/core",
		mod + "/internal/gpu/gl",
		mod + "/pkg/consumer/a",
		mod + "/pkg/docs",
		mod + "/pkg/parser/v1",
	}
	if issues := cfg.ValidateAgainstPackages(mod, known); len(issues) != 0 {
		t.Fatalf("ValidateAgainstPackages unexpected issues: %v", issues)
	}

	consumers, matched := cfg.MatchAssetConsumers("testdata/shared/sub/a.bin", mod, known)
	if !matched || !slices.Equal(consumers, []string{mod + "/pkg/docs", mod + "/pkg/parser/v1"}) {
		t.Fatalf("MatchAssetConsumers = (%v, %v)", consumers, matched)
	}

	// Missing package should be caught by ValidateAgainstPackages.
	if issues := cfg.ValidateAgainstPackages(mod, []string{mod}); len(issues) == 0 {
		t.Fatal("expected ValidateAgainstPackages to flag missing packages")
	}

	// -no-config bypasses auto-discovery and uses pure defaults.
	noCfg, err := Load("", dir, true)
	if err != nil {
		t.Fatalf("Load(noConfig): %v", err)
	}
	if noCfg.SourcePath() != "" || noCfg.IsAlwaysAllPackage(mod+"/e2e/core", mod) {
		t.Fatalf("expected built-in defaults when noConfig=true, got source=%q", noCfg.SourcePath())
	}
}

func TestDisableBuiltinDefaultsAndValidationErrors(t *testing.T) {
	t.Parallel()

	cfg, err := DecodeBytes([]byte(`
version: 1
files:
  default_ignore: false
  ignore:
    - only.md
tests:
  default_uncertain: false
  uncertain:
    - "^TestCustom$"
`))
	if err != nil {
		t.Fatalf("DecodeBytes: %v", err)
	}
	if cfg.IsIgnoredFile("README.md") || !cfg.IsIgnoredFile("only.md") {
		t.Fatal("default_ignore: false did not suppress built-in ignores")
	}
	if cfg.IsUncertainTestName("TestHomunX") || !cfg.IsUncertainTestName("TestCustom") || !cfg.IsUncertainTestName("FuzzAlways") {
		t.Fatal("default_uncertain: false did not suppress built-in uncertain while keeping Fuzz*")
	}

	// JSON input must also decode cleanly.
	jcfg, err := DecodeBytes([]byte(`{"version":1,"tests":{"always_all":["e2e/..."]}}`))
	if err != nil || !jcfg.IsAlwaysAllPackage("example.com/m/e2e/sub", "example.com/m") {
		t.Fatalf("JSON decode failed: cfg=%+v err=%v", jcfg, err)
	}

	badConfigs := map[string]string{
		"unknown_field":       "unknown_key: true\n",
		"legacy_field":        "unindexed_packages:\n  - e2e/core\n",
		"bad_version":         "version: 2\n",
		"trailing_slash_glob": "files:\n  ignore:\n    - docs/\n",
		"parent_glob":         "files:\n  global:\n    - ../outside.yml\n",
		"unclosed_class":      "files:\n  ignore:\n    - '[abc'\n",
		"recursive_binary":    "deps:\n  binaries:\n    cmd/...:\n      - pkg/a\n",
		"empty_bin_consumers": "deps:\n  binaries:\n    cmd/a: []\n",
		"asset_no_match":      "deps:\n  assets:\n    - packages: [pkg/a]\n",
		"asset_no_packages":   "deps:\n  assets:\n    - match: [docs/a.md]\n",
		"bad_regexp":          "tests:\n  uncertain:\n    - '[unclosed'\n",
		"bad_part_duration":   "tests:\n  part: notaduration\n",
		"zero_part_duration":  "tests:\n  part: 0s\n",
		"bad_pkg_mid_ellip":   "tests:\n  always_all:\n    - a/.../b\n",
		"malformed_yaml_tag":  "version: 1\ntests:\n  always_all:\n   !00000000 ",
	}
	for name, body := range badConfigs {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeBytes([]byte(body)); err == nil {
				t.Fatalf("DecodeBytes(%s) unexpectedly succeeded", name)
			}
		})
	}
}

func TestIndexDigestSensitivity(t *testing.T) {
	t.Parallel()

	const mod = "example.com/m"
	cfg1, err := DecodeBytes([]byte(`
version: 1
files:
  ignore: ["docs/**"]
tests:
  always_all: ["e2e/...", "pkg/b"]
  uncertain: ["^TestA", "^TestB"]
  part: 5s
`))
	if err != nil {
		t.Fatal(err)
	}
	// Reordering lists and changing non-index fields (files.ignore, tests.part) must preserve IndexDigest.
	cfg2, err := DecodeBytes([]byte(`
version: 1
files:
  ignore: ["**/*.md"]
  default_ignore: false
tests:
  always_all: ["pkg/b", "./e2e/..."]
  uncertain: ["^TestB", "^TestA"]
  part: 20s
  no_split: ["internal/gpu/..."]
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg1.IndexDigest(mod) != cfg2.IndexDigest(mod) {
		t.Fatalf("IndexDigest changed across equivalent index configs: %s != %s", cfg1.IndexDigest(mod), cfg2.IndexDigest(mod))
	}

	// Changing tests.always_all or tests.uncertain must change IndexDigest.
	cfg3, err := DecodeBytes([]byte(`
version: 1
tests:
  always_all: ["e2e/..."]
  uncertain: ["^TestA", "^TestB"]
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg1.IndexDigest(mod) == cfg3.IndexDigest(mod) {
		t.Fatalf("IndexDigest failed to change when tests.always_all changed")
	}
}

func FuzzDecodeConfig(f *testing.F) {
	f.Add("version: 1\ntests:\n  always_all:\n    - e2e/...\n")
	f.Add(`{"version":1,"files":{"ignore":["docs/**"]}}`)
	f.Add("unknown_field: 123\n")
	f.Add("")
	f.Fuzz(func(t *testing.T, data string) {
		cfg, err := DecodeBytes([]byte(data))
		if err != nil {
			return
		}
		_ = cfg.IndexDigest("example.com/m")
		_ = cfg.IsIgnoredFile("README.md")
		_ = cfg.IsGlobalInvalidationFile("go.mod")
		_ = cfg.IsUncertainTestName("TestFoo")
	})
}

func FuzzCompileGlob(f *testing.F) {
	f.Add("docs/**")
	f.Add("**/*.md")
	f.Add("a/**/b/*/c?.go")
	f.Add("[a-z]*.txt")
	f.Add("bad/[")
	f.Fuzz(func(t *testing.T, pat string) {
		g, err := CompileGlob(pat)
		if err != nil {
			return
		}
		_ = g.Match("a/b/c.md")
		_ = g.Match("README.md")
		if slices.Contains(strings.Split(g.String(), "/"), "..") {
			t.Fatalf("compiled glob retained '..' segment: %q", g.String())
		}
	})
}

func writeConfigFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSpotPercent(t *testing.T) {
	if _, ok := Default().SpotPercent(); ok {
		t.Fatal("unexpected default")
	}
	for input, want := range map[string]int{"0": 0, "100": 100, "101": -1, "-1": -1} {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.yaml")
		writeConfigFile(t, path, "version: 1\ntests: {spot_percent: "+input+"}\n")
		cfg, err := Load(path, dir, false)
		if want < 0 {
			if err == nil || !strings.Contains(err.Error(), "spot_percent") {
				t.Errorf("%s: %v", input, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if n, ok := cfg.SpotPercent(); !ok || n != want {
			t.Errorf("%s: %d, %t", input, n, ok)
		}
	}
}

func TestVerdictCache(t *testing.T) {
	for input, want := range map[string]bool{"": false, "tests: {verdict_cache: false}": false, "tests: {verdict_cache: true}": true} {
		cfg, err := DecodeBytes([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		if got, set := cfg.VerdictCache(); got != want || set != (input != "") {
			t.Errorf("%q: got %v, set %v", input, got, set)
		}
	}
}

func TestWorkspaceConfigDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	member := filepath.Join(root, "modB")
	memberFile := filepath.Join(member, ".testtools.yaml")
	writeConfigFile(t, memberFile, "tests: {always_all: [ex.test/b]}\n")
	cfg, err := LoadForScope("", root, false, new(true), member)
	if err != nil || cfg.SourcePath() != "" {
		t.Fatalf("unexpected member fallback with -workspace: %s, %v", cfg.SourcePath(), err)
	}
	rootFile := filepath.Join(root, ".testtools.yaml")
	writeConfigFile(t, rootFile, "workspace: true\ntests: {always_all: [ex.test/a]}\n")
	cfg, err = Load("", root, false, member)
	if err != nil || cfg.SourcePath() != rootFile || !cfg.IsAlwaysAllPackage("ex.test/a", "") {
		t.Fatalf("missing root settings: %s, %v", cfg.SourcePath(), err)
	}
	cfg, err = LoadForScope("", root, false, new(false), member)
	if err != nil || cfg.SourcePath() != memberFile {
		t.Fatalf("missing single-module settings: %s, %v", cfg.SourcePath(), err)
	}
}
