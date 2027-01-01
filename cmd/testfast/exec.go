package main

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
func executePartWithRetry(ctx context.Context, p part, o options) (map[string]time.Duration, []planfmt.TestEvent, string, []flakyRecord, error) {
	times, events, out, err := p.exec(ctx, o)
	if err == nil || o.retry <= 0 || ctx.Err() != nil {
		return times, events, out, nil, err
	}

	var settled []planfmt.TestEvent
	var flakies []flakyRecord
	failedOnce := map[string]struct{}{}
	pkgFailure := false // a failure no single test accounts for
	cur := p
	attempt := 0

	// settle records final results, marking tests that failed before as flaky.
	settle := func(evs []planfmt.TestEvent) {
		for _, ev := range evs {
			if _, failed := failedOnce[ev.Test]; failed && ev.Test != "" && ev.Test == ev.Parent {
				if ev.Status == "pass" {
					ev.Status = "flaky"
					ev.Detail = fmt.Sprintf("passed on retry %d/%d", attempt, o.retry)
				}
				if ev.Status == "flaky" {
					fl := flakyRecord{pkg: p.ImportPath, test: ev.Test}
					if !slices.Contains(flakies, fl) {
						flakies = append(flakies, fl)
					}
				}
			}
			settled = append(settled, ev)
		}
	}

	for err != nil && attempt < o.retry && ctx.Err() == nil {
		rerun := unsettledTests(cur.tests, events, o.count)
		failed := failedTopLevelTests(events)
		for _, name := range failed {
			failedOnce[name] = struct{}{}
		}
		if len(failed) == 0 {
			pkgFailure = true
		}
		next := part{pkg: p.pkg, tests: rerun, subSuffix: p.subSuffix}
		if len(rerun) == 0 || len(rerun) == len(cur.tests) || len(next.runRegexp()) > planfmt.MaxRunArgBytes {
			// Nothing to single out (or too much to name): repeat the same run.
			next = cur
		} else {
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
		maps.Copy(times, rTimes)
	}

	if err != nil {
		return times, append(settled, events...), out, flakies, err
	}
	settle(events)
	if pkgFailure || len(flakies) == 0 {
		flakies = append(flakies, flakyRecord{pkg: p.ImportPath, test: "(package)"})
		settled = append(settled, planfmt.TestEvent{
			Package: p.ImportPath,
			Status:  "flaky",
			Detail:  fmt.Sprintf("passed on retry %d/%d", attempt, o.retry),
		})
	}
	return times, settled, out, flakies, nil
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
		if ev.Status == "fail" {
			failed[ev.Test] = true
		}
	}
	var out []string
	for _, name := range planned {
		if failed[name] || results[name] < count {
			out = append(out, name)
		}
	}
	return out
}

func failedTopLevelTests(events []planfmt.TestEvent) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, ev := range events {
		if ev.Status == "fail" && ev.Test != "" && ev.Test == ev.Parent {
			if _, ok := seen[ev.Test]; !ok {
				seen[ev.Test] = struct{}{}
				out = append(out, ev.Test)
			}
		}
	}
	slices.Sort(out)
	return out
}

func emitFailureAnnotations(repoRoot string, p *pkg, events []planfmt.TestEvent, execErr error) {
	emitted := false
	for _, ev := range events {
		switch ev.Status {
		case "fail":
			if ev.Test != "" && ev.Test == ev.Parent {
				file := annotationFile(repoRoot, p.Dir, ev.File)
				emitGHAAnnotation("error", file, ev.Line, fmt.Sprintf("FAIL %s %s", p.ImportPath, ev.Test), cmp.Or(ev.Detail, execErr.Error()))
				emitted = true
			}
		case "panic", "timeout", "no_event":
			emitGHAAnnotation("error", "", 0, fmt.Sprintf("%s %s", strings.ToUpper(ev.Status), p.ImportPath), cmp.Or(ev.Detail, execErr.Error()))
			emitted = true
		}
	}
	if !emitted && execErr != nil {
		emitGHAAnnotation("error", "", 0, "FAIL "+p.ImportPath, execErr.Error())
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

func emitGHAAnnotation(level, file string, line int, title, msg string) {
	props := "title=" + escapeGHAProp(title)
	if file != "" && line > 0 {
		props = fmt.Sprintf("file=%s,line=%d,%s", escapeGHAProp(file), line, props)
	}
	fmt.Printf("::%s %s::%s\n", level, props, escapeGHAMsg(firstLine(msg)))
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

func (p part) exec(ctx context.Context, o options) (map[string]time.Duration, []planfmt.TestEvent, string, error) {
	args := []string{
		planfmt.VerboseFlag,
		"-test.count", strconv.Itoa(o.count),
		"-test.timeout", o.timeout.String(),
		"-test.parallel", strconv.Itoa(max(2*runtime.NumCPU()/o.jobs, 2)),
	}
	if !p.allTests {
		args = append(args, "-test.run", p.runRegexp())
	}
	if o.short {
		args = append(args, "-test.short")
	}
	cmd := exec.CommandContext(ctx, p.bin, args...)
	cmd.Dir = p.Dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 10 * time.Second
	began := time.Now()
	err := cmd.Run()
	wall := time.Since(began)
	if !o.strictWait && errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	outStr := out.String()
	times, events := planfmt.ParseTestOutput(p.ImportPath, outStr, wall, err)
	for i := range events {
		events[i].Detail = indexfmt.RedactGoFlags(events[i].Detail)
		events[i].Output = indexfmt.RedactGoFlags(events[i].Output)
	}
	return times, events, indexfmt.RedactGoFlags(planfmt.DisplayTestOutput(outStr)), err
}
