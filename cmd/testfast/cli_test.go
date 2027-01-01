package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/planfmt"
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

func TestSubtestProbeCLI(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "testfast.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"go.mod": "module example.org/probe\n\ngo 1.25\n", "probe_test.go": `package probe
import ("os";"testing";"time")
func TestTree(t *testing.T){
 mode:=os.Getenv("PROBE_MODE")
 for _,a:=range []string{"a","b"}{
  t.Run(a,func(t *testing.T){
   for _,b:=range []string{"c","d"}{
    if mode=="missing" && a=="a" && b=="c"{continue}
    t.Run(b,func(t *testing.T){
     wanted:=a=="a" && b=="c" || a=="b" && b=="d"
     if mode=="seed" && wanted {t.Fail()}
     if mode=="retry" && a=="a" && b=="c" {
      if _,err:=os.Stat("marker");err!=nil {if err:=os.WriteFile("marker",nil,0600);err!=nil{t.Fatal(err)};t.Fail()}
     }
     if mode!="seed" && mode!="full" && !wanted {t.Fatal("cross-product")}
     time.Sleep(20*time.Millisecond)
    })
   }
  })
 }
 for i:=0;i<2;i++ {
  t.Run("한 글+|[]",func(t *testing.T){if mode=="seed" && i==1{t.Fail()}})
 }
}
func TestLegacy(t *testing.T){if os.Getenv("PROBE_MODE")=="seed"{t.Fail()}}
`})
	events := filepath.Join(dir, "events")
	cache := filepath.Join(dir, "times")
	run := func(mode string, code int, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"-cache", cache, "-events", events, "-slowest=1"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PROBE_MODE="+mode)
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
			t.Fatal(mode, args, err, string(out))
		}
		return string(out)
	}
	run("", 2, "-subtests")
	run("", 2, "-subtests", "-failed", "-run=")
	if out := run("seed", 1); !strings.Contains(out, "Slowest subtests:") {
		t.Fatal(out)
	}
	before, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	out := run("retry", 0, "-failed", "-subtests", "-retry=1", "-no-split=.")
	if !strings.Contains(out, "NOT cleared") || !strings.Contains(out, "testfast -failed") || !strings.Contains(out, "FLAKY") {
		t.Fatal(out)
	}
	evs, m, err := planfmt.ReadEventsAndManifest(events)
	if err != nil || m == nil || m.Completed || !m.Filtered {
		t.Fatal(err, m)
	}
	want := map[string]bool{"TestLegacy": true, "TestTree": true, "TestTree/a": true, "TestTree/b": true, "TestTree/a/c": true, "TestTree/b/d": true, "TestTree/한_글+|[]#01": true}
	for _, ev := range evs {
		if !ev.Partial || !want[ev.Test] {
			t.Fatal(ev)
		}
		delete(want, ev.Test)
	}
	if len(want) > 0 {
		t.Fatal(want)
	}
	if out := run("missing", 1, "-failed", "-subtests"); !strings.Contains(out, "unverified: targeted subtest not executed: TestTree/a/c") {
		t.Fatal(out)
	}
	if after, err := os.ReadFile(cache); err != nil || string(after) != string(before) {
		t.Fatal("probe changed timings", err)
	}
	run("full", 0, "-failed")
	evs, _, err = planfmt.ReadEventsAndManifest(events)
	if err != nil || len(evs) != 10 {
		t.Fatal(err, evs)
	}
	if out := run("full", 0, "-failed"); !strings.Contains(out, "no recorded failures") {
		t.Fatal(out)
	}
}
