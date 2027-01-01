package runner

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
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/workspace"
)

// newTest is the assumed duration for a test with no recorded timing yet.
const newTest = 300 * time.Millisecond

type pkg struct {
	probe                     bool // -failed -subtests, shared by every part and retry
	restricted                bool
	branches                  []runBranch
	partial                   map[string]bool // immutable per parent, shared by parts and retries
	original                  string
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
	tests    []string
	spot     bool // isolated spot process
	priority int
	cost     time.Duration
	allTests bool // true when this single part runs the entire package unfiltered
	original string
}

// Read the effective GOFLAGS, including settings persisted by go env -w.
// All coverage flags share the -cover prefix. Fail closed on lookup errors.
func (o Options) uninstrumentedBuild(ctx context.Context, root string) bool {
	cmd := o.command(ctx, "go", "env", "GOFLAGS")
	cmd.Dir = root
	flags, err := cmd.Output()
	return err == nil && !bytes.Contains(flags, []byte("-cover"))
}

func list(ctx context.Context, o Options, patterns []string) ([]*pkg, error) {
	args := append([]string{"list", "-json=ImportPath,Dir,TestGoFiles,XTestGoFiles"}, o.build()...)
	var pkgs []*pkg
	seen := map[string]bool{}
	for _, batch := range indexfmt.GoListBatches(o.work.Patterns(patterns)) {
		cmd := o.command(ctx, "go", append(args, batch...)...)
		var diagnostics bytes.Buffer
		cmd.Stderr = &diagnostics
		out, err := cmd.Output()
		if diagnostics.Len() > 0 {
			fmt.Fprint(o.Stderr, indexfmt.RedactGoFlagsWithValue(diagnostics.String(), o.goFlags()))
		}
		if err != nil {
			if o.work == nil {
				err = workspace.Hint(cmd.Dir, err)
			}
			return nil, fmt.Errorf("go list: %w", err)
		}
		for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
			var p pkg
			if err := dec.Decode(&p); err != nil {
				return nil, err
			}
			if err := o.work.CheckPackage(p.ImportPath, p.Dir); err != nil {
				return nil, err
			}
			if !seen[p.ImportPath] && len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 {
				seen[p.ImportPath] = true
				pkgs = append(pkgs, &p)
			}
		}
	}
	return pkgs, nil
}

func (p *pkg) build(ctx context.Context, o Options, buildOnly bool) error {
	args := append([]string{"test", "-c", "-o", p.bin}, o.build()...)
	if out, err := o.command(ctx, "go", append(args, p.ImportPath)...).CombinedOutput(); err != nil {
		err = errors.New(strings.TrimSpace(indexfmt.RedactGoFlagsWithValue(string(out), o.goFlags())))
		if o.work == nil {
			return workspace.Hint(p.Dir, err)
		}
		return err
	}
	if buildOnly && o.EventsPath == "" {
		return nil
	}
	tests, err := p.listTests(ctx, o)
	if err != nil {
		return err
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

func (p *pkg) listTests(ctx context.Context, o Options) ([]string, error) {
	cmd := o.command(ctx, p.bin, "-test.list", ".")
	cmd.Dir = p.Dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the tests: %w", err)
	}
	names := planfmt.ParseTestList(string(out))
	if len(names) == 0 {
		return nil, p.verifyEmptyList()
	}
	return names, nil
}

func (p *pkg) key(o Options) string {
	var b strings.Builder
	b.WriteString(p.ImportPath)
	if o.work != nil {
		b.WriteString(" " + o.work.Key())
	}
	if o.Race {
		b.WriteString(" race")
	}
	if o.Tags != "" {
		b.WriteString(" tags=")
		b.WriteString(o.Tags)
	}
	return b.String()
}

// prepareSingle ensures a no_split selection fits in one process.
func (p *pkg) prepareSingle(o Options) error {
	if !p.filtered || len(p.tests) == 0 {
		return nil
	}
	if !p.restricted && !o.Failed {
		p.original = o.Run
	}
	item := part{pkg: p, tests: p.tests, original: p.original}
	if runArgBytes(item.runRegexp()) > planfmt.MaxRunArgBytes {
		return fmt.Errorf("no_split package %s: -run exceeds %d bytes and cannot widen selection", p.ImportPath, planfmt.MaxRunArgBytes)
	}
	return nil
}

func (p *pkg) singlePart(took map[string]time.Duration, filtered bool) []part {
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
	return []part{{pkg: p, tests: slices.Clone(p.tests), cost: total, allTests: !filtered, original: p.original}}
}

func (p *pkg) split(took map[string]time.Duration, want time.Duration, filtered bool) []part {
	return p.splitNames(p.tests, took, want, filtered)
}

func (p *pkg) splitNames(names []string, took map[string]time.Duration, want time.Duration, filtered bool) []part {
	if len(names) == 0 {
		return nil
	}
	cost := func(test string) time.Duration {
		if d, ok := took[test]; ok {
			return clamp(d)
		}
		return newTest
	}
	overhead := 4 // "^(" + ")$"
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
			pkg:      p,
			tests:    slices.Clone(names),
			cost:     total,
			allTests: true,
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
			parts = append(parts, part{pkg: p})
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
	// The top-level byte estimate is a lower bound. Recheck the actual
	// escaped branch union and subdivide only between parents.
	var packed []part
	var pack func([]string)
	pack = func(names []string) {
		if len(names) == 0 {
			return
		}
		item := part{pkg: p, tests: names}
		if len(names) > 1 && runArgBytes(item.runRegexp()) > planfmt.MaxRunArgBytes {
			mid := len(names) / 2
			pack(names[:mid])
			pack(names[mid:])
			return
		}
		for _, name := range names {
			item.cost = addCost(item.cost, cost(name))
		}
		packed = append(packed, item)
	}
	for _, item := range parts {
		pack(item.tests)
	}
	return packed
}

func (p *pkg) spotOnly(names []string) bool {
	return len(names) > 0 && !slices.ContainsFunc(names, func(name string) bool { return !p.spotSet[name] })
}

func (p *pkg) schedule(took map[string]time.Duration, want time.Duration, single bool) []part {
	// Even a package with no listed tests can fail in TestMain.
	if len(p.tests) == 0 && !p.filtered {
		return []part{{pkg: p, allTests: true, priority: 2}}
	}
	_, all := p.previous["*"]
	if single {
		parts := p.singlePart(took, p.filtered)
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

	if p.probe {
		var parts []part
		for _, name := range p.tests {
			parts = append(parts, p.splitNames([]string{name}, took, want, true)...)
		}
		for i := range parts {
			parts[i].priority = 2
		}
		return parts
	}
	return p.scheduleNames(p.tests, took, want, p.filtered)
}

func (p *pkg) scheduleNames(names []string, took map[string]time.Duration, want time.Duration, filteredSelection bool) []part {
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
		failed := p.splitNames(first[group], took, math.MaxInt64, true)
		groupParts := append(failed, p.splitNames(rest[group], took, want, filtered)...)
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

func orderedPackages(pkgs []*pkg, took timingCache, o Options) []*pkg {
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
