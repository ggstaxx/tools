package main

import (
	"bytes"
	"io"
	"net/url"
	"os"
	"os/exec"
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
	return assertPlanOperations(t, o, wantCheckouts, 2*wantCheckouts)
}

func assertPlanOperations(t testing.TB, o planOptions, wantCheckouts, minLists int) []byte {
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
	if fast.checkouts != wantCheckouts || wantCheckouts == 0 && fast.lists != 0 || fast.lists < minLists {
		t.Fatalf("unexpected BASE operations %+v, reference %+v", fast, slow)
	}
	p, err := planfmt.ReadPlan(o.outPath)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mode != "full" && (o.baseDir == "" || p.StaleCommits > 0) && (p.IndexCommit != p.HeadCommit || p.WorktreeTree != "") && (slow.checkouts < 1 || slow.lists < 2) {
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
	// Reuse the already downloaded project dependency as a local proxy.
	original, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	downloadDir := filepath.ToSlash(filepath.Join(strings.TrimSpace(string(original)), "cache", "download"))
	if !strings.HasPrefix(downloadDir, "/") {
		downloadDir = "/" + downloadDir
	}
	proxy := url.URL{Scheme: "file", Path: downloadDir}
	t.Setenv("GOPROXY", proxy.String())
	t.Setenv("GOSUMDB", "off")
	cache := filepath.Join(r.dir, ".cache", "mod")
	t.Setenv("GOMODCACHE", cache)
	t.Cleanup(func() {
		cmd := exec.Command("go", "clean", "-modcache")
		cmd.Env = append(os.Environ(), "GOMODCACHE="+cache)
		if err := cmd.Run(); err != nil {
			t.Error(err)
		}
	})
	if out, err := exec.Command("go", "mod", "download", "github.com/goccy/go-yaml@v1.19.2").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(cache, "github.com/goccy/go-yaml@v1.19.2/go.mod")); err != nil {
		t.Fatal(err)
	}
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
	// CLI summaries would split the benchmark name from its metrics on -count > 1.
	sink, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}
	defer sink.Close()
	stdout := os.Stdout
	os.Stdout = sink
	defer func() { os.Stdout = stdout }()

	// Pin both revisions across invocations and keep setup out of the cold cache.
	b.Setenv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	b.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	b.Setenv("GOTOOLCHAIN", "local")
	r := newDemoRepo(b, demoFiles())
	idx := readGraphIndex(b, r.index)
	// Measure the indexer's extra capture step on the warm BASE checkout.
	start := time.Now()
	graph, mutable, err := captureGraph(b.Context(), io.Discard, r.dir, r.dir, idx.ModulePath, idx.ModuleRel, r.base, "", nil, nil)
	capture := time.Since(start)
	if err != nil || mutable || graph == nil || !reflect.DeepEqual(graph, idx.BaseGraph) {
		b.Fatalf("snapshot mismatch (mutable=%t): %v", mutable, err)
	}
	without := filepath.Join(b.TempDir(), "without.gz")
	idx.BaseGraph, idx.GraphSnapshotVersion = nil, 0
	if err := indexfmt.WriteIndex(without, idx); err != nil {
		b.Fatal(err)
	}
	delta := len(readPlanBytes(b, r.index)) - len(readPlanBytes(b, without))

	r.write(map[string]string{"lib/lib.go": strings.Replace(demoLib, "return 1", "return 2", 1), "lib/other.go": demoOther + "\nfunc Helper(){}\n", "nested/v/v.go": "package v\nfunc V() int{return 2}\n"})
	r.commit()
	o := graphPlanOptions(r)
	want := assertPlanParity(b, o, 0)
	if p, err := planfmt.ReadPlan(o.outPath); err != nil || p.Mode != "impact" || len(p.Packages) == 0 {
		b.Fatal(p, err)
	}
	o.noBaseGraph = disable
	b.Setenv("GOCACHE", b.TempDir())
	b.Setenv("GOMODCACHE", b.TempDir())
	run := func() comparisonCounts {
		var counts comparisonCounts
		o.counts = &counts
		if err := generatePlan(b.Context(), o, []string{"./..."}); err != nil {
			b.Fatal(err)
		}
		if disable && (counts.checkouts < 1 || counts.lists < 2) || !disable && counts != (comparisonCounts{}) {
			b.Fatal(counts)
		}
		return counts
	}
	check := func() {
		if !bytes.Equal(want, readPlanBytes(b, o.outPath)) {
			b.Fatal("plan differs")
		}
	}
	start = time.Now()
	run()
	cold := time.Since(start)
	check()
	b.ReportAllocs()
	var checkouts, lists int
	for b.Loop() {
		counts := run()
		b.StopTimer()
		check()
		checkouts += counts.checkouts
		lists += counts.lists
		b.StartTimer()
	}
	b.ReportMetric(float64(cold.Microseconds())/1000, "cold-ms")
	b.ReportMetric(float64(capture.Microseconds())/1000, "capture-ms")
	b.ReportMetric(float64(delta), "index-delta-B")
	b.ReportMetric(float64(checkouts)/float64(b.N), "BASE-checkouts/op")
	b.ReportMetric(float64(lists)/float64(b.N), "BASE-lists/op")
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

const graphModule = "module ex.test/m\n\ngo 1.27\n"
const graphUse = "package use\nimport \"testing\"\nfunc TestX(t *testing.T){}\n"

func (r *demoRepo) assertFresh(pkg string) {
	r.t.Helper()
	for _, disable := range []bool{false, true} {
		o := graphIndexOptions(r.t)
		o.prevPath = r.index
		o.noBaseGraph = disable
		if err := buildIndex(r.t.Context(), o, []string{"./..."}); err != nil {
			r.t.Fatal(err)
		}
		idx := readGraphIndex(r.t, o.outPath)
		if !slices.Contains(idx.Packages, pkg) || idx.ReuseGen[pkg] != 0 {
			r.t.Fatalf("stale or missing %s (disable=%v): %v", pkg, disable, idx.ReuseGen)
		}
	}
}

func TestTestdataBinarySource(t *testing.T) {
	r := newDemoRepo(t, map[string]string{
		"go.mod": graphModule, "root_test.go": "package m\nimport \"testing\"\nfunc TestRoot(t *testing.T){}\n",
		"use/x_test.go": graphUse, "testdata/tool/main.go": "package main\nfunc main(){}\n",
		".github/testtools.yaml": "version: 1\ndeps:\n  binaries:\n    testdata/tool: [use]\n",
	})
	r.write(map[string]string{"testdata/tool/main.go": "package main\nfunc main(){println(1)}\n"})
	r.commit()
	if p := r.plan(nil); p.Packages["ex.test/m/use"].Mode != "all" {
		t.Fatal(modes(p))
	}
	r.assertFresh("ex.test/m/use")
}

func TestNestedDependencyEmbed(t *testing.T) {
	r := newDemoRepo(t, map[string]string{
		"go.mod":            graphModule + "require ex.test/ext v1.0.0\nreplace ex.test/ext => ./nested\n",
		"nested/go.mod":     "module ex.test/ext\n\ngo 1.27\n",
		"nested/ext.go":     "package ext\nimport \"embed\"\n//go:embed data/*.txt\nvar FS embed.FS\n",
		"nested/data/a.txt": "a", ".gitignore": "nested/data/b.txt\n",
		"use/x_test.go": "package use\nimport (\"testing\"; _ \"ex.test/ext\")\nfunc TestX(t *testing.T){}\n",
	})
	const ignored = "nested/data/b.txt"
	r.write(map[string]string{ignored: "b"})
	if p := r.plan(func(o *planOptions) { o.worktree = true }); p.Mode != "full" || !strings.Contains(p.FallbackReason, ignored) {
		t.Fatal(p)
	}
	if err := buildIndex(t.Context(), graphIndexOptions(t), []string{"./..."}); err == nil || !strings.Contains(err.Error(), ignored) {
		t.Fatal(err)
	}
	if err := os.Remove(ignored); err != nil {
		t.Fatal(err)
	}
	r.write(map[string]string{"nested/data/a.txt": "changed"})
	r.commit()
	if got := modes(r.plan(nil)); got != "use=all" {
		t.Fatal(got)
	}
	r.assertFresh("ex.test/m/use")
}

func TestEmbedOutput(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": graphModule, "p/data/a.json": "{}",
		"p/x_test.go": "package p_test\nimport (\"testing\"; \"embed\")\n//go:embed data/*.json\nvar data embed.FS\nfunc TestX(t *testing.T){}\n"})
	o := graphIndexOptions(t)
	o.outPath = "p/data/index.json"
	if err := buildIndex(t.Context(), o, []string{"./..."}); err == nil || !strings.Contains(err.Error(), o.outPath) {
		t.Fatal(err)
	}
	const out = "p/data/plan.json"
	if p := r.plan(func(o *planOptions) { o.worktree = true; o.outPath = out }); p.Mode != "full" || !strings.Contains(p.FallbackReason, out) {
		t.Fatal(p)
	}
}

func TestForTestReplace(t *testing.T) {
	const mod = graphModule + "require ex.test/ext v1.0.0\nreplace ex.test/ext => ./"
	files := map[string]string{"go.mod": mod + "v1\n",
		"p/p.go": "package p\nconst X=1\n", "p/internal_test.go": "package p\nconst Internal=true\n",
		"p/external_test.go": "package p_test\nimport (\"testing\";\"ex.test/ext\")\nfunc TestX(t *testing.T){_ = ext.F()}\n"}
	for _, v := range []string{"1", "2"} {
		files["v"+v+"/go.mod"] = "module ex.test/ext\n\ngo 1.27\n"
		files["v"+v+"/x.go"] = "package ext\nimport \"ex.test/m/p\"\nfunc F()int{return p.X+" + v + "}\n"
	}
	r := newDemoRepo(t, files)
	g := readGraphIndex(t, r.index).BaseGraph
	if !slices.Contains(g.Paths, "ex.test/ext [ex.test/m/p.test]") {
		t.Fatal("missing variant")
	}
	r.write(map[string]string{"go.mod": mod + "v2\n"})
	r.commit()
	if got := modes(r.plan(nil)); got != "p=all" {
		t.Fatal(got)
	}
	r.assertFresh("ex.test/m/p")
}

func TestIgnoredTiaReplace(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": graphModule, "use/x_test.go": graphUse, ".gitignore": ".tia/\n"})
	r.write(map[string]string{"go.mod": graphModule + "require ex.test/lib v1.0.0\nreplace ex.test/lib => ./.tia/lib\n",
		".tia/lib/go.mod": "module ex.test/lib\n\ngo 1.27\n", ".tia/lib/x.go": "package lib\n",
		"use/x_test.go": "package use\nimport (\"testing\"; _ \"ex.test/lib\")\nfunc TestX(t *testing.T){}\n"})
	r.commit()
	if err := buildIndex(t.Context(), graphIndexOptions(t), []string{"./..."}); err == nil || !strings.Contains(err.Error(), ".tia/lib/") {
		t.Fatal(err)
	}
	if p := r.plan(func(o *planOptions) { o.worktree = true }); p.Mode != "full" || !strings.Contains(p.FallbackReason, ".tia/lib/") {
		t.Fatal(p)
	}
}

func TestSymlinkBinary(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": graphModule, "use/x_test.go": graphUse, ".tool/main.go": "package main\nfunc main(){}\n",
		".github/testtools.yaml": "version: 1\ndeps:\n  binaries:\n    cmd/alias: [use]\n"})
	if err := os.Mkdir("cmd", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.tool", "cmd/alias"); err != nil {
		t.Skip(err)
	}
	r.commit()
	if p := r.plan(nil); p.Mode != "full" || !strings.Contains(p.FallbackReason, "symlink") {
		t.Fatal(p)
	}
	o := graphIndexOptions(t)
	o.prevPath = r.index
	if err := buildIndex(t.Context(), o, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	if idx := readGraphIndex(t, o.outPath); idx.BaseGraph != nil || len(idx.ReuseGen) != 0 {
		t.Fatal("reused symlink binary")
	}
}

func TestRelativeBaseDir(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": graphModule, "use/x_test.go": graphUse})
	base := filepath.Join(t.TempDir(), "base")
	r.git("worktree", "add", "-q", "--detach", base, r.base)
	r.write(map[string]string{"use/x_test.go": graphUse + "\n"})
	r.commit()
	rel, err := filepath.Rel(r.dir, base)
	if err != nil {
		t.Fatal(err)
	}
	o := graphPlanOptions(r)
	o.baseDir = rel
	if err := generatePlan(t.Context(), o, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	if p, err := planfmt.ReadPlan(o.outPath); err != nil || p.Mode != "impact" {
		t.Fatal(p, err)
	}
}

func TestLocationDependentReplace(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": graphModule, "use/x_test.go": graphUse,
		"lib/go.mod": "module ex.test/lib\n\ngo 1.27\n", "lib/x.go": "package lib\n"})
	for _, target := range []string{filepath.ToSlash(filepath.Join(r.dir, "lib")), "../" + filepath.Base(r.dir) + "/lib"} {
		r.write(map[string]string{"go.mod": graphModule + "require ex.test/lib v1.0.0\nreplace ex.test/lib => " + target + "\n",
			"use/x_test.go": "package use\nimport (\"testing\"; _ \"ex.test/lib\")\nfunc TestX(t *testing.T){}\n"})
		r.commit()
		o := graphIndexOptions(t)
		if err := buildIndex(t.Context(), o, []string{"./..."}); err != nil {
			t.Fatal(err)
		}
		if idx := readGraphIndex(t, o.outPath); idx.BaseGraph != nil {
			t.Fatalf("captured %s", target)
		}
	}
}

func TestNonDirectoryBaseAncestor(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": graphModule, "use/x_test.go": graphUse, "LICENSE": "original"})
	if err := os.Remove("LICENSE"); err != nil {
		t.Fatal(err)
	}
	r.write(map[string]string{"LICENSE/x.go": "package use\n", "LICENSE/x_test.go": graphUse})
	r.commit()
	assertPlanParity(t, graphPlanOptions(r), 1)
}

func TestEffectiveGitAttributes(t *testing.T) {
	r := newDemoRepo(t, map[string]string{"go.mod": graphModule, "use/x_test.go": graphUse, "use/_inactive.go": "package use\n"})
	r.write(map[string]string{"use/x_test.go": graphUse + "\n"})
	r.commit()
	r.write(map[string]string{".git/info/attributes": "use/_inactive.go working-tree-encoding=UTF-16\n"})
	assertPlanParity(t, graphPlanOptions(r), 1)
}
