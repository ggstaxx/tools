package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTake(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	take := func(exclude ...string) string {
		t.Helper()
		s, err := Take(context.Background(), dir, exclude)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		cmd := exec.Command("git", "ls-tree", "-r", "--name-only", s.Tree)
		cmd.Dir, cmd.Env = dir, s.Env
		if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(out), "out/") {
			t.Fatalf("ls-tree: %v\n%s", err, out)
		}
		return s.Tree
	}

	git("init", "-q")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "Test")
	write(".gitignore", "out/\n")
	write("a.txt", "1\n")
	write("tracked.json", "{}\n")
	git("add", ".")
	git("commit", "-q", "-m", "one")
	committed := git("rev-parse", "HEAD^{tree}")

	if got := take(); got != committed {
		t.Fatalf("clean tree = %s, want the committed tree %s", got, committed)
	}
	// Excluded files count for nothing: ignored, untracked, tracked, missing.
	write("out/index.gz", "x")
	write("plan.json", "x")
	write("tracked.json", "edited\n")
	if got := take("out/index.gz", "plan.json", "tracked.json", "missing.json"); got != committed {
		t.Fatalf("excluded files changed the tree: %s", got)
	}
	if take() == committed {
		t.Fatal("untracked and edited files did not change the tree")
	}
	// Same size right after a commit, the case a stale stat cache would miss.
	write("a.txt", "2\n")
	if take("plan.json", "tracked.json") == committed {
		t.Fatal("edit not noticed")
	}
	if staged := git("diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("Take staged files: %s", staged)
	}
}
