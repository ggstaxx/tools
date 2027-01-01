package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

func readPlanBytes(t testing.TB, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Used by all demoRepo scenarios, including the real testfast mutant gate.
// Keep the same output path for worktree exclusion and digest parity.
func assertPlanParity(t testing.TB, o planOptions, wantCheckouts int) []byte {
	t.Helper()
	run := func(disable bool) ([]byte, comparisonCounts) {
		var n comparisonCounts
		o.counts = &n
		o.noBaseGraph = disable
		if err := generatePlan(t.Context(), o, []string{"./..."}); err != nil {
			t.Fatal(err)
		}
		return readPlanBytes(t, o.outPath), n
	}
	ref, slow := run(true)
	got, fast := run(false)
	if !bytes.Equal(got, ref) {
		t.Fatalf("snapshot plan differs\n%s\nreference\n%s", got, ref)
	}
	if fast.checkouts != wantCheckouts || wantCheckouts == 0 && fast.lists != 0 || wantCheckouts > 0 && fast.lists < 2 {
		t.Fatalf("unexpected BASE operations %+v, reference %+v", fast, slow)
	}
	if slow.checkouts > 0 && slow.lists < 2 {
		t.Fatalf("missing BASE lists %+v", slow)
	}
	return got
}

func readGraphIndex(t testing.TB, file string) *Index {
	t.Helper()
	idx, err := indexfmt.ReadIndex(file)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func graphIndexOptions(t testing.TB) indexOptions {
	return indexOptions{outPath: filepath.Join(t.TempDir(), "index.gz"), coverPkg: "./...", maxCohortTests: 10, jobs: 2, shard: "all", timeout: time.Minute}
}

func graphPlanOptions(r *demoRepo) planOptions {
	return planOptions{baseRef: r.base, headRef: "HEAD", indexPath: r.index, outPath: filepath.Join(r.t.TempDir(), "plan.json"), mode: "impact"}
}

func TestStaleGraphParity(t *testing.T) {
	r := newDemoRepo(t, demoFiles())
	r.write(map[string]string{"lib/lib.go": strings.Replace(demoLib, "return 1", "return 2", 1)})
	r.commit()
	stale := r.git("rev-parse", "HEAD")
	r.write(map[string]string{"lib/other.go": demoOther + "\nfunc min(a,b int) int {return b}\n", "nested/v/v.go": "package v\nfunc V() int{return 3}\n"})
	r.commit()
	for _, mode := range []string{"impact", "spot", "shadow"} {
		p := r.plan(func(o *planOptions) { o.maxStaleCommits = 3; o.baseDir = r.dir; o.baseRef = stale; o.mode = mode })
		if p.StaleCommits != 1 || p.Mode != mode || p.Packages["ex.test/m/usenest"].Mode != "all" {
			t.Fatalf("unexpected stale plan %+v", p)
		}
	}
}

func TestVendorAndPrevParity(t *testing.T) {
	t.Setenv("GOFLAGS", "-mod=vendor")
	r := newDemoRepo(t, map[string]string{
		"go.mod":                      "module ex.test/m\n\ngo 1.27\nrequire example.org/lib v1.0.0\n",
		"vendor/modules.txt":          "# example.org/lib v1.0.0\n## explicit; go 1.25\nexample.org/lib\n",
		"vendor/example.org/lib/x.go": "package lib\nfunc F()int{return 1}\n",
		"use/f_test.go":               strings.Replace(demoUse, "ex.test/m/lib", "example.org/lib", 1),
		"other/o.go":                  "package other\nfunc V()int{return 1}\n",
		"other/o_test.go":             "package other\nimport \"testing\"\nfunc TestOther(t *testing.T){if V()!=1{t.Fail()}}\n",
	})
	r.write(map[string]string{"vendor/example.org/lib/x.go": "package lib\nfunc F()int{return 2-1}\n"})
	r.commit()
	if got := modes(r.plan(nil)); got != "other=build_only use=all" {
		t.Fatal(got)
	}
	run := func(disable bool) *Index {
		var n comparisonCounts
		o := graphIndexOptions(t)
		o.counts = &n
		o.prevPath = r.index
		o.noBaseGraph = disable
		if err := buildIndex(t.Context(), o, []string{"./..."}); err != nil {
			t.Fatal(err)
		}
		if disable && (n.checkouts != 1 || n.lists != 2) || !disable && n != (comparisonCounts{}) {
			t.Fatal(n)
		}
		idx := readGraphIndex(t, o.outPath)
		idx.GeneratedAt = ""
		return idx
	}
	a, b := run(false), run(true)
	if !reflect.DeepEqual(a, b) || len(a.Symbols["other/o.go::V"]) != 1 || a.ReuseGen["ex.test/m/use"] != 0 || a.ReuseGen["ex.test/m/other"] != 1 {
		t.Fatalf("different metadata or incorrect reuse %+v %+v", a.ReuseGen, b.ReuseGen)
	}
}

func TestOutsideReplace(t *testing.T) {
	root := t.TempDir()
	lib := filepath.Join(root, "lib")
	writeFile(t, filepath.Join(lib, "go.mod"), "module ex.test/lib\n\ngo 1.27\n")
	writeFile(t, filepath.Join(lib, "lib.go"), "package lib\nfunc F()int{return 1}\n")
	for name, src := range map[string]string{"relative": "../lib", "absolute": filepath.ToSlash(lib)} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp(root, "repo")
			if err != nil {
				t.Fatal(err)
			}
			r := &demoRepo{t: t, dir: dir}
			r.git("init", "-q")
			r.git("config", "user.email", "test@example.com")
			r.git("config", "user.name", "Test")
			r.write(map[string]string{"go.mod": "module ex.test/m\n\ngo 1.27\nrequire ex.test/lib v1.0.0\nreplace ex.test/lib => " + src + "\n", "use/f_test.go": strings.Replace(demoUse, "ex.test/m/lib", "ex.test/lib", 1)})
			r.commit()
			t.Chdir(dir)
			o := graphIndexOptions(t)
			if err := buildIndex(t.Context(), o, []string{"./..."}); err != nil {
				t.Fatal(err)
			}
			idx := readGraphIndex(t, o.outPath)
			if idx.BaseGraph != nil || idx.GraphSnapshotVersion != 0 {
				t.Fatal("mutable dependency captured")
			}
			r.base, r.index = idx.BaseCommit, o.outPath
			writeFile(t, filepath.Join(lib, "lib.go"), "package lib\nfunc F()int{return 2}\n")
			p := r.plan(nil)
			if p.Mode != "full" || !strings.Contains(p.FallbackReason, "outside checkout") {
				t.Fatal(p.FallbackReason)
			}
			writeFile(t, filepath.Join(lib, "lib.go"), "package lib\nfunc F()int{return 1}\n")
		})
	}
}

func TestGraphCacheInCheckout(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": "module ex.test/m\n\ngo 1.27\n", "use/x_test.go": "package use\nimport \"testing\"\nfunc TestX(t *testing.T){}\n"})
	r.write(map[string]string{".gitignore": ".cache/\n"})
	r.commit()
	t.Setenv("GOMODCACHE", filepath.Join(r.dir, ".cache", "mod"))
	o := graphIndexOptions(t)
	if err := buildIndex(t.Context(), o, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	if idx := readGraphIndex(t, o.outPath); idx.BaseGraph != nil || idx.GraphSnapshotVersion != 0 {
		t.Fatal("captured cache in checkout")
	}
}

func TestGraphBinaries(t *testing.T) {
	const helper = "package main\nfunc main(){}\n"
	const cfg = "version: 1\ndeps:\n  binaries:\n    testdata/tool: [use]\n"
	r := newDemoRepo(t, map[string]string{"go.mod": "module ex.test/m\n\ngo 1.27\n", "use/x_test.go": "package use\nimport \"testing\"\nfunc TestX(t *testing.T){}\n", "testdata/tool/main.go": helper, ".hidden/main.go": helper, "main.go": helper, ".github/testtools.yaml": cfg})
	idx := readGraphIndex(t, r.index)
	if idx.BaseGraph == nil || !slices.Equal(idx.BaseGraph.Binaries, []string{"ex.test/m/testdata/tool"}) {
		t.Fatal("missing testdata binary")
	}
	r.write(map[string]string{"main.go": helper + "\n"})
	r.commit()
	o := graphPlanOptions(r)
	assertPlanParity(t, o, 0)
	for _, content := range []string{"version: 1\n", cfg + "    .hidden: [use]\n", cfg + "    '.': [use]\n", strings.Replace(cfg, "testdata/tool", ".hidden", 1)} {
		o.configPath = filepath.Join(t.TempDir(), "config.yaml")
		writeFile(t, o.configPath, content)
		assertPlanParity(t, o, 1)
		p, err := planfmt.ReadPlan(o.outPath)
		if err != nil || p.Mode == "full" {
			t.Fatal(content, p, err)
		}
	}
}

func TestGraphEmbeds(t *testing.T) {
	files := map[string]string{"go.mod": "module ex.test/m\n\ngo 1.27\n", ".gitignore": "p/ignored/README.md\np/ignored/*.txt\n"}
	for _, ext := range []string{"README.md", "input.txt"} {
		pkg := "p"
		if ext == "input.txt" {
			pkg = "p_test"
		}
		files["p/"+pkg+"_test.go"] = "package " + pkg + "\nimport (_ \"embed\"; \"testing\")\n//go:embed */" + ext + "\nvar data string\nfunc TestData(t *testing.T){}\n"
		files["p/tracked/"+ext] = "ok"
	}
	r := newDemoRepo(t, files)
	for _, ext := range []string{"README.md", "input.txt"} {
		r.reset()
		r.write(map[string]string{"p/tracked/" + ext: "changed"})
		r.commit()
		if got := modes(r.plan(nil)); got != "p=all" {
			t.Fatal(got)
		}
		name := "p/ignored/" + ext
		r.write(map[string]string{name: "ignored"})
		if err := buildIndex(t.Context(), graphIndexOptions(t), []string{"./..."}); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("ignored %s: %v", name, err)
		}
		if p := r.plan(func(o *planOptions) { o.worktree = true }); p.Mode != "full" || !strings.Contains(p.FallbackReason, name) {
			t.Fatal(p.FallbackReason)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMergeGraphSnapshots(t *testing.T) {
	r := newDemoRepo(t, demoFiles(), "./use")
	o := graphIndexOptions(t)
	o.shard = "child"
	if err := buildIndex(t.Context(), o, []string{"./child"}); err != nil {
		t.Fatal(err)
	}
	a, b := readGraphIndex(t, r.index), readGraphIndex(t, o.outPath)
	if a.BaseGraph == nil || b.BaseGraph == nil || a.BaseGraph.Digest != b.BaseGraph.Digest {
		t.Fatal("shard-dependent graph")
	}
	if m, err := mergeIndexes([]*Index{a, b}); err != nil || m.BaseGraph == nil {
		t.Fatal(err)
	}
	// Unused intern entries can shift every module ID without changing the graph.
	b.BaseGraph.Modules = append([]string{"a@v1.0.0"}, b.BaseGraph.Modules...)
	for i := range b.BaseGraph.DepNodes {
		if b.BaseGraph.DepNodes[i].Module != 0 {
			b.BaseGraph.DepNodes[i].Module++
		}
	}
	b.BaseGraph.Digest = b.BaseGraph.ComputeDigest()
	if _, err := mergeIndexes([]*Index{a, b}); err != nil {
		t.Fatal(err)
	}
	b.BaseGraph.PkgNodes[0].EmbedFiles = []string{"changed"}
	b.BaseGraph.Digest = b.BaseGraph.ComputeDigest()
	if _, err := mergeIndexes([]*Index{a, b}); err == nil {
		t.Fatal("merged conflicting graphs")
	}
	b.BaseGraph = nil
	b.GraphSnapshotVersion = 0
	if m, err := mergeIndexes([]*Index{a, b}); err != nil || m.BaseGraph != nil || m.GraphSnapshotVersion != 0 {
		t.Fatal("did not clear missing graph", err)
	}
}

func benchmarkGraph(b *testing.B, disable bool) {
	r := newDemoRepo(b, demoFiles())
	r.write(map[string]string{"lib/lib.go": strings.Replace(demoLib, "return 1", "return 2", 1), "lib/other.go": demoOther + "\nfunc Helper(){}\n", "nested/v/v.go": "package v\nfunc V() int{return 2}\n"})
	r.commit()
	o := graphPlanOptions(r)
	want := assertPlanParity(b, o, 0)
	if p, err := planfmt.ReadPlan(o.outPath); err != nil || p.Mode != "impact" {
		b.Fatal(p, err)
	}
	o.noBaseGraph = disable
	for b.Loop() {
		if err := generatePlan(b.Context(), o, []string{"./..."}); err != nil {
			b.Fatal(err)
		}
		if !bytes.Equal(want, readPlanBytes(b, o.outPath)) {
			b.Fatal("plan differs")
		}
	}
}
func BenchmarkPlanWithBaseGraph(b *testing.B)    { benchmarkGraph(b, false) }
func BenchmarkPlanWithoutBaseGraph(b *testing.B) { benchmarkGraph(b, true) }

func TestGraphFallbacks(t *testing.T) {
	files := map[string]string{"go.mod": "module ex.test/m\n\ngo 1.27\n", "lib/lib.go": demoLib, "use/f_test.go": demoUse}
	r := newDemoRepo(t, files)
	r.write(map[string]string{"lib/lib.go": "// doc\n" + demoLib})
	r.commit()
	o := graphPlanOptions(r)
	idx := readGraphIndex(t, r.index)
	idx.BaseGraph.Digest = "corrupt"
	if err := indexfmt.WriteIndex(r.index, idx); err != nil {
		t.Fatal(err)
	}
	if p := r.plan(nil); p.Mode != "full" || !strings.Contains(p.FallbackReason, "digest mismatch") {
		t.Fatal(p.FallbackReason)
	}
	prev := graphIndexOptions(t)
	prev.prevPath = r.index
	if err := buildIndex(t.Context(), prev, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	if fresh := readGraphIndex(t, prev.outPath); len(fresh.ReuseGen) != 0 || fresh.BaseGraph == nil {
		t.Fatal("corrupt previous graph was reused")
	}
	idx.BaseGraph = nil
	idx.GraphSnapshotVersion = 0
	if err := indexfmt.WriteIndex(r.index, idx); err != nil {
		t.Fatal(err)
	}
	assertPlanParity(t, o, 1)

	files[".gitattributes"] = "*.go text eol=lf\n"
	r = newDemoRepo(t, files)
	r.write(map[string]string{"lib/lib.go": "// doc\n" + demoLib})
	r.commit()
	assertPlanParity(t, graphPlanOptions(r), 1)
}

func TestGitTreePackageFiles(t *testing.T) {
	r := &demoRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	r.git("config", "user.email", "test@example.com")
	r.git("config", "user.name", "Test")
	r.write(map[string]string{"p/a file.go": "package p\n", "p/b.go": "package p\nvar X=1\n", "p/data": "data"})
	r.commit()
	v := treeView{rev: "HEAD", root: noCheckout, modDir: noCheckout, repoRoot: r.dir}
	if _, err := os.ReadDir(v.modDir); err == nil || os.IsNotExist(err) {
		t.Fatal("missing checkout was not a hard error")
	}
	if err := v.inspectTree(t.Context(), "m", nil, map[string]bool{"p": true, "gone": true}); err != nil {
		t.Fatal(err)
	}
	disk := treeView{root: r.dir, modDir: r.dir}
	for _, dir := range []string{"p", "gone"} {
		a, err := v.packageFiles(dir)
		if err != nil {
			t.Fatal(err)
		}
		b, err := disk.packageFiles(dir)
		if err != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("%s: %q != %q, %v", dir, a, b, err)
		}
	}
	if _, err := v.packageFiles("unread"); err == nil {
		t.Fatal("silently read cwd")
	}
	if err := os.Symlink("b.go", filepath.Join(r.dir, "p", "link.go")); err == nil {
		r.commit()
		if err := v.inspectTree(t.Context(), "m", nil, map[string]bool{"p": true}); err == nil {
			t.Fatal("accepted symlink")
		}
	}
}
