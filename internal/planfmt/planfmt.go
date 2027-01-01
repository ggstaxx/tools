// Package planfmt defines the shared on-disk contracts exchanged between
// cmd/testimpact and cmd/testfast: impact plans and structured per-test events.
package planfmt

import (
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/workspace"
)

type WorkspaceModule = workspace.Module

const (
	// SchemaVersion is the on-disk schema version for plans and run manifests.
	SchemaVersion = 5

	// MaxRunArgBytes keeps each process's -test.run regular expression well
	// below Linux's 128 KiB MAX_ARG_STRLEN and Windows' 32 KiB CreateProcess limit.
	MaxRunArgBytes = 24 * 1024

	// SetupTimingKey stores per-process setup/teardown overhead in timing maps.
	SetupTimingKey = "setup"
)

// Plan describes how testfast should compile or execute each package.
type Plan struct {
	WorkspaceVersion int               `json:"workspace_version"`
	WorkFileRel      string            `json:"work_file_rel,omitempty"`
	WorkspaceModules []WorkspaceModule `json:"workspace_modules,omitempty"`
	SymbolKeyVersion int               `json:"symbol_key_version"`

	Scope                   string                 `json:"scope,omitempty"`
	SchemaVersion           int                    `json:"schema_version"`
	Mode                    string                 `json:"mode"` // "spot" | "impact" | "full" | "shadow"
	BaseCommit              string                 `json:"base_commit,omitempty"`
	HeadCommit              string                 `json:"head_commit,omitempty"`
	WorktreeTree            string                 `json:"worktree_tree,omitempty"`    // git tree of the uncommitted state planned on top of HeadCommit
	WorktreeExclude         []string               `json:"worktree_exclude,omitempty"` // repo-relative tool files left out of WorktreeTree
	IndexCommit             string                 `json:"index_commit,omitempty"`
	StaleCommits            int                    `json:"stale_commits,omitempty"`
	FallbackReason          string                 `json:"fallback_reason,omitempty"`
	IndexedTotalTests       int                    `json:"indexed_total_tests,omitempty"`
	AddedTotalTests         int                    `json:"added_total_tests,omitempty"` // selected tests outside the indexed denominator
	SelectedTotalTests      int                    `json:"selected_total_tests,omitempty"`
	WideningCauses          []WideningCause        `json:"widening_causes,omitempty"`
	Packages                map[string]PackagePlan `json:"packages"`
	ModulePath              string                 `json:"module_path,omitempty"`
	ConfigDigest            string                 `json:"config_digest,omitempty"`
	BuildIdentityDigest     string                 `json:"build_identity_digest,omitempty"`
	PlanDigest              string                 `json:"plan_digest,omitempty"`
	SpotPercent             int                    `json:"spot_percent,omitempty"`
	SpotSeed                string                 `json:"spot_seed,omitempty"`
	SpotTotalTests          int                    `json:"spot_total_tests,omitempty"`
	UncoveredChangedSymbols []string               `json:"uncovered_changed_symbols,omitempty"`
	UncoveredChangedTotal   int                    `json:"uncovered_changed_total,omitempty"`
	VacuousCohorts          []string               `json:"vacuous_cohorts,omitempty"`
}

// WideningCause records a change source that widened one or more target
// packages to mode "all".
type WideningCause struct {
	Source           string `json:"source"`
	Reason           string `json:"reason"`
	AffectedPackages int    `json:"affected_packages"`
}

// PackagePlan controls compilation and execution of a single Go package.
type PackagePlan struct {
	HelperNarrowed bool     `json:"helper_narrowed,omitempty"`
	Mode           string   `json:"mode"` // "all" | "select" | "build_only"
	Tests          []string `json:"tests,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	Reasons        []string `json:"reasons,omitempty"`
	SpotTests      []string `json:"spot_tests,omitempty"`
	Depth          *int     `json:"depth,omitempty"`
}

// TestEvent is a structured per-test or package-level execution record written
// as JSON Lines by testfast -events and consumed by testimpact shadow.
type TestEvent struct {
	Package              string  `json:"package"`
	Test                 string  `json:"test,omitempty"`
	Parent               string  `json:"parent,omitempty"`
	Status               string  `json:"status"` // pass | fail | skip | flaky | build_fail | panic | timeout | no_event
	DurationMs           float64 `json:"duration_ms,omitempty"`
	Detail               string  `json:"detail,omitempty"`
	File                 string  `json:"file,omitempty"`          // source file of the failure, as printed by package testing
	Line                 int     `json:"line,omitempty"`          // line in File
	Output               string  `json:"output,omitempty"`        // captured log of a failure (capped)
	Unfinished           bool    `json:"-"`                       // inferred from an interrupted process, no explicit FAIL record
	ProcessScope         string  `json:"process_scope,omitempty"` // impacted, spot, or mixed on package failures
	Partial              bool    `json:"partial,omitempty"`       // parent ran under a subtest filter
	SpotCheck            bool    `json:"spot_check,omitempty"`
	VerdictContradiction bool    `json:"verdict_contradiction,omitempty"`
	Contradiction        bool    `json:"contradiction,omitempty"`
	Cached               bool    `json:"cached,omitempty"`
	FirstAttemptFailed   bool    `json:"first_attempt_failed,omitempty"`
}

// RunManifest is the final events.jsonl record (status "run_manifest").
type RunManifest struct {
	WorkspaceVersion int               `json:"workspace_version"`
	WorkFileRel      string            `json:"work_file_rel,omitempty"`
	WorkspaceModules []WorkspaceModule `json:"workspace_modules,omitempty"`
	SymbolKeyVersion int               `json:"symbol_key_version"`

	Preflight           bool                `json:"preflight,omitempty"`
	OmittedPackages     []string            `json:"omitted_packages,omitempty"`
	OmissionReasons     map[string]string   `json:"omission_reasons,omitempty"`
	Scope               string              `json:"scope,omitempty"`
	Status              string              `json:"status"`
	SchemaVersion       int                 `json:"schema_version"`
	PlanDigest          string              `json:"plan_digest"`
	PlanMode            string              `json:"plan_mode"`
	CheckoutDigest      string              `json:"checkout_digest"`
	BuildIdentityDigest string              `json:"build_identity_digest"`
	Incompatible        bool                `json:"incompatible,omitempty"`
	Filtered            bool                `json:"filtered"`
	Count               int                 `json:"count"`
	Completed           bool                `json:"completed"`
	EventCount          int                 `json:"event_count"`
	CachedCount         int                 `json:"cached_count"`
	DiscoveredInventory map[string][]string `json:"discovered_inventory"`
}

func (p *Plan) Selective() bool { return p != nil && (p.Mode == "impact" || p.Mode == "spot") }

// ComputePlanDigest hashes the canonical JSON without its own digest.
func ComputePlanDigest(p *Plan) string {
	copyPlan := *p
	copyPlan.PlanDigest = ""
	copyPlan.normalizeSingle()
	data, _ := json.Marshal(copyPlan)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// ReadPlan loads and validates a Plan JSON file.
func ReadPlan(path string) (*Plan, error) {
	p, err := readPlanFile(path)
	if err != nil {
		return nil, err
	}
	if err := ValidatePlan(p); err != nil {
		return nil, err
	}
	return p, nil
}

func readPlanFile(path string) (*Plan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open plan: %w", err)
	}
	defer f.Close()
	const limit = 256 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(data) > limit {
		return nil, fmt.Errorf("plan exceeds %d bytes", limit)
	}
	if err != nil {
		return nil, fmt.Errorf("read plan: %w", err)
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("decode plan: %w", err)
	}
	return &p, nil
}

// ValidatePlan checks the same invariants for decoded and in-memory plans.
func ValidatePlan(p *Plan) error {
	if p == nil {
		return fmt.Errorf("missing plan")
	}
	if err := workspace.Validate(p.Scope, p.WorkFileRel, p.WorkspaceModules, p.WorkspaceVersion, p.SymbolKeyVersion); err != nil {
		return err
	}
	if p.Scope == workspace.Multi {
		if p.PlanDigest != "" && p.PlanDigest != ComputePlanDigest(p) || p.Selective() && p.PlanDigest == "" {
			return fmt.Errorf("missing or mismatched workspace plan digest")
		}
		w := &workspace.Workspace{Modules: p.WorkspaceModules}
		if p.ModulePath != "" {
			return fmt.Errorf("unexpected module path on workspace plan")
		}
		for pkg := range p.Packages {
			if w.Dir(pkg) == "" {
				return fmt.Errorf("package outside workspace: %s", pkg)
			}
		}
	}
	if p.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported plan schema_version %d (want %d)", p.SchemaVersion, SchemaVersion)
	}
	if !p.Selective() && p.Mode != "full" && p.Mode != "shadow" {
		return fmt.Errorf("unknown plan mode %q", p.Mode)
	}
	if p.Selective() && len(p.Packages) == 0 {
		return fmt.Errorf("%s plan has empty packages map", p.Mode)
	}
	return p.validatePackages()
}

func (p *Plan) validatePackages() error {
	for pkg, pp := range p.Packages {
		if pkg == "" {
			return fmt.Errorf("empty package name")
		}
		if err := pp.validate(p.Mode); err != nil {
			return fmt.Errorf("package %s: %w", pkg, err)
		}
	}
	return nil
}

func (pp PackagePlan) validate(mode string) error {
	switch pp.Mode {
	case "all":
		if len(pp.Tests)+len(pp.SpotTests) > 0 {
			return fmt.Errorf("all plan contains tests")
		}
	case "build_only":
		if len(pp.Tests) > 0 {
			return fmt.Errorf("build_only plan contains impacted tests")
		}
	case "select":
		if len(pp.Tests) == 0 {
			return fmt.Errorf("select plan has no tests")
		}
	default:
		return fmt.Errorf("unknown package mode %q", pp.Mode)
	}
	if mode != "spot" && len(pp.SpotTests) > 0 {
		return fmt.Errorf("spot tests outside spot plan")
	}
	seen := map[string]bool{}
	for _, group := range [][]string{pp.Tests, pp.SpotTests} {
		for _, name := range group {
			if name == "" || seen[name] {
				return fmt.Errorf("empty or duplicate test %q", name)
			}
			seen[name] = true
		}
	}
	return nil
}

// WritePlan atomically writes a Plan JSON file.
func WritePlan(path string, p *Plan) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	copyPlan := *p
	copyPlan.normalizeSingle()
	data, err := json.MarshalIndent(copyPlan, "", "  ")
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
	// Legacy callers cannot distinguish spot results from impacted results.
	if plan.Selective() && plan.Mode == "spot" {
		return "all", discovered, false, "spot plan requires v4 execution; widening to all"
	}
	r := ApplyPackagePlanV4(plan, importPath, discovered)
	return r.Mode, r.Impacted, r.Filtered, r.Warning
}

type PlanSelection struct {
	Mode           string
	Impacted, Spot []string
	Filtered       bool
	Warning        string
}

// ApplyPackagePlanV4 validates both selections against the same inventory.
func ApplyPackagePlanV4(plan *Plan, importPath string, discovered []string) PlanSelection {
	all := PlanSelection{Mode: "all", Impacted: discovered}
	if !plan.Selective() {
		return all
	}
	pp, ok := plan.Packages[importPath]
	if !ok {
		all.Warning = fmt.Sprintf("package %s missing from plan; widening to all", importPath)
		return all
	}
	if err := pp.validate(plan.Mode); err != nil {
		all.Warning = fmt.Sprintf("package %s: %v; widening to all", importPath, err)
		return all
	}
	if pp.Mode == "all" {
		return all
	}
	if len(pp.Tests)+len(pp.SpotTests) == 0 {
		return PlanSelection{Mode: "build_only"}
	}
	available := make(map[string]bool, len(discovered))
	for _, name := range discovered {
		available[name] = true
	}
	r := PlanSelection{Mode: "select", Impacted: slices.Clone(pp.Tests), Spot: slices.Clone(pp.SpotTests), Filtered: true}
	for _, names := range [][]string{r.Impacted, r.Spot} {
		for _, name := range names {
			if !available[name] {
				all.Warning = fmt.Sprintf("package %s planned test %q missing from inventory; widening to all", importPath, name)
				return all
			}
		}
		slices.Sort(names)
	}
	return r
}

// WriteEventsJSONL atomically writes structured test events as NDJSON.
func WriteEventsJSONL(path string, events []TestEvent) error {
	return writeEvents(path, events, nil)
}

// WriteEventsJSONLWithManifest appends a single terminal inventory record.
func WriteEventsJSONLWithManifest(path string, events []TestEvent, m RunManifest) error {
	m.Status = "run_manifest"
	if m.Scope == "" {
		m.Scope = "single"
	}
	if m.Scope == "single" && m.SymbolKeyVersion == 0 {
		m.SymbolKeyVersion = 2
	}
	if err := workspace.Validate(m.Scope, m.WorkFileRel, m.WorkspaceModules, m.WorkspaceVersion, m.SymbolKeyVersion); err != nil {
		return err
	}
	m.SchemaVersion = SchemaVersion
	m.EventCount = len(events)
	m.CachedCount = 0
	for _, e := range events {
		if e.Cached {
			m.CachedCount++
		}
	}
	return writeEvents(path, events, &m)
}

func writeEvents(path string, events []TestEvent, manifest *RunManifest) error {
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
	if manifest != nil {
		if err := enc.Encode(manifest); err != nil {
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

	events, _, err := ReadEventsAndManifest(path)
	return events, err
}

// ReadEventsAndManifest returns a nil manifest for legacy event streams.
func ReadEventsAndManifest(path string) ([]TestEvent, *RunManifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	var events []TestEvent
	var manifest *RunManifest
	dec := json.NewDecoder(f)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return nil, nil, fmt.Errorf("decode event line: %w", err)
		}
		if manifest != nil {
			return nil, nil, fmt.Errorf("run_manifest must be final")
		}
		var ev TestEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, nil, err
		}
		if ev.Status == "run_manifest" {
			if err := json.Unmarshal(raw, &manifest); err != nil {
				return nil, nil, err
			}
			if err := workspace.Validate(manifest.Scope, manifest.WorkFileRel, manifest.WorkspaceModules, manifest.WorkspaceVersion, manifest.SymbolKeyVersion); err != nil {
				return nil, nil, err
			}
			continue
		}
		events = append(events, ev)
	}
	return events, manifest, nil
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

// ExpectedTestRuns accounts for Go running examples once regardless of -count.
func ExpectedTestRuns(name string, count int) int {
	if strings.HasPrefix(name, "Example") {
		return 1
	}
	return count
}

// AnchoredRunRegexp builds an exact anchored -test.run expression matching tests.
func AnchoredRunRegexp(tests []string) string {
	quoted := make([]string, len(tests))
	for i, name := range tests {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

type junitTestSuites struct {
	XMLName  xml.Name         `xml:"testsuites"`
	Tests    int              `xml:"tests,attr"`
	Failures int              `xml:"failures,attr"`
	Skipped  int              `xml:"skipped,attr"`
	Time     string           `xml:"time,attr"`
	Suites   []junitTestSuite `xml:"testsuite"`
}

type junitTestSuite struct {
	Name     string          `xml:"name,attr"`
	Tests    int             `xml:"tests,attr"`
	Failures int             `xml:"failures,attr"`
	Skipped  int             `xml:"skipped,attr"`
	Time     string          `xml:"time,attr"`
	Cases    []junitTestCase `xml:"testcase"`
}

type junitTestCase struct {
	ClassName string        `xml:"classname,attr"`
	Name      string        `xml:"name,attr"`
	Time      string        `xml:"time,attr"`
	Failure   *junitFailure `xml:"failure,omitempty"`
	Skipped   *junitSkipped `xml:"skipped,omitempty"`
}

type junitFailure struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr,omitempty"`
	Body    string `xml:",chardata"`
}

type junitSkipped struct {
	Message string `xml:"message,attr,omitempty"`
}

// WriteJUnitXML atomically writes structured test events in JUnit XML format
// grouped by Go package. Subtest events are emitted alongside top-level events
// unless a package-level failure (build_fail/panic/timeout/no_event) occurred.
func WriteJUnitXML(path string, events []TestEvent) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	byPkg := make(map[string][]TestEvent)
	for _, ev := range events {
		byPkg[ev.Package] = append(byPkg[ev.Package], ev)
	}
	pkgNames := make([]string, 0, len(byPkg))
	for p := range byPkg {
		pkgNames = append(pkgNames, p)
	}
	slices.Sort(pkgNames)

	var root junitTestSuites
	var totalMs float64

	for _, pkgName := range pkgNames {
		evs := byPkg[pkgName]
		suite := junitTestSuite{Name: pkgName}
		var suiteMs float64

		for _, ev := range evs {
			if ev.VerdictContradiction {
				ev.Status = "verdict_contradiction"
			} else if ev.Contradiction {
				ev.Status = "soundness_contradiction"
			}
			// Skip subtest events when top-level events carry the summary, except
			// keep subtests if they failed or skipped for visibility.
			if ev.Test != "" && ev.Parent != "" && ev.Test != ev.Parent && ev.Status == "pass" {
				continue
			}
			name := ev.Test
			if name == "" {
				name = "(" + ev.Status + ")"
			}
			tc := junitTestCase{
				ClassName: pkgName,
				Name:      name,
				Time:      fmt.Sprintf("%.3f", ev.DurationMs/1000.0),
			}
			suiteMs += ev.DurationMs
			suite.Tests++
			switch ev.Status {
			case "pass", "flaky":
			case "skip":
				suite.Skipped++
				tc.Skipped = &junitSkipped{Message: ev.Detail}
			default:
				suite.Failures++
				msg := ev.Detail
				if msg == "" {
					msg = ev.Status
				}
				body := ev.Output
				if body == "" {
					body = ev.Detail
				}
				tc.Failure = &junitFailure{
					Message: msg,
					Type:    ev.Status,
					Body:    body,
				}
			}
			suite.Cases = append(suite.Cases, tc)
		}
		suite.Time = fmt.Sprintf("%.3f", suiteMs/1000.0)
		root.Suites = append(root.Suites, suite)
		root.Tests += suite.Tests
		root.Failures += suite.Failures
		root.Skipped += suite.Skipped
		totalMs += suiteMs
	}
	root.Time = fmt.Sprintf("%.3f", totalMs/1000.0)

	body, err := xml.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	data := append([]byte(xml.Header), body...)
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

func (p *Plan) normalizeSingle() {
	if p.Scope == "" {
		p.Scope = workspace.Single
	}
	if p.Scope == workspace.Single && p.SymbolKeyVersion == 0 {
		p.SymbolKeyVersion = 2
	}
}

func (p *Plan) Bind(w *workspace.Workspace) {
	p.Scope = w.Scope()
	p.SymbolKeyVersion = 2
	if w != nil {
		p.WorkFileRel, p.WorkspaceModules, p.WorkspaceVersion, p.SymbolKeyVersion = w.WorkFileRel, w.Modules, workspace.Version, workspace.SymbolVersion
	}
}
func (m *RunManifest) Bind(w *workspace.Workspace) {
	m.Scope = w.Scope()
	m.SymbolKeyVersion = 2
	if w != nil {
		m.WorkFileRel, m.WorkspaceModules, m.WorkspaceVersion, m.SymbolKeyVersion = w.WorkFileRel, w.Modules, workspace.Version, workspace.SymbolVersion
	}
}
