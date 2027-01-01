package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestCLIExitAndVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "testfast.exe")
	if out, err := exec.Command("go", "build", "-ldflags", "-X main.version=fixture", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	for arg, code := range map[string]int{"-version": 0, "-verdict-check=bad": 2, "-failed=true": 1} {
		args := []string{arg}
		if code == 1 {
			args = append(args, "-no-cache")
		}
		cmd := exec.Command(bin, args...)
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code || code == 0 && string(out) != "testfast fixture\n" {
			t.Fatal(arg, err, string(out))
		}
	}
}
func commitFixture(t *testing.T, dir string) string {
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "baseline")
	return gitIn(t, dir, "rev-parse", "HEAD")
}
