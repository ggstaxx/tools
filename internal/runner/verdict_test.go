package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/verdict"
)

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
	p.partial = map[string]bool{"TestB": true}
	if parts, _ := p.verdictParts(traces, nil, false); len(parts) != 0 {
		t.Fatal("partial cohort used a verdict")
	}
	disjoint := []*verdictMatch{{trace: verdict.Trace{Tests: []string{"TestA"}}}}
	if parts, remaining := p.verdictParts(disjoint, nil, false); len(parts) != 1 || !slices.Equal(remaining, []string{"TestC", "TestB"}) {
		t.Fatalf("partial test lost: %+v %v", parts, remaining)
	}
	p.partial = nil
	parts, remaining := p.verdictParts(traces, nil, false)
	if len(parts) != 1 || !slices.Equal(parts[0].tests, traces[0].trace.Tests) || !slices.Equal(remaining, []string{"TestC"}) {
		t.Fatalf("overlapping or partial match: %+v %v", parts, remaining)
	}
	rest := p.scheduleNames(remaining, nil, newTest, true)
	if len(rest) != 1 || rest[0].allTests || !slices.Equal(rest[0].tests, remaining) {
		t.Fatalf("incorrect residual selection: %+v", rest)
	}
}

func TestVerdictCoverageFlags(t *testing.T) {
	for _, flags := range []string{"-coverpkg=fmt", "-cover", "-covermode=count", "-coverprofile=out", "--cover=true"} {
		t.Setenv("GOFLAGS", flags)
		if (Options{}).uninstrumentedBuild(t.Context(), ".") {
			t.Errorf("allowed %s", flags)
		}
	}
	t.Setenv("GOFLAGS", "-trimpath")
	if !(Options{}).uninstrumentedBuild(t.Context(), ".") {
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
			_, events, _, _, err := executePartWithRetry(ctx, p, Options{Count: 1, Jobs: 1, Timeout: verdict.DefaultTestTimeout, FailFast: true})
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

func TestRulesV1RequiresExecution(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	ctx := t.Context()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/m\n\ngo 1.25\n",
		"m.go":   "package m\nfunc F() int{return 1}\n",
		"m_test.go": `package m
import "testing"
func TestF(t *testing.T){if F()!=1{t.Fail()}}`,
	})
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "test.exe")
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	digest, err := verdict.HashBinary(bin)
	check(err)
	cfg := config.Default()
	id, err := indexfmt.CurrentBuildIdentity(ctx, dir, "", nil)
	check(err)
	const mod = "example.org/m"
	if indexfmt.CurrentCapabilityRulesVersion != 2 {
		t.Fatal("expected v2 rules")
	}
	for _, version := range []int{1, indexfmt.CurrentCapabilityRulesVersion} {
		input := verdict.ConeInput{ModRoot: dir, Package: mod, BuildIdentity: id, ConfigDigest: cfg.IndexDigest(mod), AnalysisVersion: indexfmt.CurrentAnalysisVersion, CapabilityRulesVersion: version, CoveredSymbols: []string{"m.go::F"}}
		cone, err := verdict.ComputeConeDigest(ctx, input)
		check(err)
		row := verdict.PassRow{Package: mod, Tests: []string{"TestF"}, CoveredSymbols: input.CoveredSymbols, ConeDigest: cone, BinaryDigest: digest, ConfigDigest: input.ConfigDigest, BuildIdentityDigest: id.Digest(), AnalysisVersion: input.AnalysisVersion, CapabilityRulesVersion: version, ExecFlags: verdict.ExecFlags{Count: 1, TimeoutMs: verdict.DefaultTestTimeout.Milliseconds()}, Origin: "executed", RecordedAt: time.Now().Format(time.RFC3339Nano)}
		row.Key = verdict.ComputeVerdictKey(row.Trace(), digest)
		for _, source := range []string{"local", "portable"} {
			v := VerdictOptions{Explicit: true, Enabled: true, Dir: t.TempDir(), Check: string(verdict.CheckTrust)}
			if source == "portable" {
				v.In = filepath.Join(t.TempDir(), "bundle.gz")
				check(verdict.SavePortable(v.In, "", []verdict.PassRow{row}))
			} else {
				store := verdict.Store{Root: v.Dir, Mode: verdict.ModeReadWrite}
				check(store.RecordTrace(ctx, row.Trace()))
				check(store.WritePass(ctx, row))
			}
			run, err := v.start(cfg, dir)
			check(err)
			run.module, run.identity, run.stderr = mod, id, io.Discard
			p := pkg{bin: bin, ImportPath: mod, tests: row.Tests}
			matches := run.beforeBuild(ctx, mod)
			parts, left := p.verdictParts(matches, nil, false)
			if version == 1 {
				if len(matches) != 0 || len(parts) != 0 || !slices.Equal(left, row.Tests) {
					t.Fatalf("%s v1 reduced execution: %v %v", source, parts, left)
				}
			} else if len(parts) != 1 || len(left) != 0 || len(matches[0].probeHit(ctx)) != 1 || !matches[0].probe.Hit {
				t.Fatalf("%s v2 control did not hit", source)
			}
		}
	}
}
