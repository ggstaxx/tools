package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/verdict"
)

func TestVerdictCLI(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	path := func(name string) string { return filepath.Join(tmp, name) }
	cli := func(ok bool, bin string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		out, err := cmd.CombinedOutput()
		if (err == nil) != ok || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() < 0 {
			t.Fatalf("%q: %v\n%s", cmd.Args, err, out)
		}
		return string(out)
	}
	build := func(name string) string {
		bin := path(name + ".exe")
		cli(true, "go", "build", "-o", bin, "../"+name)
		return bin
	}
	fast, impact := build("testfast"), build("testimpact")
	t.Chdir(dir)
	t.Setenv("GGSTAXX_NO_VERDICT_CACHE", "")
	t.Setenv("GGSTAXX_VERDICT_DIR", path("local"))
	const pkgPath = "example.test/trace"
	writeFiles(t, dir, map[string]string{
		"go.mod":    "module " + pkgPath + "\n\ngo 1.25\n",
		"p.go":      "package p\nfunc F()int{return 1}\nfunc H()int{return 1}\n",
		"p_test.go": "package p\nimport \"testing\"\nfunc TestT(t *testing.T){if F()!=1{t.Fatal(\"broken\")}}\n",
	})
	base := committedPlan(t, dir)
	id, err := indexfmt.CurrentBuildIdentity(t.Context(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	cli(true, impact, "index", "-record-traces", "-out", path("index"))
	reuse := cli(true, impact, "index", "-prev", path("index"), "-out", path("next"), "-verdict-dir", path("unused"))
	if !strings.Contains(reuse, "1 reused") {
		t.Fatal(reuse)
	}
	if _, err := os.Stat(path("unused")); !os.IsNotExist(err) {
		t.Fatalf("reused package minted traces: %v", err)
	}
	events, cache, bundle := path("events"), path("times"), path("bundle.json.gz")
	runCLI := func(ok, cached bool, args ...string) string {
		t.Helper()
		out := cli(ok, fast, append([]string{"-events", events, "-cache", cache}, args...)...)
		ev, m, err := planfmt.ReadEventsAndManifest(events)
		if err != nil || m == nil || !m.Completed || !slices.Equal(m.DiscoveredInventory[pkgPath], []string{"TestT"}) || len(ev) == 0 || ev[0].Test != "TestT" || ev[0].Cached != cached || cached != (m.CachedCount == 1) || cached && ev[0].Status != "pass" {
			t.Fatalf("events %v %+v %v\n%s", ev, m, err, out)
		}
		return out
	}
	check := func(data, fragment string) {
		t.Helper()
		if !strings.Contains(data, fragment) {
			t.Fatalf("missing %q in %s", fragment, data)
		}
	}
	read := func(file string) string {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	check(runCLI(true, false, "-verdict-cache", "-verdicts-out", bundle), "1 recorded passes")
	check(runCLI(true, false, "-verdict-cache"), "1 cohort hits")
	b, err := verdict.LoadPortable(bundle)
	if err != nil || len(b.Rows) != 1 || b.Rows[0].Origin != "executed" {
		t.Fatalf("portable: %+v %v", b, err)
	}
	row := b.Rows[0]
	// Seed a failure and a deliberately slow timing sample. A synthetic
	// event must leave both untouched, and must not populate another bundle.
	failure, err := failuresPath(cache, pkgPath, dir)
	if err != nil {
		t.Fatal(err)
	}
	key := (&pkg{ImportPath: pkgPath}).variantKey(options{identity: id})
	data, err := json.Marshal(FailureStore{SchemaVersion: 1, NextGen: 1, Packages: map[string]map[string]FailureEntry{key: {"TestT": {Gen: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, tmp, map[string]string{filepath.Base(failure): string(data), "times": `{"example.test/trace":{"TestT":99000000000}}`})
	trust := []string{"-verdict-cache", "-verdict-check=trust"}
	check(runCLI(true, true, append(trust, "-verdicts-out", path("empty"))...), "1 cached tests")
	empty, err := verdict.LoadPortable(path("empty"))
	if err != nil || len(empty.Rows) != 0 {
		t.Fatalf("exported cached hit: %v %v", empty, err)
	}
	check(read(failure), "TestT")
	check(read(cache), "99000000000")
	for _, lane := range []string{"-failed", "-short", "-count=2", "-run=TestT/child", "-no-verdict-cache", "-race"} {
		if lane == "-race" && (id.CGOEnabled != "1" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
			continue
		}
		check(runCLI(true, false, append(trust, lane)...), "0 recorded passes")
	}
	// A real invocation may pass or time out depending on scheduling.
	shortRun := exec.CommandContext(t.Context(), fast, "-cache", cache, "-verdict-cache", "-verdict-check=trust", "-timeout=1ms")
	shortOut, shortErr := shortRun.CombinedOutput()
	if shortErr != nil && !strings.Contains(string(shortOut), "test timed out") {
		t.Fatalf("short timeout: %v %s", shortErr, shortOut)
	}
	check(string(shortOut), "0 cohort hits, 0 cached tests, 0 recorded passes")
	runCLI(true, true, "-verdict-cache", "-verdict-check=spot", "-verdict-spot-percent=0")
	runCLI(true, false, "-verdict-cache", "-verdict-check=spot", "-verdict-spot-percent=100")
	writeFiles(t, tmp, map[string]string{"cfg": "tests: {verdict_cache: true}\ndeps: {assets: [{match: [file], packages: ['.']}]}\n"})
	runCLI(true, false, "-config", path("cfg"), "-verdict-check=trust")
	writeFiles(t, tmp, map[string]string{"cfg": "tests: {verdict_cache: true}\n"})
	runCLI(true, true, "-config", path("cfg"), "-verdict-check=trust")
	// A -> B -> C must not rehash F's old coverage at B.
	commit := func(label, body string) {
		writeFiles(t, dir, map[string]string{"p.go": "package p\nfunc F()int{return H()}\nfunc H()int{return " + body + "}\n"})
		gitIn(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qam", label)
	}
	commit("B", "1")
	check(runCLI(true, false, trust...), "0 recorded passes")
	commit("C", "2")
	check(runCLI(false, false, trust...), "broken")
	store := verdict.Store{Root: path("local"), Mode: verdict.ModeReadWrite}
	traces, err := store.PackageTraces(t.Context(), pkgPath)
	if err != nil || len(traces) != 1 || traces[0].ConeDigest != row.ConeDigest {
		t.Fatalf("changed traces %v %v", traces, err)
	}
	// Plant a structurally valid pass for C's failing binary. The independent
	// verifier must contradict it, even with retries, then reject every replay.
	broken := row
	broken.CoveredSymbols = []string{"p.go::F", "p.go::H"}
	broken.ConeDigest, err = verdict.ComputeConeDigest(t.Context(), verdict.ConeInput{
		ModRoot:                dir,
		Package:                pkgPath,
		CoveredSymbols:         broken.CoveredSymbols,
		BuildIdentity:          id,
		ConfigDigest:           row.ConfigDigest,
		AnalysisVersion:        row.AnalysisVersion,
		CapabilityRulesVersion: row.CapabilityRulesVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	cli(true, "go", "test", "-c", "-o", path("broken.exe"), pkgPath)
	broken.BinaryDigest, err = verdict.HashBinary(path("broken.exe"))
	if err != nil {
		t.Fatal(err)
	}
	broken.Key = verdict.ComputeVerdictKey(broken.Trace(), broken.BinaryDigest)
	if err := verdict.SavePortable(path("bad"), "", []verdict.PassRow{broken}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"shadow", "disabled", "env", "corrupt", "corruptTrust"} {
		root := path(mode)
		args := []string{"-verdicts-in", path("bad"), "-verdict-dir", root, "-retry=1", "-gha-annotations", "-junit", path("xml"), "-summary", path("summary")}
		if mode != "shadow" {
			args = append(args, "-verdict-cache", "-verdict-check=trust")
		}
		if strings.HasPrefix(mode, "corrupt") {
			local := verdict.Store{Root: root, Mode: verdict.ModeReadWrite}
			if err := local.RecordTrace(t.Context(), broken.Trace()); err != nil {
				t.Fatal(err)
			}
			paths, err := filepath.Glob(filepath.Join(root, "traces", "*", "*.json"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("catalog: %v %v", paths, err)
			}
			if err := os.WriteFile(paths[0], []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if mode == "disabled" || mode == "corrupt" {
			args = append(args, "-no-verdict-cache")
		}
		if mode == "env" {
			t.Setenv("GGSTAXX_NO_VERDICT_CACHE", "1")
		}
		out := runCLI(false, false, args...)
		t.Setenv("GGSTAXX_NO_VERDICT_CACHE", "")
		if mode == "shadow" {
			check(out, "VERDICT CONTRADICTION: "+pkgPath+" TestT")
			check(out, "::error ")
			check(out, "title=VERDICT CONTRADICTION")
			check(read(path("xml")), `type="verdict_contradiction"`)
			check(read(path("summary")), "#### VERDICT CONTRADICTION")
			check(read(events), `"contradiction":true`)
		} else if strings.Contains(out, "CONTRADICTION") {
			t.Fatal(out)
		}
		read(filepath.Join(root, "revoked", broken.Key[:2], broken.Key+".revoked"))
		check(runCLI(false, false, "-verdicts-in", path("bad"), "-verdict-dir", root, "-verdict-check=trust"), "0 cohort hits")
	}
	// A failed tombstone write cannot disappear behind a retry.
	writeFiles(t, tmp, map[string]string{"blocked/revoked": "not a directory"})
	check(runCLI(false, false, "-verdicts-in", path("bad"), "-verdict-dir", path("blocked"), "-no-verdict-cache", "-retry=1"), "write verdict tombstone")
	gitIn(t, dir, "checkout", "-q", base.HeadCommit)
	runCLI(true, true, trust...)
	imported := []string{"-verdicts-in", bundle, "-verdict-dir", path("fresh")}
	runCLI(true, true, append(imported, "-verdict-check=trust")...)
	check(runCLI(true, false, imported...), "1 cohort hits")
	// The same trace and cone cannot authorize a different executable.
	wrong := row
	wrong.BinaryDigest = broken.BinaryDigest
	wrong.Key = verdict.ComputeVerdictKey(wrong.Trace(), wrong.BinaryDigest)
	if err := verdict.SavePortable(path("wrong"), "", []verdict.PassRow{wrong}); err != nil {
		t.Fatal(err)
	}
	runCLI(true, false, "-verdicts-in", path("wrong"), "-verdict-dir", path("wrong-store"), "-verdict-check=trust")
	cli(false, fast, "-verdicts-in", bundle, "-verdicts-out", bundle)
	cli(false, fast, "-verdicts-in", cache)
	cli(false, fast, "-verdict-check=invalid")
	cli(false, fast, "-verdict-spot-percent=101")
}

func TestVerdictPartition(t *testing.T) {
	p := &pkg{bin: filepath.Join(t.TempDir(), "bin"), tests: []string{"TestC", "TestB", "TestA"}}
	if err := os.WriteFile(p.bin, []byte("binary"), 0600); err != nil {
		t.Fatal(err)
	}
	traces := []*verdictMatch{
		{trace: verdict.Trace{Tests: []string{"TestA", "TestB"}}},
		{trace: verdict.Trace{Tests: []string{"TestB", "TestC"}}},
		{trace: verdict.Trace{Tests: []string{"TestC", "TestD"}}},
	}
	if parts, remaining := p.verdictParts(traces, nil, true); len(parts) != 0 || !slices.Equal(remaining, p.tests) {
		t.Fatal("split no_split package")
	}
	parts, remaining := p.verdictParts(traces, nil, false)
	if len(parts) != 1 || !slices.Equal(parts[0].tests, traces[0].trace.Tests) || !slices.Equal(remaining, []string{"TestC"}) {
		t.Fatalf("overlapping or partial match: %+v %v", parts, remaining)
	}
	rest := p.scheduleNames(remaining, nil, newTest, true, "")
	if len(rest) != 1 || rest[0].allTests || !slices.Equal(rest[0].tests, remaining) {
		t.Fatalf("incorrect residual selection: %+v", rest)
	}
}

func TestVerdictCoverageFlags(t *testing.T) {
	for _, flags := range []string{"-coverpkg=fmt", "-cover", "-covermode=count", "-coverprofile=out", "--cover=true"} {
		t.Setenv("GOFLAGS", flags)
		if uninstrumentedBuild(t.Context(), ".") {
			t.Errorf("allowed %s", flags)
		}
	}
	t.Setenv("GOFLAGS", "-trimpath")
	if !uninstrumentedBuild(t.Context(), ".") {
		t.Fatal("rejected ordinary build")
	}
}

func TestVerdictFailFastCancellation(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module ex.test/cancel\n\ngo 1.25\n",
		"cancel_test.go": `package cancel
import ("os";"testing";"time")
func TestA(t *testing.T){if os.Getenv("FAIL_A")=="1"{t.Fail()}}
func TestB(t *testing.T){
 if err:=os.WriteFile("ready",nil,0600);err!=nil{t.Fatal(err)}
 time.Sleep(time.Minute)
}`,
	})
	bin := filepath.Join(dir, "cancel.exe")
	cmd := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	digest, err := verdict.HashBinary(bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, fail := range []string{"0", "1"} {
		t.Run("failA="+fail, func(t *testing.T) {
			t.Setenv("FAIL_A", fail)
			run := &verdictRun{store: verdict.Store{Root: t.TempDir(), Mode: verdict.ModeReadWrite}}
			row := verdict.PassRow{
				Package: "ex.test/cancel", Tests: []string{"TestA", "TestB"},
				CoveredSymbols: []string{"cancel_test.go::TestA"},
				BinaryDigest:   digest, ConeDigest: digest, ConfigDigest: digest, BuildIdentityDigest: digest,
				ExecFlags: verdict.ExecFlags{Count: 1, TimeoutMs: verdict.DefaultTestTimeout.Milliseconds()},
				Origin:    "executed", RecordedAt: time.Now().Format(time.RFC3339Nano),
			}
			row.Key = verdict.ComputeVerdictKey(row.Trace(), digest)
			if err := run.store.WritePass(t.Context(), row); err != nil {
				t.Fatal(err)
			}
			m := &verdictMatch{run: run, trace: row.Trace(), binary: digest}
			p := part{pkg: &pkg{Dir: dir, bin: bin, ImportPath: row.Package}, tests: row.Tests, match: m}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					if os.Remove(filepath.Join(dir, "ready")) == nil {
						cancel()
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			_, events, _, _, err := executePartWithRetry(ctx, p, options{count: 1, jobs: 1, timeout: verdict.DefaultTestTimeout, failFast: true})
			if ctx.Err() != context.Canceled || !m.probe.Hit || !m.probe.Verify || m.pass != nil {
				t.Fatalf("expected interrupted verification: %v %+v", err, m.probe)
			}
			_, revoked, lookupErr := run.store.Lookup(t.Context(), row.Key, digest)
			if lookupErr != nil || revoked != (fail == "1") {
				t.Fatalf("revoked=%v err=%v", revoked, lookupErr)
			}
			if fail == "0" {
				if len(events) != 0 || !errors.Is(err, context.Canceled) {
					t.Fatalf("reported cancellation: %v %+v", err, events)
				}
			} else if len(events) != 1 || events[0].Test != "TestA" || !events[0].VerdictContradiction {
				t.Fatalf("lost genuine failure: %+v", events)
			}
		})
	}
}
