package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestSpotExecution(t *testing.T) {
	dir, tmp := t.TempDir(), t.TempDir()
	cli := func(wantSuccess bool, binary string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary, args...)
		out, err := cmd.CombinedOutput()
		if (err == nil) != wantSuccess || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() < 0 {
			t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
		}
		return string(out)
	}
	build := func(name string) string {
		bin := filepath.Join(tmp, name)
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cli(true, "go", "build", "-o", bin, "../"+name)
		return bin
	}
	fast, impact := build("testfast"), build("testimpact")
	t.Chdir(dir)
	const pkg = "ex.test/probe"
	writeFiles(t, dir, map[string]string{
		"go.mod": "module " + pkg + "\n\ngo 1.25\n",
		"p.go":   "package p\nfunc F() int {return 1}\n",
		"p_test.go": `package p
import ("os";"testing";"flag")
func TestMain(m *testing.M) {
 flag.Parse()
 if testing.Verbose() && os.Getenv("PROBE") == "early" {os.Exit(0)}
 os.Exit(m.Run())
}
func TestImpacted(t *testing.T) {
 F()
 if os.Getenv("PROBE") == "panic" {panic("sibling")}
}
func TestSpot(t *testing.T) {
 F()
 switch os.Getenv("PROBE") {
 case "crash": os.Exit(3)
 case "skip": t.Skip()
 case "retry":
  path:=os.Getenv("MARKER")
  if _,err:=os.Stat(path); err!=nil {os.WriteFile(path,nil,0600);t.Fatal("first")}
 }
 t.Run("child",func(t *testing.T){if os.Getenv("PROBE")=="miss"{t.Fatal("planted")}})
}
func TestOther(t *testing.T) { F() }
`,
		"other/p.go":      "package other\nfunc G(){}\n",
		"other/p_test.go": "package other\nimport \"testing\"\nfunc TestOther(t *testing.T){G()}\n",
	})
	t.Setenv("PROBE", "")
	t.Setenv("MARKER", filepath.Join(tmp, "marker"))
	commitFixture(t, dir)
	var plan planfmt.Plan
	index, path, log := filepath.Join(tmp, "index.gz"), filepath.Join(tmp, "plan.json"), filepath.Join(tmp, "events.jsonl")
	junit, summary := filepath.Join(tmp, "report.xml"), filepath.Join(tmp, "summary.md")
	cli(true, impact, "index", "-out", index)
	runFast := func(success bool, args ...string) string {
		t.Helper()
		return cli(success, fast, append([]string{"-no-cache", "-gha-annotations", "-plan", path, "-events", log, "-junit", junit, "-summary", summary}, args...)...)
	}
	read := func() []planfmt.TestEvent {
		t.Helper()
		ev, m, err := planfmt.ReadEventsAndManifest(log)
		if err != nil || m == nil || !m.Completed || len(m.DiscoveredInventory[pkg]) != 3 || len(m.DiscoveredInventory[pkg+"/other"]) != 1 {
			t.Fatalf("inventory: %+v %v", m, err)
		}
		return ev
	}
	for _, mode := range []string{"shadow", "spot"} {
		args := []string{"plan", "-index", index, "-base", "HEAD", "-mode", mode, "-out", path}
		if mode == "spot" {
			args = append(args, "-spot-percent", "100")
		}
		cli(true, impact, args...)
		generated, err := planfmt.ReadPlan(path)
		if err != nil || generated.Mode != mode || generated.Packages[pkg].Mode != "build_only" {
			t.Fatalf("generated plan: %+v %v", generated, err)
		}
		plan = *generated
		t.Setenv("PROBE", "miss")
		if mode == "spot" {
			// The build-only shortcut must also be disabled without -events.
			if out := cli(false, fast, "-no-cache", "-plan", path); !strings.Contains(out, "SOUNDNESS CONTRADICTION") {
				t.Fatal(out)
			}
		}
		out := runFast(false)
		events := read()
		report := cli(true, impact, "shadow", "-plan", path, "-events", log)
		if !strings.Contains(report, `"incomplete": false`) {
			t.Fatal(report)
		}
		if mode == "shadow" {
			if strings.Contains(out, "SOUNDNESS CONTRADICTION") {
				t.Fatal(out)
			}
			continue
		}
		for _, want := range []string{"SOUNDNESS CONTRADICTION (possible TIA miss): " + pkg + " TestSpot", "::error ", "title=SOUNDNESS CONTRADICTION " + pkg + " TestSpot"} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing %q: %s", want, out)
			}
		}
		for _, name := range []string{"TestSpot", "TestSpot/child"} {
			if !slices.ContainsFunc(events, func(e planfmt.TestEvent) bool {
				return e.Test == name && e.Contradiction && e.SpotCheck && e.Status == "fail"
			}) {
				t.Fatal(events)
			}
		}
		for file, want := range map[string]string{junit: `type="soundness_contradiction"`, summary: "#### Soundness Contradictions"} {
			data, err := os.ReadFile(file)
			if err != nil || !strings.Contains(string(data), want) {
				t.Fatalf("%s: %s %v", file, data, err)
			}
		}
	}
	plan.Mode = "spot"
	plan.Packages[pkg] = planfmt.PackagePlan{Mode: "select", Tests: []string{"TestImpacted"}, SpotTests: []string{"TestSpot"}}
	plan.Packages[pkg+"/other"] = planfmt.PackagePlan{Mode: "build_only"}
	plan.PlanDigest = planfmt.ComputePlanDigest(&plan)
	if err := planfmt.WritePlan(path, &plan); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		scenario       string
		success        bool
		args           []string
		output, status string
	}{
		{"panic", false, nil, "sibling", "pass"},
		{"crash", false, []string{"-no-split", "."}, "unattributed package failure", ""},
		{"retry", true, []string{"-retry", "1"}, "::warning title=SPOT FLAKY " + pkg + " TestSpot", "flaky"},
		{"skip", true, nil, "unverified", "skip"},
		{"early", false, nil, "SOUNDNESS CONTRADICTION", "no_event"},
		{"miss", false, []string{"-no-split", "."}, "SOUNDNESS CONTRADICTION", "fail"},
		{"filtered", true, []string{"-run", "^TestSpot$/child"}, "unverified", "skip"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			t.Setenv("PROBE", tc.scenario)
			out := runFast(tc.success, tc.args...)
			if !strings.Contains(out, tc.output) {
				t.Fatal(out)
			}
			events := read()
			found := false
			wantContradiction := tc.status == "fail" || tc.status == "no_event"
			for _, e := range events {
				if e.Test == "TestOther" || (tc.scenario == "filtered" && e.Parent != "TestSpot") || (e.Contradiction && !wantContradiction) {
					t.Fatalf("unexpected event: %+v", e)
				}
				if e.Test == "TestSpot" {
					found = true
					if !e.SpotCheck || e.Status != tc.status || e.Contradiction != wantContradiction || (tc.status == "flaky" && !e.FirstAttemptFailed) {
						t.Fatalf("%+v", e)
					}
				}
			}
			if found != (tc.status != "") {
				t.Fatal(events)
			}
			if tc.scenario == "early" && !slices.ContainsFunc(events, func(e planfmt.TestEvent) bool {
				return e.Test == "" && e.Status == "no_event" && strings.Contains(e.Detail, "TestImpacted")
			}) {
				t.Fatal(events)
			}
			if tc.scenario == "panic" || tc.scenario == "crash" {
				cli(true, impact, "shadow", "-plan", path, "-events", log, "-fail-on-miss")
			} else if tc.scenario != "filtered" {
				cli(true, impact, "shadow", "-plan", path, "-events", log)
			}
		})
	}

	t.Setenv("PROBE", "")
	runFast(true, "-run", "TestImpacted/x|TestSpot/y")
	if ev := read(); len(ev) != 2 || !slices.ContainsFunc(ev, func(e planfmt.TestEvent) bool { return e.Test == "TestSpot" && e.SpotCheck && e.Status == "skip" }) {
		t.Fatal(ev)
	}
	if out := cli(false, impact, "shadow", "-plan", path, "-events", log); !strings.Contains(out, `"spot_verified": 0`) {
		t.Fatal(out)
	}
	runFast(true, ".")
	_, m, err := planfmt.ReadEventsAndManifest(log)
	if err != nil || m == nil || m.Completed || len(m.DiscoveredInventory) != 2 {
		t.Fatalf("omitted package: %+v %v", m, err)
	}
	cli(false, impact, "shadow", "-plan", path, "-events", log)

	plan.Packages[pkg+"/other"] = planfmt.PackagePlan{Mode: "all"}
	plan.PlanDigest = planfmt.ComputePlanDigest(&plan)
	if err := planfmt.WritePlan(path, &plan); err != nil {
		t.Fatal(err)
	}
	runFast(true)
	if !slices.ContainsFunc(read(), func(e planfmt.TestEvent) bool {
		return e.Package == pkg+"/other" && e.Test == "TestOther" && e.Status == "pass" && !e.SpotCheck
	}) {
		t.Fatal("missing all-package result")
	}
	cli(true, impact, "shadow", "-plan", path, "-events", log)
}
