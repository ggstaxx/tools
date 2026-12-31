package planfmt

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func statuses(events []TestEvent) []string {
	var out []string
	for _, ev := range events {
		out = append(out, ev.Test+"="+ev.Status)
	}
	return out
}

func TestParseMarkedOutput(t *testing.T) {
	t.Parallel()

	out := "\x16=== RUN   TestSub\n" +
		"no newline\x16=== RUN   TestSub/a\n" +
		"    p_test.go:3: just a log\n" +
		"\x0f    p_test.go:9: bad\n        second line\x0e\n" +
		"\x16--- FAIL: TestSub/a (0.10s)\n" +
		"\x16=== NAME  TestSub\n" +
		"--- PASS: TestFromChildProcess (0.00s)\n" +
		"\x16--- FAIL: TestSub (0.20s)\n" +
		"\x16=== NAME  \n" +
		"\x16FAIL\n"
	times, events := ParseTestOutput("p", out, time.Second, errors.New("exit status 1"))
	if got := statuses(events); !slices.Equal(got, []string{"TestSub/a=fail", "TestSub=fail"}) {
		t.Fatalf("events = %v", got)
	}
	if _, ok := times["TestSub/a"]; ok || times["TestSub"] != 200*time.Millisecond {
		t.Fatalf("times = %v", times)
	}
	sub, top := events[0], events[1]
	if sub.File != "p_test.go" || sub.Line != 9 || sub.Detail != "p_test.go:9: bad" || !strings.Contains(sub.Output, "second line") {
		t.Fatalf("subtest failure = %+v", sub)
	}
	if top.Line != 9 || top.Detail != "a: p_test.go:9: bad" {
		t.Fatalf("parent does not name the failing subtest: %+v", top)
	}
	display := DisplayTestOutput(out)
	if strings.ContainsAny(display, "\x16\x0e\x0f") || !strings.Contains(display, "no newline\n=== RUN   TestSub/a\n") {
		t.Fatalf("display = %q", display)
	}
}

func TestParseCrashReportsRunningTests(t *testing.T) {
	t.Parallel()

	started := "\x16=== RUN   TestDone\n\x16--- PASS: TestDone (0.00s)\n" +
		"\x16=== RUN   TestWaiting\n\x16=== PAUSE TestWaiting\n" +
		"\x16=== RUN   TestCulprit\n"
	for name, tc := range map[string]struct{ tail, status string }{
		"timeout": {"panic: test timed out after 1s\n\trunning tests:\n", "timeout"},
		"exit":    {"", "no_event"},
	} {
		_, events := ParseTestOutput("p", started+tc.tail, time.Second, errors.New("exit status 2"))
		if got := statuses(events); !slices.Equal(got, []string{"TestDone=pass", "TestCulprit=fail", "=" + tc.status}) {
			t.Errorf("%s: events = %v", name, got)
		}
	}
}

func TestFailureOutputIsCapped(t *testing.T) {
	t.Parallel()
	out := "\x16=== RUN   TestBig\n" + strings.Repeat("line\n", 100_000) + "\x16--- FAIL: TestBig (0.00s)\n"
	_, events := ParseTestOutput("p", out, 0, errors.New("exit status 1"))
	if n := len(events[0].Output); n == 0 || n > maxEventOutput+100 {
		t.Fatalf("captured %d bytes", n)
	}
}
