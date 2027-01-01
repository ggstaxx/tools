package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/workspace"
)

// PkgPattern represents an exact or recursive ('...') Go package selector
// relative to a module path (or a full import path).
type PkgPattern struct {
	work      *workspace.Workspace
	Raw       string
	Base      string // "." for module root, or cleaned module-relative / full path without "/..."
	Recursive bool
}

// ParsePkgPattern validates and parses a Go package selector such as:
//   - "." or "./"            (module root package only)
//   - "..." or "./..."       (module root and all subpackages)
//   - "e2e/..."              (e2e and all subpackages)
//   - "e2e/core"             (exact package)
//   - "example.com/m/e2e/..." (full import path pattern)
func ParsePkgPattern(spec string) (PkgPattern, error) {
	raw := strings.TrimSpace(spec)
	if raw == "" {
		return PkgPattern{}, fmt.Errorf("empty package pattern")
	}
	s := strings.ReplaceAll(raw, "\\", "/")
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimSuffix(s, "/")

	if s == "" || s == "." {
		return PkgPattern{Raw: raw, Base: ".", Recursive: false}, nil
	}
	if s == "..." {
		return PkgPattern{Raw: raw, Base: ".", Recursive: true}, nil
	}
	if strings.HasSuffix(s, "/...") {
		base := strings.TrimSuffix(s, "/...")
		base = strings.TrimSuffix(base, "/")
		if base == "" || base == "." {
			return PkgPattern{Raw: raw, Base: ".", Recursive: true}, nil
		}
		if strings.Contains(base, "...") {
			return PkgPattern{}, fmt.Errorf("package pattern %q only supports trailing '...'", spec)
		}
		if err := validatePkgBase(base, spec); err != nil {
			return PkgPattern{}, err
		}
		return PkgPattern{Raw: raw, Base: base, Recursive: true}, nil
	}
	if strings.Contains(s, "...") {
		return PkgPattern{}, fmt.Errorf("package pattern %q only supports trailing '/...'", spec)
	}
	if err := validatePkgBase(s, spec); err != nil {
		return PkgPattern{}, err
	}
	return PkgPattern{Raw: raw, Base: s, Recursive: false}, nil
}

func validatePkgBase(base, raw string) error {
	if strings.HasPrefix(base, "/") {
		return fmt.Errorf("package pattern %q must not start with '/'", raw)
	}
	for seg := range strings.SplitSeq(base, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("package pattern %q contains invalid path segment %q", raw, seg)
		}
	}
	return nil
}

// ResolvePkgSpec resolves a non-recursive package spec to a full import path.
func ResolvePkgSpec(modPath, spec string) string {
	p, err := ParsePkgPattern(spec)
	if err != nil {
		s := strings.TrimSpace(spec)
		s = strings.TrimPrefix(s, "./")
		s = strings.TrimSuffix(s, "/")
		if s == "" || s == "." {
			return modPath
		}
		if modPath == "" || s == modPath || strings.HasPrefix(s, modPath+"/") {
			return s
		}
		return modPath + "/" + s
	}
	return p.Resolve(modPath)
}

// Explicit ./ selectors refer to checkout directories. Bare selectors
// matching a member import path take precedence over directory names.
func (p PkgPattern) relative() bool {
	if p.work == nil {
		return false
	}
	_, full := p.work.ModuleForImport(p.Base)
	return !full || strings.HasPrefix(strings.ReplaceAll(p.Raw, "\\", "/"), "./")
}

// Resolve returns the full base import path for p under modPath.
func (p PkgPattern) Resolve(modPath string) string {
	if p.work != nil {
		if p.relative() {
			return p.work.Import(p.Base)
		}
		return p.Base
	}
	if p.Base == "." || p.Base == "" {
		return modPath
	}
	if modPath == "" || p.Base == modPath || strings.HasPrefix(p.Base, modPath+"/") {
		return p.Base
	}
	return modPath + "/" + p.Base
}

// Canonical returns the canonical module-resolved string representation.
func (p PkgPattern) Canonical(modPath string) string {
	if p.relative() && p.Recursive {
		if p.Base == "." {
			return "./..."
		}
		return "./" + p.Base + "/..."
	}
	base := p.Resolve(modPath)
	if p.Recursive {
		if base == "" {
			return "..."
		}
		return base + "/..."
	}
	return base
}

// Match reports whether importPath satisfies p under modPath.
func (p PkgPattern) Match(importPath, modPath string) bool {
	// A recursive checkout directory can span nested Use roots with
	// unrelated import paths, or be above every member.
	if p.relative() && p.Recursive {
		dir := p.work.Dir(importPath)
		return dir != "" && (p.Base == "." || dir == p.Base || strings.HasPrefix(dir, p.Base+"/"))
	}
	base := p.Resolve(modPath)
	if !p.Recursive {
		return importPath == base
	}
	if base == "" {
		return true
	}
	return importPath == base || strings.HasPrefix(importPath, base+"/")
}

// ExpandPatterns expands a list of PkgPatterns against knownPkgs. Exact
// patterns are always included even if not yet present in knownPkgs; recursive
// patterns expand to all matching entries in knownPkgs.
func ExpandPatterns(modPath string, patterns []PkgPattern, knownPkgs []string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(pkg string) {
		if pkg == "" {
			return
		}
		if _, ok := seen[pkg]; !ok {
			seen[pkg] = struct{}{}
			out = append(out, pkg)
		}
	}
	for _, pat := range patterns {
		if !pat.Recursive {
			add(pat.Resolve(modPath))
			continue
		}
		for _, pkg := range knownPkgs {
			if pat.Match(pkg, modPath) {
				add(pkg)
			}
		}
	}
	slices.Sort(out)
	return out
}
