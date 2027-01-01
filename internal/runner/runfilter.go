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
	p.branches = f.branches
	if p.partial == nil {
		p.partial = make(map[string]bool)
	}
	var selected []string
	for _, name := range names {
		matched, unrestricted := false, false
		for _, b := range f.branches {
			if b.top.MatchString(name) {
				matched = true
				if b.tail == "" {
					unrestricted = true
					break
				}
			}
		}
		if matched {
			selected = append(selected, name)
			p.partial[name] = !unrestricted
		}
	}
	return selected
}

// Render each original branch once, narrowing its top to this part. A valid
// final tail like /[[] leaves testing's scanner inside a character class, so
// appending another alternative after it would swallow the following branch.
func (p part) runRegexp() string {
	if p.probe {
		// Repeat the parent on each branch. Combining alternatives within
		// individual segments would select unrelated cross-products.
		var branches []string
		for _, name := range p.tests {
			top := "^" + regexp.QuoteMeta(name) + "$"
			paths := p.previous[name].Subtests
			if len(paths) == 0 {
				branches = append(branches, top)
			}
			for _, path := range paths {
				segments := strings.Split(path, "/")
				for i, segment := range segments {
					segments[i] = "^" + regexp.QuoteMeta(segment) + "$"
				}
				branches = append(branches, top+"/"+strings.Join(segments, "/"))
			}
		}
		return strings.Join(branches, "|")
	}
	if p.original != "" {
		return p.original
	}
	if len(p.branches) == 0 {
		return planfmt.AnchoredRunRegexp(p.tests)
	}
	var branches []string
	var names []string
	for _, b := range p.branches {
		names = names[:0]
		for _, name := range p.tests {
			if b.top.MatchString(name) {
				names = append(names, name)
			}
		}
		switch len(names) {
		case 0:
			continue
		case 1:
			branches = append(branches, "^"+regexp.QuoteMeta(names[0])+"$"+b.tail)
		default:
			branches = append(branches, planfmt.AnchoredRunRegexp(names)+b.tail)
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
