package runner

import (
	"encoding/json"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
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
			o := Options{Count: 2}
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
			newGen := read()[name].Gen
			if newGen <= p.previous[name].Gen {
				t.Fatal("failure generation did not advance")
			}
			p.observations = observations{outcomes: map[string]outcome{"TestA": {passes: 2}}}
			save()
			if read()[name].Gen != newGen {
				t.Fatal("stale pass cleared newer failure")
			}
			p.previous = read()
			for _, v := range []outcome{{}, {passes: 1}, {passes: 2, unclean: true}} {
				p.outcomes["TestA"] = v
				save()
				if read()[name].Gen != newGen {
					t.Fatal("incomplete pass cleared failure")
				}
			}
			p.outcomes["TestA"] = outcome{passes: 2}
			p.outcomes["TestA"] = outcome{passes: 2, partial: true}
			save()
			if read()[name].Gen != newGen {
				t.Fatal("subtest cleared failure")
			}
			p.outcomes["TestA"] = outcome{passes: 2}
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
	for _, o := range []Options{{Race: true}, {Short: true}, {Tags: "tag"}} {
		if p.variantKey(o) == p.variantKey(Options{}) {
			t.Fatal("shared variant")
		}
	}
}

func TestFailurePriority(t *testing.T) {
	p := &pkg{ImportPath: "z", tests: []string{"TestSlow", "TestBad"}, previous: map[string]FailureEntry{"TestBad": {Gen: 1}}}
	other := &pkg{ImportPath: "a"}
	took := timingCache{"a": {"TestA": time.Hour}, "z": {"TestSlow": time.Second}}
	if orderedPackages([]*pkg{other, p}, took, Options{})[0] != p {
		t.Fatal("wrong build order")
	}
	parts := p.schedule(took["z"], time.Hour, false)
	if len(parts) != 2 || parts[0].allTests || parts[1].allTests || !slices.Equal(parts[0].tests, []string{"TestBad"}) || !slices.Equal(parts[1].tests, []string{"TestSlow"}) {
		t.Fatalf("%+v", parts)
	}
	q := newPartQueue()
	q.Push(parts...)
	first, _ := q.Pop(t.Context())
	if first.priority != 2 || first.tests[0] != "TestBad" {
		t.Fatal(first)
	}
	parts = p.schedule(took["z"], time.Hour, true)
	if len(parts) != 1 || !parts[0].allTests || parts[0].priority != 2 {
		t.Fatal(parts)
	}
	p.discovered = []string{"TestNew"}
	if names, filtered := p.selectFailed(io.Discard); filtered || !slices.Equal(names, p.discovered) {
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
	o := Options{Failed: true, CachePath: filepath.Join(dir, "times"), Count: 2, Timeout: time.Minute}
	check := func(want, invalid bool) {
		t.Helper()
		ok, err := run(t.Context(), o, nil)
		if ok != want || (err != nil) != invalid {
			t.Fatalf("got %v %v", ok, err)
		}
	}
	check(false, true)
	o.Failed = false
	o.Run = "TestA"
	check(false, false)
	writeFiles(t, dir, map[string]string{"f_test.go": `package f
 import "testing"
 func TestA(t *testing.T){t.Run("ok",func(t *testing.T){})}
 func TestB(t *testing.T){t.Fail()}`})
	o.Failed = true
	o.Run = "TestA/ok"
	check(true, false)
	path, err := failuresPath(o.CachePath, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := readFailures(t.Context(), path, true)
	if err != nil || len(store.Packages) != 1 {
		t.Fatal(store, err)
	}
	o.Run = ""
	check(true, false)
	store, err = readFailures(t.Context(), path, true)
	if err != nil || len(store.Packages) != 0 {
		t.Fatal(store, err)
	}
	o.EventsPath = filepath.Join(dir, "events")
	if err := os.WriteFile(o.EventsPath, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	check(true, false)
	events, m, err := planfmt.ReadEventsAndManifest(o.EventsPath)
	if err != nil || len(events) != 0 || m == nil || !m.Completed || !m.Filtered || len(m.DiscoveredInventory) != 0 {
		t.Fatal(events, m, err)
	}
	// Seed two parent failures and check the exact -failed intersection.
	o.Failed = false
	writeFiles(t, dir, map[string]string{"f_test.go": `package f
 import "testing"
 func TestA(t *testing.T){t.Run("x",func(t *testing.T){});t.Run("y",func(t *testing.T){t.Fail()})}
 func TestB(t *testing.T){t.Run("y",func(t *testing.T){});t.Run("x",func(t *testing.T){t.Fail()})}
 func TestC(t *testing.T){}
 `})
	o.Count = 1
	check(false, false)
	o.Failed = true
	o.Run = "TestA/x|TestB/y|TestC"
	check(true, false)
	got, _, err := planfmt.ReadEventsAndManifest(o.EventsPath)
	if err != nil || !slices.Equal(eventNames(got), []string{"TestA", "TestA/x", "TestB", "TestB/y"}) {
		t.Fatal(got, err)
	}
	o.Run = ""
	o.EventsPath = dir
	check(false, true)
	o.EventsPath = ""
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check(false, true)
	for _, bad := range []Options{{Failed: true, PlanPath: "x"}, {Failed: true, NoCache: true}} {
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
	if err := writeTimes(t.Context(), path, timingCache{"p": {"old": 10, "gone": 10}}, []*pkg{p}, Options{}); err != nil {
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
	parts := p.schedule(nil, time.Hour, false)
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
	o := Options{CachePath: filepath.Join(dir, "times"), EventsPath: filepath.Join(dir, "events"), Timeout: time.Minute}
	for _, failed := range []bool{false, true, true} {
		o.Failed = failed
		if failed {
			t.Setenv("SUPPRESS_LIST", "yes")
		}
		ok, err := run(t.Context(), o, nil)
		if ok || err != nil {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		events, err := planfmt.ReadEventsJSONL(o.EventsPath)
		if err != nil || len(events) != 1 || (failed && !strings.Contains(events[0].Detail, "empty -test.list")) {
			t.Fatal(events, err)
		}
	}
}

func TestFailureExamplesAndEmptySetup(t *testing.T) {
	o := Options{Count: 2}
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
		id, err := indexfmt.CurrentBuildIdentity(t.Context(), "", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		key := p.variantKey(Options{identity: id})
		if seen[key] {
			t.Fatalf("shared key for %v", env)
		}
		seen[key] = true
	}
}

func FuzzFailureStoreDecode(f *testing.F) {
	const legacy = `{"schema_version":1,"next_gen":2,"packages":{"p":{"TestA":{"gen":1},"*":{"gen":2}}}}`
	const withPaths = `{"schema_version":1,"next_gen":2,"packages":{"p":{"TestA":{"gen":1,"subtests":["a/c","b/d"]},"*":{"gen":2}}}}`
	f.Add([]byte(legacy))
	f.Add([]byte(withPaths))
	f.Add([]byte(`{"schema_version":1,"packages":{"p":null}}`))
	for _, paths := range []string{`[""]`, `["a","a"]`, `["b","a"]`, `[null]`} {
		f.Add([]byte(`{"schema_version":1,"next_gen":2,"packages":{"p":{"TestA":{"gen":1,"subtests":` + paths + `},"*":{"gen":2}}}}`))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		path := filepath.Join(t.TempDir(), "failures")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		s, err := loadFailures(path, true)
		if string(data) == legacy || string(data) == withPaths {
			var paths []string
			if string(data) == withPaths {
				paths = []string{"a/c", "b/d"}
			}
			want := FailureStore{SchemaVersion: 1, NextGen: 2, Packages: map[string]map[string]FailureEntry{
				"p": {"TestA": {Gen: 1, Subtests: paths}, "*": {Gen: 2}},
			}}
			if err != nil || !reflect.DeepEqual(s, want) {
				t.Fatalf("valid v1 store %s decoded as %+v, err %v", data, s, err)
			}
		}
		if err != nil {
			return
		}
		encoded, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, encoded, 0600); err != nil {
			t.Fatal(err)
		}
		round, err := loadFailures(path, true)
		if err != nil {
			t.Fatal(err)
		}
		// Empty subtest slices normalize to nil via omitempty.
		again, err := json.Marshal(round)
		if err != nil || string(again) != string(encoded) {
			t.Fatal("unstable v1 encoding", err, string(encoded), string(again))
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
				for i, path := range entry.Subtests {
					if path == "" || i > 0 && entry.Subtests[i-1] >= path {
						t.Fatal(entry.Subtests)
					}
				}
				if entry.Gen == 0 || entry.Gen > s.NextGen {
					t.Fatal("accepted invalid generation")
				}
			}
		}
	})
}

func TestPartialKeepsAllFailureGenerations(t *testing.T) {
	o := Options{Count: 1, Run: "TestA/x|TestB", Failed: true}
	for _, crash := range []bool{false, true} {
		p := &pkg{ImportPath: "p", filtered: true, tests: []string{"TestA", "TestB"}, removed: []string{"TestGone"}}
		p.previous = map[string]FailureEntry{"TestA": {Gen: 1}, "TestB": {Gen: 2}, "TestGone": {Gen: 3}, "*": {Gen: 4}}
		p.wildcard = crash
		p.outcomes = map[string]outcome{"TestA": {passes: 1, partial: true}, "TestB": {passes: 1}}
		entries := maps.Clone(p.previous)
		store := FailureStore{SchemaVersion: 1, NextGen: 4, Packages: map[string]map[string]FailureEntry{p.variantKey(o): entries}}
		if err := store.apply(p, o); err != nil {
			t.Fatal(err)
		}
		for n, old := range p.previous {
			if got := store.Packages[p.variantKey(o)][n]; got.Gen < old.Gen {
				t.Fatal(n, old, got)
			}
		}
	}
}

func TestProbeGenerations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	o := Options{Count: 1}
	p := &pkg{ImportPath: "p", tests: []string{"TestA", "TestB"}, removed: []string{"TestGone"}}
	key := p.variantKey(o)
	read := func() map[string]FailureEntry {
		t.Helper()
		s, err := readFailures(t.Context(), path, true)
		if err != nil {
			t.Fatal(err)
		}
		return s.Packages[key]
	}
	save := func() {
		t.Helper()
		if err := writeFailures(t.Context(), path, []*pkg{p}, o); err != nil {
			t.Fatal(err)
		}
	}
	p.outcomes = map[string]outcome{"TestA": {failed: true, subtests: []string{"a", "a+", "a/c", "a/c"}}}
	save()
	p.previous = read()
	if got := p.previous["TestA"].Subtests; !slices.Equal(got, []string{"a+", "a/c"}) {
		t.Fatal(got)
	}
	// Two writers started at the same generation, the second commits stale.
	p.outcomes["TestA"] = outcome{failed: true, subtests: []string{"b/d"}}
	save()
	p.outcomes["TestA"] = outcome{failed: true, subtests: []string{"a/c"}}
	save()
	p.previous = read()
	if got := p.previous["TestA"].Subtests; !slices.Equal(got, []string{"a/c", "b/d"}) {
		t.Fatal(got)
	}
	o.Failed, o.Subtests, p.probe = true, true, true
	p.partial = map[string]bool{"TestA": true, "TestB": true}
	p.observations = observations{}
	pt := part{pkg: p, tests: p.tests}
	p.observeAttempt(pt, nil, []planfmt.TestEvent{{Test: "TestA/a/c/deep", Status: "fail"}, {Test: "TestA/a/c", Status: "fail"}})
	p.observeAttempt(pt, map[string]time.Duration{"TestA": time.Second, planfmt.SetupTimingKey: time.Second}, []planfmt.TestEvent{{Test: "TestA", Status: "pass"}, {Test: "TestB", Status: "pass"}})
	if len(p.samples) > 0 || !p.outcomes["TestA"].partial || !p.outcomes["TestB"].partial {
		t.Fatal(p.observations)
	}
	save()
	if got := read()["TestA"].Subtests; !slices.Equal(got, []string{"a/c/deep", "b/d"}) {
		t.Fatal(got)
	}
}

func TestInvalidFailureStorePreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	for _, bad := range []string{`{"schema_version":2,"packages":{}}`, `{"schema_version":1,"next_gen":1,"packages":{"p":{"T":{"gen":1,"subtests":["z","a"]}}}}`} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeFailures(t.Context(), path, nil, Options{}); err == nil {
			t.Fatal("accepted", bad)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != bad {
			t.Fatal(err, string(got))
		}
	}
}

func TestProbeMixedEntries(t *testing.T) {
	o := Options{Failed: true, Subtests: true, Count: 1}
	p := &pkg{ImportPath: "p", planMode: "all", discovered: []string{"TestA", "TestB"}}
	p.previous = map[string]FailureEntry{"TestA": {Gen: 1, Subtests: []string{"x"}}, "TestB": {Gen: 2}, "TestGone": {Gen: 3}, "*": {Gen: 4}}
	p.tests, p.filtered = p.selectFailed(io.Discard)
	p.outcomes = map[string]outcome{"TestA": {passes: 1}, "TestB": {passes: 1}}
	key := p.variantKey(o)
	store := FailureStore{SchemaVersion: 1, NextGen: 4, Packages: map[string]map[string]FailureEntry{key: maps.Clone(p.previous)}}
	for _, crash := range []bool{false, true} {
		p.wildcard = crash
		if err := store.apply(p, o); err != nil {
			t.Fatal(err)
		}
		for n, old := range p.previous {
			got := store.Packages[key][n]
			if got.Gen < old.Gen || !slices.Equal(got.Subtests, old.Subtests) {
				t.Fatal(n, got)
			}
		}
	}
	o.Subtests, p.wildcard = false, false
	p.previous = maps.Clone(store.Packages[key])
	if err := store.apply(p, o); err != nil || len(store.Packages) != 0 {
		t.Fatal(err, store)
	}
}

func TestIndependentSlowest(t *testing.T) {
	rows := slowestSubtests([]planfmt.TestEvent{
		{Package: "p", Test: "T", Parent: "T", DurationMs: 300},
		{Package: "p", Test: "T/a", Parent: "T", DurationMs: 20},
		{Package: "p", Test: "T/c", Parent: "T"},
		{Package: "p", Test: "T/b", Parent: "T", DurationMs: 40},
	}, 3)
	if len(rows) != 2 || rows[0].Test != "T/b" || rows[1].Test != "T/a" {
		t.Fatal(rows)
	}
}

func TestProbeRemovedParent(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		dir := t.TempDir()
		t.Chdir(dir)
		seed := "package p\nimport \"testing\"\nfunc TestOld(t *testing.T){t.Run(\"x\", func(t *testing.T){t.Fail()})}\n"
		fixed := "package p\nimport \"testing\"\nfunc TestNew(t *testing.T){}\n"
		if mixed {
			for _, name := range []string{"TestB", "TestC"} {
				seed += "func " + name + "(t *testing.T){t.Fail()}\n"
				fixed += "func " + name + "(t *testing.T){}\n"
			}
		}
		writeFiles(t, dir, map[string]string{"go.mod": "module example.org/p\n\ngo 1.25\n", "p_test.go": seed})
		o := Options{CachePath: filepath.Join(dir, "times"), Timeout: time.Minute}
		if r, err := Run(t.Context(), o, nil); err != nil || r.OK {
			t.Fatal(err, r)
		}
		writeFiles(t, dir, map[string]string{"p_test.go": fixed})
		o.Failed, o.Subtests = true, true
		r, err := Run(t.Context(), o, nil)
		if err != nil || r.OK || !slices.Equal(r.FailedPkgs, []string{"example.org/p"}) {
			t.Fatal(err, r)
		}
		var missing, passes int
		for _, ev := range r.Events {
			if ev.Status == "pass" {
				passes++
			}
			if ev.Status == "no_event" {
				missing++
				if !ev.Partial || !strings.Contains(ev.Detail, "TestOld/x") {
					t.Fatal(ev)
				}
			}
		}
		if missing != 1 || passes == 0 {
			t.Fatal(r.Events)
		}
		o.Subtests = false
		if r, err := Run(t.Context(), o, nil); err != nil || !r.OK {
			t.Fatal(err, r)
		}
		if r, err := Run(t.Context(), o, nil); err != nil || !r.OK || r.Packages != 0 {
			t.Fatal(err, r)
		}
	}
}

func TestInterruptedFailurePreservesSiblings(t *testing.T) {
	o := Options{Failed: true, Count: 1}
	for _, event := range []planfmt.TestEvent{{Status: "panic"}, {Test: "TestA", Status: "fail", Unfinished: true}} {
		p := &pkg{ImportPath: "p", tests: []string{"TestA"}, previous: map[string]FailureEntry{"TestA": {Gen: 1, Subtests: []string{"a", "b"}}}}
		key := p.variantKey(o)
		s := FailureStore{NextGen: 1, Packages: map[string]map[string]FailureEntry{key: maps.Clone(p.previous)}}
		p.observe(nil, []planfmt.TestEvent{{Test: "TestA/a", Status: "fail"}, {Test: "TestA/a/deep", Status: "fail"}, event})
		if err := s.apply(p, o); err != nil {
			t.Fatal(err)
		}
		entries := s.Packages[key]
		if !slices.Equal(entries["TestA"].Subtests, []string{"a/deep", "b"}) || event.Status == "panic" && entries["*"].Gen == 0 {
			t.Fatal(event, entries)
		}
		p.previous, p.probe = entries, true
		if got := (part{pkg: p, tests: p.tests}).runRegexp(); got != "^TestA$/^a$/^deep$|^TestA$/^b$" {
			t.Fatal(got)
		}
	}
}

func TestProbeLeavesPortableVerdictsUntouched(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/p\n\ngo 1.25\n",
		"p_test.go": `package p
 import "testing"
 func TestA(t *testing.T){t.Run("x",func(t *testing.T){t.Fail()})}`,
	})
	o := Options{CachePath: filepath.Join(dir, "times"), Timeout: time.Minute}
	if r, err := Run(t.Context(), o, nil); err != nil || r.OK {
		t.Fatal(err, r)
	}
	writeFiles(t, dir, map[string]string{"p_test.go": `package p
 import "testing"
 func TestA(t *testing.T){t.Run("x",func(t *testing.T){})}`})
	o.Failed, o.Subtests = true, true
	o.Verdicts.Out = filepath.Join(dir, "existing.gz")
	const original = "preserve existing bundle"
	if err := os.WriteFile(o.Verdicts.Out, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"", filepath.Join(dir, "missing.gz")} {
		o.Verdicts.In = in
		if r, err := Run(t.Context(), o, nil); err != nil || !r.OK || r.Parts == 0 || r.verdictSummary != "" {
			t.Fatal(err, r)
		}
		if got, err := os.ReadFile(o.Verdicts.Out); err != nil || string(got) != original {
			t.Fatal(err, string(got))
		}
	}
}
