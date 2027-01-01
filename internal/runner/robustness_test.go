package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/worktree"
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

// TestRetryNeverHidesUnfinishedTests crashes a process after some tests failed
// and checks that a retry still accounts for the tests that never reported.
func TestRetryNeverHidesUnfinishedTests(t *testing.T) {
	dir := t.TempDir()
	marks := t.TempDir()
	once := fmt.Sprintf("func first(name string) bool {\n\tp := %q + \"/\" + name\n\tif _, err := os.Stat(p); err == nil {\n\t\treturn false\n\t}\n\treturn os.WriteFile(p, nil, 0o644) == nil\n}\n", marks)
	const flakyA = "func TestA(t *testing.T) {\n\tif first(pkgName + \"a\") {\n\t\tt.Fatal(\"flaky\")\n\t}\n}\n"
	src := func(pkg, imports, tests string) string {
		return "package " + pkg + "\n\nimport (\n\t\"os\"\n\t\"testing\"\n" + imports + ")\n\nconst pkgName = \"" + pkg + "\"\n\n" + once + "\n" + flakyA + "\n" + tests
	}
	writeFiles(t, dir, map[string]string{
		"go.mod":           "module ex.test/retry\n\ngo 1.25\n",
		"hidden/h_test.go": src("hidden", "", "func TestB(t *testing.T) {\n\tif first(pkgName + \"b\") {\n\t\tpanic(\"flaky\")\n\t}\n}\n\nfunc TestC(t *testing.T) { t.Fatal(\"always\") }\n"),
		"hang/h_test.go":   src("hang", "\t\"time\"\n", "func TestHang(t *testing.T) { time.Sleep(time.Hour) }\n"),
		"exits/e_test.go":  src("exits", "", "func TestB(t *testing.T) {\n\tif first(pkgName + \"b\") {\n\t\tos.Exit(3)\n\t}\n}\n\nfunc TestC(t *testing.T) {}\n"),
	})
	t.Chdir(dir)
	evPath := filepath.Join(t.TempDir(), "events.jsonl")
	ok, err := run(context.Background(), Options{
		Jobs: 3, BuildJobs: 3, Part: time.Minute, Count: 1, Timeout: 2 * time.Second,
		NoCache: true, NoConfig: true, Retry: 1, EventsPath: evPath,
	}, []string{"./..."})
	if err != nil || ok {
		t.Fatalf("run: ok=%v err=%v, want a failure", ok, err)
	}
	events, err := planfmt.ReadEventsJSONL(evPath)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, ev := range events {
		if ev.Test != "" {
			pkg := strings.TrimPrefix(ev.Package, "ex.test/retry/")
			got[pkg] = append(got[pkg], ev.Test+"="+ev.Status)
		}
	}
	for pkg, want := range map[string][]string{
		"hidden": {"TestC=fail"},
		"hang":   {"TestHang=fail"},
		"exits":  {"TestA=flaky", "TestB=flaky", "TestC=pass"},
	} {
		slices.Sort(got[pkg])
		for _, w := range want {
			if !slices.Contains(got[pkg], w) {
				t.Errorf("%s: missing %s in %v", pkg, w, got[pkg])
			}
		}
	}
	if len(got["exits"]) != 3 {
		t.Errorf("exits: want exactly one final result per test, got %v", got["exits"])
	}
}

func TestUnsettledTestsCountsEveryRun(t *testing.T) {
	t.Parallel()
	ev := func(name, status string) planfmt.TestEvent {
		return planfmt.TestEvent{Test: name, Parent: name, Status: status}
	}
	events := []planfmt.TestEvent{ev("TestA", "pass"), ev("TestB", "pass"), ev("TestC", "skip"), ev("TestA", "pass"), ev("TestC", "skip"), ev("TestD", "fail"), ev("TestD", "pass")}
	if got := unsettledTests([]string{"TestA", "TestB", "TestC", "TestD", "TestE"}, events, 2); !slices.Equal(got, []string{"TestB", "TestD", "TestE"}) {
		t.Fatalf("got %v", got)
	}
}

func TestPlanCheckoutMismatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "config", "user.email", "test@example.com")
	gitIn(t, dir, "config", "user.name", "Test")
	writeFiles(t, dir, map[string]string{"a.txt": "1\n", ".gitignore": "ignored\n"})
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "one")
	head := gitIn(t, dir, "rev-parse", "HEAD")
	ctx := context.Background()

	check := func(name string, plan planfmt.Plan, want string) {
		t.Helper()
		_, got := (Options{}).checkoutIdentity(ctx, dir, &plan)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
	check("same commit", planfmt.Plan{Mode: "impact", HeadCommit: head}, "")
	check("unknown commit", planfmt.Plan{Mode: "impact"}, "missing head commit")
	check("spot", planfmt.Plan{Mode: "spot"}, "missing head commit")
	check("full", planfmt.Plan{Mode: "full"}, "")
	check("other commit", planfmt.Plan{Mode: "impact", HeadCommit: strings.Repeat("a", 40)}, "planned for commit")

	writeFiles(t, dir, map[string]string{"a.txt": "2\n", "new.txt": "n\n"})
	snap, err := worktree.Take(ctx, dir, []string{"plan.json"})
	if err != nil {
		t.Fatal(err)
	}
	snap.Close()
	plan := planfmt.Plan{Mode: "impact", HeadCommit: head, WorktreeTree: snap.Tree, WorktreeExclude: []string{"plan.json"}}
	writeFiles(t, dir, map[string]string{"plan.json": "{\"schema_version\":4,\"mode\":\"full\"}", "ignored": "x"})
	check("legacy exclusion", plan, "unrecognized tool artifact")
	writeFiles(t, dir, map[string]string{"plan.json": fmt.Sprintf(`{"schema_version":%d,"scope":"single","symbol_key_version":2,"mode":"full"}`, planfmt.SchemaVersion)})
	check("same worktree", plan, "")
	invalid := plan
	invalid.WorktreeExclude = []string{"a.txt"}
	check("tracked exclusion", invalid, "tracked tool path")
	writeFiles(t, dir, map[string]string{"new.txt": "m\n"})
	check("edited worktree", plan, "working tree changed")
	if status := gitIn(t, dir, "diff", "--cached", "--name-only"); status != "" {
		t.Errorf("snapshot staged files: %s", status)
	}
}

func TestAnnotationFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"pkg/a_test.go": "package pkg\n"})
	pkgDir := filepath.Join(root, "pkg")
	for file, want := range map[string]string{"a_test.go": "pkg/a_test.go", "helper_elsewhere.go": "", "": ""} {
		if got := annotationFile(root, pkgDir, file); got != want {
			t.Errorf("annotationFile(%q) = %q, want %q", file, got, want)
		}
	}
}

func TestAttemptProvenance(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module ex.test/provenance\n\ngo 1.25\n",
		"p_test.go": `package p
import ("os";"testing")
func first(name string)bool{
 if _,err:=os.Stat(name);err==nil{return false}
 return os.WriteFile(name,nil,0600)==nil
}
func TestImpacted(t *testing.T){}
func TestSpotA(t *testing.T){if first("a"){panic("first")}}
func TestSpotB(t *testing.T){}
func TestSpotRetry(t *testing.T){if first("retry"){t.Fatal("first")};os.Exit(0)}
func TestOrdinary(t *testing.T){if first("ordinary"){os.Exit(0)}}
`})
	p := &pkg{Dir: dir, ImportPath: "ex.test/provenance", bin: filepath.Join(dir, "p.test"), spotSet: map[string]bool{"TestSpotA": true, "TestSpotB": true, "TestSpotRetry": true}}
	o := Options{Jobs: 1, Count: 1, Retry: 1, Timeout: time.Minute}
	if err := p.build(t.Context(), o, false); err != nil {
		t.Fatal(err)
	}
	grouped := part{pkg: p, tests: []string{"TestSpotA", "TestSpotB"}, spot: true}
	_, events, _, flaky, err := executePartWithRetry(t.Context(), grouped, o)
	if err != nil || !slices.ContainsFunc(events, func(e planfmt.TestEvent) bool {
		return e.Test == "TestSpotB" && e.Status == "pass" && !e.Contradiction && !e.FirstAttemptFailed
	}) || slices.Contains(flaky, FlakyRecord{Package: p.ImportPath, Test: "TestSpotB"}) {
		t.Fatal(events, flaky, err)
	}
	mixed := part{pkg: p, tests: []string{"TestImpacted", "TestSpotRetry"}}
	_, events, _, _, err = executePartWithRetry(t.Context(), mixed, o)
	if err == nil || !slices.ContainsFunc(events, func(e planfmt.TestEvent) bool {
		return e.Test == "TestSpotRetry" && e.Status == "no_event" && e.Contradiction
	}) {
		t.Fatal(events, err)
	}
	ordinary := part{pkg: p, tests: []string{"TestOrdinary"}}
	obs, events, _, _, err := executePartWithRetry(t.Context(), ordinary, o)
	if err != nil || !obs.samples["TestOrdinary"].OnlyIfSlower || slices.ContainsFunc(events, func(e planfmt.TestEvent) bool { return e.Contradiction }) {
		t.Fatal(obs, events, err)
	}
}

func TestNoSplitOversize(t *testing.T) {
	names := []string{"TestA" + strings.Repeat("x", planfmt.MaxRunArgBytes/2), "TestB" + strings.Repeat("x", planfmt.MaxRunArgBytes/2)}
	p := &pkg{tests: names, discovered: slices.Concat(names, []string{"TestOther"}), filtered: true}
	p.restricted = true
	for _, o := range []Options{{Run: "Test"}, {Failed: true}, {}} {
		if p.prepareSingle(o) == nil {
			t.Fatal("silently widened selection")
		}
	}
	p.restricted = false
	if err := p.prepareSingle(Options{Run: "Test"}); err != nil || p.original != "Test" {
		t.Fatal(err)
	}
}

func TestPlanRechecksEmbeds(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "config", "user.email", "test@example.com")
	gitIn(t, dir, "config", "user.name", "Test")
	writeFiles(t, dir, map[string]string{
		"go.mod": "module ex.test/m\n\ngo 1.27\n", ".gitignore": "p/data/ignored.txt\n",
		"p/data/a.txt": "a", "p/data/a.json": "{}",
		"p/x_test.go": "package p_test\nimport (\"testing\";\"embed\")\n//go:embed data/*.txt data/*.json\nvar data embed.FS\nfunc TestX(t *testing.T){}\n",
	})
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-qm", "base")
	ctx := t.Context()
	o := Options{Count: 1}
	o.identity.GOOS = "test"
	cfg := config.Default()
	p := &planfmt.Plan{Scope: "single", SymbolKeyVersion: 2, Mode: "impact", HeadCommit: gitIn(t, dir, "rev-parse", "HEAD"), ModulePath: "ex.test/m", ConfigDigest: cfg.PlanDigest("ex.test/m"), BuildIdentityDigest: o.identity.Digest()}
	check := func(want string) {
		t.Helper()
		reason := o.planMismatch(ctx, dir, dir, p.ModulePath, cfg, p)
		if (reason == "") != (want == "") || !strings.Contains(reason, want) {
			t.Fatalf("want %q got %q", want, reason)
		}
	}
	check("")
	writeFiles(t, dir, map[string]string{"p/data/ignored.txt": "bad"})
	check("ignored.txt")
	if err := os.Remove(filepath.Join(dir, "p/data/ignored.txt")); err != nil {
		t.Fatal(err)
	}
	const out = "p/data/plan.json"
	p.WorktreeExclude = []string{out}
	snap, err := worktree.Take(ctx, dir, p.WorktreeExclude)
	if err != nil {
		t.Fatal(err)
	}
	p.WorktreeTree = snap.Tree
	snap.Close()
	if err := planfmt.WritePlan(filepath.Join(dir, out), &planfmt.Plan{SchemaVersion: planfmt.SchemaVersion, Mode: "full"}); err != nil {
		t.Fatal(err)
	}
	check(out)
}
