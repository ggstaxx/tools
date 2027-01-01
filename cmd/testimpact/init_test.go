package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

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
	if runtime.GOOS != "windows" {
		if err := os.Link(path, filepath.Join(dir, "hard")); err == nil && write("hard", true) == nil {
			t.Fatal("accepted hard link")
		}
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
