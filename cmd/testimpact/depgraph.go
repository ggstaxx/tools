package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/indexfmt"
)

// depGraph is the full build graph of one checkout: module packages plus every
// standard library and external package their builds and tests link. It is
// slower to load than pkgGraph and answers questions pkgGraph cannot: which
// module version provides a package, and what a package already links.
type depGraph struct {
	modules map[string]string   // module identities by exact go list ID
	forward map[string][]string // exact go list IDs, including test variants
	pkgs    map[string]*depNode
	rev     map[string]map[string]struct{} // package -> packages whose build or tests import it
}

type depNode struct {
	name     string
	module   string // identity of the providing module version; "" for std, mainModule for the main module
	relDir   string // slash path below the checkout root; "" when outside it
	standard bool
	imports  []string // non-test imports
}

const mainModule = "main"

type listedModule struct {
	Path    string
	Version string
	Sum     string
	Main    bool
	Replace *struct {
		Path    string
		Version string
	}
}

func (m *listedModule) identity() string {
	if m == nil {
		return ""
	}
	if m.Main {
		return mainModule
	}
	id := m.Path + "@" + m.Version
	if m.Replace != nil {
		id += " => " + m.Replace.Path
		if m.Replace.Version != "" {
			id += "@" + m.Replace.Version
		}
	}
	if m.Sum != "" {
		id += " " + m.Sum
	}
	return id
}

// loadDepGraph lists the dependency closure of ./... (plus extraPkgs) in
// modDir. root is the checkout root that relDir values are relative to.
func loadDepGraph(ctx context.Context, root, modDir, tags string, extraPkgs []string) (*depGraph, error) {
	return listDepGraph(ctx, root, modDir, tags, append([]string{"./..."}, extraPkgs...))
}

func listDepGraph(ctx context.Context, root, modDir, tags string, packages []string) (*depGraph, error) {
	args := []string{"list", "-deps", "-test", "-json=ImportPath,Name,Dir,Standard,ForTest,Module,Imports"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	g := &depGraph{modules: map[string]string{}, forward: map[string][]string{}, pkgs: make(map[string]*depNode), rev: make(map[string]map[string]struct{})}
	for _, batch := range indexfmt.GoListBatches(packages) {
		cmd := exec.CommandContext(ctx, "go", append(args, batch...)...)
		cmd.Dir = modDir
		out, err := indexfmt.GoOutput(cmd)
		if err != nil {
			return nil, fmt.Errorf("go list -deps: %w", err)
		}
		if err := g.mergeList(root, out); err != nil {
			return nil, err
		}
	}
	return g, nil
}

func (g *depGraph) mergeList(root string, out []byte) error {
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var p struct {
			ImportPath, Name, Dir, ForTest string
			Standard                       bool
			Module                         *listedModule
			Imports                        []string
		}
		if err := dec.Decode(&p); err != nil {
			return err
		}
		g.modules[p.ImportPath] = p.Module.identity()
		g.forward[p.ImportPath] = slices.Clone(p.Imports)
		for i, imp := range p.Imports {
			p.Imports[i] = stripTestVariant(imp)
		}
		// A test variant ("p [q.test]", "q_test [q.test]") only exists to
		// test q, so q's tests are what depends on its imports.
		importer := p.ImportPath
		if p.ForTest != "" {
			importer = p.ForTest
		} else {
			n := &depNode{name: p.Name, module: p.Module.identity(), standard: p.Standard, imports: p.Imports}
			if dir, err := filepath.EvalSymlinks(p.Dir); err == nil {
				if rel, err := filepath.Rel(root, dir); err == nil && filepath.IsLocal(rel) {
					n.relDir = filepath.ToSlash(rel)
				}
			}
			g.pkgs[p.ImportPath] = n
		}
		for _, imp := range p.Imports {
			if imp == importer {
				continue
			}
			m := g.rev[imp]
			if m == nil {
				m = make(map[string]struct{})
				g.rev[imp] = m
			}
			m[importer] = struct{}{}
		}
	}
	return nil
}

// Variants of dependencies may have no ordinary node in this listing.
// The target's own test sources are already included by SnapshotModuleFiles.
func (g *depGraph) linkedMainPackages(pkg string) []string {
	main := map[string]bool{pkg: true}
	for _, id := range g.linkedPackages(pkg) {
		name := stripTestVariant(id)
		if id == pkg+".test" || id != name && (name == pkg || name == pkg+"_test") {
			continue
		}
		if g.modules[id] == mainModule {
			main[name] = true
		}
	}
	return slices.Sorted(maps.Keys(main))

}

// linkedPackages follows the synthetic binary's imports before the reverse
// graph collapses variants. Other packages' test-only imports stay isolated.
func (g *depGraph) linkedPackages(pkg string) []string {
	seen := map[string]bool{}
	queue := []string{pkg + ".test"}
	var ids []string
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		queue = append(queue, g.forward[id]...)
	}
	slices.Sort(ids)
	return ids
}

func stripTestVariant(importPath string) string {
	p, _, _ := strings.Cut(importPath, " ")
	return p
}

// dependents returns every package whose build or tests reach a seed,
// including the seeds.
func (g *depGraph) dependents(seeds []string) map[string]struct{} {
	visited := make(map[string]struct{}, len(seeds))
	queue := slices.Clone(seeds)
	for _, s := range seeds {
		visited[s] = struct{}{}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for importer := range g.rev[cur] {
			if _, ok := visited[importer]; !ok {
				visited[importer] = struct{}{}
				queue = append(queue, importer)
			}
		}
	}
	return visited
}

// links reports whether any program linking pkg also links dep.
func (g *depGraph) links(pkg, dep string) bool {
	if g.pkgs[pkg] == nil {
		return false
	}
	visited := map[string]struct{}{pkg: {}}
	queue := []string{pkg}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		n := g.pkgs[cur]
		if n == nil {
			continue
		}
		for _, imp := range n.imports {
			if imp == dep {
				return true
			}
			if _, ok := visited[imp]; !ok {
				visited[imp] = struct{}{}
				queue = append(queue, imp)
			}
		}
	}
	return false
}

// inDir returns the packages whose source directory is relDir.
func (g *depGraph) inDir(relDir string) []string {
	relDir = path.Clean(relDir)
	var out []string
	for p, n := range g.pkgs {
		if n.relDir == relDir {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// changedModulePackages groups the external packages that base and head get
// from different module versions (or that only one of them links) by a
// description of the module change.
func changedModulePackages(base, head *depGraph) map[string][]string {
	out := make(map[string][]string)
	shortID := func(id string) string {
		parts := strings.Fields(id)
		if len(parts) > 0 && strings.HasPrefix(parts[len(parts)-1], "h1:") {
			parts = parts[:len(parts)-1]
		}
		return strings.Join(parts, " ")
	}
	add := func(p, from, to string) {
		reason := "module dependency changed: "
		switch {
		case from == "":
			reason += "added " + shortID(to)
		case to == "":
			reason += "removed " + shortID(from)
		default:
			reason += shortID(from) + " -> " + shortID(to)
		}
		out[reason] = append(out[reason], p)
	}
	for p, b := range base.pkgs {
		h := head.pkgs[p]
		if h == nil {
			if !b.standard && b.module != mainModule {
				add(p, b.module, "")
			}
			continue
		}
		if b.module != h.module {
			add(p, b.module, h.module)
		}
	}
	for p, h := range head.pkgs {
		if base.pkgs[p] == nil && !h.standard && h.module != mainModule {
			add(p, "", h.module)
		}
	}
	return out
}
