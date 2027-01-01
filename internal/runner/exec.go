package runner

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

// executePartWithRetry runs p and, when it fails, reruns what is not settled:
// tests that failed plus tests a crash, timeout, or early exit kept from
// reporting a result. A part only passes once every one of its tests has.
func executePartWithRetry(ctx context.Context, p part, o Options) (observations, []planfmt.TestEvent, string, []FlakyRecord, error) {
	if p.match != nil {
		if cached := p.match.probeHit(ctx); len(cached) > 0 {
			return observations{}, cached, "", nil, nil
		}
		// WaitDelay is never a clean exit for a verdict.
		o.StrictWait = true
	}
	began := time.Now()
	times, events, out, err := p.exec(ctx, o)
	if errors.Is(err, context.Canceled) {
		return observations{}, nil, "", nil, err
	}
	if p.match != nil {
		if verdictErr := p.match.finish(ctx, events, time.Since(began), err); verdictErr != nil {
			err = errors.Join(err, verdictErr)
			o.Retry = 0
		}
	}
	firstFailed := make(map[string]bool)
	for i := range events {
		ev := &events[i]
		if ev.Contradiction {
			ev.FirstAttemptFailed = true
			firstFailed[ev.Test] = true
			firstFailed[ev.Parent] = true
		}
	}
	var obs observations
	obs.observeAttempt(p, times, events)
	if err == nil || o.Retry <= 0 || ctx.Err() != nil {
		return obs, events, out, nil, err
	}

	// A mixed process can die before reporting a previously failed spot
	// parent. Keep its last explicit failure until a result settles it.
	spotFailures := make(map[string]planfmt.TestEvent)
	var settled []planfmt.TestEvent
	var flakies []FlakyRecord
	failedOnce := map[string]struct{}{}
	pkgFailure := false // a failure no single test accounts for
	cur := p
	attempt := 0

	// settle records final results, marking tests that failed before as flaky.
	settle := func(evs []planfmt.TestEvent) {
		for _, ev := range evs {
			if ev.Test == ev.Parent {
				delete(spotFailures, ev.Test)
			}
			ev.FirstAttemptFailed = firstFailed[ev.Test]
			if _, failed := failedOnce[ev.Test]; failed && ev.Test != "" && ev.Test == ev.Parent {
				if ev.Status == "pass" {
					ev.Status = "flaky"
					ev.Detail = fmt.Sprintf("passed on retry %d/%d", attempt, o.Retry)
				}
				if ev.Status == "flaky" {
					fl := FlakyRecord{Package: p.ImportPath, Test: ev.Test}
					if !slices.Contains(flakies, fl) {
						flakies = append(flakies, fl)
					}
				}
			}
			settled = append(settled, ev)
		}
	}

	for err != nil && attempt < o.Retry && ctx.Err() == nil {
		for _, ev := range events {
			if ev.SpotCheck && ev.Test == ev.Parent && ev.Status == "fail" && !ev.Unfinished {
				spotFailures[ev.Test] = ev
			}
		}
		rerun := unsettledTests(cur.tests, events, o.Count)
		failed := failedTopLevelTests(events)
		for _, name := range failed {
			failedOnce[name] = struct{}{}
		}
		if len(failed) == 0 {
			pkgFailure = true
		}
		next := part{pkg: p.pkg, tests: rerun, spot: p.spotOnly(rerun)}
		if len(rerun) == 0 || len(rerun) == len(cur.tests) {
			// Nothing to single out: repeat the same run.
			next = cur
		} else {
			if runArgBytes(next.runRegexp()) > planfmt.MaxRunArgBytes {
				err = fmt.Errorf("retry -run exceeds %d bytes", planfmt.MaxRunArgBytes)
				break
			}
			keep := make(map[string]struct{}, len(rerun))
			for _, name := range rerun {
				keep[name] = struct{}{}
			}
			var done []planfmt.TestEvent
			for _, ev := range events {
				if _, again := keep[ev.Parent]; !again && ev.Test != "" {
					done = append(done, ev)
				}
			}
			settle(done)
		}
		attempt++
		cur = next
		var rTimes map[string]time.Duration
		rTimes, events, out, err = cur.exec(ctx, o)
		obs.observeAttempt(cur, rTimes, events)
		for _, e := range events {
			if e.Contradiction {
				firstFailed[e.Test] = true
				firstFailed[e.Parent] = true
			}
		}
	}

	settle(events)
	for _, name := range p.tests {
		if ev, ok := spotFailures[name]; ok {
			settle([]planfmt.TestEvent{ev})
		}
	}
	if err != nil {
		return obs, settled, out, flakies, err
	}
	if pkgFailure || len(flakies) == 0 {
		flakies = append(flakies, FlakyRecord{Package: p.ImportPath, Test: "(package)"})
		settled = append(settled, planfmt.TestEvent{
			Package: p.ImportPath,
			Status:  "flaky",
			Detail:  fmt.Sprintf("passed on retry %d/%d", attempt, o.Retry),
		})
	}
	return obs, settled, out, flakies, nil
}

// unsettledTests returns the tests of planned that failed or reported fewer
// than count results.
func unsettledTests(planned []string, events []planfmt.TestEvent, count int) []string {
	results := make(map[string]int, len(planned))
	failed := make(map[string]bool)
	for _, ev := range events {
		if ev.Test == "" || ev.Test != ev.Parent {
			continue
		}
		results[ev.Test]++
		if failedEvent(ev) {
			failed[ev.Test] = true
		}
	}
	var out []string
	for _, name := range planned {
		if failed[name] || results[name] < planfmt.ExpectedTestRuns(name, count) {
			out = append(out, name)
		}
	}
	return out
}

func failedTopLevelTests(events []planfmt.TestEvent) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, ev := range events {
		if failedEvent(ev) && ev.Test != "" && ev.Test == ev.Parent {
			if _, ok := seen[ev.Test]; !ok {
				seen[ev.Test] = struct{}{}
				out = append(out, ev.Test)
			}
		}
	}
	slices.Sort(out)
	return out
}

func failedEvent(ev planfmt.TestEvent) bool {
	switch ev.Status {
	case "fail", "panic", "timeout", "no_event":
		return true
	}
	return false
}

func (o Options) emitFailureAnnotations(repoRoot string, p *pkg, events []planfmt.TestEvent, execErr error) {
	emitted := false
	for _, ev := range events {
		if ev.Contradiction && ev.Test == ev.Parent {
			title := "SOUNDNESS CONTRADICTION "
			if ev.VerdictContradiction {
				title = "VERDICT CONTRADICTION "
			}
			o.emitGHAAnnotation("error", annotationFile(repoRoot, p.Dir, ev.File), ev.Line, title+p.ImportPath+" "+ev.Test, cmp.Or(ev.Detail, execErr.Error()))
			emitted = true
			continue
		}
		switch ev.Status {
		case "fail":
			if ev.Test != "" && ev.Test == ev.Parent {
				file := annotationFile(repoRoot, p.Dir, ev.File)
				o.emitGHAAnnotation("error", file, ev.Line, fmt.Sprintf("FAIL %s %s", p.ImportPath, ev.Test), cmp.Or(ev.Detail, execErr.Error()))
				emitted = true
			}
		case "panic", "timeout", "no_event":
			o.emitGHAAnnotation("error", "", 0, fmt.Sprintf("%s %s", strings.ToUpper(ev.Status), p.ImportPath), cmp.Or(ev.Detail, execErr.Error()))
			emitted = true
		}
	}
	if !emitted && execErr != nil {
		o.emitGHAAnnotation("error", "", 0, "FAIL "+p.ImportPath, execErr.Error())
	}
}

// annotationFile turns a file name printed by package testing (a base name)
// into a repository-relative path, or "" when it is not a file of the package.
func annotationFile(repoRoot, pkgDir, file string) string {
	if file == "" {
		return ""
	}
	abs := file
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(pkgDir, filepath.FromSlash(file))
	}
	if _, err := os.Stat(abs); err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(repoRoot); err == nil {
		repoRoot = resolved
	}
	rel, err := filepath.Rel(repoRoot, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
}

func (o Options) emitGHAAnnotation(level, file string, line int, title, msg string) {
	props := "title=" + escapeGHAProp(title)
	if file != "" && line > 0 {
		props = fmt.Sprintf("file=%s,line=%d,%s", escapeGHAProp(file), line, props)
	}
	fmt.Fprintf(o.Stdout, "::%s %s::%s\n", level, props, escapeGHAMsg(firstLine(msg)))
}

func escapeGHAMsg(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func escapeGHAProp(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return strings.TrimSpace(line)
	}
	return s
}

func (p part) exec(ctx context.Context, o Options) (map[string]time.Duration, []planfmt.TestEvent, string, error) {
	args := []string{
		planfmt.VerboseFlag,
		"-test.count", strconv.Itoa(o.Count),
		"-test.timeout", o.Timeout.String(),
		"-test.parallel", strconv.Itoa(max(2*runtime.NumCPU()/o.Jobs, 2)),
	}
	if !p.allTests {
		expr := p.runRegexp()
		if runArgBytes(expr) > planfmt.MaxRunArgBytes {
			return nil, nil, "", fmt.Errorf("-run argument exceeds %d bytes", planfmt.MaxRunArgBytes)
		}
		args = append(args, "-test.run", expr)
	}
	if o.Short {
		args = append(args, "-test.short")
	}
	cmd := o.command(ctx, p.bin, args...)
	// Only discard a process actually stopped by the supervisor. The context
	// can also be canceled after a genuine failure has already exited.
	killed := false
	if p.match != nil && cmd.Cancel != nil {
		kill := cmd.Cancel
		cmd.Cancel = func() error {
			err := kill()
			killed = err == nil
			return err
		}
	}
	cmd.Dir = p.Dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second
	began := time.Now()
	err := cmd.Run()
	wall := time.Since(began)
	if !o.StrictWait && errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	outStr := out.String()
	// A package with no runnable declarations is rechecked in one
	// unfiltered process. Require the testing harness's framed PASS.
	if len(p.tests) == 0 && p.allTests && err == nil {
		if !strings.Contains(outStr, "\x16PASS\n") {
			err = errors.New("missing package PASS from m.Run")
		} else {
			p.emptyVerified = true
		}
	}
	times, events := planfmt.ParseTestOutput(p.ImportPath, outStr, wall, err)
	if killed {
		// Keep explicit failures reported before the kill, never inferred ones.
		events = slices.DeleteFunc(events, func(e planfmt.TestEvent) bool { return e.Unfinished || e.Status == "no_event" })
		if !slices.ContainsFunc(events, failedEvent) {
			return nil, nil, "", context.Canceled
		}
	} else {
		events, err = p.checkAttempt(events, o.Count, err)
	}
	flags := o.goFlags()
	for i := range events {
		events[i].Detail = indexfmt.RedactGoFlagsWithValue(events[i].Detail, flags)
		events[i].Output = indexfmt.RedactGoFlagsWithValue(events[i].Output, flags)
	}
	return times, events, indexfmt.RedactGoFlagsWithValue(planfmt.DisplayTestOutput(outStr), flags), err
}

// checkAttempt runs before retries can discard evidence. A mixed no_split
// process may die while an unrelated spot test is running in parallel.
// Only explicit test failures are attributable in that case.
func (p part) checkAttempt(events []planfmt.TestEvent, count int, err error) ([]planfmt.TestEvent, error) {
	mixed := !p.spot && len(p.spotSet) > 0 && slices.ContainsFunc(p.tests, func(name string) bool { return p.spotSet[name] })
	unattributed := mixed || (p.spot && len(p.tests) > 1)
	if unattributed {
		events = slices.DeleteFunc(events, func(ev planfmt.TestEvent) bool {
			return ev.Unfinished && p.spotSet[ev.Parent]
		})
	}
	results := make(map[string]int, len(p.tests))
	packageFailure := false
	for i := range events {
		ev := &events[i]
		if ev.Test == "" {
			packageFailure = true
			continue
		}
		if ev.Test == ev.Parent {
			results[ev.Test]++
		}
		if failedEvent(*ev) && err == nil {
			err = fmt.Errorf("%s failed despite successful process exit", ev.Test)
		}
		if p.spotSet[ev.Parent] {
			ev.SpotCheck = true
			ev.Contradiction = failedEvent(*ev)
			if ev.Status == "skip" {
				ev.Detail = "unverified (skipped spot check)"
			}
		}
	}
	// TestMain may exit successfully without invoking m.Run. A successful
	// process alone is never evidence that the requested tests completed.
	for _, name := range p.tests {
		if results[name] >= planfmt.ExpectedTestRuns(name, count) {
			continue
		}
		detail := "missing terminal result for " + name
		if err == nil {
			err = errors.New(detail)
		}
		if p.spot && !unattributed {
			events = append(events, planfmt.TestEvent{Package: p.ImportPath, Test: name, Parent: name, Status: "no_event", Detail: detail, SpotCheck: true, Contradiction: true})
		} else if !packageFailure {
			events = append(events, planfmt.TestEvent{Package: p.ImportPath, Status: "no_event", Detail: detail})
			packageFailure = true
		}
	}
	if packageFailure {
		for i := range events {
			if events[i].Test != "" {
				continue
			}
			switch {
			case mixed:
				events[i].ProcessScope = "mixed"
			case p.spot:
				events[i].ProcessScope = "spot"
			default:
				events[i].ProcessScope = "impacted"
			}
		}
	}
	if unattributed && packageFailure {
		err = fmt.Errorf("unattributed package failure: %w", err)
		for i := range events {
			if events[i].Test == "" {
				events[i].Detail = "unattributed package failure: " + events[i].Detail
			}
		}
	}
	return events, err
}

// observations includes every attempt, even when the public event stream
// reports only a settled retry. Each parent belongs to exactly one part.
type observations struct {
	samples  map[string]timingSample
	outcomes map[string]outcome
	wildcard bool
}

type outcome struct {
	subtests        []string
	partial         bool
	passes          int
	unclean, failed bool
}

// A missing result in a singleton process taints its next timing sample
// without manufacturing a duration or a public test failure.
func (r *observations) observeAttempt(p part, times map[string]time.Duration, events []planfmt.TestEvent) {
	r.observe(times, events)
	if p.probe {
		clear(r.samples)
	}
	for _, name := range p.tests {
		if p.partial[name] {
			v := r.outcomes[name]
			v.partial = true
			r.outcomes[name] = v
			delete(r.samples, name)
			delete(r.samples, planfmt.SetupTimingKey)
		}
	}
	if len(p.tests) == 1 && slices.ContainsFunc(events, func(e planfmt.TestEvent) bool { return e.Test == "" && e.Status == "no_event" }) {
		name := p.tests[0]
		v := r.outcomes[name]
		v.failed = true
		r.outcomes[name] = v
	}
}

func (r *observations) observe(times map[string]time.Duration, events []planfmt.TestEvent) {
	if r.samples == nil {
		r.samples = map[string]timingSample{}
		r.outcomes = map[string]outcome{}
	}
	if setup, ok := times[planfmt.SetupTimingKey]; ok {
		r.samples[planfmt.SetupTimingKey] = timingSample{Duration: clamp(setup)}
	}
	for _, e := range events {
		name := planfmt.TopLevelParent(e.Test)
		v := r.outcomes[name]
		v.unclean = v.unclean || e.Unfinished
		if e.Status == "fail" && !e.Unfinished {
			if path, ok := strings.CutPrefix(e.Test, name+"/"); ok && path != "" {
				v.subtests = append(v.subtests, path)
			}
		}
		_, measured := times[name]
		switch {
		case e.Cached || e.Status == "cached":
			v.unclean = true
			measured = false
		case e.Status == "panic" || e.Status == "timeout" || e.Status == "no_event" || e.Status == "build_fail":
			r.wildcard = true
			v.failed = true
			measured = e.DurationMs > 0
		case e.Status == "fail" || e.Status == "flaky" || e.FirstAttemptFailed:
			v.failed = true
		case e.Status == "pass":
			if name == e.Test {
				v.passes++
			}
		default:
			v.unclean = true
			measured = false
		}
		if name == "" {
			continue
		}
		r.outcomes[name] = v
		// Only actual top-level results appear in times. Use event durations
		// because the parser's map holds just the last result for -count.
		s, seen := r.samples[name]
		if name == e.Test && measured {
			ms := min(max(e.DurationMs, 0), float64(maxTimingDuration/time.Millisecond))
			s.Duration = max(s.Duration, time.Duration(ms*float64(time.Millisecond)))
			seen = true
		}
		if seen {
			s.OnlyIfSlower = v.failed
			r.samples[name] = s
		}
	}
}

func (p *pkg) collect(obs observations) {
	if p.samples == nil {
		p.samples = map[string]timingSample{}
		p.outcomes = map[string]outcome{}
	}
	if setup, ok := obs.samples[planfmt.SetupTimingKey]; ok {
		p.setups = append(p.setups, setup.Duration)
		delete(obs.samples, planfmt.SetupTimingKey)
	}
	maps.Copy(p.samples, obs.samples)
	maps.Copy(p.outcomes, obs.outcomes)
	p.wildcard = p.wildcard || obs.wildcard
}

// Check settled events so an earlier failed attempt cannot supply the
// missing evidence for a passing retry. A parent PASS alone proves nothing.
func (p part) verifySubtests(events []planfmt.TestEvent, count int) error {
	seen := make(map[string]int)
	for _, ev := range events {
		if !ev.Unfinished && !ev.Cached && (ev.Status == "pass" || ev.Status == "fail" || ev.Status == "skip") {
			seen[ev.Test]++
		}
	}
	var missing []string
	for _, name := range p.tests {
		for _, path := range p.previous[name].Subtests {
			full := name + "/" + path
			if seen[full] < planfmt.ExpectedTestRuns(name, count) {
				missing = append(missing, full)
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("unverified: targeted subtest not executed: %s", strings.Join(missing, ", "))
	}
	return nil
}
