package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
)

// treeView is one side of a comparison: a git revision and a directory it is
// checked out in.
type treeView struct {
	rev      string // commit or tree object
	root     string // checkout root
	repoRoot string // repository git commands run in
	gitEnv   []string
	modDir   string
	tags     string
	binaries []string

	deps    *depGraph
	depsErr error
}

func (v *treeView) git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = v.repoRoot
	cmd.Env = v.gitEnv
	return cmd.Output()
}

func (v *treeView) show(ctx context.Context, repoRel string) ([]byte, error) {
	out, err := v.git(ctx, "show", v.rev+":"+repoRel)
	if err != nil {
		return nil, fmt.Errorf("git show %s:%s failed: %w", shortSHA(v.rev), repoRel, err)
	}
	return out, nil
}

// depGraph loads the full dependency graph on first use.
func (v *treeView) depGraph(ctx context.Context) (*depGraph, error) {
	if v.deps == nil && v.depsErr == nil {
		v.deps, v.depsErr = loadDepGraph(ctx, v.root, v.modDir, v.tags, v.binaries)
	}
	return v.deps, v.depsErr
}

// comparison holds everything needed to judge which packages the changes
// between two revisions can affect. plan and index -prev share it, so a rule
// about what a file change means exists once.
type comparison struct {
	cfg             *config.Config
	modPath, modRel string
	base, head      *treeView
	graph           *pkgGraph // BASE ∪ HEAD
	changes         []FileChange
	cleanups        []func()
}

type comparisonOptions struct {
	cfg             *config.Config
	repoRoot        string
	modPath, modRel string
	tags            string
	baseRev         string
	headRev         string   // commit or tree object
	baseDir         string   // existing checkout of baseRev; "" checks one out
	headInPlace     bool     // repoRoot's working tree is headRev
	gitEnv          []string // environment for git commands that read headRev
}

// close removes the temporary checkouts.
func (c *comparison) close() {
	for _, fn := range slices.Backward(c.cleanups) {
		fn()
	}
	c.cleanups = nil
}

func openComparison(ctx context.Context, o comparisonOptions) (_ *comparison, err error) {
	c := &comparison{cfg: o.cfg, modPath: o.modPath, modRel: o.modRel}
	defer func() {
		if err != nil {
			c.close()
		}
	}()
	view := func(rev, dir string) *treeView {
		return &treeView{
			rev: rev, root: dir, repoRoot: o.repoRoot, gitEnv: o.gitEnv,
			modDir: joinModDir(dir, o.modRel), tags: o.tags,
		}
	}
	checkout := func(rev, prefix string) (string, error) {
		dir, cleanup, err := checkoutWorktree(ctx, o.repoRoot, rev, prefix)
		if err != nil {
			return "", err
		}
		c.cleanups = append(c.cleanups, cleanup)
		return dir, nil
	}

	headDir := o.repoRoot
	if !o.headInPlace {
		if headDir, err = checkout(o.headRev, "testimpact-head-"); err != nil {
			return nil, fmt.Errorf("checkout HEAD worktree: %w", err)
		}
	}
	c.head = view(o.headRev, headDir)
	if c.graph, err = loadPkgGraph(ctx, c.head.modDir, o.modPath, o.modRel, o.tags, o.cfg); err != nil {
		return nil, fmt.Errorf("load HEAD package graph: %w", err)
	}
	c.base = c.head
	if o.baseRev != o.headRev {
		baseDir := o.baseDir
		if baseDir == "" {
			if baseDir, err = checkout(o.baseRev, "testimpact-base-"); err != nil {
				return nil, fmt.Errorf("checkout BASE worktree: %w", err)
			}
		}
		c.base = view(o.baseRev, baseDir)
		baseGraph, err := loadPkgGraph(ctx, c.base.modDir, o.modPath, o.modRel, o.tags, o.cfg)
		if err != nil {
			return nil, fmt.Errorf("load BASE package graph: %w", err)
		}
		c.graph.union(baseGraph)
	}
	for _, bc := range o.cfg.BinaryConsumers() {
		bin := config.ResolvePkgSpec(o.modPath, bc.Binary)
		for _, v := range []*treeView{c.base, c.head} {
			rel := strings.TrimPrefix(strings.TrimPrefix(bin, o.modPath), "/")
			if fi, err := os.Stat(filepath.Join(v.modDir, filepath.FromSlash(rel))); err == nil && fi.IsDir() && !slices.Contains(v.binaries, bin) {
				v.binaries = append(v.binaries, bin)
			}
		}
	}

	diff, err := c.head.git(ctx, "diff", "-z", "--name-status", "--no-renames", o.baseRev, o.headRev)
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}
	if c.changes, err = parseNameStatusZ(diff); err != nil {
		return nil, fmt.Errorf("parse git diff: %w", err)
	}
	return c, nil
}

// cause is one package affected by a change, and why.
type cause struct {
	pkg, source, reason string
}

// goFileEdit is a changed .go file of a known package, still to be judged by
// its content.
type goFileEdit struct {
	pkg, repoRel, modRelPath, status string
	result                           GoDiffResult
}

// changeSet is the file-level verdict on a comparison.
type changeSet struct {
	wide  []cause      // pkg and everything that depends on it
	local []cause      // only pkg's own tests
	edits []goFileEdit // depends on what changed inside the file
}

// classify sorts every changed file into a changeSet. An error means a change
// could affect anything, so the caller must fall back to a full run.
func (c *comparison) classify(ctx context.Context) (*changeSet, error) {
	cs := &changeSet{}
	addWide := func(pkg, source, reason string) {
		if pkg != "" {
			cs.wide = append(cs.wide, cause{pkg, source, reason})
		}
	}
	knownPkgs := c.graph.knownPackages()
	touched := make(map[string]struct{})
	var moduleFiles []FileChange

	for _, ch := range c.changes {
		repoRel := filepath.ToSlash(ch.Path)
		ownModuleFile := c.isOwnModuleFile(repoRel) && !c.cfg.MatchesGlobalRule(repoRel)
		if c.cfg.IsGlobalInvalidationFile(repoRel) && !ownModuleFile {
			return nil, errors.New("global invalidation file changed: " + repoRel)
		}

		consumers, matchedAsset := c.cfg.MatchAssetConsumers(repoRel, c.modPath, knownPkgs)
		for _, consumer := range consumers {
			addWide(consumer, repoRel, "non-import asset changed: "+repoRel)
		}
		for owner := range c.graph.embedOwner[repoRel] {
			matchedAsset = true
			addWide(owner, repoRel, "embedded file changed: "+repoRel)
		}
		if ownModuleFile {
			moduleFiles = append(moduleFiles, ch)
			continue
		}

		modRelPath, insideMod := toModuleRelPath(repoRel, c.modRel)
		if !insideMod {
			if matchedAsset || c.cfg.IsIgnoredFile(repoRel) {
				continue
			}
			return nil, errors.New("unclassified file outside module changed: " + repoRel)
		}

		if isTestdataPath(modRelPath) {
			if owner := enclosingTestdataPkg(c.modPath, modRelPath, c.graph); owner != "" {
				cs.local = append(cs.local, cause{owner, repoRel, "testdata changed: " + repoRel})
				continue
			}
			if matchedAsset {
				continue
			}
			return nil, errors.New("unowned testdata file changed: " + repoRel)
		}

		pkgPath := importPathForFile(c.modPath, modRelPath)

		if isPackageNativeSource(modRelPath) {
			if c.graph.nodes[pkgPath] != nil {
				addWide(pkgPath, repoRel, "native source changed: "+repoRel)
				continue
			}
			if matchedAsset {
				continue
			}
			return nil, errors.New("unclassified native source changed: " + repoRel)
		}

		if !strings.HasSuffix(modRelPath, ".go") {
			if matchedAsset || c.cfg.IsIgnoredFile(repoRel) {
				continue
			}
			return nil, errors.New("unclassified non-Go file changed: " + repoRel)
		}

		if c.graph.nodes[pkgPath] == nil {
			// Not a package of this module: a nested module or vendored
			// package the build may still link, or a file no build uses.
			users, err := c.dependentsOfDir(ctx, path.Dir(repoRel))
			if err != nil {
				return nil, fmt.Errorf("Go file outside the module's packages changed: %s: %w", repoRel, err)
			}
			for _, pkg := range users {
				addWide(pkg, repoRel, "linked package outside this module changed: "+repoRel)
			}
			continue
		}
		if strings.HasSuffix(modRelPath, ".pb.go") {
			addWide(pkgPath, repoRel, "generated protobuf changed: "+repoRel)
			continue
		}
		cs.edits = append(cs.edits, goFileEdit{pkg: pkgPath, repoRel: repoRel, modRelPath: modRelPath, status: ch.Status})
	}

	if len(moduleFiles) > 0 {
		causes, err := c.moduleFileCauses(ctx, moduleFiles)
		if err != nil {
			return nil, fmt.Errorf("global invalidation file changed: %w", err)
		}
		cs.wide = append(cs.wide, causes...)
	}

	if len(cs.edits)+len(cs.wide) > 0 {
		base, head, err := c.depGraphs(ctx)
		if err != nil {
			return nil, err
		}
		// Merge edges before traversal: a path may cross external modules
		// or combine edges from different revisions.
		for _, g := range []*depGraph{base, head} {
			c.graph.union(&pkgGraph{revDeps: g.rev})
		}
		if err := c.analyzeEdits(ctx, cs); err != nil {
			return nil, err
		}
	}
	for _, e := range cs.edits {
		if !e.result.TestOnly {
			touched[e.pkg] = struct{}{}
		}
	}
	for _, w := range cs.wide {
		touched[w.pkg] = struct{}{}
	}
	for _, bc := range c.cfg.BinaryConsumers() {
		bin := config.ResolvePkgSpec(c.modPath, bc.Binary)
		deps := c.graph.transitiveForwardDeps(bin)
		for pkg := range touched {
			if c.base.deps != nil && c.head.deps != nil && (c.base.deps.links(bin, pkg) || c.head.deps.links(bin, pkg)) {
				deps[pkg] = struct{}{}
			}
		}
		for dep := range deps {
			if _, hit := touched[dep]; hit {
				for _, consumer := range config.ExpandPatterns(c.modPath, bc.Consumers, knownPkgs) {
					addWide(consumer, bc.Binary, "external test binary input changed: "+bc.Binary)
				}
				break
			}
		}
	}
	return cs, nil
}

func (c *comparison) isOwnModuleFile(repoRel string) bool {
	return repoRel == repoRelFromMod(c.modRel, "go.mod") || repoRel == repoRelFromMod(c.modRel, "go.sum")
}

func (c *comparison) depGraphs(ctx context.Context) (base, head *depGraph, err error) {
	if base, err = c.base.depGraph(ctx); err != nil {
		return nil, nil, err
	}
	if head, err = c.head.depGraph(ctx); err != nil {
		return nil, nil, err
	}
	return base, head, nil
}

// modulePackages returns this module's packages whose build or tests reach any
// of seeds, in BASE or HEAD.
func (c *comparison) modulePackages(base, head *depGraph, seeds []string) []string {
	set := base.dependents(seeds)
	maps.Copy(set, head.dependents(seeds))
	var out []string
	for p := range set {
		if c.graph.nodes[p] != nil {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func (c *comparison) dependentsOfDir(ctx context.Context, repoRelDir string) ([]string, error) {
	base, head, err := c.depGraphs(ctx)
	if err != nil {
		return nil, err
	}
	seeds := append(base.inDir(repoRelDir), head.inDir(repoRelDir)...)
	if len(seeds) == 0 {
		return nil, nil
	}
	return c.modulePackages(base, head, seeds), nil
}

// moduleFileCauses narrows an edit of the module's own go.mod/go.sum to the
// packages that link a module whose selected version changed. Anything else in
// go.mod (language version, godebug, toolchain, ...) stays global.
func (c *comparison) moduleFileCauses(ctx context.Context, files []FileChange) ([]cause, error) {
	for _, ch := range files {
		repoRel := filepath.ToSlash(ch.Path)
		isSum := path.Base(repoRel) == "go.sum"
		if ch.Status != "M" {
			if isSum {
				continue // appears with the first requirement, goes with the last
			}
			return nil, errors.New(repoRel + " added or removed")
		}
		baseSrc, err := c.base.show(ctx, repoRel)
		if err != nil {
			return nil, err
		}
		headSrc, err := c.head.show(ctx, repoRel)
		if err != nil {
			return nil, err
		}
		if isSum {
			if mod := conflictingSum(baseSrc, headSrc); mod != "" {
				return nil, fmt.Errorf("%s: checksum of %s changed", repoRel, mod)
			}
			continue
		}
		baseMod, err := goModBeyondRequirements(ctx, baseSrc)
		if err != nil {
			return nil, err
		}
		headMod, err := goModBeyondRequirements(ctx, headSrc)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(baseMod, headMod) {
			return nil, errors.New(repoRel + ": more than module requirements changed")
		}
	}
	base, head, err := c.depGraphs(ctx)
	if err != nil {
		return nil, err
	}
	var out []cause
	source := repoRelFromMod(c.modRel, "go.mod")
	changed := changedModulePackages(base, head)
	for _, reason := range slices.Sorted(maps.Keys(changed)) {
		for _, pkg := range c.modulePackages(base, head, changed[reason]) {
			out = append(out, cause{pkg, source, reason})
		}
	}
	return out, nil
}

// goModBeyondRequirements decodes go.mod without the directives that only
// select module versions, whose effect the dependency graphs show directly.
func goModBeyondRequirements(ctx context.Context, src []byte) (map[string]any, error) {
	dir, err := os.MkdirTemp("", "testimpact-gomod-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(file, src, 0o600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "go", "mod", "edit", "-json", file)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go mod edit -json: %w", err)
	}
	var mod map[string]any
	if err := json.Unmarshal(out, &mod); err != nil {
		return nil, err
	}
	for _, key := range []string{"Require", "Replace", "Exclude", "Retract"} {
		delete(mod, key)
	}
	return mod, nil
}

// conflictingSum returns a module whose recorded hash differs between two
// go.sum files, or "".
func conflictingSum(base, head []byte) string {
	parse := func(data []byte) map[string]string {
		m := make(map[string]string)
		for line := range bytes.Lines(data) {
			if f := strings.Fields(string(line)); len(f) == 3 {
				m[f[0]+" "+f[1]] = f[2]
			}
		}
		return m
	}
	b, h := parse(base), parse(head)
	for _, k := range slices.Sorted(maps.Keys(b)) {
		if sum, ok := h[k]; ok && sum != b[k] {
			return k
		}
	}
	return ""
}

// importChangeReason explains why an import change in a file of pkg can affect
// code beyond the functions edited with it, or returns "". It cannot when no
// name that existing code uses changes its meaning and no program starts or
// stops linking (and so initializing) a package.
func (c *comparison) importChangeReason(ctx context.Context, pkg string, baseImports, headImports []importSpec) string {
	base, head, err := c.depGraphs(ctx)
	if err != nil {
		return "imports changed"
	}
	bind := func(g *depGraph, specs []importSpec) (names map[string]string, paths map[string]struct{}, ok bool) {
		names, paths = make(map[string]string), make(map[string]struct{})
		for _, s := range specs {
			paths[s.path] = struct{}{}
			name := s.name
			if name == "" {
				n := g.pkgs[s.path]
				if n == nil {
					return nil, nil, false
				}
				name = n.name
			}
			switch name {
			case "_":
			case ".":
				names[". "+s.path] = s.path
			default:
				names[name] = s.path
			}
		}
		return names, paths, true
	}
	baseNames, basePaths, ok1 := bind(base, baseImports)
	headNames, headPaths, ok2 := bind(head, headImports)
	if !ok1 || !ok2 {
		return "imports changed"
	}
	for name, p := range headNames {
		old, existed := baseNames[name]
		if existed && old != p {
			return fmt.Sprintf("import name %s now means %s", name, p)
		}
		if !existed && (strings.HasPrefix(name, ".") || isPredeclared(name)) {
			return "import changes the meaning of existing names: " + p
		}
	}
	for name, p := range baseNames {
		if _, kept := headNames[name]; !kept && (strings.HasPrefix(name, ".") || isPredeclared(name)) {
			return "import changes the meaning of existing names: " + p
		}
	}
	for p := range headPaths {
		if _, had := basePaths[p]; !had && p != "unsafe" && !base.links(pkg, p) {
			return "import newly links " + p
		}
	}
	for p := range basePaths {
		if _, kept := headPaths[p]; !kept && p != "unsafe" && !head.links(pkg, p) {
			return "import no longer links " + p
		}
	}
	return ""
}

// packageSyntax includes inactive files and internal and external tests. A
// binding's identity includes its file and kind so moves and replacements
// cannot disappear when comparing the two sets.
type packageSyntax struct {
	bindings map[string]map[string]bool
	dot      bool
	reached  map[string]bool
}

func readPackage(v *treeView, dir string) (packageSyntax, error) {
	p := packageSyntax{bindings: map[string]map[string]bool{}}
	files := map[string]*ast.File{}
	abs := filepath.Join(v.modDir, filepath.FromSlash(dir))
	entries, err := os.ReadDir(abs)
	if err != nil && !os.IsNotExist(err) {
		return p, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(abs, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			return p, err
		}
		files[path.Join(dir, e.Name())] = file
		bind := func(name, kind string) {
			if name == "_" {
				return
			}
			if p.bindings[name] == nil {
				p.bindings[name] = map[string]bool{}
			}
			p.bindings[name][e.Name()+":"+kind] = true
		}
		for _, imp := range fileImports(file) {
			name := imp.name
			if name == "" {
				if dep := v.deps.pkgs[imp.path]; dep != nil {
					name = dep.name
				} else {
					name = path.Base(imp.path)
				}
			}
			if name == "." {
				p.dot = true
			}
			bind(name, "import "+imp.path)
		}
		for _, d := range file.Decls {
			switch x := d.(type) {
			case *ast.FuncDecl:
				if x.Recv == nil && x.Name.Name != "init" {
					bind(x.Name.Name, "func")
				}
			case *ast.GenDecl:
				for _, spec := range x.Specs {
					switch y := spec.(type) {
					case *ast.TypeSpec:
						bind(y.Name.Name, "type")
					case *ast.ValueSpec:
						for _, id := range y.Names {
							bind(id.Name, x.Tok.String())
						}
					}
				}
			}
		}
	}
	p.reached, err = indexfmt.VarInitClosure(files)
	return p, err
}

func packageGuard(base, head packageSyntax, e goFileEdit) string {
	// Non-isolated test edits (including shared helpers) do not carry
	// individual changed keys. Conservatively consider the entire file.
	if !e.result.Isolated {
		for _, reached := range []map[string]bool{base.reached, head.reached} {
			for sym := range reached {
				if strings.HasPrefix(sym, e.modRelPath+"::") {
					return "package variable initializer depends on " + e.modRelPath
				}
			}
		}
	}
	for _, name := range slices.Concat(e.result.AddedFuncs, e.result.RemovedFuncs, e.result.AddedTests, e.result.RemovedTests) {
		sym := e.modRelPath + "::" + name
		if base.reached[sym] || head.reached[sym] {
			return "package variable initializer depends on " + sym
		}
	}
	for _, sym := range e.result.ChangedFuncs {
		if e.result.TestOnly {
			sym = e.modRelPath + "::" + sym
		}
		if base.reached[sym] || head.reached[sym] {
			return "package variable initializer depends on " + sym
		}
	}
	for _, name := range slices.Sorted(maps.Keys(base.bindings)) {
		old, now := base.bindings[name], head.bindings[name]
		removed, added := false, false
		for id := range old {
			removed = removed || !now[id]
		}
		for id := range now {
			added = added || !old[id]
		}
		if removed && added {
			return "declaration replaced or moved to another file: " + name
		}
	}
	for _, name := range slices.Concat(e.result.AddedFuncs, e.result.AddedDecls, e.result.AddedTests) {
		if base.dot || head.dot || len(base.bindings[name]) > 0 || len(head.bindings[name]) != 1 || isPredeclared(name) {
			return "possible name collision: " + name
		}
	}
	return ""
}

// analyzeEdits leaves only isolated, meaningful edits for the two consumers.
// A test helper may be shared by every test in its package.
func (c *comparison) analyzeEdits(ctx context.Context, cs *changeSet) error {
	byPkg := map[string][]goFileEdit{}
	for _, e := range cs.edits {
		byPkg[e.pkg] = append(byPkg[e.pkg], e)
	}
	cs.edits = nil
	for _, pkg := range slices.Sorted(maps.Keys(byPkg)) {
		edits := byPkg[pkg]
		dir := path.Dir(edits[0].modRelPath)
		base, be := readPackage(c.base, dir)
		head, he := readPackage(c.head, dir)
		if err := errors.Join(be, he); err != nil {
			cs.wide = append(cs.wide, cause{pkg, edits[0].repoRel, "cannot inspect package: " + err.Error()})
			continue
		}
		for _, e := range edits {
			test := strings.HasSuffix(e.modRelPath, "_test.go")
			if e.status == "M" {
				b, err := c.base.show(ctx, e.repoRel)
				if err != nil {
					return err
				}
				h, err := c.head.show(ctx, e.repoRel)
				if err != nil {
					return err
				}
				e.result = classifyGoFileChangeWith(b, h, e.modRelPath, func(b, h []importSpec) string { return c.importChangeReason(ctx, pkg, b, h) })
			} else {
				e.result.Reason = "go file " + e.status
			}
			r := e.result
			guard := packageGuard(base, head, e)
			if guard != "" || !r.Isolated {
				dst := &cs.wide
				reason := r.Reason
				if guard != "" && r.Isolated {
					reason = guard
				}
				if test && guard == "" {
					dst = &cs.local
				}
				*dst = append(*dst, cause{pkg, e.repoRel, e.repoRel + ": " + reason})
				continue
			}
			if r.Reordered || len(r.ChangedFuncs)+len(r.AddedFuncs)+len(r.RemovedFuncs)+len(r.AddedTests)+len(r.RemovedTests)+len(r.AddedDecls) > 0 {
				cs.edits = append(cs.edits, e)
			}
		}
	}
	return nil
}
