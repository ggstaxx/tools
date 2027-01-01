package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/indexfmt"
)

const runTestFile = `package p
import "testing"
func TestP(t *testing.T){t.Run("child",func(t *testing.T){if Value()!=1{t.Fatal("changed")}})}
`

func runRepo(t *testing.T, files map[string]string) *demoRepo {
	t.Helper()
	// Preserve the compiler's warm cache when relocating the user cache.
	data, err := exec.Command("go", "env", "GOCACHE", "GOPATH").Output()
	if err != nil {
		t.Fatal(err)
	}
	cache, gopath, ok := strings.Cut(strings.TrimSpace(string(data)), "\n")
	if !ok {
		t.Fatal("missing Go cache paths")
	}
	t.Setenv("GOCACHE", strings.TrimSpace(cache))
	t.Setenv("GOPATH", strings.TrimSpace(gopath))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("LocalAppData", home)
	t.Setenv("GOWORK", "off")
	r := &demoRepo{t: t, dir: t.TempDir(), index: filepath.Join(t.TempDir(), "override.gz")}
	r.git("init", "-q", "-b", "main")
	r.git("config", "user.email", "test@example.com")
	r.git("config", "user.name", "Test")
	r.write(map[string]string{"go.mod": "module ex.test/m\n\ngo 1.27\n", "p.go": "package p\nfunc Value()int{return 1}\n", "p_test.go": runTestFile})
	r.write(files)
	r.commit()
	t.Chdir(r.dir)
	return r
}

func runJSON(t *testing.T, wantOK bool, args ...string) (runSummary, string) {
	t.Helper()
	var out, diag bytes.Buffer
	err := runCmd(t.Context(), append([]string{"-json"}, args...), &out, &diag)
	var s runSummary
	if e := json.Unmarshal(out.Bytes(), &s); e != nil || s.OK != wantOK || (err == nil) != wantOK || s.Failures == nil || s.OmittedPackages == nil {
		t.Fatalf("%q: %v, decode %v\n%s\n%s", args, err, e, out.String(), diag.String())
	}
	return s, diag.String()
}

func runIndexes(t *testing.T) []string {
	t.Helper()
	dir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "ggstaxx-testimpact", "*", "index.json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestRunLifecycle(t *testing.T) {
	r := runRepo(t, nil)
	s, d := runJSON(t, true)
	files := runIndexes(t)
	if s.IndexAction != "refreshed" || s.EffectiveMode != "impact" || s.Selected != 0 || s.Indexed != 1 || !s.Complete || len(files) != 1 || r.git("status", "--porcelain") != "" {
		t.Fatalf("%+v %v %s", s, files, d)
	}
	if len(filepath.Base(filepath.Dir(files[0]))) != 64 {
		t.Fatal(files)
	}
	for _, name := range []string{files[0], files[0] + ".lock", filepath.Dir(files[0])} {
		if fi, err := os.Stat(name); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm()&0077 != 0 {
			t.Fatalf("not private: %s %v %v", name, fi, err)
		}
	}
	r.write(map[string]string{"p.go": "package p\nfunc Value()int{return 2}\n"})
	s, d = runJSON(t, false, "-worktree")
	if s.IndexAction != "reused" || s.EffectiveMode != "impact" || s.Selected != 1 || s.Failed != 1 || len(s.Failures) == 0 || s.Error != "" {
		t.Fatalf("%+v %s", s, d)
	}
}

func TestRunIsolatedIndex(t *testing.T) {
	r := runRepo(t, map[string]string{"edit_test.go": `package p
import("testing";"os";"bytes")
func TestDuringCollection(t *testing.T){
 if testing.CoverMode()==""{return}
 if err:=os.WriteFile(os.Getenv("LIVE_SOURCE"),[]byte("package p\nfunc Value()int{return 2}\n"),0600);err!=nil{t.Fatal(err)}
 data,err:=os.ReadFile("p.go")
 if err!=nil||!bytes.Contains(data,[]byte("return 1")){t.Fatal("not isolated")}
}
`})
	t.Setenv("LIVE_SOURCE", filepath.Join(r.dir, "p.go"))
	s, d := runJSON(t, false)
	if s.IndexAction != "refreshed" || s.EffectiveMode != "impact" || s.Failed != 1 || strings.Count(r.git("worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatalf("%+v %s", s, d)
	}
	files := runIndexes(t)
	if len(files) != 1 {
		t.Fatal(files)
	}
	idx, err := indexfmt.ReadIndex(files[0])
	if err != nil || idx.BaseCommit != r.git("rev-parse", "HEAD") {
		t.Fatalf("%v %v", idx, err)
	}
}

func TestRunFailingHEAD(t *testing.T) {
	r := runRepo(t, map[string]string{"p.go": "package p\nfunc Value()int{return 3}"})
	s, d := runJSON(t, false)
	if s.EffectiveMode != "full" || s.IndexAction != "fallback" || s.Failed != 1 || len(runIndexes(t)) != 0 || strings.Count(r.git("worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatalf("%+v %s", s, d)
	}
}

func TestRunFallbacks(t *testing.T) {
	r := runRepo(t, nil)
	for _, arg := range []string{"-short", "-race", "-count=2"} {
		if arg == "-race" {
			cgo, _ := exec.Command("go", "env", "CGO_ENABLED").Output()
			if strings.TrimSpace(string(cgo)) != "1" {
				continue
			}
		}
		s, d := runJSON(t, true, arg, "-depth=0")
		if s.IndexAction != "skipped" || s.Preflight || s.Passed != 1 || !strings.Contains(d, "ignoring -depth") || !strings.Contains(d, "full") {
			t.Fatalf("%+v %s", s, d)
		}
	}
	t.Run("unsafe GOFLAGS", func(t *testing.T) {
		t.Setenv("GOFLAGS", "-pgo=off")
		s, d := runJSON(t, true)
		if s.IndexAction != "skipped" || s.Passed != 1 || !strings.Contains(d, "unsafe GOFLAGS") {
			t.Fatalf("%+v %s", s, d)
		}
	})
	s, d := runJSON(t, true, "-index", r.index)
	if _, err := os.Stat(r.index); !os.IsNotExist(err) {
		t.Fatal("override written without -refresh")
	}
	if _, err := os.Stat(r.index + ".lock"); !os.IsNotExist(err) || s.IndexAction != "fallback" || s.Passed != 1 {
		t.Fatalf("%+v %s", s, d)
	}
	r.write(map[string]string{"note": "untracked"})
	s, d = runJSON(t, true, "-depth=1")
	if s.IndexAction != "fallback" || s.Preflight || !strings.Contains(d, "dirty checkout") || s.Passed != 1 {
		t.Fatalf("%+v %s", s, d)
	}
	r.commit()
	s, d = runJSON(t, true, "-base", "HEAD^1")
	if s.IndexAction != "fallback" || s.Passed != 1 || len(runIndexes(t)) != 0 {
		t.Fatalf("%+v %s", s, d)
	}
	s, d = runJSON(t, true, "-index", r.index, "-refresh")
	if s.IndexAction != "refreshed" {
		t.Fatalf("%+v %s", s, d)
	}
	s, d = runJSON(t, true, "-index", r.index, "-base", "HEAD^1")
	if s.EffectiveMode != "full" || s.IndexAction != "fallback" {
		t.Fatalf("%+v %s", s, d)
	}
	for _, args := range [][]string{{"-depth=-2"}, {"-depth=1", "-mode=shadow"}, {"-head", "HEAD^1"}, {"-worktree", "-base", "HEAD"}, {"-config", "missing.yaml"}, {"-unknown"}} {
		s, _ := runJSON(t, false, args...)
		if s.Error == "" || s.Complete {
			t.Fatal(s)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out, diag bytes.Buffer
	if err := runCmd(ctx, []string{"-json"}, &out, &diag); !errors.Is(err, context.Canceled) || !json.Valid(out.Bytes()) {
		t.Fatalf("%v %s", err, out.String())
	}
}

func TestRunPreflight(t *testing.T) {
	r := runRepo(t, map[string]string{
		".github/testtools.yaml": "version: 1\ntests: {always_all: [always]}\n",
		"always/a_test.go":       "package always\nimport \"testing\"\nfunc TestAlways(t *testing.T){}",
		"leaf/l.go":              "package leaf\nconst X=1",
		"mid/m.go":               "package mid\nimport \"ex.test/m/leaf\"\nconst Y=leaf.X",
		"far/f_test.go":          "package far\nimport (\"ex.test/m/mid\"; \"testing\")\nfunc TestFar(t *testing.T){if mid.Y!=1{t.Fail()}}",
	})
	s, d := runJSON(t, true)
	if s.IndexAction != "refreshed" || s.Passed != 1 {
		t.Fatalf("%+v %s", s, d)
	}
	r.write(map[string]string{"leaf/l.go": "package leaf\nconst X=2", "new/n_test.go": "package fresh\nimport \"testing\"\nfunc TestNew(t *testing.T){}"})
	for _, tc := range []struct {
		args   []string
		passed int
	}{
		{[]string{"-depth=1"}, 2},
		{[]string{"-depth=1", "./far"}, 0},
		{[]string{"-depth=0", "-mode=spot", "-spot-percent=100"}, 3},
	} {
		s, d = runJSON(t, true, tc.args...)
		if !s.Preflight || s.Complete || s.OmittedCount != 1 || s.OmittedPackages[0].Package != "ex.test/m/far" || s.OmittedPackages[0].Reason == "" || !strings.Contains(d, "complete=false") || s.Passed != tc.passed {
			t.Fatalf("%+v %s", s, d)
		}
	}
}

func TestRunIgnoredEmbed(t *testing.T) {
	r := runRepo(t, map[string]string{".gitignore": "ignored.txt\n", "embed.go": "package p\nimport _ \"embed\"\n//go:embed ignored.txt\nvar data string\n"})
	r.write(map[string]string{"ignored.txt": "input"})
	s, d := runJSON(t, true)
	if s.IndexAction != "fallback" || s.Passed != 1 || len(runIndexes(t)) != 0 || !strings.Contains(d, "ignored.txt") {
		t.Fatalf("%+v %s", s, d)
	}
}

func TestRunFailedRefreshPreservesIndex(t *testing.T) {
	r := runRepo(t, nil)
	s, d := runJSON(t, true, "-index", r.index, "-refresh")
	if s.IndexAction != "refreshed" {
		t.Fatalf("%+v %s", s, d)
	}
	before, err := os.ReadFile(r.index)
	if err != nil {
		t.Fatal(err)
	}
	r.write(map[string]string{"p.go": "package p\nfunc Value()int{return 3}"})
	r.commit()
	s, d = runJSON(t, false, "-index", r.index, "-refresh", "-tags", "changed")
	after, err := os.ReadFile(r.index)
	if err != nil || !bytes.Equal(before, after) || s.IndexAction != "fallback" || s.Failed != 1 {
		t.Fatalf("%+v %s %v", s, d, err)
	}
}

func TestRunTestMainOnly(t *testing.T) {
	r := runRepo(t, map[string]string{"p_test.go": `package p
import("os";"slices";"testing")
func TestMain(m *testing.M){
 if slices.Contains(os.Args,"-test.list"){os.Exit(0)}
 m.Run()
 os.Exit(1)
}
`})
	if err := runIndexCmd(t.Context(), []string{"-out", r.index}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"-index", r.index}} {
		s, d := runJSON(t, false, args...)
		if s.EffectiveMode != "full" || s.IndexAction != "fallback" || !strings.Contains(s.FallbackReason, "reported no tests") || len(s.Failures) == 0 {
			t.Fatalf("%+v %s", s, d)
		}
	}
}

func wrapGoList(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell wrapper")
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nset -eu\n"+script+"\nexec \"$REAL_GO\" \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GO", goPath)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunDriftAfterDiscovery(t *testing.T) {
	runRepo(t, nil)
	// The runner checks linked inputs after its first snapshot and before the second.
	wrapGoList(t, `if [ "$1 $2 ${3:-}" = "list -test -deps" ]; then
 mkdir -p late
 printf 'package late\nimport "testing"\nfunc TestLate(t *testing.T){t.Fail()}\n' > late/late_test.go
fi`)
	s, d := runJSON(t, false, "-depth=0", "-verdict-cache")
	if s.EffectiveMode != "full" || !strings.Contains(s.FallbackReason, "working tree changed") || s.Preflight || s.Passed != 1 || s.Failed != 1 || s.Cached != 0 {
		t.Fatalf("%+v %s", s, d)
	}
}

func TestRunIndexMatchesInput(t *testing.T) {
	for _, rule := range []string{"files: {global: [state.gz]}", "deps: {assets: [{match: [state.gz], packages: [ex.test/m]}]}"} {
		t.Run(rule, func(t *testing.T) {
			runRepo(t, map[string]string{".github/testtools.yaml": "version: 1\n" + rule + "\n"})
			s, d := runJSON(t, true, "-index", "state.gz", "-refresh")
			if _, err := os.Stat("state.gz"); !os.IsNotExist(err) || s.EffectiveMode != "full" || s.Passed != 1 || !strings.Contains(s.FallbackReason, "configured input") {
				t.Fatalf("%+v %v %s", s, err, d)
			}
		})
	}
}

func TestRunIgnoredDuringCollection(t *testing.T) {
	for _, rule := range []string{"files: {global: [seed.dat]}", "deps: {assets: [{match: [seed.dat], packages: [ex.test/m]}]}"} {
		t.Run(rule, func(t *testing.T) {
			r := runRepo(t, map[string]string{".github/testtools.yaml": "version: 1\n" + rule + "\n", ".gitignore": "seed.dat\n", "p_test.go": `package p
import("testing";"os")
func TestSeed(t *testing.T){
 if testing.CoverMode()!=""{if err:=os.WriteFile(os.Getenv("LIVE_SEED"),nil,0600);err!=nil{t.Fatal(err)};return}
 if _,err:=os.Stat("seed.dat");err==nil{t.Fail()}
}
`})
			t.Setenv("LIVE_SEED", filepath.Join(r.dir, "seed.dat"))
			s, d := runJSON(t, false)
			if s.IndexAction != "refreshed" || s.EffectiveMode != "full" || s.Failed != 1 || !strings.Contains(s.FallbackReason, "seed.dat") {
				t.Fatalf("%+v %s", s, d)
			}
		})
	}
}

func TestRunIgnoredGlobal(t *testing.T) {
	r := runRepo(t, map[string]string{".github/testtools.yaml": "version: 1\nfiles: {global: ['*seed.dat']}\n", ".gitignore": "*seed.dat\n"})
	for _, name := range []string{"seed.dat", " seed.dat"} {
		r.write(map[string]string{name: "input"})
		s, d := runJSON(t, true)
		if s.IndexAction != "fallback" || s.Passed != 1 || !strings.Contains(s.FallbackReason, `"`+name+`"`) {
			t.Fatalf("%+v %s", s, d)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunRefreshLock(t *testing.T) {
	r := runRepo(t, nil)
	target := func(home string) string {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", home)
		lock, err := refreshLockTarget(t.Context(), r.git("rev-parse", "--show-toplevel"), "state.gz")
		if err != nil {
			t.Fatal(err)
		}
		return lock
	}
	a, b := target(t.TempDir()), target(filepath.Join(r.dir, "cache"))
	if a != b || filepath.Dir(a) != filepath.Join(r.git("rev-parse", "--absolute-git-dir"), "ggstaxx-locks") {
		t.Fatal(a, b)
	}
	s, d := runJSON(t, true, "-index", "state.gz", "-refresh")
	if _, err := os.Stat(a + ".lock"); err != nil || s.IndexAction != "refreshed" {
		t.Fatalf("%+v %s %v", s, d, err)
	}
	if _, err := os.Stat(filepath.Join(r.dir, "cache", "ggstaxx-testimpact")); !os.IsNotExist(err) {
		t.Fatalf("refresh created in-repo index cache dir: %v", err)
	}
	if status := r.git("status", "--porcelain"); !strings.Contains(status, "?? state.gz") || strings.Contains(status, ".lock") {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestRunFailureNameRedaction(t *testing.T) {
	runRepo(t, map[string]string{"p_test.go": `package p
import("os";"testing")
func TestP(t *testing.T){t.Run(os.Getenv("GOFLAGS"),func(t *testing.T){t.Fail()})}
`})
	t.Setenv("GOFLAGS", "-tags=privateTag")
	s, _ := runJSON(t, false, "-short")
	data, err := json.Marshal(s)
	if err != nil || bytes.Contains(data, []byte("privateTag")) || !bytes.Contains(data, []byte("TestP/[REDACTED_GOFLAGS]")) {
		t.Fatalf("%s %v", data, err)
	}
}

func TestRunGoDiagnostics(t *testing.T) {
	runRepo(t, nil)
	wrapGoList(t, `if [ "$1" = list ]; then echo "marker $*" >&2; fi`)
	process, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer process.Close()
	saved := os.Stderr
	os.Stderr = process
	defer func() { os.Stderr = saved }()
	s, d := runJSON(t, true)
	if data, err := os.ReadFile(process.Name()); err != nil || len(data) > 0 {
		t.Fatalf("unexpected process stderr %q: %v", data, err)
	}
	for _, marker := range []string{"list -json=ImportPath,Dir", "list -test -json=", "list -deps -test", "list -test -deps"} {
		if s.EffectiveMode != "impact" || !strings.Contains(d, "marker "+marker) {
			t.Fatalf("missing %q: %+v %s", marker, s, d)
		}
	}
}

func TestRunJSONParseError(t *testing.T) {
	for _, flag := range []string{"-json=1", "--json=T", "-json=True", "--json"} {
		var out, diag bytes.Buffer
		var s runSummary
		if err := runCmd(t.Context(), []string{flag, "-unknown"}, &out, &diag); err == nil || json.Unmarshal(out.Bytes(), &s) != nil || s.Error == "" || s.OK {
			t.Fatalf("%s: %s %s", flag, out.String(), diag.String())
		}
	}
}
