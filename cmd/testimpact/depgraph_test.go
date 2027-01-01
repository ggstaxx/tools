package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/verdict"
)

func TestDepGraphBatches(t *testing.T) {
	paths := slices.Repeat([]string{"example.test/m/long/package/name"}, 1200)
	batches := indexfmt.GoListBatches(paths)
	if len(batches) < 3 || !slices.Equal(slices.Concat(batches...), paths) {
		t.Fatal("lost paths or missing split")
	}
	for _, batch := range batches {
		if len(strings.Join(batch, " "))+1 > 16<<10 {
			t.Fatal("oversize batch")
		}
	}
	root := t.TempDir()
	g, err := listDepGraph(t.Context(), io.Discard, root, root, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"p", "r"} {
		data := strings.ReplaceAll(`{"ImportPath":"TARGET.test","Imports":["q [TARGET.test]"]}
{"ImportPath":"q [TARGET.test]","ForTest":"TARGET","Imports":["shared"],"Module":{"Main":true}}
{"ImportPath":"shared","Module":{"Main":true}}`, "TARGET", target)
		if err := g.mergeList(root, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	for _, target := range []string{"p", "r"} {
		if _, ok := g.rev["shared"][target]; !ok || !slices.Contains(g.linkedPackages(target), "q ["+target+".test]") {
			t.Fatalf("lost edges for %s", target)
		}
	}
}

func TestVariantSnapshotAndPartialCoverage(t *testing.T) {
	const pkg = "ex.test/m"
	r := newDemoRepo(t, map[string]string{
		"go.mod":           "module ex.test/m\n\ngo 1.25\n",
		"p.go":             "package p\nfunc F()int{return 1}\n",
		"internal_test.go": "package p\nconst Internal=true\n",
		"q/q.go":           "package q\nimport \"ex.test/m\"\nfunc Q()int{return p.F()}\n",
		"p_test.go":        "package p_test\nimport (\"testing\"; \"ex.test/m/q\")\nfunc TestQ(t *testing.T){if q.Q()!=1{t.Fail()}}\n",
	}, ".")
	g, err := listDepGraph(t.Context(), io.Discard, r.dir, r.dir, "", []string{pkg})
	if err != nil {
		t.Fatal(err)
	}
	linked := g.linkedMainPackages(pkg)
	if !slices.Contains(g.linkedPackages(pkg), "ex.test/m/q [ex.test/m.test]") || !slices.Equal(linked, []string{pkg, "ex.test/m/q"}) {
		t.Fatalf("linked %v, IDs %v", linked, g.linkedPackages(pkg))
	}
	for _, cover := range []string{"./...", "."} {
		store := verdict.Store{Root: t.TempDir(), Mode: verdict.ModeReadWrite}
		opts := indexOptions{
			outPath: r.index, shard: "all", jobs: 1, maxCohortTests: 10,
			timeout: verdict.DefaultTestTimeout, coverPkg: cover, recordTraces: true, verdictDir: store.Root,
		}
		if err := buildIndex(t.Context(), opts, []string{"."}); err != nil {
			t.Fatal(err)
		}
		idx, err := indexfmt.ReadIndex(r.index)
		if err != nil {
			t.Fatal(err)
		}
		if len(idx.Symbols["p.go::F"]) == 0 || !idx.Cohorts[0].CacheEligible || (len(idx.Symbols["q/q.go::Q"]) > 0) != (cover == "./...") {
			t.Fatalf("expected eligible cohort with coverpkg %s, got %v %v", cover, idx.Symbols, idx.Cohorts)
		}
		traces, err := store.PackageTraces(t.Context(), pkg)
		if err != nil || (len(traces) > 0) != (cover == "./...") {
			t.Fatalf("coverpkg %s: traces %v err %v", cover, traces, err)
		}
	}
	snapshot := func() string {
		digest, err := verdict.SnapshotModuleFiles(t.Context(), r.dir, linked)
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	before := snapshot()
	r.write(map[string]string{"q/new.go": "package q\n"})
	if before == snapshot() {
		t.Fatal("added q source did not invalidate snapshot")
	}
}

func TestNestedModuleCapabilities(t *testing.T) {
	root := t.TempDir()
	mod := filepath.Join(root, "services", "api")
	if err := os.MkdirAll(mod, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(mod, "go.mod"), "module ex.test/api\n\ngo 1.25\n")
	writeFile(t, filepath.Join(mod, "p.go"), "package p\nfunc F()int{return 1}\n")
	writeFile(t, filepath.Join(mod, "p_test.go"), "package p\nimport \"testing\"\nfunc TestF(t *testing.T){if F()!=1{t.Fail()}}\n")
	idx := &Index{
		ModuleRel: "services/api", ModulePath: "ex.test/api", Packages: []string{"ex.test/api"},
		Cohorts: []Cohort{{Tests: []string{"TestF"}}}, Symbols: map[string][]int{"p.go::F": {0}},
	}
	if err := analyzeIndex(t.Context(), idx, nil, root, mod, "", 1, false); err != nil {
		t.Fatal(err)
	}
	if c := idx.Cohorts[0]; c.Tier != capability.TierPure || !c.CacheEligible {
		t.Fatalf("nested: %+v", c)
	}
}
