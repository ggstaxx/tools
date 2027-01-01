package planfmt

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// VerboseFlag makes a test binary print Go's own framing markers (the format
// cmd/test2json consumes), so result lines stay recognizable even when a test
// prints without a trailing newline or echoes another test binary's output.
const VerboseFlag = "-test.v=test2json"

// Framing bytes emitted by package testing in -test.v=test2json mode.
const (
	markFraming  = 'V' &^ '@' // ^V: start of a framing line
	markErrBegin = 'O' &^ '@' // ^O: start of t.Error/t.Fatal output
	markErrEnd   = 'N' &^ '@' // ^N: end of t.Error/t.Fatal output
	markEscape   = '[' &^ '@' // ^[: next byte is literal
)

// maxEventOutput caps the captured log attached to one failure event.
const maxEventOutput = 16 * 1024

var (
	resultLine   = regexp.MustCompile(`^(\s*)--- (PASS|FAIL|SKIP): ([^\s/]\S*) \((\d+\.\d+)s\)`)
	stateLine    = regexp.MustCompile(`^=== (RUN|PAUSE|CONT|NAME)\s+(\S*)`)
	locationLine = regexp.MustCompile(`^\s*([^\s:]+\.go):(\d+): (.*)$`)
)

// TopLevelParent returns the top-level test name for a possibly nested subtest.
func TopLevelParent(name string) string {
	if i := strings.IndexByte(name, '/'); i > 0 {
		return name[:i]
	}
	return name
}

type outputLine struct {
	text    string
	framed  bool // may carry a "=== RUN" / "--- PASS" framing record
	isError bool // starts t.Error/t.Fatal output
}

// splitTestOutput splits raw output into display lines. In marked output only
// text following a ^V marker is framing; in plain -v output any line may be.
func splitTestOutput(out string) (lines []outputLine, marked bool) {
	marked = strings.Contains(out, "\x16=== ") || strings.Contains(out, "\x16--- ")
	if !marked {
		for line := range strings.SplitSeq(out, "\n") {
			lines = append(lines, outputLine{text: strings.TrimRight(line, "\r"), framed: true})
		}
		return lines, false
	}
	for raw := range strings.SplitSeq(out, "\n") {
		cur := outputLine{}
		var b strings.Builder
		for i := 0; i < len(raw); i++ {
			switch c := raw[i]; {
			case c == markEscape && i+1 < len(raw) && isMark(raw[i+1]):
				i++
				b.WriteByte(raw[i])
			case c == markFraming:
				if b.Len() > 0 {
					cur.text = b.String()
					lines = append(lines, cur)
					b.Reset()
				}
				cur = outputLine{framed: true}
			case c == markErrBegin:
				cur.isError = true
			case c == markErrEnd:
			default:
				b.WriteByte(c)
			}
		}
		cur.text = strings.TrimRight(b.String(), "\r")
		lines = append(lines, cur)
	}
	return lines, true
}

func isMark(b byte) bool {
	return b == markFraming || b == markErrBegin || b == markErrEnd || b == markEscape
}

// DisplayTestOutput removes framing markers so output reads like `go test -v`.
func DisplayTestOutput(out string) string {
	lines, marked := splitTestOutput(out)
	if !marked {
		return out
	}
	var b strings.Builder
	b.Grow(len(out))
	for i, l := range lines {
		if l.framed && strings.TrimSpace(l.text) == "=== NAME" {
			continue // "no test is current", only of use to parsers
		}
		b.WriteString(l.text)
		if i < len(lines)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// ParseTestOutput parses verbose test output into top-level timings and
// structured execution events (pass, fail, skip, subtests with parent
// normalization, panics, timeouts, and missing-event failures). Failure events
// carry the first error location and the captured log. When a marked process
// dies, every top-level test that was running without a result is reported as
// failed, so a crash can never make a test silently disappear.
func ParseTestOutput(importPath, out string, wall time.Duration, execErr error) (map[string]time.Duration, []TestEvent) {
	times := map[string]time.Duration{}
	rest := wall
	var events []TestEvent
	var panicLine string
	panicAt := -1
	hasTimeout := false
	sawTopLevelFail := false

	lines, marked := splitTestOutput(out)
	logs := map[string][]outputLine{}
	running := map[string]bool{}
	var started []string
	current := ""

	for i, l := range lines {
		if strings.HasPrefix(l.text, "panic:") || strings.HasPrefix(l.text, "fatal error:") {
			if panicAt < 0 {
				panicAt, panicLine = i, l.text
			}
			if strings.HasPrefix(l.text, "panic: test timed out after ") {
				hasTimeout = true
				panicAt, panicLine = i, l.text
			}
		}
		if l.framed {
			if m := stateLine.FindStringSubmatch(l.text); m != nil {
				current = m[2]
				if m[1] != "NAME" && current != "" && !strings.Contains(current, "/") {
					if _, seen := running[current]; !seen {
						started = append(started, current)
					}
					running[current] = m[1] != "PAUSE"
				}
				continue
			}
			if m := resultLine.FindStringSubmatch(l.text); m != nil {
				indent, verdict, name, secsStr := m[1], m[2], m[3], m[4]
				secs, _ := strconv.ParseFloat(secsStr, 64)
				d := time.Duration(secs * float64(time.Second))
				status := strings.ToLower(verdict)
				parent := TopLevelParent(name)
				current = name
				events = append(events, TestEvent{
					Package:    importPath,
					Test:       name,
					Parent:     parent,
					Status:     status,
					DurationMs: secs * 1000,
				})
				// Marked subtest results are not indented, so use the name there.
				topLevel := indent == ""
				if marked {
					topLevel = name == parent
				}
				if topLevel {
					running[name] = false
					if status == "fail" {
						sawTopLevelFail = true
					}
					if status == "pass" || status == "fail" {
						times[name] = d
						rest -= d
					}
				}
				continue
			}
		}
		if current != "" {
			logs[current] = append(logs[current], l)
		}
	}
	times[SetupTimingKey] = max(rest, 0)

	if execErr != nil {
		if marked {
			reason := execErr.Error()
			if panicLine != "" {
				reason = panicLine
			}
			for _, name := range started {
				if running[name] {
					events = append(events, TestEvent{
						Package:    importPath,
						Test:       name,
						Parent:     name,
						Status:     "fail",
						Unfinished: true,
						Detail:     "test did not finish: " + reason,
					})
				}
			}
		}
		status := ""
		switch {
		case hasTimeout:
			status = "timeout"
		case panicAt >= 0:
			status = "panic"
		case !sawTopLevelFail:
			status = "no_event"
		}
		if status != "" {
			ev := TestEvent{Package: importPath, Status: status, Detail: execErr.Error()}
			if panicAt >= 0 {
				ev.Detail = panicLine + " (" + execErr.Error() + ")"
				ev.Output = joinCapped(lines[panicAt:])
			}
			events = append(events, ev)
		}
	}
	attachFailureDetails(events, logs)
	return times, events
}

// attachFailureDetails fills Detail, File, Line, and Output of failed tests
// from their logs; parents without their own error inherit a subtest's.
func attachFailureDetails(events []TestEvent, logs map[string][]outputLine) {
	for i := range events {
		ev := &events[i]
		if ev.Status != "fail" || ev.Test == "" {
			continue
		}
		log := logs[ev.Test]
		ev.Output = joinCapped(log)
		var located bool
		for _, l := range log {
			m := locationLine.FindStringSubmatch(l.text)
			if m == nil || (located && !l.isError) {
				continue
			}
			line, err := strconv.Atoi(m[2])
			if err != nil {
				continue
			}
			ev.File, ev.Line = m[1], line
			if !strings.HasPrefix(ev.Detail, "test did not finish") {
				ev.Detail = m[1] + ":" + m[2] + ": " + m[3]
			}
			located = true
			if l.isError {
				break
			}
		}
		if ev.Detail == "" {
			for _, l := range log {
				if strings.HasPrefix(l.text, "panic:") {
					ev.Detail = l.text
					break
				}
			}
		}
	}
	for i := range events {
		ev := &events[i]
		if ev.Status != "fail" || ev.Test == "" || ev.Detail != "" {
			continue
		}
		for _, sub := range events {
			if sub.Status == "fail" && sub.Detail != "" && strings.HasPrefix(sub.Test, ev.Test+"/") {
				ev.Detail = strings.TrimPrefix(sub.Test, ev.Test+"/") + ": " + sub.Detail
				ev.File, ev.Line = sub.File, sub.Line
				if strings.TrimSpace(ev.Output) == "" {
					ev.Output = sub.Output
				}
				break
			}
		}
	}
}

func joinCapped(lines []outputLine) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.text)
		b.WriteByte('\n')
	}
	s := strings.TrimRight(b.String(), "\n")
	if len(s) <= maxEventOutput {
		return s
	}
	const head = maxEventOutput / 4
	return strings.ToValidUTF8(s[:head]+"\n... output truncated ...\n"+s[len(s)-(maxEventOutput-head):], "")
}
