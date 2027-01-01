package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/workspace"
	"github.com/ggstaxx/tools/internal/worktree"
)

type rawDependency struct {
	name, module, dir, owner string
	standard                 bool
	imports                  []string
	embeds                   []string
}

// depGraph is the full build graph of one checkout: module packages plus every
// standard library and external package their builds and tests link. It is
// slower to load than pkgGraph and answers questions pkgGraph cannot: which
// module version provides a package, and what a package already links.
type depGraph struct {
	inputs            map[string]worktree.Inputs
	raw               map[string]rawDependency
	outside           string
	locationDependent bool
	modules           map[string]string   // module identities by exact go list ID
	forward           map[string][]string // exact go list IDs, including test variants
	pkgs              map[string]*depNode
	rev               map[string]map[string]struct{} // package -> packages whose build or tests import it
}

type depNode struct {
	name     string
	module   string // identity of the providing module version; "" for std, mainModule for the main module
	relDir   string // slash path below the checkout root; "" when outside it
	standard bool
	imports  []string // non-test imports
}

const mainModule = "main:"

type listedModule struct {
	Path    string
	Version string
	Sum     string
	Main    bool
	Replace *struct {
		Path    string
		Version string
		Sum     string
	}
}

func (m *listedModule) identity() string {
	if m == nil {
		return ""
	}
	if m.Main {
		return mainModule + m.Path
	}
	id := m.Path + "@" + m.Version
	if m.Replace != nil {
		id += " => " + m.Replace.Path
		if m.Replace.Version != "" {
			id += "@" + m.Replace.Version
			if m.Replace.Sum != "" {
				id += " " + m.Replace.Sum
			}
		}
	}
	if m.Sum != "" {
		id += " " + m.Sum
	}
	return id
}

// loadDepGraph lists the dependency closure of ./... (plus extraPkgs) in
// modDir. root is the checkout root that relDir values are relative to.
func loadDepGraph(ctx context.Context, diagnostics io.Writer, root, modDir, tags string, extraPkgs []string) (*depGraph, error) {
	return listDepGraph(ctx, diagnostics, root, modDir, tags, append(workspace.From(ctx).Patterns([]string{"./..."}), extraPkgs...))
}

func listDepGraph(ctx context.Context, diagnostics io.Writer, root, modDir, tags string, packages []string) (*depGraph, error) {
	args := []string{"list", "-deps", "-test", "-json=ImportPath,Name,Dir,Standard,ForTest,Module,Imports," + worktree.InputFields}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	root, err := worktree.CheckoutRoot(root)
	if err != nil {
		return nil, err
	}
	g := newDepGraph()
	for _, batch := range indexfmt.GoListBatches(packages) {
		countList(ctx)
		cmd := exec.CommandContext(ctx, "go", append(args, batch...)...)
		cmd.Dir = modDir
		workspace.From(ctx).Configure(cmd)
		out, err := indexfmt.GoOutputTo(cmd, diagnostics)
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
			worktree.Inputs
			ImportPath, Name, Dir, ForTest string
			Standard                       bool
			Module                         *listedModule
			Imports                        []string
		}
		if err := dec.Decode(&p); err != nil {
			return err
		}
		dir := worktree.ResolvedRel(root, p.Dir)
		if p.Module != nil && p.Module.Replace != nil && p.Module.Replace.Version == "" && !filepath.IsLocal(p.Module.Replace.Path) {
			g.locationDependent = true
		}
		if dir == "" && !p.Standard && (p.Module == nil || p.Module.Version == "" || p.Module.Replace != nil && p.Module.Replace.Version == "") {
			if g.outside == "" || p.ImportPath < g.outside {
				g.outside = p.ImportPath
			}
		}
		var embeds []string
		if dir != "" && !p.Standard {
			g.inputs[p.ImportPath] = p.Inputs
			embeds = p.Embeds()
		}
		g.add(p.ImportPath, rawDependency{p.Name, p.Module.identity(), dir, p.ForTest, p.Standard, p.Imports, embeds})
	}
	return nil
}

func newDepGraph() *depGraph {
	return &depGraph{
		inputs:  make(map[string]worktree.Inputs),
		raw:     make(map[string]rawDependency),
		modules: make(map[string]string),
		forward: make(map[string][]string),
		pkgs:    make(map[string]*depNode),
		rev:     make(map[string]map[string]struct{}),
	}
}

func (g *depGraph) checkInputs(ctx context.Context, root string, outputs []string) error {
	var files []string
	for _, id := range slices.Sorted(maps.Keys(g.inputs)) {
		names, err := g.inputs[id].Check(g.raw[id].dir, outputs)
		if err != nil {
			return err
		}
		files = append(files, names...)
	}
	return worktree.CheckIgnored(ctx, root, files...)
}

// Dependency assets can belong to vendor or nested replacement modules
// absent from ./... . Preserve their reverse edges through hydration.
func (g *depGraph) addEmbeds(pg *pkgGraph) {
	for id, d := range g.raw {
		owner := stripTestVariant(id)
		if d.owner != "" {
			owner = d.owner
		}
		for _, file := range d.embeds {
			name := path.Join(d.dir, file)
			if pg.embedOwner[name] == nil {
				pg.embedOwner[name] = map[string]struct{}{}
			}
			pg.embedOwner[name][owner] = struct{}{}
		}
	}
}

// Preserve exact forward IDs. Only the reverse and ordinary package
// projections collapse test variants, identically on disk and at hydration.
func (g *depGraph) add(id string, d rawDependency) {
	g.raw[id] = d
	g.modules[id] = d.module
	g.forward[id] = d.imports
	imports := make([]string, len(d.imports))
	for i, imp := range d.imports {
		imports[i] = stripTestVariant(imp)
	}
	importer := d.owner
	if importer == "" {
		importer = id
		g.pkgs[id] = &depNode{name: d.name, module: d.module, relDir: d.dir, standard: d.standard, imports: imports}
	}
	for _, imp := range imports {
		if imp == importer {
			continue
		}
		if g.rev[imp] == nil {
			g.rev[imp] = map[string]struct{}{}
		}
		g.rev[imp][importer] = struct{}{}
	}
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
		if strings.HasPrefix(g.modules[id], mainModule) {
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
	// Some dependencies exist only as test variants. Their imports have
	// already been collapsed onto the package under test in the reverse graph.
	var out []string
	for id, n := range g.pkgs {
		if n.relDir == relDir {
			out = append(out, id)
		}
	}
	for id, d := range g.raw {
		if d.owner != "" && d.dir == relDir {
			out = append(out, stripTestVariant(id))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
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
	// A dependency imported by external tests may exist only as a ForTest ID.
	for id, b := range base.raw {
		h, ok := head.raw[id]
		if !ok && (b.standard || strings.HasPrefix(b.module, mainModule)) {
			continue
		}
		if b.module != h.module {
			add(stripTestVariant(id), b.module, h.module)
			if b.owner != "" {
				add(b.owner, b.module, h.module)
			}
			if h.owner != "" && h.owner != b.owner {
				add(h.owner, b.module, h.module)
			}
		}
	}
	for id, h := range head.raw {
		if _, ok := base.raw[id]; !ok && !h.standard && !strings.HasPrefix(h.module, mainModule) {
			add(stripTestVariant(id), "", h.module)
			if h.owner != "" {
				add(h.owner, "", h.module)
			}
		}
	}
	return out
}

func snapshotGraph(pg *pkgGraph, dg *depGraph, bins []string) *indexfmt.GraphSnapshot {
	paths, mods := map[string]int{}, map[string]int{}
	collect := func(list []string) {
		for _, p := range list {
			paths[p] = 0
		}
	}
	for id, d := range dg.raw {
		paths[id] = 0
		if d.owner != "" {
			paths[d.owner] = 0
		}
		if d.module != "" {
			mods[d.module] = 0
		}
		collect(d.imports)
	}
	for id, n := range pg.nodes {
		paths[id] = 0
		collect(n.Imports)
		collect(n.TestImports)
		collect(n.XTestImports)
	}
	intern := func(m map[string]int) []string {
		names := slices.Sorted(maps.Keys(m))
		for i, name := range names {
			m[name] = i + 1
		}
		return names
	}
	g := &indexfmt.GraphSnapshot{Paths: intern(paths), Modules: intern(mods), Binaries: bins}
	ids := func(names []string) []int {
		var list []int
		for _, s := range names {
			list = append(list, paths[s])
		}
		return list
	}
	for _, id := range g.Paths {
		if n := pg.nodes[id]; n != nil {
			g.PkgNodes = append(g.PkgNodes, indexfmt.PkgNodeSnap{
				ImportPath: paths[id], RelDir: n.RelDir, TestGoFiles: n.TestGoFiles, XTestGoFiles: n.XTestGoFiles,
				Imports: ids(n.Imports), TestImports: ids(n.TestImports), XTestImports: ids(n.XTestImports),
				EmbedFiles: n.EmbedFiles, TestEmbedFiles: n.TestEmbedFiles, XTestEmbedFiles: n.XTestEmbedFiles})
		}
		if d, ok := dg.raw[id]; ok {
			g.DepNodes = append(g.DepNodes, indexfmt.DepNodeSnap{ID: paths[id], Name: d.name, ForTest: paths[d.owner], Module: mods[d.module], RelDir: d.dir, Standard: d.standard, Imports: ids(d.imports), EmbedFiles: d.embeds})
		}
	}
	g.Digest = g.ComputeDigest()
	return g
}

// hydrateGraph requires a validated snapshot.
func hydrateGraph(g *indexfmt.GraphSnapshot, modPath, modRel string) (*pkgGraph, *depGraph) {
	lookup := func(table []string, id int) string {
		if id == 0 {
			return ""
		}
		return table[id-1]
	}
	names := func(ids []int) []string {
		var list []string
		for _, id := range ids {
			list = append(list, g.Paths[id-1])
		}
		return list
	}
	dg := newDepGraph()
	for _, d := range g.DepNodes {
		dg.add(g.Paths[d.ID-1], rawDependency{d.Name, lookup(g.Modules, d.Module), d.RelDir, lookup(g.Paths, d.ForTest), d.Standard, names(d.Imports), d.EmbedFiles})
	}
	var nodes []pkgGraphNode
	for _, n := range g.PkgNodes {
		nodes = append(nodes, pkgGraphNode{ImportPath: g.Paths[n.ImportPath-1], RelDir: n.RelDir, TestGoFiles: n.TestGoFiles, XTestGoFiles: n.XTestGoFiles,
			Imports: names(n.Imports), TestImports: names(n.TestImports), XTestImports: names(n.XTestImports),
			EmbedFiles: n.EmbedFiles, TestEmbedFiles: n.TestEmbedFiles, XTestEmbedFiles: n.XTestEmbedFiles})
	}
	pg := buildPkgGraphWithModRel(modPath, modRel, nodes)
	dg.addEmbeds(pg)
	return pg, dg
}
