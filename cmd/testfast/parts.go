package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
)

// newTest is the assumed duration for a test with no recorded timing yet.
const newTest = 300 * time.Millisecond

type pkg struct {
	ImportPath, Dir string
	bin             string
	tests           []string
	discovered      []string
	planMode        string
	filtered        bool
}

type part struct {
	*pkg
	tests     []string
	cost      time.Duration
	allTests  bool // true when this single part runs the entire package unfiltered
	subSuffix string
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
		var p struct {
			pkg
			TestGoFiles, XTestGoFiles []string
		}
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		if len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 {
			pkgs = append(pkgs, &p.pkg)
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
	if !hasImpactPlan && o.eventsPath == "" && topRunExpr != "" {
		listExpr = topRunExpr
	}
	tests, err := p.listTests(ctx, listExpr)
	if err != nil {
		return err
	}
	p.tests = tests
	return nil
}

func (p *pkg) listTests(ctx context.Context, expr string) ([]string, error) {
	cmd := exec.CommandContext(ctx, p.bin, "-test.list", expr)
	cmd.Dir = p.Dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("listing the tests: %w", err)
	}
	return planfmt.ParseTestList(string(out)), nil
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
	if expr == "" {
		return "", ""
	}
	paren := 0
	inBracket := false
	escaped := false
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if inBracket {
			if c == ']' {
				inBracket = false
			}
			continue
		}
		switch c {
		case '[':
			inBracket = true
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case '/':
			if paren == 0 {
				return expr[:i], expr[i:]
			}
		}
	}
	return expr, ""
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

// singlePart keeps the package in a single process unless filtered tests exceed
// MaxRunArgBytes (in which case byte-capped splitting is still required).
func (p *pkg) singlePart(took map[string]time.Duration, filtered bool, subSuffix string) []part {
	if len(p.tests) == 0 {
		return nil
	}
	if !filtered {
		var total time.Duration
		for _, test := range p.tests {
			if d, ok := took[test]; ok {
				total += d
			} else {
				total += newTest
			}
		}
		return []part{{
			pkg:       p,
			tests:     slices.Clone(p.tests),
			cost:      total,
			allTests:  true,
			subSuffix: subSuffix,
		}}
	}
	// Filtered single-part still enforces MaxRunArgBytes.
	return p.split(took, 24*time.Hour, true, subSuffix)
}

func (p *pkg) split(took map[string]time.Duration, want time.Duration, filtered bool, subSuffix string) []part {
	if len(p.tests) == 0 {
		return nil
	}
	cost := func(test string) time.Duration {
		if d, ok := took[test]; ok {
			return d
		}
		return newTest
	}
	overhead := 4 + len(subSuffix) // "^(" + ")$" + subSuffix
	maxPayload := max(planfmt.MaxRunArgBytes-overhead, 1)
	var total time.Duration
	var totalBytes int
	for _, test := range p.tests {
		total += cost(test)
		totalBytes += len(regexp.QuoteMeta(test)) + 1
	}
	want = max(want, time.Millisecond, 2*took[planfmt.SetupTimingKey])
	n := int((total + want - 1) / want)
	if n < 1 {
		n = 1
	}
	if n > 1 || filtered {
		minByBytes := (totalBytes + maxPayload - 1) / maxPayload
		n = max(n, minByBytes)
	}
	n = min(n, len(p.tests))
	parts := make([]part, n)
	if n == 1 && !filtered {
		parts[0] = part{
			pkg:       p,
			tests:     slices.Clone(p.tests),
			cost:      total,
			allTests:  true,
			subSuffix: subSuffix,
		}
		return parts
	}
	partBytes := make([]int, n)
	for _, test := range slices.SortedStableFunc(slices.Values(p.tests), func(a, b string) int { return cmp.Compare(cost(b), cost(a)) }) {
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
		parts[least].cost += cost(test)
		partBytes[least] += addLen
	}
	for i := range parts {
		parts[i].pkg = p
		parts[i].subSuffix = subSuffix
	}
	return parts
}

func (p part) runRegexp() string {
	return planfmt.AnchoredRunRegexp(p.tests) + p.subSuffix
}
