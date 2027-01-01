package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
)

func TestInitConfig(t *testing.T) {
	r := &demoRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	const path = ".github/testtools.yaml"
	r.write(map[string]string{
		path:                              "invalid: [",
		".github/workflows/test.yaml":     "name: test",
		".github/actions/test/action.yml": "name: test",
		"sub/go.mod":                      "module ex.test/m\n\ngo 1.25\n",
		"sub/p.go":                        "package p\n",
		"sub/e2e/api/tagged_test.go": `//go:build integration

package api
import("os";"os/exec";"testing")
func TestAPI(t *testing.T){
 _=os.Setenv("X","1")
 _,_=os.ReadFile("../../../data/[a]*?.txt")
 _=exec.Command("tool")
}`,
	})
	t.Chdir(filepath.Join(r.dir, "sub"))
	run := func(fail bool, args ...string) string {
		t.Helper()
		var out, diag strings.Builder
		err := initConfig(t.Context(), args, &out, &diag)
		if (err != nil) != fail {
			t.Fatalf("args %v: %v %s", args, err, &diag)
		}
		return out.String()
	}
	read := func() string {
		data, err := os.ReadFile(filepath.Join(r.dir, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := run(false); strings.Contains(got, "e2e") || strings.Contains(got, "assets:") {
		t.Fatal(got)
	}
	data := run(false, "-tags", "integration")
	if read() != "invalid: [" {
		t.Fatal("dry run changed config")
	}
	cfg, err := config.DecodeBytes([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	known := []string{"ex.test/m", "ex.test/m/e2e/api"}
	if issues := cfg.ValidateAgainstPackages("ex.test/m", known); len(issues) != 0 {
		t.Fatal(issues)
	}
	got, _ := cfg.MatchAssetConsumers("data/[a]*?.txt", "ex.test/m", known)
	if !slices.Equal(got, known[1:]) || !slices.Equal(cfg.Tests.AlwaysAll, []string{"e2e/..."}) || !slices.Equal(cfg.Tests.NoSplit, []string{"e2e/api"}) || !slices.Equal(cfg.Files.Global, []string{".github/actions/**", ".github/workflows/**"}) {
		t.Fatal(data)
	}
	if len(cfg.Files.Ignore) != 0 || len(cfg.Deps.Binaries) != 0 || !strings.Contains(data, `# ignore: ["docs/**", "**/*.md"]`) || !strings.Contains(data, "# Review exec") {
		t.Fatal(data)
	}
	run(true, "-write")
	if read() != "invalid: [" {
		t.Fatal("clobbered config")
	}
	if run(false, "-write", "-force", "-tags", "integration") != "" || read() != data || run(false, "-tags", "integration") != data {
		t.Fatal("generation not idempotent")
	}
}

func TestWriteStarter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out", "config.yaml")
	write := func(name string, force bool) error { return writeStarter(dir, name, []byte("version: 1\n"), force) }
	if err := write(path, false); err != nil {
		t.Fatal(err)
	}
	if err := write(path, false); err == nil {
		t.Fatal("clobbered existing file")
	}
	for _, name := range []string{"../other", "out", "nested/" + strings.Repeat("a", 300)} {
		if err := write(name, true); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected disk changes: %v %v", entries, err)
	}
	if err := os.Link(path, filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	if err := write("hard", true); err == nil || !strings.Contains(err.Error(), "hard-linked") {
		t.Fatalf("expected hard link refusal, got %v", err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "alias")); err == nil {
		for _, force := range []bool{true, false} {
			if err := write("alias", force); err == nil {
				t.Fatal("accepted symlink")
			}
		}
		if err := os.Symlink(filepath.Dir(path), filepath.Join(dir, "linked")); err != nil {
			t.Fatal(err)
		}
		if err := write("linked/other", true); err == nil {
			t.Fatal("followed symlink directory")
		}
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected disk changes: %v %v", entries, err)
	}
}

func TestInitRejectsModuleEdits(t *testing.T) {
	r := &demoRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	const mod = "module ex.test/m\n\ngo 1.25\n\nreplace ex.test/dep => ./dep\n"
	r.write(map[string]string{
		"go.mod":                 mod,
		"m.go":                   "package m\nimport _ \"ex.test/dep\"\n",
		"dep/go.mod":             "module ex.test/dep\n\ngo 1.25\n",
		"dep/dep.go":             "package dep\n",
		".github/testtools.yaml": "existing",
	})
	t.Chdir(r.dir)
	t.Setenv("GOFLAGS", "-mod=mod")
	for _, args := range [][]string{nil, {"-write"}} {
		err := initConfig(t.Context(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "GOFLAGS") {
			t.Fatalf("args %v: expected refusal, got %v", args, err)
		}
		for path, want := range map[string]string{"go.mod": mod, ".github/testtools.yaml": "existing"} {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Fatalf("args %v changed %s: %q, %v", args, path, got, err)
			}
		}
	}
}

func TestStarterSuggestions(t *testing.T) {
	graph := buildPkgGraph("e2e", []pkgGraphNode{{ImportPath: "e2e/e2e/api"}, {ImportPath: "e2e/unit"}})
	const path = "a\x7fb"
	data, err := suggestions(graph, []capability.AuditFinding{{Kind: "file_read", Package: "e2e/unit", Path: path}}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(string(data), '\x7f') {
		t.Fatalf("raw DEL in %q", data)
	}
	cfg, err := config.DecodeBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := cfg.MatchAssetConsumers(path, graph.modPath, graph.knownPackages())
	if !slices.Equal(got, []string{"e2e/unit"}) {
		t.Errorf("asset consumers %v in %s", got, data)
	}
	if !cfg.IsAlwaysAllPackage("e2e/e2e/api", graph.modPath) || cfg.IsAlwaysAllPackage("e2e/unit", graph.modPath) {
		t.Errorf("incorrect always_all selection in %s", data)
	}
}

func TestWriteStarterNestedSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "out", "real"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "out", "alias")); err != nil {
		t.Skip(err)
	}
	for _, force := range []bool{false, true} {
		if err := writeStarter(dir, "out/alias/sub/config.yaml", []byte("data"), force); err == nil {
			t.Fatal("accepted nested relative directory symlink")
		}
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "out", "real")); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected disk changes: %v %v", entries, err)
	}
}

func TestPublishStarterPinnedDirectory(t *testing.T) {
	dir := t.TempDir()
	path, moved := filepath.Join(dir, "out"), filepath.Join(dir, "moved")
	if err := os.Mkdir(path, 0755); err != nil {
		t.Fatal(err)
	}
	parent, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err := os.Rename(path, moved); err != nil {
		t.Skipf("cannot move open directory: %v", err)
	}
	if err := os.Mkdir(path, 0755); err != nil {
		t.Fatal(err)
	}
	var prev os.FileInfo
	for i, content := range []string{"create", "replace"} {
		if err := publishStarter(parent, "config.yaml", []byte(content), i > 0); err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(moved, "config.yaml")
		if got, err := os.ReadFile(config); err != nil || string(got) != content {
			t.Fatalf("got %q, %v", got, err)
		}
		info, err := parent.Stat("config.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if prev != nil && os.SameFile(prev, info) {
			t.Fatal("updated in place")
		}
		prev = info
		for dir, want := range map[string]int{path: 0, moved: 1} {
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != want {
				t.Fatalf("unexpected entries in %s: %v %v", dir, entries, err)
			}
		}
	}
}
