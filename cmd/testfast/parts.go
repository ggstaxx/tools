package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"math"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

// newTest is the assumed duration for a test with no recorded timing yet.
const newTest = 300 * time.Millisecond

type pkg struct {
	ImportPath, Dir           string
	TestGoFiles, XTestGoFiles []string
	emptyVerified             bool
	bin                       string
	tests                     []string
	discovered                []string
	spotSet                   map[string]bool
	planMode                  string
	filtered                  bool
	previous                  map[string]FailureEntry
	removed                   []string
	observations
	setups []time.Duration
}

type part struct {
	match *verdictMatch
	*pkg
	tests     []string
	spot      bool // isolated spot process
	priority  int
	cost      time.Duration
	allTests  bool // true when this single part runs the entire package unfiltered
	subSuffix string
}

// Read the effective GOFLAGS, including settings persisted by go env -w.
// All coverage flags share the -cover prefix. Fail closed on lookup errors.
func uninstrumentedBuild(ctx context.Context, root string) bool {
	cmd := exec.CommandContext(ctx, "go", "env", "GOFLAGS")
	cmd.Dir = root
	flags, err := cmd.Output()
	return err == nil && !bytes.Contains(flags, []byte("-cover"))
}

func list(ctx context.Context, o options, patterns []string) ([]*pkg, error) {
	args := append([]string{"list", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles"}, o.build()...)
	cmd := exec.CommandContext(ctx, "go", append(args, patterns...)...)
	out, err := indexfmt.GoOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var pkgs []*pkg
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var p pkg
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		if len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 {
			pkgs = append(pkgs, &p)
		}
	}
	return pkgs, nil
}

func (p *pkg) build(ctx context.Context, o options, buildOnly, hasImpactPlan bool, topRunExpr string) error {
	args := append([]string{"test", "-c", "-o", p.bin}, o.build()...)
	if out, err := exec.CommandContext(ctx, "go", append(args, p.ImportPath)...).CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(indexfmt.RedactGoFlags(string(out))))
	}
	if buildOnly && o.eventsPath == "" {
		return nil
	}
	listExpr := "."
	if !o.useVerdicts && !o.failed && !hasImpactPlan && o.eventsPath == "" && topRunExpr != "" {
		listExpr = topRunExpr
	}
	tests, err := p.listTests(ctx, listExpr)
	if err != nil {
		return err
	}
	if len(tests) == 0 && listExpr != "." {
		// A user filter may legitimately match nothing. Check full discovery
		// before diagnosing a suppressed listing.
		if _, err := p.listTests(ctx, "."); err != nil {
			return err
		}
	}
	p.tests = tests
	return nil
}

// A TestMain that exits before m.Run suppresses even -test.list.
func (p *pkg) verifyEmptyList() error {
	for _, name := range slices.Concat(p.TestGoFiles, p.XTestGoFiles) {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(p.Dir, name), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("checking empty test list: %w", err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			n := fn.Name.Name
			if !strings.HasPrefix(n, "Test") && !strings.HasPrefix(n, "Fuzz") {
				continue
			}
			r, _ := utf8.DecodeRuneInString(n[4:])
			if unicode.IsLower(r) {
				continue
			}
			// TestMain(*testing.T) is a test, TestMain(*testing.M) is not.
			if n == "TestMain" && fn.Type.Params.NumFields() == 1 {
				if star, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr); ok {
					typ := star.X
					if sel, ok := typ.(*ast.SelectorExpr); ok {
						typ = sel.Sel
					}
					if id, ok := typ.(*ast.Ident); ok && id.Name == "M" {
						continue
					}
				}
			}
			return fmt.Errorf("empty -test.list despite %s in %s", n, name)
		}
		for _, e := range doc.Examples(f) {
			if e.Output != "" || e.EmptyOutput {
				return fmt.Errorf("empty -test.list despite Example%s in %s", e.Name, name)
			}
		}
	}
	return nil
}

func (p *pkg) listTests(ctx context.Context, expr string) ([]string, error) {
	cmd := exec.CommandContext(ctx, p.bin, "-test.list", expr)
	cmd.Dir = p.Dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the tests: %w", err)
	}
	names := planfmt.ParseTestList(string(out))
	if len(names) == 0 && expr == "." {
		return nil, p.verifyEmptyList()
	}
	return names, nil
}

func intersectTests(selected, allowed []string) []string {
	allowSet := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		allowSet[name] = struct{}{}
	}
	var out []string
	for _, name := range selected {
		if _, ok := allowSet[name]; ok {
			out = append(out, name)
		}
	}
	return out
}

// splitRunFilter splits a Go -run regular expression at the first top-level
// (unparenthesized, unbracketed, unescaped) '/' into the top-level test
// pattern and the subtest suffix (including its leading '/'), matching
// Go's testing.splitRegexp rules.
func splitRunFilter(expr string) (topExpr, subSuffix string) {
	slash, _ := runSeparators(expr)
	if slash < 0 {
		return expr, ""
	}
	return expr[:slash], expr[slash:]
}

func runSeparators(expr string) (slash int, alternative bool) {
	slash = -1
	paren, bracket := 0, 0
	for i := 0; i < len(expr); i++ {
		switch expr[i] {
		case '\\':
			i++
		case '[':
			bracket++
		case ']':
			bracket = max(0, bracket-1)
		case '(':
			if bracket == 0 {
				paren++
			}
		case ')':
			if bracket == 0 {
				paren--
			}
		case '/':
			if paren == 0 && bracket == 0 && slash < 0 {
				slash = i
			}
		case '|':
			if paren == 0 && bracket == 0 {
				alternative = true
			}
		}
	}
	return slash, alternative
}

func (p *pkg) key(o options) string {
	var b strings.Builder
	b.WriteString(p.ImportPath)
	if o.race {
		b.WriteString(" race")
	}
	if o.tags != "" {
		b.WriteString(" tags=")
		b.WriteString(o.tags)
	}
	return b.String()
}

// prepareSingle ensures a no_split selection fits in one process.
func (p *pkg) prepareSingle(o options, suffix string) error {
	if !p.filtered || len(p.tests) == 0 || len(planfmt.AnchoredRunRegexp(p.tests))+len(suffix) <= planfmt.MaxRunArgBytes {
		return nil
	}
	if o.run != "" || o.failed {
		return fmt.Errorf("no_split package %s: -run exceeds %d bytes and cannot widen user selection", p.ImportPath, planfmt.MaxRunArgBytes)
	}
	p.tests, p.filtered, p.planMode = p.discovered, false, "all"
	return nil
}

func (p *pkg) singlePart(took map[string]time.Duration, filtered bool, subSuffix string) []part {
	if len(p.tests) == 0 {
		return nil
	}
	var total time.Duration
	for _, test := range p.tests {
		d, ok := took[test]
		if !ok {
			d = newTest
		}
		total = addCost(total, d)
	}
	return []part{{pkg: p, tests: slices.Clone(p.tests), cost: total, allTests: !filtered, subSuffix: subSuffix}}
}

func (p *pkg) split(took map[string]time.Duration, want time.Duration, filtered bool, subSuffix string) []part {
	return p.splitNames(p.tests, took, want, filtered, subSuffix)
}

func (p *pkg) splitNames(names []string, took map[string]time.Duration, want time.Duration, filtered bool, subSuffix string) []part {
	if len(names) == 0 {
		return nil
	}
	cost := func(test string) time.Duration {
		if d, ok := took[test]; ok {
			return clamp(d)
		}
		return newTest
	}
	overhead := 4 + len(subSuffix) // "^(" + ")$" + subSuffix
	maxPayload := max(planfmt.MaxRunArgBytes-overhead, 1)
	var total time.Duration
	var totalBytes int
	for _, test := range names {
		total = addCost(total, cost(test))
		totalBytes += len(regexp.QuoteMeta(test)) + 1
	}
	want = max(want, time.Millisecond, 2*clamp(took[planfmt.SetupTimingKey]))
	n := int(min(1+(total-1)/want, time.Duration(len(names))))
	if n < 1 {
		n = 1
	}
	if n > 1 || filtered {
		minByBytes := (totalBytes + maxPayload - 1) / maxPayload
		n = max(n, minByBytes)
	}
	n = min(n, len(names))
	parts := make([]part, n)
	if n == 1 && !filtered {
		parts[0] = part{
			pkg:       p,
			tests:     slices.Clone(names),
			cost:      total,
			allTests:  true,
			subSuffix: subSuffix,
		}
		return parts
	}
	partBytes := make([]int, n)
	for _, test := range slices.SortedStableFunc(slices.Values(names), func(a, b string) int { return cmp.Compare(cost(b), cost(a)) }) {
		qLen := len(regexp.QuoteMeta(test))
		least := -1
		for i := range parts {
			addLen := qLen
			if partBytes[i] > 0 {
				addLen++ // '|' separator
			}
			if partBytes[i] > 0 && overhead+partBytes[i]+addLen > planfmt.MaxRunArgBytes {
				continue
			}
			if least == -1 || parts[i].cost < parts[least].cost {
				least = i
			}
		}
		if least == -1 {
			parts = append(parts, part{pkg: p, subSuffix: subSuffix})
			partBytes = append(partBytes, 0)
			least = len(parts) - 1
		}
		addLen := qLen
		if partBytes[least] > 0 {
			addLen++
		}
		parts[least].tests = append(parts[least].tests, test)
		parts[least].cost = addCost(parts[least].cost, cost(test))
		partBytes[least] += addLen
	}
	for i := range parts {
		parts[i].pkg = p
		parts[i].subSuffix = subSuffix
	}
	return slices.DeleteFunc(parts, func(p part) bool { return len(p.tests) == 0 })
}

func (p part) runRegexp() string {
	return planfmt.AnchoredRunRegexp(p.tests) + p.subSuffix
}

func (p *pkg) spotOnly(names []string) bool {
	return len(names) > 0 && !slices.ContainsFunc(names, func(name string) bool { return !p.spotSet[name] })
}

func (p *pkg) schedule(took map[string]time.Duration, want time.Duration, single bool, suffix string) []part {
	// A build failure or deleted last test can leave just TestMain to recheck.
	if len(p.tests) == 0 && !p.filtered && len(p.previous) > 0 {
		return []part{{pkg: p, allTests: true, priority: 2}}
	}
	_, all := p.previous["*"]
	if single {
		parts := p.singlePart(took, p.filtered, suffix)
		for i := range parts {
			parts[i].spot = p.spotOnly(parts[i].tests)
			for _, name := range parts[i].tests {
				if _, failed := p.previous[name]; failed || all {
					parts[i].priority = 2
				}
			}
		}
		return parts
	}

	return p.scheduleNames(p.tests, took, want, p.filtered, suffix)
}

func (p *pkg) scheduleNames(names []string, took map[string]time.Duration, want time.Duration, filteredSelection bool, suffix string) []part {
	_, all := p.previous["*"]
	// Partition before splitting so even short packages use separate processes.
	var first, rest [2][]string
	for _, name := range names {
		group := 0
		if p.spotSet[name] {
			group = 1
		}
		if _, failed := p.previous[name]; failed && !all {
			first[group] = append(first[group], name)
		} else {
			rest[group] = append(rest[group], name)
		}
	}
	var parts []part
	for group := range first {
		filtered := filteredSelection || len(p.spotSet) > 0 || len(first[group]) > 0
		failed := p.splitNames(first[group], took, math.MaxInt64, true, suffix)
		groupParts := append(failed, p.splitNames(rest[group], took, want, filtered, suffix)...)
		for i := range groupParts {
			groupParts[i].spot = group == 1
			if all || i < len(failed) {
				groupParts[i].priority = 2
			}
		}
		parts = append(parts, groupParts...)
	}
	return parts
}

func orderedPackages(pkgs []*pkg, took timingCache, o options) []*pkg {
	ordered := slices.Clone(pkgs)
	slices.SortFunc(ordered, func(a, b *pkg) int {
		if (len(a.previous) > 0) != (len(b.previous) > 0) {
			if len(a.previous) > 0 {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(pkgEstimatedCost(took[b.key(o)]), pkgEstimatedCost(took[a.key(o)])), strings.Compare(a.ImportPath, b.ImportPath))
	})
	return ordered
}
