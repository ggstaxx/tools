// Copyright 2015 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package runner

import (
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/planfmt"
)

// RunFilter preserves whole slash sequences, including empty alternatives.
type RunFilter struct {
	branches []runBranch
	hasTail  bool
}
type runBranch struct {
	top  *regexp.Regexp
	tail string
}

// ParseRunFilter validates even branches that won't match a discovered parent.
func ParseRunFilter(expr string) (RunFilter, error) {
	var f RunFilter
	for _, seq := range splitRegexp(expr) {
		var b runBranch
		for i, segment := range seq {
			re, err := regexp.Compile(rewrite(segment))
			if err != nil {
				return RunFilter{}, fmt.Errorf("invalid -run segment %q: %w", segment, err)
			}
			if i == 0 {
				b.top = re
			}
		}
		if len(seq) > 1 {
			b.tail = "/" + strings.Join(seq[1:], "/")
			f.hasTail = true
		}
		f.branches = append(f.branches, b)
	}
	return f, nil
}

func (f RunFilter) selectNames(p *pkg, names []string) []string {
	if p.tails == nil {
		p.tails = make(map[string][]string)
		p.partial = make(map[string]bool)
	}
	var selected []string
	for _, name := range names {
		var tails []string
		unrestricted := false
		for _, b := range f.branches {
			if b.top.MatchString(name) {
				tails = append(tails, b.tail)
				unrestricted = unrestricted || b.tail == ""
			}
		}
		if len(tails) > 0 {
			selected = append(selected, name)
			p.tails[name] = tails
			p.partial[name] = !unrestricted
		}
	}
	return selected
}

// Group only identical ordered tails. A slash or pipe inside a segment is
// opaque here, including those protected by character classes and groups.
func (p part) runRegexp() string {
	if p.original != "" {
		return p.original
	}
	var groups [][]string
	indices := map[string]int{}
	for _, name := range p.tests {
		var key []byte
		for _, tail := range p.tails[name] {
			key = strconv.AppendQuote(key, tail)
		}
		i, ok := indices[string(key)]
		if !ok {
			i = len(groups)
			indices[string(key)] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], name)
	}
	var branches []string
	for _, names := range groups {
		top := planfmt.AnchoredRunRegexp(names)
		if len(names) == 1 {
			top = "^" + regexp.QuoteMeta(names[0]) + "$"
		}
		tails := p.tails[names[0]]
		if len(tails) == 0 {
			branches = append(branches, top)
		}
		for _, tail := range tails {
			branches = append(branches, top+tail)
		}
	}
	return strings.Join(branches, "|")
}

func runArgBytes(expr string) int {
	if runtime.GOOS != "windows" {
		return len(expr)
	}
	return windowsArgBytes(expr)
}

// Account for EscapeArg's outer quotes and doubled backslashes before quotes.
func windowsArgBytes(s string) int {
	n, slashes := len(s), 0
	quoted := strings.ContainsAny(s, " \t")
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			slashes++
			continue
		case '"':
			n += slashes + 1
		}
		slashes = 0
	}
	if quoted {
		n += 2 + slashes
	}
	return n
}

// Scanner and name rewriting from Go's src/testing/match.go, with the
// single-branch result also represented as a slice of sequences.
func splitRegexp(s string) [][]string {
	a := make([]string, 0, strings.Count(s, "/"))
	b := make([][]string, 0, strings.Count(s, "|"))
	cs := 0
	cp := 0
	for i := 0; i < len(s); {
		switch s[i] {
		case '[':
			cs++
		case ']':
			if cs--; cs < 0 { // An unmatched ']' is legal.
				cs = 0
			}
		case '(':
			if cs == 0 {
				cp++
			}
		case ')':
			if cs == 0 {
				cp--
			}
		case '\\':
			i++
		case '/':
			if cs == 0 && cp == 0 {
				a = append(a, s[:i])
				s = s[i+1:]
				i = 0
				continue
			}
		case '|':
			if cs == 0 && cp == 0 {
				a = append(a, s[:i])
				s = s[i+1:]
				i = 0
				b = append(b, a)
				a = make([]string, 0, len(a))
				continue
			}
		}
		i++
	}

	a = append(a, s)
	return append(b, a)
}

// rewrite rewrites a subname to having only printable characters and no white
// space.
func rewrite(s string) string {
	b := []byte{}
	for _, r := range s {
		switch {
		case isSpace(r):
			b = append(b, '_')
		case !strconv.IsPrint(r):
			s := strconv.QuoteRune(r)
			b = append(b, s[1:len(s)-1]...)
		default:
			b = append(b, string(r)...)
		}
	}
	return string(b)
}

func isSpace(r rune) bool {
	if r < 0x2000 {
		switch r {
		// Note: not the same as Unicode Z class.
		case '\t', '\n', '\v', '\f', '\r', ' ', 0x85, 0xA0, 0x1680:
			return true
		}
	} else {
		if r <= 0x200a {
			return true
		}
		switch r {
		case 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
			return true
		}
	}
	return false
}
