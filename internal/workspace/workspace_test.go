package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func put(t *testing.T, dir, name, src string) {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverAndRebase(t *testing.T) {
	ctx := t.Context()
	fixture := func() string {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		put(t, root, "go.work", "go 1.25\nuse (\n ./members/x\n .\n)\n")
		put(t, root, "go.mod", "module ex.test/root\ngo 1.25\n")
		put(t, root, "members/x/go.mod", "module ex.test/root/sub\ngo 1.25\nreplace ex.test/local => ../../local\n")
		put(t, root, "local/go.mod", "module ex.test/local\n")
		return root
	}
	head, base := fixture(), fixture()
	t.Setenv("GOWORK", filepath.Join(head, "go.work"))
	w, err := Discover(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	b, err := w.Rebase(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if !slices.Equal(w.Modules, []Module{{"ex.test/root", "."}, {"ex.test/root/sub", "members/x"}}) || w.Key() != b.Key() {
		t.Fatalf("unexpected manifest: %+v", w)
	}
	if got := w.Patterns([]string{"./...", "./members/...", "./members/x/..."}); !slices.Equal(got, []string{"./...", "./members/...", "./members/x/..."}) {
		t.Fatalf("directory patterns: %v", got)
	}
	if got := w.Patterns([]string{"ex.test/root/..."}); !slices.Equal(got, []string{"./...", "./members/x/..."}) {
		t.Fatalf("import prefix: %v", got)
	}
	if !slices.Contains(w.TestEnv(), "GOWORK="+filepath.Join(head, "go.work")) || slices.ContainsFunc(b.TestEnv(), func(v string) bool { return strings.HasPrefix(v, "GOWORK=") }) {
		t.Fatal("test binaries should only inherit an absolute GOWORK in the original checkout")
	}
	if w.CoverPkg() != "ex.test/root/...,ex.test/root/sub/..." {
		t.Fatal(w.CoverPkg())
	}
	for _, pair := range [][2]string{{"members/x/a", "ex.test/root/sub/a"}, {"members/xyz", "ex.test/root/members/xyz"}, {"subtle", "ex.test/root/subtle"}, {".", "ex.test/root"}} {
		if w.Dir(pair[1]) != pair[0] || w.Import(pair[0]) != pair[1] {
			t.Fatalf("round trip %q", pair)
		}
	}
	if _, ok := w.ModuleForImport("ex.test/rooted"); ok {
		t.Fatal("missing segment boundary")
	}
	for _, scope := range []*Workspace{w, b, nil} {
		want := "off"
		if scope != nil {
			want = filepath.Join(scope.Root, "go.work")
		}
		got := scope.Env([]string{"GOWORK=stale", "OTHER=keep", "gowork=bad"})
		if !slices.Equal(got, []string{"OTHER=keep", "GOWORK=" + want}) {
			t.Fatal(got)
		}
	}
	put(t, base, "members/x/go.mod", "module ex.test/changed\n")
	if _, err := w.Rebase(ctx, base); err == nil {
		t.Fatal("accepted changed membership")
	}
}

func TestRejectWorkspaceEscapes(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	put(t, root, "../outside/go.mod", "module ex.test/out\n")
	put(t, root, "../go.work", "go 1.25\nuse ./repo/a\n")
	put(t, root, "a/go.mod", "module ex.test/a\n")
	put(t, root, "b/go.mod", "module ex.test/a\n")
	t.Setenv("GOWORK", "")
	reject := func() {
		t.Helper()
		w, err := Discover(t.Context(), root)
		if err == nil {
			w.Close()
			t.Fatalf("accepted %+v", w)
		}
	}
	reject()
	const valid = "go 1.25\nuse ./a\n"
	for _, s := range []string{"go 1.25\n", valid + "use ../outside\n", valid + "use ./missing\n", valid + "use ./a\n", valid + "use ./b\n", valid + "replace x.org/y => ../outside\n", valid + "replace x.org/y => ./missing\n", "go 1.25\nuse " + filepath.ToSlash(filepath.Join(root, "a")) + "\n"} {
		put(t, root, "go.work", s)
		reject()
	}
	put(t, root, "go.work", valid)
	for _, s := range []string{"../../outside", "../missing"} {
		put(t, root, "a/go.mod", "module ex.test/a\nreplace x.org/y => "+s+"\n")
		reject()
	}
	put(t, root, "a/go.mod", "module ex.test/a\n")
	t.Setenv("GOWORK", "off")
	if _, err := Discover(t.Context(), root); !errors.Is(err, ErrOff) {
		t.Fatal(err)
	}
	t.Setenv("GOWORK", filepath.Join(root, "..", "go.work"))
	reject()
	t.Setenv("GOWORK", "")
	if err := os.Symlink("../outside", filepath.Join(root, "escape")); err == nil {
		put(t, root, "go.work", valid+"use ./escape\n")
		reject()
		put(t, root, "go.work", valid+"replace x.org/y => ./escape\n")
		reject()
		if err = os.Remove(filepath.Join(root, "go.work")); err != nil {
			t.Fatal(err)
		}
		if err = os.Symlink("../go.work", filepath.Join(root, "go.work")); err != nil {
			t.Fatal(err)
		}
		reject()
	}
}

func TestWorkspaceValidation(t *testing.T) {
	m := Module{"ex.test/m", "m"}
	for _, mods := range [][]Module{nil, {m, m}, {m, {"ex.test/n", "m"}}, {m, {"ex.test/a", "z"}}, {{"ex.test/m", "../x"}}, {{"ex.test/m", "C:/x"}}} {
		if Validate(Multi, "go.work", mods, 1, 3) == nil {
			t.Errorf("accepted %v", mods)
		}
	}
}
