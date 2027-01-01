package main

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestFailureGeneration(t *testing.T) {
	for _, name := range []string{"TestA", "*"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store")
			o := options{count: 2}
			p := &pkg{ImportPath: "p", planMode: "all", tests: []string{"TestA"}}
			read := func() map[string]FailureEntry {
				store, err := readFailures(t.Context(), path, true)
				if err != nil {
					t.Fatal(err)
				}
				return store.Packages[p.variantKey(o)]
			}
			save := func() {
				if err := writeFailures(t.Context(), path, []*pkg{p}, o); err != nil {
					t.Fatal(err)
				}
			}
			p.observe(nil, []planfmt.TestEvent{{Test: "TestA/sub", Status: "fail"}})
			p.wildcard = name == "*"
			save()
			p.previous = read()
			save()
			p.observations = observations{outcomes: map[string]outcome{"TestA": {passes: 2}}}
			save()
			if read()[name].Gen != 2 {
				t.Fatal("stale pass cleared newer failure")
			}
			p.previous = read()
			for _, v := range []outcome{{}, {passes: 1}, {passes: 2, unclean: true}} {
				p.outcomes["TestA"] = v
				save()
				if read()[name].Gen != 2 {
					t.Fatal("incomplete pass cleared failure")
				}
			}
			p.outcomes["TestA"] = outcome{passes: 2}
			o.run = "TestA/sub"
			save()
			if read()[name].Gen != 2 {
				t.Fatal("subtest cleared failure")
			}
			o.run = ""
			save()
			if len(read()) != 0 {
				t.Fatal("clean pass retained failure")
			}
		})
	}
}

func TestFailureScope(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, cache := range []string{"", "shared"} {
		x, err := failuresPath(cache, "mod", a)
		if err != nil {
			t.Fatal(err)
		}
		y, err := failuresPath(cache, "mod", b)
		if err != nil || x == y {
			t.Fatalf("%s %s %v", x, y, err)
		}
	}
	p := &pkg{ImportPath: "p"}
	for _, o := range []options{{race: true}, {short: true}, {tags: "tag"}} {
		if p.variantKey(o) == p.variantKey(options{}) {
			t.Fatal("shared variant")
		}
	}
}

func TestFailurePriority(t *testing.T) {
	p := &pkg{ImportPath: "z", tests: []string{"TestSlow", "TestBad"}, previous: map[string]FailureEntry{"TestBad": {Gen: 1}}}
	other := &pkg{ImportPath: "a"}
	took := timingCache{"a": {"TestA": time.Hour}, "z": {"TestSlow": time.Second}}
	if orderedPackages([]*pkg{other, p}, took, options{})[0] != p {
		t.Fatal("wrong build order")
	}
	parts := p.schedule(took["z"], time.Hour, false, "")
	if len(parts) != 2 || parts[0].allTests || parts[1].allTests || !slices.Equal(parts[0].tests, []string{"TestBad"}) || !slices.Equal(parts[1].tests, []string{"TestSlow"}) {
		t.Fatalf("%+v", parts)
	}
	q := newPartQueue()
	q.Push(parts...)
	first, _ := q.Pop(t.Context())
	if first.priority != 2 || first.tests[0] != "TestBad" {
		t.Fatal(first)
	}
	parts = p.schedule(took["z"], time.Hour, true, "")
	if len(parts) != 1 || !parts[0].allTests || parts[0].priority != 2 {
		t.Fatal(parts)
	}
	p.discovered = []string{"TestNew"}
	if names, filtered := p.selectFailed(); filtered || !slices.Equal(names, p.discovered) {
		t.Fatal(names)
	}
}

func TestFailedWorkflow(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/f\n\ngo 1.25\n",
		"f_test.go": `package f
 import "testing"
 func TestA(t *testing.T){t.Run("bad",func(t *testing.T){t.Fail()})}
 func TestB(t *testing.T){t.Fail()}`,
	})
	o := options{failed: true, cachePath: filepath.Join(dir, "times"), count: 2, timeout: time.Minute}
	check := func(want, invalid bool) {
		t.Helper()
		ok, err := run(t.Context(), o, nil)
		if ok != want || (err != nil) != invalid {
			t.Fatalf("got %v %v", ok, err)
		}
	}
	check(false, true)
	o.failed = false
	o.run = "TestA"
	check(false, false)
	writeFiles(t, dir, map[string]string{"f_test.go": `package f
 import "testing"
 func TestA(t *testing.T){t.Run("ok",func(t *testing.T){})}
 func TestB(t *testing.T){t.Fail()}`})
	o.failed = true
	o.run = "TestA/ok"
	check(true, false)
	path, err := failuresPath(o.cachePath, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := readFailures(t.Context(), path, true)
	if err != nil || len(store.Packages) != 1 {
		t.Fatal(store, err)
	}
	o.run = ""
	check(true, false)
	store, err = readFailures(t.Context(), path, true)
	if err != nil || len(store.Packages) != 0 {
		t.Fatal(store, err)
	}
	o.eventsPath = filepath.Join(dir, "events")
	if err := os.WriteFile(o.eventsPath, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	check(true, false)
	events, m, err := planfmt.ReadEventsAndManifest(o.eventsPath)
	if err != nil || len(events) != 0 || m == nil || !m.Completed || !m.Filtered || len(m.DiscoveredInventory) != 0 {
		t.Fatal(events, m, err)
	}
	o.eventsPath = dir
	check(false, true)
	o.eventsPath = ""
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false, true)
	for _, bad := range []options{{failed: true, planPath: "x"}, {failed: true, noCache: true}, {failed: true, run: "TestA/x|TestB/y"}} {
		o = bad
		check(false, true)
	}
}

func TestTimingReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache")
	for _, data := range []string{"", "null", "{", `{"p":null}`, `{"p":{"x":null}}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readTimes(t.Context(), path); err == nil {
			t.Fatal(data)
		}
		if _, err := readFailures(t.Context(), path, true); err == nil {
			t.Fatal(data)
		}
	}
	if err := os.WriteFile(path, []byte(`{"p":{"gone":10,"new":5,"old":100,"bad":9223372036854775807}}`), 0600); err != nil {
		t.Fatal(err)
	}
	p := &pkg{ImportPath: "p", planMode: "all", discovered: []string{"old"}}
	p.samples = map[string]timingSample{"old": {}}
	if err := writeTimes(t.Context(), path, timingCache{"p": {"old": 10, "gone": 10}}, []*pkg{p}, options{}); err != nil {
		t.Fatal(err)
	}
	m, err := readTimes(t.Context(), path)
	if err != nil || len(m["p"]) != 3 || m["p"]["new"] != 5 || m["p"]["old"] != 75 || m["p"]["bad"] != maxTimingDuration {
		t.Fatal(m, err)
	}
	if addCost(math.MaxInt64-1, time.Hour) != math.MaxInt64 || medianSetup([]time.Duration{3, 100, 1}) != 3 {
		t.Fatal("aggregate")
	}
}

func TestAttemptObservations(t *testing.T) {
	var r observations
	r.observe(map[string]time.Duration{"A": 0, "B": 0, "C": 0, "D": 0}, []planfmt.TestEvent{
		{Test: "A", Status: "pass", DurationMs: 60}, {Test: "A", Status: "fail", DurationMs: 10},
		{Test: "B", Status: "skip"}, {Test: "C", Status: "pass", Cached: true}, {Test: "D", Status: "pass"},
		{Test: "D/sub", Status: "skip"}, {Test: "E", Status: "fail"}, {Status: "timeout"},
	})
	r.observe(map[string]time.Duration{"A": 0}, []planfmt.TestEvent{{Test: "A", Status: "pass", DurationMs: 20}})
	if len(r.samples) != 2 || r.samples["A"] != (timingSample{60 * time.Millisecond, true}) || !r.wildcard || !r.outcomes["D"].unclean {
		t.Fatal(r)
	}
	if _, ok := r.samples["D"]; !ok {
		t.Fatal("rounded pass lost")
	}
}

func TestFailurePriorityByteLimit(t *testing.T) {
	p := &pkg{previous: map[string]FailureEntry{}}
	for _, suffix := range []string{"A", "B", "C"} {
		name := "Test" + strings.Repeat(suffix, planfmt.MaxRunArgBytes/2)
		p.tests = append(p.tests, name)
		p.previous[name] = FailureEntry{Gen: 1}
	}
	parts := p.schedule(nil, time.Hour, false, "")
	if len(parts) != 3 {
		t.Fatal(len(parts))
	}
	seen := map[string]bool{}
	for _, part := range parts {
		if part.priority != 2 || part.allTests || len(part.tests) != 1 || len(part.runRegexp()) > planfmt.MaxRunArgBytes || seen[part.tests[0]] {
			t.Fatal("unsafe priority split")
		}
		seen[part.tests[0]] = true
	}
}

func TestSuppressedDiscovery(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/exit\n\ngo 1.25\n",
		"p_test.go": `package p_test
 import("testing";"os")
 func TestMain(m *testing.M){if os.Getenv("SUPPRESS_LIST")=="yes"{os.Exit(0)};os.Exit(m.Run())}
 func TestLive(t *testing.T){t.Fail()}`})
	o := options{cachePath: filepath.Join(dir, "times"), eventsPath: filepath.Join(dir, "events"), timeout: time.Minute}
	for _, failed := range []bool{false, true, true} {
		o.failed = failed
		if failed {
			t.Setenv("SUPPRESS_LIST", "yes")
		}
		ok, err := run(t.Context(), o, nil)
		if ok || err != nil {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		events, err := planfmt.ReadEventsJSONL(o.eventsPath)
		if err != nil || len(events) != 1 || (failed && !strings.Contains(events[0].Detail, "empty -test.list")) {
			t.Fatal(events, err)
		}
	}
}

func TestFailureExamplesAndEmptySetup(t *testing.T) {
	o := options{count: 2}
	p := &pkg{ImportPath: "p", planMode: "all", setups: []time.Duration{time.Second}, previous: map[string]FailureEntry{"*": {Gen: 1}}}
	s := FailureStore{Packages: map[string]map[string]FailureEntry{p.variantKey(o): p.previous}}
	if err := s.apply(p, o); err != nil || len(s.Packages) == 0 {
		t.Fatal("setup cleared failure", err)
	}
	p.tests = []string{"ExampleFoo"}
	p.observe(nil, []planfmt.TestEvent{{Test: "ExampleFoo", Status: "pass"}})
	if err := s.apply(p, o); err != nil || len(s.Packages) != 0 {
		t.Fatal(s, err)
	}
}

func TestFailureEffectiveVariant(t *testing.T) {
	p := &pkg{ImportPath: "p"}
	seen := map[string]bool{}
	for _, env := range [][3]string{{"linux", "amd64", ""}, {"windows", "amd64", ""}, {"linux", "arm64", ""}, {"linux", "amd64", "-tags=integration"}, {"linux", "amd64", "-race"}} {
		t.Setenv("GOOS", env[0])
		t.Setenv("GOARCH", env[1])
		t.Setenv("GOFLAGS", env[2])
		id, err := indexfmt.CurrentBuildIdentity(t.Context(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		key := p.variantKey(options{identity: id})
		if seen[key] {
			t.Fatalf("shared key for %v", env)
		}
		seen[key] = true
	}
}

func FuzzFailureStoreDecode(f *testing.F) {
	f.Add([]byte(`{"schema_version":1,"next_gen":2,"packages":{"p":{"TestA":{"gen":1},"*":{"gen":2}}}}`))
	f.Add([]byte(`{"schema_version":1,"packages":{"p":null}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		path := filepath.Join(t.TempDir(), "failures")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		s, err := loadFailures(path, true)
		if err != nil {
			return
		}
		if s.SchemaVersion != 1 || s.Packages == nil {
			t.Fatal("accepted invalid failure store")
		}
		for key, entries := range s.Packages {
			if key == "" || entries == nil {
				t.Fatal("accepted empty package key or null entries")
			}
			for name, entry := range entries {
				if name == "" {
					t.Fatal("accepted empty test name")
				}
				if entry.Gen == 0 || entry.Gen > s.NextGen {
					t.Fatal("accepted invalid generation")
				}
			}
		}
	})
}
