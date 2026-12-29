package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestSplitColdWarmSinglePartAndArgLimit(t *testing.T) {
	t.Parallel()

	t.Run("zero_tests", func(t *testing.T) {
		p := &pkg{ImportPath: "example.com/empty"}
		if parts := p.split(nil, 8*time.Second, false); len(parts) != 0 {
			t.Fatalf("got %d parts for 0 tests, want 0", len(parts))
		}
	})

	t.Run("single_part_unfiltered_sets_allTests", func(t *testing.T) {
		p := &pkg{
			ImportPath: "example.com/small",
			tests:      []string{"TestA", "TestB", "TestC"},
		}
		parts := p.split(nil, 8*time.Second, false)
		if len(parts) != 1 || !parts[0].allTests {
			t.Fatalf("expected 1 part with allTests=true, got %+v", parts)
		}
	})

	t.Run("single_part_filtered_keeps_explicit_filter", func(t *testing.T) {
		p := &pkg{
			ImportPath: "example.com/small",
			tests:      []string{"TestA", "TestB"},
		}
		parts := p.split(nil, 8*time.Second, true)
		if len(parts) != 1 || parts[0].allTests {
			t.Fatalf("expected 1 part with allTests=false, got %+v", parts)
		}
	})

	t.Run("no_split_keeps_large_package_together_unfiltered", func(t *testing.T) {
		tests := make([]string, 60)
		for i := range tests {
			tests[i] = fmt.Sprintf("TestCase%03d", i)
		}
		p := &pkg{ImportPath: "example.com/gpu", tests: tests}
		parts := p.singlePart(nil, false)
		if len(parts) != 1 || !parts[0].allTests || len(parts[0].tests) != 60 {
			t.Fatalf("unexpected singlePart: %+v", parts)
		}
	})

	t.Run("caps_run_arg_bytes", func(t *testing.T) {
		tests := make([]string, 2000)
		for i := range tests {
			tests[i] = fmt.Sprintf("TestVeryLongDescriptiveNameForArgLimit_%04d", i)
		}
		p := &pkg{ImportPath: "example.com/huge", tests: tests}
		took := make(map[string]time.Duration, len(tests))
		for _, name := range tests {
			took[name] = time.Millisecond
		}
		parts := p.split(took, 10*time.Second, true)
		if len(parts) < 3 {
			t.Fatalf("expected >= 3 parts to satisfy MaxRunArgBytes, got %d", len(parts))
		}
		var seen []string
		for i, pt := range parts {
			if n := len(pt.runRegexp()); n > planfmt.MaxRunArgBytes+8 {
				t.Fatalf("part %d runRegexp length %d exceeds cap %d", i, n, planfmt.MaxRunArgBytes)
			}
			seen = append(seen, pt.tests...)
		}
		slices.Sort(seen)
		slices.Sort(tests)
		if !slices.Equal(seen, tests) {
			t.Fatalf("byte-capped split lost or duplicated tests")
		}
	})
}

func TestWriteAndAppendSummary(t *testing.T) {
	t.Parallel()

	o := options{slowest: 2, title: "test-core"}
	stats := runStats{
		ok:         false,
		packages:   5,
		parts:      10,
		elapsed:    12500 * time.Millisecond,
		built:      2100 * time.Millisecond,
		failedPkgs: []string{"example.com/mod/pkg/a", "example.com/mod"},
		modPrefix:  "example.com/mod",
		results: map[string]map[string]time.Duration{
			"example.com/mod/pkg/a": {
				planfmt.SetupTimingKey: 200 * time.Millisecond,
				"TestSlow":             9500 * time.Millisecond,
				"TestFast":             100 * time.Millisecond,
				"TestMid":              3200 * time.Millisecond,
			},
		},
	}

	var buf bytes.Buffer
	if err := writeSummary(&buf, o, stats); err != nil {
		t.Fatalf("writeSummary: %v", err)
	}
	got := buf.String()
	for _, want := range []string{
		"### test-core",
		"`FAIL` — 5 packages in 10 parts, 12.5s (2.1s building)",
		"- `pkg/a`",
		"- `.`",
		"| 9.50 | `pkg/a` | `TestSlow` |",
		"| 3.20 | `pkg/a` | `TestMid` |",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "TestFast") {
		t.Fatalf("summary exceeded slowest=2 limit:\n%s", got)
	}

	path := filepath.Join(t.TempDir(), "summary.md")
	if err := appendSummary(path, o, stats); err != nil {
		t.Fatalf("appendSummary: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "### test-core") {
		t.Fatalf("appendSummary output invalid: err=%v data=%q", err, data)
	}
}
