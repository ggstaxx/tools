package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/workspace"
)

func workspaceCLI(t *testing.T) func(bool, ...string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "testfast.exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../testfast")
	build.Env = workspace.SingleModeEnv()
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return func(ok bool, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, append([]string{"-no-cache"}, args...)...)
		out, err := cmd.CombinedOutput()
		if (err == nil) != ok || cmd.ProcessState == nil {
			t.Fatalf("testfast %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
}

func workspaceFiles() map[string]string {
	return map[string]string{
		"go.work": "go 1.25\nuse (\n ./modB\n ./modA\n)\n",
		".github/testtools.yaml": `version: 1
workspace: true
deps:
  binaries:
    ./modA/cmd/tool: [ex.test/b]
  assets:
    - match: [fixture.txt]
      packages: [./modB]
tests:
  no_split: [./modA/pkg]
  always_all: [ex.test/b/e2e/...]
`,
		"modA/go.mod":           "module ex.test/a\ngo 1.25\n",
		"modB/go.mod":           "module ex.test/b\ngo 1.25\n",
		"modA/lib.go":           "package a\nfunc V()int{return 1}\n",
		"modA/cmd/tool/main.go": "package main\nfunc main(){}\n",
		"modB/hit_test.go": `package b
import ("testing";"ex.test/a")
func TestHit(t *testing.T){if a.V()!=1{t.Fatal("mutant")}}
`,
		"modB/unrelated_test.go": `package b
import "testing"
func TestUnrelated(t *testing.T){}
`,
		"modB/e2e/x_test.go":   "package e2e\nimport \"testing\"\nfunc TestE2E(t *testing.T){}\n",
		"modA/pkg/foo.go":      "package pkg\nfunc Calc()int{return 42}\n",
		"modB/pkg/foo.go":      "package pkg\nfunc Calc()int{return 42}\n",
		"modA/pkg/foo_test.go": "package pkg\nimport \"testing\"\nfunc TestA(t *testing.T){if Calc()!=42{t.Fatal()}}\n",
		"modB/pkg/foo_test.go": "package pkg\nimport \"testing\"\nfunc TestB(t *testing.T){if Calc()!=42{t.Fatal()}}\n",
	}
}

func TestWorkspaceSoundnessMutant(t *testing.T) {
	fast := workspaceCLI(t)
	t.Setenv("GOWORK", "")
	t.Setenv("GOPROXY", "off")
	files := workspaceFiles()
	// A normal member requirement is satisfied by go.work without a replace.
	files["modB/go.mod"] += "require ex.test/a v0.0.0\n"
	r := newDemoRepo(t, files)
	ctx := t.Context()
	dir := t.TempDir()
	idx := readGraphIndex(t, r.index)
	if idx.Scope != "workspace" || idx.WorkspaceVersion != 1 || idx.SymbolKeyVersion != 3 || idx.CoverPkg != "ex.test/a/...,ex.test/b/..." || idx.BaseGraph == nil || !slices.Equal(idx.UnindexedPackages, []string{"ex.test/b/e2e"}) {
		t.Fatalf("workspace inventory %s %s %v", idx.Scope, idx.CoverPkg, idx.UnindexedPackages)
	}
	for _, m := range []string{"a", "b"} {
		sym := "mod" + strings.ToUpper(m) + "/pkg/foo.go::Calc"
		hits := idx.Symbols[sym]
		if len(hits) != 1 || idx.Packages[idx.Cohorts[hits[0]].PkgID] != "ex.test/"+m+"/pkg" {
			t.Fatalf("%s: %v", sym, hits)
		}
	}
	for _, mutate := range []func(*Index){
		func(i *Index) { i.SymbolKeyVersion = 2 },
		func(i *Index) { i.WorkspaceVersion = 0 },
		func(i *Index) { i.WorkFileRel = "../go.work" },
		func(i *Index) { i.WorkspaceModules = nil },
		func(i *Index) { i.CoverPkg = "ex.test/a/..." },
		func(i *Index) { i.Cohorts = slices.Clone(i.Cohorts); i.Cohorts[0].CacheEligible = true },
	} {
		bad := *idx
		mutate(&bad)
		if indexfmt.ValidateIndex(&bad, indexfmt.ValidateOptions{}) == nil {
			t.Fatal("accepted corrupt workspace index")
		}
	}
	for _, c := range idx.Cohorts {
		if c.CacheEligible {
			t.Fatalf("eligible: %+v", c)
		}
	}
	if err := checkConfig(ctx, []string{"-workspace", "-audit", "-index", r.index}, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := initConfig(ctx, []string{"-workspace"}, &out, io.Discard); err != nil || !strings.Contains(out.String(), "workspace: true") || !strings.Contains(out.String(), "ex.test/b/e2e/...") {
		t.Fatalf("init: %v %s", err, &out)
	}
	if err := runAffectedCmd(ctx, []string{"-workspace", "-index", r.index, "modA/lib.go::V"}); err != nil {
		t.Fatal(err)
	}
	if got := queryAffected(idx, nil, []string{"./modA"}, ""); len(got.Symbols["modA/lib.go::V"]) != 1 {
		t.Fatal(got)
	}
	if err := runMergeCmd([]string{"-workspace", "-out", filepath.Join(dir, "merged"), r.index}); err != nil {
		t.Fatal(err)
	}
	if err := runMergeCmd([]string{"-workspace=false", "-out", filepath.Join(dir, "bad"), r.index}); err == nil {
		t.Fatal("cross-scope merge")
	}
	out.Reset()
	if err := explain([]string{"-workspace", "-tiers", "-index", r.index}, &out, io.Discard); err != nil || !strings.Contains(out.String(), "scope=workspace") {
		t.Fatalf("tiers: %v %s", err, &out)
	}
	r.write(map[string]string{"modA/lib.go": strings.Replace(files["modA/lib.go"], "return 1", "return 2", 1)})
	r.commit()
	opts := graphPlanOptions(r)
	data := assertPlanParity(t, opts, 0)
	p, err := planfmt.ReadPlan(opts.outPath)
	if err != nil || p.Mode != "impact" || !slices.Equal(p.Packages["ex.test/b"].Tests, []string{"TestHit"}) {
		t.Fatalf("mutant plan: %v %s", err, data)
	}
	events := filepath.Join(dir, "events")
	fast(false, "-workspace", "-events", events, "-plan", opts.outPath)
	ev, m, err := planfmt.ReadEventsAndManifest(events)
	if err != nil || m == nil || m.Scope != "workspace" || m.PlanDigest != p.PlanDigest || !slices.Equal(m.WorkspaceModules, p.WorkspaceModules) || !slices.ContainsFunc(ev, func(e planfmt.TestEvent) bool { return e.Test == "TestHit" && e.Status == "fail" }) || slices.ContainsFunc(ev, func(e planfmt.TestEvent) bool { return e.Test == "TestUnrelated" }) {
		t.Fatalf("SURVIVED or incorrect selection: %v %+v %+v", err, m, ev)
	}
	t.Log("KILLED workspace cross-module mutant")
	s, diag := runJSON(t, false, "-workspace", "-index", r.index, "-base", r.base)
	if s.EffectiveMode != "impact" || s.Failed != 1 || s.IndexAction != "reused" {
		t.Fatalf("%+v %s", s, diag)
	}
	if err := runPlanCmd(ctx, []string{"-workspace", "-index", r.index, "-mode", "shadow", "-out", opts.outPath}); err != nil {
		t.Fatal(err)
	}
	fast(false, "-workspace", "-events", events, "-plan", opts.outPath)
	if err := runShadowCmd([]string{"-workspace", "-plan", opts.outPath, "-events", events, "-fail-on-miss"}); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(dir, "relocated")
	r.git("clone", "-q", r.dir, clone)
	t.Chdir(clone)
	if got := assertPlanParity(t, opts, 0); !bytes.Equal(got, data) {
		t.Fatalf("relocated plan changed: %s", got)
	}
}

func TestWorkspaceChanges(t *testing.T) {
	t.Setenv("GOWORK", "")
	files := workspaceFiles()
	files["modB/b.go"] = "package b\nimport _ \"ex.test/a/pkg\"\n"
	r := newDemoRepo(t, files)
	for _, tc := range []struct{ name, src, mode string }{
		{"modB/b.go", "package b\n", "all"},
		{"modB/b.go", "package b\nimport (_ \"ex.test/a/pkg\";_ \"ex.test/a\")\n", "all"},
		{"fixture.txt", "changed", "all"},
		{"modA/cmd/tool/main.go", "package main\nfunc main(){println(1)}\n", "all"},
		{"modA/go.mod", files["modA/go.mod"] + "// change\n", "full"},
		{"go.work", files["go.work"] + "// change\n", "full"},
		{"go.work.sum", "", "full"},
		{"modA/vendor/file.txt", "vendor", "full"},
	} {
		r.reset()
		r.write(map[string]string{tc.name: tc.src})
		r.commit()
		p := r.plan(nil)
		if tc.mode == "full" && p.Mode != "full" || tc.mode == "all" && (p.Mode != "impact" || p.Packages["ex.test/b"].Mode != "all") {
			t.Errorf("%s: %s (%s)", tc.name, modes(p), p.FallbackReason)
		}
	}
	r.reset()
	r.write(map[string]string{"modA/pkg/foo.go": files["modA/pkg/foo.go"] + "// doc\n"})
	r.commit()
	o := graphIndexOptions(t)
	o.prevPath = r.index
	if err := buildIndex(t.Context(), o, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	next := readGraphIndex(t, o.outPath)
	if next.ReuseGen["ex.test/b/pkg"] != 1 || len(next.Symbols["modB/pkg/foo.go::Calc"]) != 1 {
		t.Fatal(next.ReuseGen, next.Symbols)
	}
}

func TestWorkspaceVerdictIsolation(t *testing.T) {
	fast := workspaceCLI(t)
	r := runRepo(t, map[string]string{
		"go.work":                "go 1.27\nuse (\n .\n ./modB\n)\n",
		".github/testtools.yaml": "tests: {verdict_cache: true}\n",
		"modB/go.mod":            "module ex.test/b\ngo 1.27\n",
		"modB/b_test.go":         "package b\nimport \"testing\"\nfunc TestB(t *testing.T){}\n",
	})
	t.Setenv("GOWORK", "")
	dir := t.TempDir()
	store := filepath.Join(dir, "verdict")
	t.Setenv("GGSTAXX_VERDICT_DIR", store)
	t.Setenv("GGSTAXX_NO_VERDICT_CACHE", "1")
	if err := runIndexCmd(t.Context(), []string{"-workspace", "-record-traces", "-out", r.index}); err != nil {
		t.Fatal(err)
	}
	idx := readGraphIndex(t, r.index)
	if len(idx.WorkspaceModules) != 2 || len(idx.Cohorts) != 2 || idx.Cohorts[0].CacheEligible || idx.Cohorts[1].CacheEligible {
		t.Fatal(idx.Cohorts)
	}
	out := fast(true, "-workspace", "-verdict-cache", "-verdict-check=trust", "-verdicts-in", filepath.Join(dir, "missing"), "-verdicts-out", filepath.Join(dir, "out"))
	if !strings.Contains(out, "disabled in workspace") || strings.Contains(out, "cohort hits") {
		t.Fatal(out)
	}
	fast(true, "-workspace", "-no-verdict-cache")
	s, d := runJSON(t, true, "-workspace", "-verdict-cache", "-verdict-check=trust", "-verdicts-in", filepath.Join(dir, "missing"), "-verdicts-out", filepath.Join(dir, "out"))
	if s.IndexAction != "refreshed" || s.Cached != 0 || s.EffectiveMode != "impact" {
		t.Fatalf("%+v %s", s, d)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("verdict touched: %v %v", entries, err)
	}
	t.Setenv("GGSTAXX_VERDICT_DIR", "")
	s, d = runJSON(t, true, "-workspace=false")
	if s.IndexAction != "refreshed" || len(runIndexes(t)) != 2 {
		t.Fatalf("mixed cache %+v %s", s, d)
	}
	o := graphPlanOptions(r)
	o.baseRef, o.workspace = r.git("rev-parse", "HEAD"), new(true)
	r.write(map[string]string{"modB/b_test.go": "package b\nimport \"testing\"\nfunc TestB(t *testing.T){ t.Fatal(\"modB failed\") }\n"})
	r.commit()
	assertPlanParity(t, o, 0)
	for _, args := range [][]string{{"-plan", o.outPath}, {"-workspace=false", "-plan", o.outPath}} {
		if out := fast(false, args...); !strings.Contains(out, "requires -workspace") || strings.Contains(out, "failing open") {
			t.Fatal(out)
		}
	}
	if out := fast(false, "-workspace", "-plan", o.outPath); !strings.Contains(out, "modB failed") {
		t.Fatal(out)
	}
	o.workspace = new(bool)
	if err := generatePlan(t.Context(), o, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	if p, err := planfmt.ReadPlan(o.outPath); err != nil || p.Mode != "full" || p.Scope != "single" {
		t.Fatalf("%v %+v", err, p)
	}
	t.Setenv("GOWORK", "off")
	if err := runIndexCmd(t.Context(), []string{"-workspace", "-out", r.index}); !errors.Is(err, workspace.ErrOff) {
		t.Fatal(err)
	}
	if out = fast(false, "-workspace"); !strings.Contains(out, "GOWORK=off") {
		t.Fatal(out)
	}
}

func TestSingleModeIgnoresAmbientWorkspace(t *testing.T) {
	fast := workspaceCLI(t)
	r := runRepo(t, map[string]string{"go.work": "go 1.27\nuse (\n .\n ./other\n)\n", "other/go.mod": "module ex.test/other\ngo 1.27\n", "other/other.go": "package other\nconst X=1\n"})
	t.Setenv("GOWORK", filepath.Join(r.dir, "go.work"))
	if err := runIndexCmd(t.Context(), []string{"-out", r.index}); err != nil {
		t.Fatal(err)
	}
	idx := readGraphIndex(t, r.index)
	if idx.Scope != "single" || idx.BuildIdentity.GoWorkDigest != "off" {
		t.Fatal(idx.BuildIdentity)
	}
	r.write(map[string]string{"p.go": "package p\nimport \"ex.test/other\"\nfunc Value()int{return other.X}\n"})
	r.commit()
	if out := fast(false); !strings.Contains(out, "-workspace") {
		t.Fatal(out)
	}
	fast(true, "-workspace")
	if err := runIndexCmd(t.Context(), []string{"-out", r.index}); err == nil || !strings.Contains(err.Error(), "-workspace") {
		t.Fatal(err)
	}
}

func TestWorkspaceScopeValidation(t *testing.T) {
	w := &workspace.Workspace{WorkFileRel: "go.work", Modules: []workspace.Module{{ModulePath: "ex.test/m", ModuleRel: "."}}}
	p := planfmt.Plan{SchemaVersion: planfmt.SchemaVersion, Mode: "full"}
	p.Bind(w)
	digest := planfmt.ComputePlanDigest(&p)
	for _, mutate := range []func(*planfmt.Plan){
		func(p *planfmt.Plan) { p.Scope = "single" },
		func(p *planfmt.Plan) { p.WorkspaceVersion = 0 },
		func(p *planfmt.Plan) { p.SymbolKeyVersion = 2 },
		func(p *planfmt.Plan) { p.WorkFileRel = "../go.work" },
		func(p *planfmt.Plan) { p.WorkspaceModules = nil },
	} {
		q := p
		mutate(&q)
		if planfmt.ValidatePlan(&q) == nil || planfmt.ComputePlanDigest(&q) == digest {
			t.Fatalf("accepted corrupt scope %+v", q)
		}
	}
	spans := newASTSpanIndex(t.TempDir())
	spans.work = w
	if _, reasons, err := parseTextfmtProfile(strings.NewReader("mode: count\nforeign/x.go:1.1,1.4 1 1\n"), "", spans); err != nil || len(reasons) == 0 {
		t.Fatalf("lost coverage: %v %v", reasons, err)
	}

}

func TestWorkspaceNestedMembers(t *testing.T) {
	fast := workspaceCLI(t)
	t.Setenv("GOWORK", "")
	t.Setenv("GOPROXY", "off")
	r := newDemoRepo(t, map[string]string{
		"go.work":                "go 1.27\nuse (\n .\n ./nested\n)\n",
		".github/testtools.yaml": "workspace: true\n",
		"go.mod":                 "module ex.test/root\ngo 1.27\nrequire ex.test/root/sub v0.0.0\nreplace ex.test/root/sub => ./sub\n",
		"root_test.go":           "package root\nimport (\"testing\"; _ \"ex.test/root/sub\")\nfunc TestRoot(t *testing.T){}\n",
		"nested/go.mod":          "module ex.test/member\ngo 1.27\n",
		"nested/n_test.go":       "package nested\nimport \"testing\"\nfunc TestNested(t *testing.T){}\n",
		"sub/go.mod":             "module ex.test/root/sub\ngo 1.27\n",
		"sub/s.go":               "package sub\n",
		"sub/s_test.go":          "package sub\nimport \"testing\"\nfunc TestNonMember(t *testing.T){ t.Fatal() }\n",
	})
	if got := readGraphIndex(t, r.index).Packages; !slices.Equal(got, []string{"ex.test/member", "ex.test/root"}) {
		t.Fatal(got)
	}
	if out := fast(true, "-workspace", "./...", "./nested/..."); !strings.Contains(out, "2 packages") {
		t.Fatal(out)
	}
}

func TestWorkspaceVendor(t *testing.T) {
	fast := workspaceCLI(t)
	r := runRepo(t, map[string]string{
		"go.work":    "go 1.27\nuse .\n",
		"go.mod":     "module ex.test/m\ngo 1.27\nrequire ex.test/dep v0.0.0\nreplace ex.test/dep => ./dep\n",
		"p.go":       "package p\nimport _ \"ex.test/dep\"\nfunc Value()int{return 1}\n",
		"dep/go.mod": "module ex.test/dep\ngo 1.27\n",
		"dep/dep.go": "package dep\n",
	})
	t.Setenv("GOWORK", "")
	t.Setenv("GOFLAGS", "")
	if out, err := exec.CommandContext(t.Context(), "go", "work", "vendor").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	r.write(map[string]string{"vendor/ex.test/dep/dep.go": "package dep\nfunc init(){ panic(\"vendored dependency\") }\n"})
	r.commit()
	for _, flags := range []string{"", "-mod=vendor"} {
		t.Setenv("GOFLAGS", flags)
		if out := fast(false, "-workspace"); !strings.Contains(out, "listing the tests") {
			t.Fatalf("GOFLAGS=%q: %s", flags, out)
		}
		if err := runIndexCmd(t.Context(), []string{"-workspace", "-out", r.index}); err == nil || !strings.Contains(err.Error(), "list tests in ex.test/m") {
			t.Fatalf("GOFLAGS=%q: %v", flags, err)
		}
	}
}

func TestWorkspaceOverlayConflict(t *testing.T) {
	fast := workspaceCLI(t)
	r := runRepo(t, map[string]string{"go.work": "go 1.27\nuse .\n", "ov.json": "{}"})
	t.Setenv("GOWORK", "")
	for _, flags := range []string{"-overlay=ov.json", "--overlay=ov.json", ""} {
		t.Setenv("GOFLAGS", flags)
		if flags == "" {
			file := filepath.Join(t.TempDir(), "goenv")
			writeFile(t, file, "GOFLAGS='-trimpath'\"--overlay=ov.json\"\n")
			t.Setenv("GOENV", file)
		}
		if out := fast(false, "-workspace"); !strings.Contains(out, "GOFLAGS") || !strings.Contains(out, "-overlay") || strings.Contains(out, "ov.json") {
			t.Fatal(out)
		}
		if err := runIndexCmd(t.Context(), []string{"-workspace", "-out", r.index}); err == nil || !strings.Contains(err.Error(), "-overlay") {
			t.Fatal(err)
		}
	}
}

func TestWorkspaceMemberConfig(t *testing.T) {
	fast := workspaceCLI(t)
	t.Setenv("GOWORK", "")
	files := workspaceFiles()
	files["modB/.github/testtools.yaml"] = "workspace: false\ntests: {always_all: [ex.test/b]}\n"
	r := newDemoRepo(t, files)
	t.Chdir(filepath.Join(r.dir, "modB"))
	for _, flags := range [][]string{nil, {"-workspace"}} {
		if err := runIndexCmd(t.Context(), append([]string{"-out", r.index}, flags...)); err != nil {
			t.Fatal(err)
		}
		idx := readGraphIndex(t, r.index)
		if idx.Scope != "workspace" || !slices.Equal(idx.UnindexedPackages, []string{"ex.test/b/e2e"}) {
			t.Fatalf("scope=%s unindexed=%v", idx.Scope, idx.UnindexedPackages)
		}
		if out := fast(true, flags...); !strings.Contains(out, "4 packages") {
			t.Fatal(out)
		}
	}
}

func TestWorkspaceTestBinaryEnv(t *testing.T) {
	fast := workspaceCLI(t)
	r := runRepo(t, map[string]string{
		"go.work": "go 1.27\nuse .\n",
		"p_test.go": `package p
import ("os"; "os/exec"; "path/filepath"; "testing")
func TestMain(m *testing.M) {
	if os.Getenv("GOWORK") != "" { panic("injected GOWORK") }
	os.Exit(m.Run())
}
func TestBuild(t *testing.T) {
	dir := t.TempDir()
	for file, src := range map[string]string{"go.mod": "module ex.test/temp\ngo 1.27\n", "temp.go": "package temp\n"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(src), 0600); err != nil { t.Fatal(err) }
	}
	cmd := exec.Command("go", "build", "./...")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil { t.Fatalf("%v: %s", err, out) }
}
`,
	})
	t.Setenv("GOWORK", "")
	fast(true, "-workspace")
	if err := runIndexCmd(t.Context(), []string{"-workspace", "-out", r.index}); err != nil {
		t.Fatal(err)
	}
	// An isolated index build must not inherit HEAD's absolute workfile.
	t.Setenv("GOWORK", filepath.Join(r.dir, "go.work"))
	if s, diag := runJSON(t, true, "-workspace"); s.IndexAction != "refreshed" {
		t.Fatalf("%+v %s", s, diag)
	}
}
