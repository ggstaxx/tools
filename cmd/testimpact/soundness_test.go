package main

import (
	"context"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

type demoRepo struct {
	t     *testing.T
	dir   string
	base  string
	index string
}

// newDemoRepo commits files, enters the repository, and indexes patterns.
func newDemoRepo(t *testing.T, files map[string]string, patterns ...string) *demoRepo {
	t.Helper()
	return newDemoRepoWithCover(t, files, "./...", patterns...)
}

func newDemoRepoWithCover(t *testing.T, files map[string]string, cover string, patterns ...string) *demoRepo {
	t.Helper()
	r := &demoRepo{t: t, dir: t.TempDir(), index: filepath.Join(t.TempDir(), "index.json.gz")}
	r.git("init", "-q", "-b", "main")
	r.git("config", "user.email", "test@example.com")
	r.git("config", "user.name", "Test")
	r.write(files)
	r.commit()
	r.base = r.git("rev-parse", "HEAD")
	t.Chdir(r.dir)
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	if err := buildIndex(context.Background(), indexOptions{
		outPath: r.index, shard: "all", jobs: 4, maxCohortTests: 10, timeout: time.Minute, coverPkg: cover,
	}, patterns); err != nil {
		t.Fatalf("buildIndex: %v", err)
	}
	return r
}

func (r *demoRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *demoRepo) write(files map[string]string) {
	r.t.Helper()
	for name, content := range files {
		writeFile(r.t, filepath.Join(r.dir, name), content)
	}
}

func (r *demoRepo) commit() {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "change")
}

func (r *demoRepo) reset() {
	r.t.Helper()
	r.git("reset", "-q", "--hard", r.base)
	r.git("clean", "-qfd")
}

func (r *demoRepo) plan(edit func(*planOptions)) *planfmt.Plan {
	r.t.Helper()
	o := planOptions{indexPath: r.index, baseRef: r.base, headRef: "HEAD", outPath: filepath.Join(r.t.TempDir(), "plan.json"), mode: "impact"}
	if edit != nil {
		edit(&o)
	}
	if err := generatePlan(context.Background(), o, []string{"./..."}); err != nil {
		r.t.Fatalf("generatePlan: %v", err)
	}
	p, err := planfmt.ReadPlan(o.outPath)
	if err != nil {
		r.t.Fatal(err)
	}
	return p
}

// modes renders a plan as "pkg=mode" with the module prefix trimmed.
func modes(p *planfmt.Plan) string {
	if p.Mode == "full" {
		return "full"
	}
	var out []string
	for _, pkg := range slices.Sorted(maps.Keys(p.Packages)) {
		pp := p.Packages[pkg]
		s := strings.TrimPrefix(pkg, "ex.test/m/") + "=" + pp.Mode
		if pp.Mode == "select" {
			s += ":" + strings.Join(pp.Tests, "+")
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

const childTest = `package child

import (
	"os"
	"os/exec"
	"testing"

	"ex.test/m/lib"
)

func TestMain(m *testing.M) {
	if os.Getenv("DEMO_CHILD") == "1" {
		if lib.F() != 1 {
			os.Exit(3)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestChild(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "DEMO_CHILD=1")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
`

const (
	demoGoMod = "module ex.test/m\n\ngo 1.25\n\nrequire (\n\tex.test/dep v0.0.0\n\tex.test/nested v0.0.0\n)\n\nreplace (\n\tex.test/dep => ./third/dep1\n\tex.test/nested => ./nested\n)\n"
	demoLib   = "package lib\n\nimport \"strings\"\n\n// T is documented.\ntype T struct{ X int }\n\nfunc F() int {\n\treturn 1\n}\n\nfunc G() string {\n\treturn strings.ToUpper(\"g\")\n}\n"
	demoOther = "package lib\n\nfunc H() int {\n\treturn 3\n}\n"
	demoUse   = "package use\n\nimport (\n\t\"testing\"\n\n\t\"ex.test/m/lib\"\n)\n\nfunc TestF(t *testing.T) {\n\tif lib.F() != 1 {\n\t\tt.Fatal(\"F\")\n\t}\n}\n"
	demoUse2  = "package use\n\nimport (\n\t\"testing\"\n\n\t\"ex.test/m/lib\"\n)\n\nfunc TestGH(t *testing.T) {\n\tif lib.G() != \"G\" || lib.H() != 3 {\n\t\tt.Fatal(\"GH\")\n\t}\n}\n"
)

func demoFiles() map[string]string {
	onValue := func(pkg, imp string) string {
		return "package " + pkg + "\n\nimport (\n\t\"testing\"\n\n\tx \"" + imp + "\"\n)\n\nfunc TestV(t *testing.T) {\n\tif x.V() != 1 {\n\t\tt.Fatal(\"V\")\n\t}\n}\n"
	}
	value := func(pkg string) string { return "package " + pkg + "\n\nfunc V() int {\n\treturn 1\n}\n" }
	return map[string]string{
		"go.mod":              demoGoMod,
		"lib/lib.go":          demoLib,
		"lib/other.go":        demoOther,
		"use/f_test.go":       demoUse,
		"use/gh_test.go":      demoUse2,
		"child/child_test.go": childTest,
		"usedep/d_test.go":    onValue("usedep", "ex.test/dep"),
		"usenest/n_test.go":   onValue("usenest", "ex.test/nested/v"),
		"nested/go.mod":       "module ex.test/nested\n\ngo 1.25\n",
		"nested/v/v.go":       value("v"),
		"nested/unused/u.go":  value("unused"),
		"third/dep1/go.mod":   "module ex.test/dep\n\ngo 1.25\n",
		"third/dep1/dep.go":   value("dep"),
		"third/dep2/go.mod":   "module ex.test/dep\n\ngo 1.25\n",
		"third/dep2/dep.go":   value("dep"),
	}
}

// TestPlanEditScenarios checks what one edit selects, against a shared index.
func TestPlanEditScenarios(t *testing.T) {
	r := newDemoRepo(t, demoFiles())
	const untouched = "child=build_only use=build_only usedep=build_only usenest=build_only"
	const libWide = "child=all use=all usedep=build_only usenest=build_only"

	replaced := func(file, from, to string) map[string]string {
		src := demoFiles()[file]
		if !strings.Contains(src, from) {
			t.Fatalf("%s does not contain %q", file, from)
		}
		return map[string]string{file: strings.Replace(src, from, to, 1)}
	}
	for _, tc := range []struct {
		name  string
		edit  map[string]string
		want  string
		cause string
	}{
		{"body edit reaches in-process and child process users", replaced("lib/lib.go", "return 1", "return 2"),
			"child=select:TestChild use=select:TestF usedep=build_only usenest=build_only", ""},
		{"doc comment", replaced("lib/lib.go", "T is documented", "T is well documented"), untouched, ""},
		{"comment in body", replaced("lib/lib.go", "\treturn 1", "\t// one\n\n\treturn 1"), untouched, ""},
		{"new helper", map[string]string{"lib/lib.go": demoLib + "\nfunc helper() int { return 1 }\n"}, untouched, ""},
		{"new helper shadowing a predeclared name", map[string]string{"lib/lib.go": demoLib + "\nfunc min(a, b int) int { return a }\n"}, libWide, "added: min"},
		{"new method", map[string]string{"lib/lib.go": demoLib + "\nfunc (T) String() string { return \"\" }\n"}, libWide, "added: String"},
		{"function moved with a new body", map[string]string{
			"lib/lib.go":   strings.Replace(demoLib, "func F() int {\n\treturn 1\n}\n\n", "", 1),
			"lib/other.go": demoOther + "\nfunc F() int {\n\treturn 2\n}\n",
		}, libWide, "moved to another file: F"},
		{"import already linked", map[string]string{"lib/other.go": "package lib\n\nimport \"strings\"\n\nfunc H() int {\n\treturn len(strings.Repeat(\"x\", 3))\n}\n"},
			"child=build_only use=select:TestGH usedep=build_only usenest=build_only", ""},
		{"import newly linked", map[string]string{"lib/other.go": "package lib\n\nimport \"net/url\"\n\nfunc H() int {\n\treturn len(url.PathEscape(\"abc\"))\n}\n"},
			libWide, "newly links net/url"},
		{"import name rebound", replaced("lib/lib.go", `import "strings"`, `import strings "ex.test/m/lib/fake"`), libWide, "strings now means"},
		{"nested module package in use", replaced("nested/v/v.go", "return 1", "return 2"),
			"child=build_only use=build_only usedep=build_only usenest=all", "outside this module"},
		{"nested module package not in use", replaced("nested/unused/u.go", "return 1", "return 2"), untouched, ""},
		{"dependency version", replaced("go.mod", "third/dep1", "third/dep2"),
			"child=build_only use=build_only usedep=all usenest=build_only", "module dependency changed"},
		{"language version", replaced("go.mod", "go 1.25", "go 1.26"), "full", "more than module requirements"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r.t = t
			r.reset()
			if tc.name == "import name rebound" {
				tc.edit["lib/fake/fake.go"] = "package strings\n\nfunc ToUpper(string) string { return \"X\" }\n"
			}
			r.write(tc.edit)
			r.commit()
			p := r.plan(nil)
			if got := modes(p); got != tc.want {
				t.Fatalf("got  %s\nwant %s\nplan %+v", got, tc.want, p)
			}
			if tc.cause != "" && !strings.Contains(p.FallbackReason, tc.cause) &&
				!slices.ContainsFunc(p.WideningCauses, func(w planfmt.WideningCause) bool { return strings.Contains(w.Reason, tc.cause) }) {
				t.Fatalf("no cause mentions %q: %q %+v", tc.cause, p.FallbackReason, p.WideningCauses)
			}
		})
	}

	t.Run("dirty module cannot mask committed dependency", func(t *testing.T) {
		r.t = t
		r.reset()
		r.write(replaced("go.mod", "third/dep1", "third/dep2"))
		r.commit()
		r.write(map[string]string{"go.mod": demoGoMod})
		p := r.plan(nil)
		if p.Mode != "impact" || p.Packages["ex.test/m/usedep"].Mode != "all" {
			t.Fatalf("committed dep2 must run TestV: %+v", p)
		}
	})
	t.Run("worktree", func(t *testing.T) {
		r.t = t
		r.reset()
		r.write(replaced("lib/lib.go", "return 1", "return 2"))
		if got := modes(r.plan(nil)); got != untouched {
			t.Fatalf("a commit plan must not see uncommitted edits: %s", got)
		}
		if p := r.plan(func(o *planOptions) { o.worktree = true; o.summaryPath = "lib" }); p.Mode != "full" || len(p.WorktreeExclude) > 0 {
			t.Fatalf("excluded lib: %+v", p)
		}
		objects := r.git("count-objects")
		inRepo := func(o *planOptions) { o.worktree = true; o.outPath = filepath.Join(r.dir, "plan.json") }
		p := r.plan(inRepo)
		if got := modes(p); got != "child=select:TestChild use=select:TestF usedep=build_only usenest=build_only" {
			t.Fatalf("uncommitted edit: %s (%s)", got, p.FallbackReason)
		}
		if p.WorktreeTree == "" || !slices.Equal(p.WorktreeExclude, []string{"plan.json"}) {
			t.Fatalf("unexpected worktree identity: %q %v", p.WorktreeTree, p.WorktreeExclude)
		}
		// The plan file itself must not count as a change the second time.
		if again := r.plan(inRepo); again.WorktreeTree != p.WorktreeTree || again.Mode != "impact" {
			t.Fatalf("replanning is not stable: %+v", again)
		}
		r.write(map[string]string{"lib/new.go": "package lib\n\nvar N = 1\n"})
		if got := modes(r.plan(inRepo)); got != libWide {
			t.Fatalf("untracked file: %s", got)
		}
		if after := r.git("count-objects"); after != objects {
			t.Fatalf("planning wrote to the repository: %s -> %s", objects, after)
		}
	})

	t.Run("incremental index keeps packages a dependency bump cannot reach", func(t *testing.T) {
		r.t = t
		r.reset()
		r.write(replaced("go.mod", "third/dep1", "third/dep2"))
		r.commit()
		reuse := r.prevReuse()
		if got := slices.Sorted(maps.Keys(reuse.dirtyPkgs)); !slices.Equal(got, []string{"ex.test/m/usedep"}) {
			t.Fatalf("dirty packages = %v", got)
		}
	})
}

func TestPlanRunsPackagesMissingFromIndex(t *testing.T) {
	r := newDemoRepo(t, map[string]string{
		"go.mod":         "module ex.test/m\n\ngo 1.25\n",
		"lib/lib.go":     demoLib,
		"lib/other.go":   demoOther,
		"use/f_test.go":  demoUse,
		"late/f_test.go": strings.Replace(demoUse, "package use", "package late", 1),
		// No statement to cover, and output that hides an unmarked result line.
		"plain/p_test.go": "package plain\n\nimport (\n\t\"fmt\"\n\t\"testing\"\n)\n\nfunc TestPlain(t *testing.T) {\n\tfmt.Print(\"no newline\")\n}\n",
	}, "./use", "./plain")
	r.write(map[string]string{"lib/lib.go": strings.Replace(demoLib, "return 1", "return 2", 1)})
	r.commit()
	if got := modes(r.plan(nil)); got != "late=all plain=build_only use=select:TestF" {
		t.Fatalf("got %s", got)
	}
}

func TestClassifyFunctionSetChanges(t *testing.T) {
	t.Parallel()
	const prod = "package p\n\nfunc A() int { return 1 }\n\nfunc B() {}\n"
	const cgo = "package p\n\n// static int one(void) { return 1; }\nimport \"C\"\n\nfunc A() int { return int(C.one()) }\n"
	const test = "package p\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n"

	res := classifyGoFileChange([]byte(prod), []byte("package p\n\nfunc A() int { return 1 }\n\nfunc C() {}\n"), "p.go")
	if !res.Isolated || !slices.Equal(res.AddedFuncs, []string{"C"}) || !slices.Equal(res.RemovedFuncs, []string{"B"}) || len(res.ChangedFuncs) != 0 {
		t.Fatalf("rename of a function: %+v", res)
	}
	res = classifyGoFileChange([]byte(test), []byte(test+"\nfunc helper() {}\n"), "p_test.go")
	if !res.Isolated || !slices.Equal(res.AddedFuncs, []string{"helper"}) {
		t.Fatalf("added test helper: %+v", res)
	}
	for name, c := range map[string][3]string{
		"cgo preamble":     {cgo, strings.Replace(cgo, "return 1;", "return 2;", 1), "p.go"},
		"signature":        {prod, strings.Replace(prod, "A() int", "A() int64", 1), "p.go"},
		"bodyless":         {prod, prod + "\nfunc D()\n", "p.go"},
		"TestMain added":   {test, test + "\nfunc TestMain(m *testing.M) {}\n", "p_test.go"},
		"helper shadowing": {test, test + "\nfunc len(string) int { return 0 }\n", "p_test.go"},
	} {
		if res := classifyGoFileChange([]byte(c[0]), []byte(c[1]), c[2]); res.Isolated {
			t.Errorf("%s: must not be isolated: %+v", name, res)
		}
	}
}

func TestCheckExpectedShards(t *testing.T) {
	t.Parallel()
	if err := checkExpectedShards([]string{"a", "b"}, "a, b"); err != nil {
		t.Fatal(err)
	}
	if err := checkExpectedShards([]string{"a"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := checkExpectedShards([]string{"a"}, "a,b,c"); err == nil || !strings.Contains(err.Error(), "b, c") {
		t.Fatalf("missing shards not reported: %v", err)
	}
}

func TestConflictingSum(t *testing.T) {
	t.Parallel()
	base := "a v1 h1:x\na v1/go.mod h1:y\n"
	if got := conflictingSum([]byte(base), []byte("a v2 h1:z\n"+base)); got != "" {
		t.Fatalf("added line reported as conflict: %s", got)
	}
	if got := conflictingSum([]byte(base), []byte("a v1 h1:other\n")); got != "a v1" {
		t.Fatalf("changed hash not reported: %q", got)
	}
}

func TestSnapshotAndIdentityGuards(t *testing.T) {
	r := newDemoRepo(t, map[string]string{
		"go.mod":      "module ex.test/m\n\ngo 1.25\n",
		"p/p_test.go": "package p\nimport \"testing\"\nfunc TestP(t *testing.T) {}\n",
	})
	opts := indexOptions{outPath: "out.json.gz", prevPath: r.index, shard: "all", maxCohortTests: 10, coverPkg: "./...", timeout: time.Minute}
	for _, name := range []string{"p/testdata/input.json.gz", "fake.json.gz"} {
		r.write(map[string]string{name: "invalid"})
		if strings.Contains(name, "/testdata/") {
			// Even a valid index is a test input here.
			idx, err := indexfmt.ReadIndex(r.index)
			if err != nil {
				t.Fatal(err)
			}
			if err := indexfmt.WriteIndex(name, idx); err != nil {
				t.Fatal(err)
			}
		}
		for _, out := range []bool{true, false} {
			o := opts
			if out {
				o.outPath = name
			} else {
				o.prevPath = name
			}
			if err := buildIndex(t.Context(), o, []string{"./..."}); err == nil || !strings.Contains(err.Error(), "dirty checkout") {
				t.Fatalf("allowed %s out=%v: %v", name, out, err)
			}
		}
		r.reset()
	}
	r.write(map[string]string{".gitignore": "generated_test.go\n"})
	r.commit()
	r.write(map[string]string{"p/generated_test.go": "package p\nimport \"testing\"\nfunc TestIgnored(t *testing.T){t.Fail()}\n"})
	if err := buildIndex(t.Context(), opts, []string{"./..."}); err == nil || !strings.Contains(err.Error(), "ignored build input") {
		t.Fatalf("ignored test: %v", err)
	}
	r.reset()
	for _, name := range []string{"p/p_test.go", "p/untracked.go"} {
		r.write(map[string]string{name: "package p\n"})
		for _, prev := range []string{"", r.index, name} {
			o := opts
			o.prevPath = prev
			if err := buildIndex(t.Context(), o, []string{"./..."}); err == nil || !strings.Contains(err.Error(), "dirty checkout") {
				t.Fatalf("dirty %s with prev %q: %v", name, prev, err)
			}
		}
		if p := r.plan(func(o *planOptions) { o.baseDir = r.dir }); p.Mode != "full" || !strings.Contains(p.FallbackReason, "dirty") {
			t.Fatalf("dirty base %+v", p)
		}
		r.reset()
	}
	r.write(map[string]string{"p/new.go": "package p\n"})
	r.commit()
	if p := r.plan(func(o *planOptions) { o.baseDir = r.dir }); p.Mode != "full" || !strings.Contains(p.FallbackReason, "-base-dir") {
		t.Fatalf("mismatched base %+v", p)
	}
	r.reset()
	idx, err := indexfmt.ReadIndex(r.index)
	if err != nil {
		t.Fatal(err)
	}
	idx.Cohorts[0].TierReasons = []string{"retained"}
	if err := indexfmt.WriteIndex(r.index, idx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := buildIndex(t.Context(), opts, []string{"./..."}); err != nil {
			t.Fatal(err)
		}
		opts.prevPath = opts.outPath
	}
	reused, err := indexfmt.ReadIndex(opts.outPath)
	if err != nil || reused.ReuseGen["ex.test/m/p"] != 2 || !slices.Equal(reused.Cohorts[0].TierReasons, idx.Cohorts[0].TierReasons) {
		t.Fatalf("reuse %+v %v", reused, err)
	}
	delete(idx.PkgAllTests, "0")
	if err := indexfmt.WriteIndex(r.index, idx); err != nil {
		t.Fatal(err)
	}
	if p := r.plan(nil); p.Mode != "full" || !strings.Contains(p.FallbackReason, "pkg_all_tests") {
		t.Fatalf("invalid index %+v", p)
	}
	opts.prevPath = r.index
	if err := buildIndex(t.Context(), opts, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	if fresh, err := indexfmt.ReadIndex(opts.outPath); err != nil || len(fresh.ReuseGen) != 0 {
		t.Fatalf("fresh index %+v %v", fresh, err)
	}
	t.Setenv("GOFLAGS", "-overlay=missing-sensitive-file")
	if p := r.plan(nil); p.Mode != "full" || !strings.Contains(p.FallbackReason, "GOFLAGS") || strings.Contains(p.FallbackReason, "sensitive") {
		t.Fatalf("unsafe GOFLAGS %+v", p)
	}
}

func TestPrevSemanticParity(t *testing.T) {
	const lib = `package lib
func F() int { return 1 }
func G() int { return 1 }
func H() int { return 1 }
`
	files := map[string]string{
		"go.mod":     "module ex.test/m\n\ngo 1.27\n",
		"lib/lib.go": lib,
		"caller/c_test.go": `package caller
import ("testing"; "ex.test/m/lib")
func helper() int { return lib.F() }
func TestF(t *testing.T){ if helper()!=1{t.Fail()} }
`,
		"other/o_test.go": `package other
import ("testing"; "ex.test/m/lib")
func TestH(t *testing.T){ if lib.H()!=1{t.Fail()} }
`,
	}
	r := newDemoRepo(t, files)
	read := func(file string) *Index {
		idx, err := indexfmt.ReadIndex(file)
		if err != nil {
			t.Fatal(err)
		}
		return idx
	}
	// The covered binary instruments production code, never test helpers.
	initial := read(r.index)
	if len(initial.Symbols["lib/lib.go::F"]) != 1 || len(initial.Symbols["caller/c_test.go::helper"]) != 0 || initial.Cohorts[initial.Symbols["lib/lib.go::F"][0]].Uncertain {
		t.Fatalf("unexpected coverage: %+v", initial)
	}
	build := func(prev string, limit int) (string, *Index) {
		out := filepath.Join(t.TempDir(), "index.gz")
		if err := buildIndex(t.Context(), indexOptions{outPath: out, prevPath: prev, maxReuseGen: limit, shard: "all", jobs: 2, maxCohortTests: 10, timeout: time.Minute, coverPkg: "./..."}, []string{"./..."}); err != nil {
			t.Fatal(err)
		}
		return out, read(out)
	}
	r.write(map[string]string{"lib/lib.go": "// doc\n" + lib})
	r.commit()
	doc, reused := build(r.index, 1)
	if len(reused.ReuseGen) != 2 {
		t.Fatalf("doc edit forced rebuild: %v", reused.ReuseGen)
	}
	_, capped := build(doc, 1)
	if len(capped.ReuseGen) != 0 {
		t.Fatalf("cap failed: %v", capped.ReuseGen)
	}
	modified := strings.Replace(lib, "return 1", "return G()", 1)
	r.write(map[string]string{"lib/lib.go": modified})
	r.commit()
	next, incremental := build(doc, 0)
	_, fresh := build("", 0)
	hits := func(idx *Index) map[[3]string]bool {
		result := map[[3]string]bool{}
		for sym, ids := range idx.Symbols {
			for _, id := range ids {
				c := idx.Cohorts[id]
				if !c.Uncertain {
					result[[3]string{sym, idx.Packages[c.PkgID], c.Name}] = true
				}
			}
		}
		return result
	}
	if incremental.ReuseGen["ex.test/m/other"] != 2 || incremental.ReuseGen["ex.test/m/caller"] != 0 || !maps.Equal(hits(incremental), hits(fresh)) || len(incremental.Symbols["lib/lib.go::G"]) != 1 {
		t.Fatalf("reuse %v hits %v fresh %v", incremental.ReuseGen, hits(incremental), hits(fresh))
	}
	r.index, r.base = next, incremental.BaseCommit
	r.write(map[string]string{"lib/lib.go": strings.Replace(modified, "return 1", "return 2", 1)})
	r.commit()
	p := r.plan(nil)
	pp := p.Packages["ex.test/m/caller"]
	if modes(p) != "caller=select:TestF other=build_only" || pp.Depth == nil || *pp.Depth != 1 {
		t.Fatalf("follow-up: %+v", p)
	}
}

func TestExternalReentry(t *testing.T) {
	files := map[string]string{
		"go.mod":       "module ex.test/m\n\ngo 1.27\nrequire ex.test/ext v1.0.0\nreplace ex.test/ext => ./third\n",
		"third/go.mod": "module ex.test/ext\n\ngo 1.27\n",
		"third/b.go": `package b
import "ex.test/m/c"
func B() int{return c.X}
`,
		"c/c.go": "package c\nconst X = 1",
		"a/a_test.go": `package a
import ("testing"; "ex.test/ext")
func TestA(t *testing.T){if b.B()!=1{t.Fail()}}
`,
	}
	r := newDemoRepo(t, files)
	r.write(map[string]string{"c/c.go": "package c\nconst X = 2"})
	r.commit()
	p := r.plan(nil)
	pp := p.Packages["ex.test/m/a"]
	if modes(p) != "a=all" || pp.Depth == nil || *pp.Depth != 3 {
		t.Fatalf("reentry: %+v", p)
	}
}

func (r *demoRepo) prevReuse() *prevReuseState {
	t := r.t
	t.Helper()
	prev, err := indexfmt.ReadIndex(r.index)
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	reuse := preparePrevReuse(context.Background(), indexOptions{prevPath: r.index, coverPkg: prev.CoverPkg, maxCohortTests: 10},
		root, root, "", "ex.test/m", r.git("rev-parse", "HEAD"), prev.BuildIdentity, config.Default(), prev.ConfigDigest)
	if !reuse.reusable {
		t.Fatalf("index not reusable: %s", reuse.invalidationNote)
	}
	return reuse
}

func TestPrevCustomCoverPkg(t *testing.T) {
	const f = `package f
import "ex.test/m/g"
func F() int { return 1 }
func Other() int { return g.H() }
`
	r := newDemoRepoWithCover(t, map[string]string{
		"go.mod": "module ex.test/m\n\ngo 1.25\n",
		"g/g.go": "package g\nfunc H() int { return 2 }\nfunc G() int { return 1 }\n",
		"f/f.go": f,
		"use/a_test.go": `package use
import ("testing"; "ex.test/m/f")
func TestA(t *testing.T) { if f.F()+f.Other()!=3 { t.Fatal() } }
`,
	}, "./g")
	r.write(map[string]string{"f/f.go": strings.Replace(f, "return 1", "return g.G()", 1)})
	r.commit()
	reuse := r.prevReuse()
	idx := reuse.prev
	if len(idx.Cohorts) != 1 || idx.Cohorts[0].Uncertain || len(idx.Symbols["f/f.go::F"]) != 0 || len(idx.Symbols["g/g.go::H"]) != 1 {
		t.Fatalf("expected a certain cohort with only H instrumented: %+v %v", idx.Cohorts, idx.Symbols)
	}
	if _, ok := reuse.dirtyPkgs["ex.test/m/use"]; !ok {
		t.Fatalf("TestA would be reused: %v", reuse.dirtyPkgs)
	}
}

func TestGroupedEmbedMove(t *testing.T) {
	const base = `package lib
import _ "embed"
var (
 //go:embed a.txt
 A string
 B string
)
func F() int { return len(A) }
`
	head := strings.Replace(base, " //go:embed a.txt\n A string", " A string\n //go:embed a.txt", 1)
	if res := classifyGoFileChange([]byte(base), []byte(head), "lib/lib.go"); res.Isolated {
		t.Errorf("isolated embed move: %+v", res)
	}
	r := newDemoRepo(t, map[string]string{
		"go.mod":     "module ex.test/m\n\ngo 1.25\n",
		"lib/lib.go": base, "lib/a.txt": "a", "use/f_test.go": demoUse,
	})
	r.write(map[string]string{"lib/lib.go": head})
	r.commit()
	if got := modes(r.plan(nil)); got != "use=all" {
		t.Errorf("plan: %s", got)
	}
	if _, ok := r.prevReuse().dirtyPkgs["ex.test/m/use"]; !ok {
		t.Error("embed move reused dependent")
	}
}

func TestTestDeclarationSelectsUncertain(t *testing.T) {
	r := newDemoRepo(t, map[string]string{
		"go.mod":     "module ex.test/m\n\ngo 1.25\n",
		"lib/lib.go": demoLib, "use/f_test.go": demoUse,
		"use/skip_test.go": "package use\nimport \"testing\"\nfunc TestSkip(t *testing.T){t.Skip()}\n",
	})
	for _, decl := range []string{"const local = 1", "type local int", "func helper() {}"} {
		r.write(map[string]string{"use/f_test.go": demoUse + "\n" + decl + "\n"})
		r.commit()
		if got := modes(r.plan(nil)); got != "use=select:TestSkip" {
			t.Errorf("%s: %s", decl, got)
		}
	}
}
