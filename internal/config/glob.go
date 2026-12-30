package config

import (
	"fmt"
	"regexp"
	"strings"
)

// Glob is a compiled repository-relative slash-path glob pattern supporting
// '*', '?', character classes '[...]', and doublestar '**'.
type Glob struct {
	raw string
	re  *regexp.Regexp
}

// CompileGlob validates and compiles a repository-relative glob pattern.
func CompileGlob(pattern string) (*Glob, error) {
	raw := strings.TrimSpace(pattern)
	raw = strings.ReplaceAll(raw, "\\", "/")
	raw = strings.TrimPrefix(raw, "./")
	if raw == "" {
		return nil, fmt.Errorf("empty glob pattern")
	}
	if strings.HasPrefix(raw, "/") {
		return nil, fmt.Errorf("glob pattern %q must be repository-relative (no leading '/')", pattern)
	}
	if strings.HasSuffix(raw, "/") {
		return nil, fmt.Errorf("glob pattern %q must not end with '/'; use %q to match files in a directory", pattern, raw+"**")
	}
	rawSegs := strings.Split(raw, "/")
	cleanSegs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg == "" {
			return nil, fmt.Errorf("glob pattern %q contains empty path segment", pattern)
		}
		if seg == ".." {
			return nil, fmt.Errorf("glob pattern %q must not contain '..'", pattern)
		}
		if seg == "**" && len(cleanSegs) > 0 && cleanSegs[len(cleanSegs)-1] == "**" {
			continue
		}
		cleanSegs = append(cleanSegs, seg)
	}
	raw = strings.Join(cleanSegs, "/")

	expr, err := globToRegexp(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid glob %q: %w", pattern, err)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("compile glob %q: %w", pattern, err)
	}
	return &Glob{raw: raw, re: re}, nil
}

// String returns the normalized glob pattern.
func (g *Glob) String() string {
	if g == nil {
		return ""
	}
	return g.raw
}

// Match reports whether repo-relative slash path matches g.
func (g *Glob) Match(relPath string) bool {
	if g == nil || g.re == nil {
		return false
	}
	return g.re.MatchString(normalizeRelPath(relPath))
}

func globToRegexp(pat string) (string, error) {
	var b strings.Builder
	b.WriteString("^")

	for i := 0; i < len(pat); {
		ch := pat[i]
		switch ch {
		case '*':
			if i+1 < len(pat) && pat[i+1] == '*' {
				// Consume any consecutive '*' (e.g. "***" behaves like "**").
				j := i + 2
				for j < len(pat) && pat[j] == '*' {
					j++
				}
				atStart := i == 0
				prevSlash := i > 0 && pat[i-1] == '/'
				atEnd := j == len(pat)
				nextSlash := j < len(pat) && pat[j] == '/'

				switch {
				case atStart && atEnd:
					b.WriteString(".*")
					i = j
				case atStart && nextSlash:
					// "**/foo" matches "foo" and "a/b/foo"
					b.WriteString("(?:.*/)?")
					i = j + 1
				case prevSlash && nextSlash:
					// Preceding '/' was already emitted; rewrite trailing '/' so
					// "a/**/b" matches "a/b" as well as "a/x/y/b".
					s := b.String()
					b.Reset()
					b.WriteString(strings.TrimSuffix(s, "/"))
					b.WriteString("(?:/|/.*/)")
					i = j + 1
				case prevSlash && atEnd:
					// "docs/**" matches any file under "docs/".
					b.WriteString(".*")
					i = j
				default:
					// Inline "**" inside a segment matches across slashes too.
					b.WriteString(".*")
					i = j
				}
				continue
			}
			b.WriteString("[^/]*")
			i++

		case '?':
			b.WriteString("[^/]")
			i++

		case '[':
			end, classExpr, err := translateCharClass(pat, i)
			if err != nil {
				return "", err
			}
			b.WriteString(classExpr)
			i = end

		default:
			b.WriteString(regexp.QuoteMeta(string(ch)))
			i++
		}
	}

	b.WriteString("$")
	return b.String(), nil
}

func translateCharClass(pat string, start int) (next int, expr string, err error) {
	i := start + 1
	if i >= len(pat) {
		return 0, "", fmt.Errorf("unclosed '['")
	}
	negated := false
	if pat[i] == '^' || pat[i] == '!' {
		negated = true
		i++
	}
	var content strings.Builder
	first := true
	for i < len(pat) {
		c := pat[i]
		if c == ']' && !first {
			if content.Len() == 0 {
				return 0, "", fmt.Errorf("empty character class '[]'")
			}
			var out strings.Builder
			out.WriteByte('[')
			if negated {
				out.WriteString("^/")
			}
			out.WriteString(content.String())
			out.WriteByte(']')
			return i + 1, out.String(), nil
		}
		if c == '/' {
			return 0, "", fmt.Errorf("character class cannot contain '/'")
		}
		if c == ']' {
			content.WriteString(`\]`)
		} else if c == '\\' {
			content.WriteString(`\\`)
		} else {
			content.WriteByte(c)
		}
		first = false
		i++
	}
	return 0, "", fmt.Errorf("unclosed '['")
}
