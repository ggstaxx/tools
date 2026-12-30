package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestConfigResolution(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, ".github", "testimpact.yaml")
	writeFile(t, yamlPath, `# Repository testimpact configuration
unindexed_packages:
  - .
  - e2e/core
executable_consumers:
  - binary: cmd/helper
    consumers:
      - pkg/consumer
non_import_assets:
  - exact: docs/guide.md
    consumers:
      - pkg/docs
global_invalidation_exact:
  - toolchain.env
global_invalidation_prefixes:
  - .github/actions/
doc_only_exact:
  - README.md
doc_only_prefixes:
  - docs/
uncertain_test_substrings:
  - Homun
  - Property
`)

	cfg, err := loadConfig(yamlPath, dir)
	if err != nil {
		t.Fatalf("loadConfig(yaml): %v", err)
	}
	if !cfg.isUnindexedPackage("example.com/m", "example.com/m") {
		t.Fatal("expected root package '.' to be unindexed")
	}
	if !cfg.isUnindexedPackage("example.com/m/e2e/core", "example.com/m") {
		t.Fatal("expected e2e/core to be unindexed")
	}
	if !cfg.isGlobalInvalidationFile(".github/testimpact.yaml") {
		t.Fatal("expected config file itself to trigger global invalidation")
	}
	if !cfg.isGlobalInvalidationFile("go.mod") || !cfg.isGlobalInvalidationFile("toolchain.env") || !cfg.isGlobalInvalidationFile(".github/actions/go/action.yml") {
		t.Fatal("expected global invalidation rules to match")
	}
	if !cfg.isUncertainTestName("FuzzParser") || !cfg.isUncertainTestName("TestWidgetProperty") || cfg.isUncertainTestName("TestNormal") {
		t.Fatal("unexpected uncertain test matching")
	}

	// JSON configs must also decode cleanly.
	jsonCfg, err := decodeConfigBytes([]byte(`{"unindexed_packages":["e2e/core"]}`))
	if err != nil || !jsonCfg.isUnindexedPackage("example.com/m/e2e/core", "example.com/m") {
		t.Fatalf("decodeConfigBytes(json): cfg=%+v err=%v", jsonCfg, err)
	}

	// Unknown keys and invalid rules must fail loudly.
	for name, bad := range map[string]string{
		"unknown_field":    "unknown_key: true\n",
		"missing_binary":   "executable_consumers:\n  - consumers: [pkg/a]\n",
		"missing_consumer": "executable_consumers:\n  - binary: cmd/foo\n",
		"empty_asset":      "non_import_assets:\n  - consumers: [pkg/a]\n",
	} {
		if _, err := decodeConfigBytes([]byte(bad)); err == nil {
			t.Fatalf("decodeConfigBytes(%s) unexpectedly succeeded", name)
		}
	}
}

func TestBuildStableCohorts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "alpha_test.go"), `package p
import "testing"
func TestA1(t *testing.T) {}
func TestA2(t *testing.T) {}
func TestA3(t *testing.T) {}
`)
	writeFile(t, filepath.Join(dir, "beta_test.go"), `package p
import "testing"
func TestB1(t *testing.T) {}
`)

	discovered := []string{"TestA3", "TestB1", "TestA1", "TestA2", "TestGenerated"}
	cohorts, err := buildStableCohorts(dir, []string{"alpha_test.go", "beta_test.go"}, nil, discovered, 2)
	if err != nil {
		t.Fatalf("buildStableCohorts: %v", err)
	}
	if len(cohorts) != 4 {
		t.Fatalf("got %d cohorts, want 4: %+v", len(cohorts), cohorts)
	}
	if cohorts[0].Name != "_other" || !slices.Equal(cohorts[0].Tests, []string{"TestGenerated"}) {
		t.Fatalf("cohort[0] = %+v", cohorts[0])
	}
	if cohorts[1].Name != "alpha_test.go#1" || !slices.Equal(cohorts[1].Tests, []string{"TestA1", "TestA2"}) {
		t.Fatalf("cohort[1] = %+v", cohorts[1])
	}
	if cohorts[2].Name != "alpha_test.go#2" || !slices.Equal(cohorts[2].Tests, []string{"TestA3"}) {
		t.Fatalf("cohort[2] = %+v", cohorts[2])
	}
	if cohorts[3].Name != "beta_test.go" || !slices.Equal(cohorts[3].Tests, []string{"TestB1"}) {
		t.Fatalf("cohort[3] = %+v", cohorts[3])
	}
}

func TestParseTextfmtProfile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	rel := "sample.go" // root package file (like github.com/ironpark/ggui)
	src := `package sample

var topInit = func() int { return 1 }()

func init() {
	_ = topInit
}

func init() {
	_ = 2
}

type Box[T any] struct{}

func (b *Box[T]) Do() int {
	fn := func() int { return 42 }
	return fn()
}

func Uncovered() int { return 0 }
`
	writeFile(t, filepath.Join(root, rel), src)
	spans := newASTSpanIndex(root)

	profile := strings.Join([]string{
		"mode: count",
		"example.com/mod/sample.go:3.26,3.37 1 1",
		"example.com/mod/sample.go:5.13,7.2 1 1",
		"example.com/mod/sample.go:9.13,11.2 1 0",
		"example.com/mod/sample.go:16.20,16.31 1 5",
		"example.com/mod/sample.go:20.22,20.32 1 0",
		"other.org/ext/foo.go:1.1,2.1 1 9",
	}, "\n")

	syms, uncertain, err := parseTextfmtProfile(strings.NewReader(profile), "example.com/mod", spans)
	if err != nil {
		t.Fatalf("parseTextfmtProfile: %v", err)
	}
	if len(uncertain) != 0 {
		t.Fatalf("unexpected uncertain reasons: %v", uncertain)
	}
	want := []string{
		"sample.go::Box.Do@L15:C1",
		"sample.go::__pkg_init__",
		"sample.go::init@L5:C1",
	}
	if !slices.Equal(syms, want) {
		t.Fatalf("symbols = %v, want %v", syms, want)
	}
}

func TestClassifyGoFileChange(t *testing.T) {
	t.Parallel()

	base := `package p

import "strings"

const secret = 1

type s struct{ v int }

func (x *s) Foo(a string) string {
	return strings.TrimSpace(a)
}

func Bar() int {
	return secret
}
`

	t.Run("isolated_body_edit_with_line_shift_uses_base_symbol_key", func(t *testing.T) {
		head := `package p

import "strings"

const secret = 1

type s struct{ v int }

func (x *s) Foo(a string) string {
	v := strings.TrimSpace(a)
	return v
}

func Bar() int {
	return secret
}
`
		res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p/p.go")
		if !res.Isolated {
			t.Fatalf("expected Isolated=true, got reason %q", res.Reason)
		}
		want := []string{"pkg/p/p.go::s.Foo@L9:C1"}
		if !slices.Equal(res.ChangedFuncs, want) {
			t.Fatalf("ChangedFuncs = %v, want %v", res.ChangedFuncs, want)
		}
	})

	for name, head := range map[string]string{
		"private_const":  strings.Replace(base, "const secret = 1", "const secret = 2", 1),
		"private_struct": strings.Replace(base, "type s struct{ v int }", "type s struct{ v int `json:\"v\"` }", 1),
		"import_alias":   strings.Replace(base, `import "strings"`, `import str "strings"`, 1),
		"signature":      strings.Replace(base, "func Bar() int", "func Bar() int64", 1),
		"method_added":   base + "\nfunc (x *s) MarshalJSON() ([]byte, error) { return nil, nil }\n",
		"build_tag":      "//go:build linux\n\n" + base,
		"init_added":     base + "\nfunc init() {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p/p.go")
			if res.Isolated {
				t.Fatalf("%s: expected Isolated=false, got true (%v)", name, res.ChangedFuncs)
			}
		})
	}

	t.Run("var_referencing_edited_test_detected", func(t *testing.T) {
		sources := map[string][]byte{
			"pkg/p_test.go": []byte(`package p
import "testing"
var ref = TestA
func TestA(t *testing.T) {}
`),
		}
		if !isTestSymbolReferencedElsewhere(sources, []string{"TestA"}) {
			t.Fatalf("expected package-level var reference to TestA to be detected")
		}
	})
}

func TestMergeIndexes(t *testing.T) {
	t.Parallel()

	ident := BuildIdentity{GoVersion: "go1.27.5", GOOS: "linux", GOARCH: "amd64", CGOEnabled: "0", GoWork: "off"}
	s1 := &Index{
		SchemaVersion:     planfmt.SchemaVersion,
		BuildIdentity:     ident,
		BaseCommit:        "abc123",
		Shards:            []string{"core"},
		Packages:          []string{"mod/core"},
		Cohorts:           []Cohort{{ID: 0, PkgID: 0, Name: "a_test.go", Tests: []string{"TestCoreA"}}},
		Symbols:           map[string][]int{"shared/util.go::Fn@L1:C1": {0}},
		PkgAllTests:       map[string][]string{"0": {"TestCoreA"}},
		UnindexedPackages: []string{"mod/e2e"},
	}
	s2 := &Index{
		SchemaVersion: planfmt.SchemaVersion,
		BuildIdentity: ident,
		BaseCommit:    "abc123",
		Shards:        []string{"ui"},
		Packages:      []string{"mod/ui"},
		Cohorts:       []Cohort{{ID: 0, PkgID: 0, Name: "b_test.go", Tests: []string{"TestUIB"}}},
		Symbols:       map[string][]int{"shared/util.go::Fn@L1:C1": {0}},
		PkgAllTests:   map[string][]string{"0": {"TestUIB"}},
	}

	merged, err := mergeIndexes([]*Index{s1, s2})
	if err != nil {
		t.Fatalf("mergeIndexes: %v", err)
	}
	if len(merged.Packages) != 2 || len(merged.Cohorts) != 2 {
		t.Fatalf("unexpected merged counts: %+v", merged)
	}
	if got := merged.Symbols["shared/util.go::Fn@L1:C1"]; !slices.Equal(got, []int{0, 1}) {
		t.Fatalf("cross-shard symbol hits = %v, want [0 1]", got)
	}
	if _, err := mergeIndexes([]*Index{s1, s1}); err == nil {
		t.Fatalf("expected error on duplicate package across shards")
	}
}

func TestEvaluateShadow(t *testing.T) {
	t.Parallel()

	plan := &planfmt.Plan{
		SchemaVersion: planfmt.SchemaVersion,
		Mode:          "shadow",
		Packages: map[string]planfmt.PackagePlan{
			"mod/a": {Mode: "select", Tests: []string{"TestHit"}},
			"mod/b": {Mode: "build_only"},
		},
	}
	events := []planfmt.TestEvent{
		{Package: "mod/a", Test: "TestHit/sub", Parent: "TestHit", Status: "fail"},
		{Package: "mod/a", Test: "TestHit", Parent: "TestHit", Status: "fail"},
		{Package: "mod/a", Test: "TestMiss", Parent: "TestMiss", Status: "fail"},
		{Package: "mod/b", Status: "build_fail"},
	}
	rep := evaluateShadow(plan, events)
	if rep.TotalFailures != 3 || rep.CaughtFailures != 2 || len(rep.MissedFailures) != 1 {
		t.Fatalf("unexpected shadow report: %+v", rep)
	}
	if rep.MissedFailures[0].Test != "TestMiss" {
		t.Fatalf("unexpected missed failure: %+v", rep.MissedFailures[0])
	}
}

func TestEndToEndIndexAndPlanMutations(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/tiademo\n\ngo 1.24\n")
	writeFile(t, filepath.Join(repo, ".github", "testimpact.yaml"), `executable_consumers:
  - binary: cmd/helper
    consumers:
      - pkg/c
non_import_assets:
  - exact: docs/spec.md
    consumers:
      - pkg/c
`)
	writeFile(t, filepath.Join(repo, "docs", "spec.md"), "# spec\n")
	writeFile(t, filepath.Join(repo, "cmd/helper/main.go"), "package main\nfunc main() {}\n")
	writeFile(t, filepath.Join(repo, "pkg/a/a.go"), `package a

const factor = 2

func Foo(x int) int {
	return x * factor
}

func Bar(x int) int {
	return x + 1
}
`)
	writeFile(t, filepath.Join(repo, "pkg/b/b.go"), `package b

import "example.com/tiademo/pkg/a"

func CallFoo(x int) int { return a.Foo(x) }
func CallBar(x int) int { return a.Bar(x) }
`)
	writeFile(t, filepath.Join(repo, "pkg/c/foo_test.go"), `package c

import (
	"testing"

	"example.com/tiademo/pkg/b"
)

func TestFooFlow(t *testing.T) {
	if b.CallFoo(3) != 6 {
		t.Fatal("bad foo")
	}
}
`)
	writeFile(t, filepath.Join(repo, "pkg/c/bar_test.go"), `package c

import (
	"testing"

	"example.com/tiademo/pkg/b"
)

func TestBarFlow(t *testing.T) {
	if b.CallBar(3) != 4 {
		t.Fatal("bad bar")
	}
}
`)
	writeFile(t, filepath.Join(repo, "pkg/c/skip_test.go"), `package c

import "testing"

func TestConditional(t *testing.T) {
	t.Skip("platform dependent")
}
`)
	writeFile(t, filepath.Join(repo, "pkg/c/testdata/fixture.go"), "package fixture\nconst V = 1\n")
	writeFile(t, filepath.Join(repo, "pkg/d/uncertain_test.go"), `package d

import (
	"testing"

	"example.com/tiademo/pkg/b"
)

func TestDownstreamConditional(t *testing.T) {
	t.Skip("downstream uncertain cohort")
	_ = b.CallFoo(1)
}
`)
	writeFile(t, filepath.Join(repo, "orphan/testdata/shared.json"), `{"v":1}`)

	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	cfgPath := filepath.Join(repo, ".github", "testimpact.yaml")
	idxPath := filepath.Join(t.TempDir(), "index.json.gz")
	err = buildIndex(context.Background(), indexOptions{
		outPath:        idxPath,
		configPath:     cfgPath,
		shard:          "all",
		jobs:           2,
		maxCohortTests: 10,
		timeout:        60_000_000_000,
		coverPkg:       "./...",
	}, []string{"./..."})
	if err != nil {
		t.Fatalf("buildIndex: %v", err)
	}

	// Mutation 1: isolated body edit inside pkg/a.Foo -> selects ONLY TestFooFlow + uncertain TestConditional.
	writeFile(t, filepath.Join(repo, "pkg/a/a.go"), `package a

const factor = 2

func Foo(x int) int {
	return x * factor + 0
}

func Bar(x int) int {
	return x + 1
}
`)
	runGit("add", "pkg/a/a.go")
	runGit("commit", "-m", "isolated edit in Foo")

	plan1Path := filepath.Join(t.TempDir(), "plan1.json")
	if err := generatePlan(context.Background(), planOptions{
		indexPath:  idxPath,
		configPath: cfgPath,
		baseRef:    baseSHA,
		headRef:    "HEAD",
		outPath:    plan1Path,
		mode:       "impact",
	}, []string{"./..."}); err != nil {
		t.Fatalf("generatePlan mutation 1: %v", err)
	}
	plan1, err := planfmt.ReadPlan(plan1Path)
	if err != nil {
		t.Fatal(err)
	}
	pp := plan1.Packages["example.com/tiademo/pkg/c"]
	if pp.Mode != "select" || !slices.Equal(pp.Tests, []string{"TestConditional", "TestFooFlow"}) {
		t.Fatalf("mutation 1 (pkg/c): got %+v", pp)
	}
	// Downstream pkg/d only has an uncertain cohort; it must still be selected when pkg/a changes.
	ppD := plan1.Packages["example.com/tiademo/pkg/d"]
	if ppD.Mode != "select" || !slices.Equal(ppD.Tests, []string{"TestDownstreamConditional"}) {
		t.Fatalf("mutation 1 (downstream uncertain pkg/d): got %+v", ppD)
	}
	mutation1SHA := runGit("rev-parse", "HEAD")

	// Mutation 2: external binary (cmd/helper) edit -> executable_consumers widens pkg/c to mode: "all".
	runGit("reset", "--hard", baseSHA)
	writeFile(t, filepath.Join(repo, "cmd/helper/main.go"), "package main\nfunc main() { _ = 1 }\n")
	runGit("add", "cmd/helper/main.go")
	runGit("commit", "-m", "edit external binary")

	plan2Path := filepath.Join(t.TempDir(), "plan2.json")
	if err := generatePlan(context.Background(), planOptions{
		indexPath:  idxPath,
		configPath: cfgPath,
		baseRef:    baseSHA,
		headRef:    "HEAD",
		outPath:    plan2Path,
		mode:       "impact",
	}, []string{"./..."}); err != nil {
		t.Fatalf("generatePlan mutation 2: %v", err)
	}
	plan2, err := planfmt.ReadPlan(plan2Path)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan2.Packages["example.com/tiademo/pkg/c"].Mode; got != "all" {
		t.Fatalf("mutation 2 (executable consumer): expected all, got %q", got)
	}

	// Mutation 3: non-import asset (docs/spec.md) edit -> widens pkg/c to mode: "all".
	runGit("reset", "--hard", baseSHA)
	writeFile(t, filepath.Join(repo, "docs", "spec.md"), "# updated spec\n")
	runGit("add", "docs/spec.md")
	runGit("commit", "-m", "edit spec doc")

	plan3Path := filepath.Join(t.TempDir(), "plan3.json")
	if err := generatePlan(context.Background(), planOptions{
		indexPath:  idxPath,
		configPath: cfgPath,
		baseRef:    baseSHA,
		headRef:    "HEAD",
		outPath:    plan3Path,
		mode:       "impact",
	}, []string{"./..."}); err != nil {
		t.Fatalf("generatePlan mutation 3: %v", err)
	}
	plan3, err := planfmt.ReadPlan(plan3Path)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan3.Packages["example.com/tiademo/pkg/c"].Mode; got != "all" {
		t.Fatalf("mutation 3 (non-import asset): expected all, got %q", got)
	}

	// Mutation 4: .go file inside pkg/c/testdata/ must widen pkg/c to mode: "all".
	runGit("reset", "--hard", baseSHA)
	writeFile(t, filepath.Join(repo, "pkg/c/testdata/fixture.go"), "package fixture\nconst V = 2\n")
	runGit("add", "pkg/c/testdata/fixture.go")
	runGit("commit", "-m", "edit testdata go file")

	plan4Path := filepath.Join(t.TempDir(), "plan4.json")
	if err := generatePlan(context.Background(), planOptions{
		indexPath:  idxPath,
		configPath: cfgPath,
		baseRef:    baseSHA,
		headRef:    "HEAD",
		outPath:    plan4Path,
		mode:       "impact",
	}, []string{"./..."}); err != nil {
		t.Fatalf("generatePlan mutation 4: %v", err)
	}
	plan4, err := planfmt.ReadPlan(plan4Path)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan4.Packages["example.com/tiademo/pkg/c"].Mode; got != "all" {
		t.Fatalf("mutation 4 (testdata .go): expected all, got %q", got)
	}

	// Mutation 5: testdata under non-package directory must fall back to full.
	runGit("reset", "--hard", baseSHA)
	writeFile(t, filepath.Join(repo, "orphan/testdata/shared.json"), `{"v":2}`)
	runGit("add", "orphan/testdata/shared.json")
	runGit("commit", "-m", "edit unowned testdata")

	plan5Path := filepath.Join(t.TempDir(), "plan5.json")
	if err := generatePlan(context.Background(), planOptions{
		indexPath:  idxPath,
		configPath: cfgPath,
		baseRef:    baseSHA,
		headRef:    "HEAD",
		outPath:    plan5Path,
		mode:       "impact",
	}, []string{"./..."}); err != nil {
		t.Fatalf("generatePlan mutation 5: %v", err)
	}
	plan5, err := planfmt.ReadPlan(plan5Path)
	if err != nil {
		t.Fatal(err)
	}
	if plan5.Mode != "full" {
		t.Fatalf("mutation 5 (unowned testdata): expected full fallback, got %+v", plan5)
	}

	// Mutation 6: -head pointing to a commit other than current HEAD uses worktree cleanly.
	plan6Path := filepath.Join(t.TempDir(), "plan6.json")
	if err := generatePlan(context.Background(), planOptions{
		indexPath:  idxPath,
		configPath: cfgPath,
		baseRef:    baseSHA,
		headRef:    mutation1SHA,
		outPath:    plan6Path,
		mode:       "impact",
	}, []string{"./..."}); err != nil {
		t.Fatalf("generatePlan mutation 6 (non-HEAD headRef): %v", err)
	}
	plan6, err := planfmt.ReadPlan(plan6Path)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan6.Packages["example.com/tiademo/pkg/c"]; got.Mode != "select" || !slices.Equal(got.Tests, []string{"TestConditional", "TestFooFlow"}) {
		t.Fatalf("mutation 6 (non-HEAD headRef): got %+v", got)
	}
}

func FuzzParseNameStatusZ(f *testing.F) {
	f.Add([]byte("M\x00pkg/a.go\x00A\x00pkg/b.go\x00"))
	f.Add([]byte("R100\x00old/a.go\x00new/b.go\x00"))
	f.Add([]byte("D\x00only_deleted.go\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		changes, err := parseNameStatusZ(data)
		if err != nil {
			return
		}
		for _, ch := range changes {
			if ch.Status == "" || ch.Path == "" {
				t.Fatalf("invalid parsed change: %+v", ch)
			}
		}
	})
}

func FuzzParseTextfmtProfile(f *testing.F) {
	f.Add("mode: count\nexample.com/m/a.go:1.1,2.2 1 1\n")
	f.Add("mode: set\nbad line\n")
	f.Add("")
	root := f.TempDir()
	writeFile(f, filepath.Join(root, "a.go"), "package m\nfunc A() int { return 1 }\n")
	spans := newASTSpanIndex(root)
	f.Fuzz(func(t *testing.T, data string) {
		_, _, _ = parseTextfmtProfile(strings.NewReader(data), "example.com/m", spans)
	})
}

func FuzzDecodeConfig(f *testing.F) {
	f.Add("unindexed_packages:\n  - e2e/core\n")
	f.Add(`{"doc_only_prefixes":["docs/"]}`)
	f.Add("unknown_field: 123\n")
	f.Add("")
	f.Fuzz(func(t *testing.T, data string) {
		_, _ = decodeConfigBytes([]byte(data))
	})
}

func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
