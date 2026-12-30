// Package planfmt defines the shared on-disk contracts exchanged between
// cmd/testimpact and cmd/testfast: impact plans and structured per-test events.
package planfmt

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// SchemaVersion is the on-disk schema version shared by plans and indexes.
	SchemaVersion = 2

	// MaxRunArgBytes keeps each process's -test.run regular expression well
	// below Linux's 128 KiB MAX_ARG_STRLEN and Windows' 32 KiB CreateProcess limit.
	MaxRunArgBytes = 24 * 1024

	// SetupTimingKey stores per-process setup/teardown overhead in timing maps.
	SetupTimingKey = "setup"
)

// Plan describes how testfast should compile or execute each package.
type Plan struct {
	SchemaVersion  int                    `json:"schema_version"`
	Mode           string                 `json:"mode"` // "impact" | "full" | "shadow"
	BaseCommit     string                 `json:"base_commit,omitempty"`
	HeadCommit     string                 `json:"head_commit,omitempty"`
	FallbackReason string                 `json:"fallback_reason,omitempty"`
	Packages       map[string]PackagePlan `json:"packages"`
}

// PackagePlan controls compilation and execution of a single Go package.
type PackagePlan struct {
	Mode   string   `json:"mode"` // "all" | "select" | "build_only"
	Tests  []string `json:"tests,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

// TestEvent is a structured per-test or package-level execution record written
// as JSON Lines by testfast -events and consumed by testimpact shadow.
type TestEvent struct {
	Package    string  `json:"package"`
	Test       string  `json:"test,omitempty"`
	Parent     string  `json:"parent,omitempty"`
	Status     string  `json:"status"` // pass | fail | skip | build_fail | panic | timeout | no_event
	DurationMs float64 `json:"duration_ms,omitempty"`
	Detail     string  `json:"detail,omitempty"`
}

// ReadPlan loads and validates a Plan JSON file.
func ReadPlan(path string) (*Plan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read plan: %w", err)
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("decode plan: %w", err)
	}
	if p.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("unsupported plan schema_version %d (want %d)", p.SchemaVersion, SchemaVersion)
	}
	switch p.Mode {
	case "impact", "full", "shadow":
	default:
		return nil, fmt.Errorf("unknown plan mode %q", p.Mode)
	}
	if p.Mode == "impact" && len(p.Packages) == 0 {
		return nil, fmt.Errorf("impact plan has empty packages map")
	}
	return &p, nil
}

// WritePlan atomically writes a Plan JSON file.
func WritePlan(path string, p *Plan) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ApplyPackagePlan validates a package's plan entry against the actual tests
// discovered in the compiled test binary. Any unknown test, duplicate test,
// malformed mode, missing package entry, or unexpected empty intersection
// widens safely back to running the full package.
func ApplyPackagePlan(plan *Plan, importPath string, discovered []string) (mode string, selected []string, filtered bool, warning string) {
	if plan == nil || plan.Mode != "impact" {
		return "all", discovered, false, ""
	}
	pp, ok := plan.Packages[importPath]
	if !ok {
		return "all", discovered, false, fmt.Sprintf("package %s missing from impact plan; widening to all", importPath)
	}
	switch pp.Mode {
	case "all":
		return "all", discovered, false, ""
	case "build_only":
		return "build_only", nil, false, ""
	case "select":
		if len(pp.Tests) == 0 {
			return "all", discovered, false, fmt.Sprintf("package %s select plan has no tests; widening to all", importPath)
		}
		available := make(map[string]struct{}, len(discovered))
		for _, t := range discovered {
			available[t] = struct{}{}
		}
		seen := make(map[string]struct{}, len(pp.Tests))
		out := make([]string, 0, len(pp.Tests))
		for _, name := range pp.Tests {
			if name == "" {
				return "all", discovered, false, fmt.Sprintf("package %s select plan contains empty test name; widening to all", importPath)
			}
			if _, dup := seen[name]; dup {
				return "all", discovered, false, fmt.Sprintf("package %s select plan has duplicate test %q; widening to all", importPath, name)
			}
			seen[name] = struct{}{}
			if _, ok := available[name]; !ok {
				return "all", discovered, false, fmt.Sprintf("package %s planned test %q not found in binary inventory; widening to all", importPath, name)
			}
			out = append(out, name)
		}
		if len(out) == 0 {
			return "all", discovered, false, fmt.Sprintf("package %s select intersection is empty; widening to all", importPath)
		}
		slices.Sort(out)
		return "select", out, true, ""
	default:
		return "all", discovered, false, fmt.Sprintf("package %s has unknown plan mode %q; widening to all", importPath, pp.Mode)
	}
}

var resultLine = regexp.MustCompile(`^(\s*)--- (PASS|FAIL|SKIP): ([^\s/]\S*) \((\d+\.\d+)s\)`)

// TopLevelParent returns the top-level test name for a possibly nested subtest.
func TopLevelParent(name string) string {
	if i := strings.IndexByte(name, '/'); i > 0 {
		return name[:i]
	}
	return name
}

// ParseTestOutput parses `go test -v` output into top-level timings and
// structured execution events (pass, fail, skip, subtests with parent
// normalization, panics, timeouts, and missing-event failures).
func ParseTestOutput(importPath, out string, wall time.Duration, execErr error) (map[string]time.Duration, []TestEvent) {
	times := map[string]time.Duration{}
	rest := wall
	var events []TestEvent
	hasPanic := false
	hasTimeout := false
	sawTopLevelFail := false

	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "panic:") || strings.HasPrefix(line, "fatal error:") {
			hasPanic = true
		}
		if strings.HasPrefix(line, "panic: test timed out after ") {
			hasTimeout = true
		}
		m := resultLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		indent, verdict, name, secsStr := m[1], m[2], m[3], m[4]
		secs, _ := strconv.ParseFloat(secsStr, 64)
		d := time.Duration(secs * float64(time.Second))
		status := strings.ToLower(verdict)
		parent := TopLevelParent(name)
		events = append(events, TestEvent{
			Package:    importPath,
			Test:       name,
			Parent:     parent,
			Status:     status,
			DurationMs: secs * 1000,
		})
		if indent == "" {
			if status == "fail" {
				sawTopLevelFail = true
			}
			if status == "pass" || status == "fail" {
				times[name] = d
				rest -= d
			}
		}
	}
	times[SetupTimingKey] = max(rest, 0)

	if execErr != nil {
		switch {
		case hasTimeout:
			events = append(events, TestEvent{
				Package: importPath,
				Status:  "timeout",
				Detail:  execErr.Error(),
			})
		case hasPanic:
			events = append(events, TestEvent{
				Package: importPath,
				Status:  "panic",
				Detail:  execErr.Error(),
			})
		case !sawTopLevelFail:
			events = append(events, TestEvent{
				Package: importPath,
				Status:  "no_event",
				Detail:  execErr.Error(),
			})
		}
	}
	return times, events
}

// WriteEventsJSONL atomically writes structured test events as NDJSON.
func WriteEventsJSONL(path string, events []TestEvent) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, ev := range events {
		if err := enc.Encode(ev); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ReadEventsJSONL reads NDJSON events written by WriteEventsJSONL.
func ReadEventsJSONL(path string) ([]TestEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var events []TestEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev TestEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, fmt.Errorf("decode event line: %w", err)
		}
		events = append(events, ev)
	}
	return events, sc.Err()
}

// ParseTestList extracts unique runnable top-level Test/Fuzz/Example names
// from `pkg.test -test.list`, preserving first-seen order.
func ParseTestList(out string) []string {
	var tests []string
	seen := make(map[string]struct{})
	for line := range strings.SplitSeq(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.ContainsAny(name, " \t") {
			continue
		}
		if IsRunnableTestName(name) {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			tests = append(tests, name)
		}
	}
	return tests
}

// IsRunnableTestName reports whether name is a Go Test, Fuzz, or Example entrypoint.
func IsRunnableTestName(name string) bool {
	return strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example")
}

// AnchoredRunRegexp builds an exact anchored -test.run expression matching tests.
func AnchoredRunRegexp(tests []string) string {
	quoted := make([]string, len(tests))
	for i, name := range tests {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}
