package main

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
)

func TestConfigAudit(t *testing.T) {
	r := newDemoRepo(t, map[string]string{
		"go.mod":             "module ex.test/m\n\ngo 1.25\n",
		"cmd/helper/main.go": "package main\nfunc main(){}\n",
		"pkg/p/p_test.go": `package p_test
import("testing";"os";"os/exec";"time";"math/rand")
func TestAudit(t *testing.T){
 _=exec.Command("helper")
 _,_=os.ReadFile("../../docs/file")
 _,_=os.ReadFile("testdata/quiet")
 _=os.Chdir(".")
 _=time.Now()
 _=rand.Int()
}`,
	})
	audit := func(wantErr bool, args ...string) string {
		t.Helper()
		var out strings.Builder
		err := checkConfig(t.Context(), append([]string{"-audit"}, args...), &out)
		if (err != nil) != wantErr {
			t.Fatalf("args %v: %v, %s", args, err, out.String())
		}
		return out.String()
	}
	got := audit(false, "-index", r.index)
	for _, want := range []string{"tiers:", "advisory exec", "high-confidence file_read", "high-confidence process_global", "os.Chdir", "os.ReadFile docs/file", "os/exec.Command"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, noise := range []string{"testdata", "time.Now", "rand.Int"} {
		if strings.Contains(got, noise) {
			t.Errorf("unexpected %s", got)
		}
	}
	audit(true, "-strict")
	audit(true, "-index", "missing.gz")
	var yaml, diagnostics strings.Builder
	err := checkConfigWithWriters(t.Context(), []string{"-audit", "-suggest", "-index", r.index, "-strict"}, &yaml, &diagnostics)
	if err == nil || !strings.Contains(err.Error(), "high-confidence") || !strings.Contains(diagnostics.String(), "tiers:") {
		t.Fatalf("strict audit: %v %s", err, &diagnostics)
	}
	suggested, err := config.DecodeBytes([]byte(yaml.String()))
	if err != nil || !strings.Contains(yaml.String(), "# Review exec") || len(suggested.Deps.Binaries) != 0 || !slices.Equal(suggested.Tests.NoSplit, []string{"pkg/p"}) || len(suggested.Deps.Assets) != 1 {
		t.Fatalf("suggestions: %v %s", err, &yaml)
	}
	if err := checkConfig(t.Context(), []string{"-suggest"}, &yaml); err == nil {
		t.Fatal("accepted -suggest without -audit")
	}
	const partial = `tests:
  no_split: [pkg/...]
deps:
  assets:
    - match: ["docs/**"]
      packages: [pkg/...]
`
	const cfg = ".github/testtools.yaml"
	r.write(map[string]string{cfg: partial})
	if got := audit(false, "-strict"); !strings.Contains(got, "advisory exec") || strings.Contains(got, "high-confidence") {
		t.Fatal(got)
	}
	r.write(map[string]string{"pkg/p/extra_test.go": `package p_test
import ("testing"; "os")
func TestOther(t *testing.T){ _,_=os.ReadFile("../../fixtures/input") }`})
	if got := audit(true, "-strict"); !strings.Contains(got, "os.ReadFile fixtures/input") || strings.Contains(got, "os.ReadFile docs/file") {
		t.Fatal(got)
	}
	for _, rules := range []string{strings.Replace(partial, "docs/**", "docs/**\", \"fixtures/**", 1) + "  binaries: {cmd/helper: [pkg/p]}\n", "tests: {always_all: [pkg/p], no_split: [pkg/p]}\n"} {
		r.write(map[string]string{cfg: rules})
		if got := audit(false, "-strict"); strings.Contains(got, "advisory") || strings.Contains(got, "high-confidence") {
			t.Fatal(got)
		}
	}
	r.write(map[string]string{cfg: "tests: {always_all: [pkg/p]}\n"})
	if got := audit(true, "-strict"); !strings.Contains(got, "process_global") || strings.Contains(got, "file_read") || strings.Contains(got, "advisory") {
		t.Fatal(got)
	}
}

func TestPrevReanalyzesLinkedPackage(t *testing.T) {
	const dep = `package dep
import "os"
func Other() string {return os.Getenv("OTHER")}
func F() string {return `
	r := newDemoRepo(t, map[string]string{
		"go.mod":   "module ex.test/m\n\ngo 1.25\n",
		"dep/d.go": dep + `""}`,
		"p/p.go":   "package p\nfunc Hit()bool{return false}\n",
		"p/p_test.go": `package p_test
import("testing";"ex.test/m/p";"ex.test/m/dep")
func TestHit(t *testing.T){if p.Hit(){_=dep.F()}}`,
	})
	const pkg = "ex.test/m/p"
	g, err := loadDepGraph(t.Context(), io.Discard, r.dir, r.dir, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	linked := g.linkedPackages(pkg)
	if !slices.Contains(linked, pkg+"_test ["+pkg+".test]") || !slices.Contains(linked, "ex.test/m/dep") || g.links(pkg, "ex.test/m/dep") {
		t.Fatalf("test links: %v", linked)
	}
	idx, err := indexfmt.ReadIndex(r.index)
	if err != nil {
		t.Fatal(err)
	}
	if c := idx.Cohorts[0]; c.Tier != capability.TierPure || !c.CacheEligible {
		t.Fatalf("initial: %+v", c)
	}
	r.write(map[string]string{"dep/d.go": dep + `os.Getenv("AMBIENT")}`})
	r.commit()
	opts := indexOptions{prevPath: r.index, outPath: filepath.Join(t.TempDir(), "next.gz"), shard: "all", maxCohortTests: 10, coverPkg: "./...", timeout: time.Minute}
	if err := buildIndex(t.Context(), opts, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	next, err := indexfmt.ReadIndex(opts.outPath)
	if err != nil {
		t.Fatal(err)
	}
	if c := next.Cohorts[0]; next.ReuseGen[pkg] != 1 || c.CacheEligible || c.Tier != capability.TierHostEffectful {
		t.Fatalf("reuse=%v cohort=%+v", next.ReuseGen, c)
	}
}

func BenchmarkIndexCapabilities(b *testing.B) {
	root := b.TempDir()
	writeFile(b, filepath.Join(root, "go.mod"), "module ex.test/p\n\ngo 1.25\n")
	writeFile(b, filepath.Join(root, "p.go"), "package p\nfunc F()int{return 1}\n")
	writeFile(b, filepath.Join(root, "p_test.go"), "package p\nimport \"testing\"\nfunc TestP(t *testing.T){if F()!=1{t.Fail()}}\n")
	idx := &Index{ModulePath: "ex.test/p", Packages: []string{"ex.test/p"}, Cohorts: []Cohort{{Tests: []string{"TestP"}}}, Symbols: map[string][]int{"p.go::F": {0}}}
	for b.Loop() {
		if err := analyzeIndex(b.Context(), idx, nil, root, root, "", 1, false); err != nil {
			b.Fatal(err)
		}
		if !idx.Cohorts[0].CacheEligible {
			b.Fatal(idx.Cohorts[0])
		}
	}
	b.Logf("additional capability analysis per index (1 package, 1 cohort): %v", b.Elapsed()/time.Duration(b.N))
}

func TestSuggestedAssetGroups(t *testing.T) {
	graph := buildPkgGraph("m", []pkgGraphNode{{ImportPath: "m"}, {ImportPath: "m/p"}})
	var findings []capability.AuditFinding
	for _, pkg := range []string{"m/p", "m", "m/p"} {
		for _, path := range []string{"data/[a]*?.txt", `data/{a}: # "quote"`, `data/a\b`, "data/trailing "} {
			findings = append(findings, capability.AuditFinding{Kind: "file_read", Path: path, Package: pkg})
		}
	}
	findings = append(findings, capability.AuditFinding{Kind: "file_read", Path: "solo", Package: "m"})
	data, err := suggestions(graph, findings, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DecodeBytes(data)
	if err != nil || len(cfg.Deps.Assets) != 2 || strings.Count(string(data), "# Review file_read") != 2 {
		t.Fatalf("%v %s", err, data)
	}
	for path, want := range map[string][]string{"data/[a]*?.txt": {"m", "m/p"}, `data/{a}: # "quote"`: {"m", "m/p"}, "solo": {"m"}, "data/abc.txt": nil, "data/[a]X?.txt": nil, "data/a/b": nil} {
		got, _ := cfg.MatchAssetConsumers(path, "m", graph.knownPackages())
		if !slices.Equal(got, want) {
			t.Errorf("%q got %v want %v\n%s", path, got, want, data)
		}
	}
}
