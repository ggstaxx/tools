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
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/workspace"
)

// A NUL cannot name a filesystem path. Passing this sentinel to os.Stat
// or os.ReadDir fails even if a caller forgets to check the view mode.
const noCheckout = "\x00"

type comparisonCounts struct{ checkouts, lists int }
type baseListKey struct{}

func countList(ctx context.Context) {
	if n, _ := ctx.Value(baseListKey{}).(*comparisonCounts); n != nil {
		n.lists++
	}
}

// treeView is a revision backed by either a checkout or prefetched blobs.
type treeView struct {
	work        *workspace.Workspace
	diagnostics io.Writer

	typed    varInitCache
	native   map[string]bool // repository-relative directories with native files
	counts   *comparisonCounts
	modRel   string
	checkout func(context.Context) (string, error)
	nodes    map[string]*pkgGraphNode
	sources  map[string]map[string][]byte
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

func (v *treeView) ensureDir(ctx context.Context) error {
	if v.root != noCheckout {
		return nil
	}
	if v.checkout == nil {
		return errors.New("no checkout available")
	}
	dir, err := v.checkout(ctx)
	if err != nil {
		return err
	}
	v.root, v.modDir = dir, joinModDir(dir, v.modRel)
	return nil
}

var errAmbiguousBinary = errors.New("configured binary crosses a non-directory or symlink")

// inspectTree probes binary roots and optionally reads every Go file in
// changed directories. Use exact names (no pathspec expansion), even for
// hidden directories, and never confuse a missing entry with a git failure.
func (v *treeView) inspectTree(ctx context.Context, modPath string, cfg *config.Config, dirs map[string]bool) error {
	bins := cfg.BinaryConsumers()
	if dirs == nil && len(bins) == 0 {
		return nil
	}
	data, err := v.git(ctx, "ls-tree", "-r", "-t", "-z", "--full-tree", v.rev)
	if err != nil {
		return fmt.Errorf("list git tree %s: %w", shortSHA(v.rev), err)
	}
	trees := map[string]bool{".": true}
	nonTrees := map[string]bool{}
	blocked := func(dir string) bool {
		for ; dir != "." && dir != "/"; dir = path.Dir(dir) {
			if nonTrees[dir] {
				return true
			}
		}
		return false
	}
	var names []string
	var requests strings.Builder
	ambiguous := false
	for record := range strings.SplitSeq(string(data), "\x00") {
		if record == "" {
			continue
		}
		header, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 {
			return errors.New("invalid git tree entry")
		}
		if fields[1] == "tree" {
			trees[name] = true
			continue
		}
		nonTrees[name] = true
		if fields[1] != "blob" || fields[0] == "120000" || path.Base(name) == ".gitattributes" {
			ambiguous = true
			continue
		}
		if dirs[path.Dir(name)] {
			v.noteNative(path.Dir(name), name)
		}
		if dirs[path.Dir(name)] && strings.HasSuffix(name, ".go") {
			names = append(names, name)
			requests.WriteString(fields[2] + "\n")
		}
	}
	v.binaries = nil
	for _, bc := range bins {
		bin := config.ResolvePkgSpec(modPath, bc.Binary)
		rel := strings.TrimPrefix(strings.TrimPrefix(bin, modPath), "/")
		if w := workspace.From(ctx); w != nil {
			rel = w.Dir(bin)
			if rel == "" {
				return fmt.Errorf("binary %q outside workspace", bin)
			}
		}
		dir := path.Join(".", v.modRel, rel)
		if blocked(dir) {
			return fmt.Errorf("%w: %s", errAmbiguousBinary, bin)
		}
		if trees[dir] {
			v.binaries = append(v.binaries, bin)
		}
	}
	slices.Sort(v.binaries)
	v.binaries = slices.Compact(v.binaries)
	if dirs == nil {
		return nil
	}
	if ambiguous {
		return errors.New("git tree requires checkout")
	}
	v.sources = map[string]map[string][]byte{}
	for dir := range dirs {
		if blocked(dir) {
			return fmt.Errorf("non-directory ancestor of %q", dir)
		}
		v.sources[dir] = map[string][]byte{}
	}
	if len(names) == 0 {
		return nil
	}
	// A repository's info/attributes and global attributes can transform
	// files even if the tree contains no .gitattributes.
	attrs := []string{"filter", "text", "eol", "ident", "working-tree-encoding"}
	check := exec.CommandContext(ctx, "git", append([]string{"check-attr", "-z", "--stdin"}, attrs...)...)
	check.Dir, check.Env, check.Stdin = v.repoRoot, v.gitEnv, strings.NewReader(strings.Join(names, "\x00")+"\x00")
	result, err := check.Output()
	if err != nil {
		return err
	}
	fields := strings.Split(string(result), "\x00")
	if len(fields) != 3*len(attrs)*len(names)+1 {
		return errors.New("ambiguous git attributes")
	}
	for i, name := range names {
		for j, attr := range attrs {
			k := 3 * (i*len(attrs) + j)
			if fields[k] != name || fields[k+1] != attr || fields[k+2] != "unspecified" {
				return fmt.Errorf("checkout attribute %s on %q", attr, name)
			}
		}
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	cmd.Dir, cmd.Env, cmd.Stdin = v.repoRoot, v.gitEnv, strings.NewReader(requests.String())
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	for _, name := range names {
		header, rest, ok := bytes.Cut(out, []byte{'\n'})
		fields := strings.Fields(string(header))
		if !ok || len(fields) != 3 || fields[1] != "blob" {
			return fmt.Errorf("missing blob %q", name)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size >= len(rest) || rest[size] != '\n' {
			return fmt.Errorf("invalid blob %q", name)
		}
		v.sources[path.Dir(name)][path.Base(name)] = rest[:size]
		out = rest[size+1:]
	}
	return nil
}

func (v *treeView) packageFiles(dir string) (map[string][]byte, error) {
	return v.repoFiles(path.Join(".", v.modRel, dir))
}

func (v *treeView) noteNative(dir, name string) {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".s", ".c", ".cc", ".cxx", ".cpp", ".syso", ".m", ".f", ".for", ".f90":
	default:
		if !strings.HasPrefix(ext, ".swig") {
			return
		}
	}
	if v.native == nil {
		v.native = map[string]bool{}
	}
	v.native[dir] = true
}

func (v *treeView) repoFiles(dir string) (map[string][]byte, error) {
	if v.root == noCheckout {
		files, ok := v.sources[dir]
		if !ok {
			return nil, fmt.Errorf("unread git directory %q", dir)
		}
		return files, nil
	}
	abs := filepath.Join(v.root, filepath.FromSlash(dir))
	entries, err := os.ReadDir(abs)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read directory %q: %w", dir, unwrapPath(err))
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		v.noteNative(dir, e.Name())
		if !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(abs, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", path.Join(dir, e.Name()), unwrapPath(err))
		}
		files[e.Name()] = data
	}
	return files, nil
}

func unwrapPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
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
		v.deps, v.depsErr = loadDepGraph(ctx, v.diagnostics, v.root, v.modDir, v.tags, v.binaries)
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
	diagnostics     io.Writer
	outputs         []string
	counts          *comparisonCounts
	baseGraph       *indexfmt.GraphSnapshot
	noBaseGraph     bool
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
			diagnostics: o.diagnostics,
			modRel:      o.modRel, rev: rev, root: dir, repoRoot: o.repoRoot, gitEnv: o.gitEnv,
			modDir: joinModDir(dir, o.modRel), tags: o.tags,
		}
	}
	checkout := func(ctx context.Context, rev, prefix string) (string, error) {
		dir, cleanup, err := checkoutWorktree(ctx, o.repoRoot, rev, prefix)
		if err != nil {
			return "", err
		}
		c.cleanups = append(c.cleanups, cleanup)
		return dir, nil
	}

	headDir := o.repoRoot
	if !o.headInPlace {
		if headDir, err = checkout(ctx, o.headRev, "testimpact-head-"); err != nil {
			return nil, fmt.Errorf("checkout HEAD worktree: %w", err)
		}
	}
	w := workspace.From(ctx)
	bind := func(v *treeView, dir string) error {
		if w == nil || dir == o.repoRoot {
			v.work = w
			return nil
		}
		rebased, err := w.Rebase(ctx, dir)
		if err != nil {
			return err
		}
		c.cleanups = append(c.cleanups, rebased.Close)
		v.work = rebased
		return nil
	}
	c.head = view(o.headRev, headDir)
	if err = bind(c.head, headDir); err != nil {
		return nil, err
	}
	diff, err := c.head.git(ctx, "diff", "-z", "--name-status", "--no-renames", o.baseRev, o.headRev)
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}
	if c.changes, err = parseNameStatusZ(diff); err != nil {
		return nil, fmt.Errorf("parse git diff: %w", err)
	}
	// Git supplies revision-specific blob identities for member manifests
	// and sums. Keep them out of the build key and compare before hydrating BASE.
	if w != nil {
		for _, ch := range c.changes {
			switch path.Base(ch.Path) {
			case "go.mod", "go.sum", "go.work", "go.work.sum":
				return nil, fmt.Errorf("workspace metadata changed: %s", ch.Path)
			}
			if strings.Contains("/"+ch.Path, "/vendor/") {
				return nil, fmt.Errorf("workspace vendor changed: %s", ch.Path)
			}
		}
	}
	if err = c.head.inspectTree(ctx, o.modPath, o.cfg, nil); err != nil {
		return nil, err
	}
	live := func(ctx context.Context, v *treeView) (*pkgGraph, error) {
		ctx = workspace.With(ctx, v.work)
		pg, err := listPkgGraph(ctx, v.diagnostics, v.root, v.modDir, o.modPath, o.modRel, o.tags, v.binaries)
		if err != nil {
			return nil, err
		}
		dg, err := v.depGraph(ctx)
		if err != nil {
			return nil, fmt.Errorf("linked dependencies (check for local replacements outside checkout): %w", err)
		}
		var outputs []string
		if v == c.head {
			outputs = o.outputs
		}
		if err := dg.checkInputs(ctx, v.root, outputs); err != nil {
			return nil, err
		}
		v.nodes = pg.nodes
		dg.addEmbeds(pg)
		if dg.outside != "" {
			return nil, fmt.Errorf("mutable dependency %s outside checkout", dg.outside)
		}
		return pg, nil
	}
	c.graph, err = live(ctx, c.head)
	if err != nil {
		return nil, fmt.Errorf("load HEAD package graph: %w", err)
	}
	c.base = c.head
	if o.baseRev == o.headRev {
		return c, nil
	}
	c.base = view(o.baseRev, o.baseDir)
	c.base.counts = o.counts
	if o.baseDir == "" {
		c.base.root, c.base.modDir = noCheckout, noCheckout
		c.base.checkout = func(ctx context.Context) (string, error) {
			if o.counts != nil {
				o.counts.checkouts++
			}
			dir, err := checkout(ctx, o.baseRev, "testimpact-base-")
			if err == nil {
				err = bind(c.base, dir)
			}
			return dir, err
		}
		if o.baseGraph != nil && !o.noBaseGraph {
			pg, dg := hydrateGraph(o.baseGraph, o.modPath, o.modRel)
			dirs := map[string]bool{}
			testDirs := map[string]bool{}
			for _, ch := range c.changes {
				if strings.HasSuffix(ch.Path, ".go") {
					dirs[path.Dir(ch.Path)] = true
					if strings.HasSuffix(ch.Path, "_test.go") {
						testDirs[path.Dir(ch.Path)] = true
					}
				}
			}
			// Batch linked sources with the changed files so helper analysis
			// can check incoming linknames without materializing BASE.
			for pkg, n := range pg.nodes {
				if testDirs[n.RelDir] {
					for _, id := range dg.linkedPackages(pkg) {
						if d := dg.raw[id]; !d.standard && d.dir != "" && id != pkg+".test" {
							dirs[d.dir] = true
						}
					}
				}
			}
			if e := c.base.inspectTree(ctx, o.modPath, o.cfg, dirs); e == nil && slices.Equal(c.base.binaries, o.baseGraph.Binaries) {
				c.base.deps = dg
				c.base.nodes = pg.nodes
				c.graph.union(pg)
				return c, nil
			}
		}
		if err = c.base.ensureDir(ctx); err != nil {
			return nil, fmt.Errorf("checkout BASE worktree: %w", err)
		}
	}
	if o.baseDir != "" {
		if err = bind(c.base, o.baseDir); err != nil {
			return nil, err
		}
	}
	if err = c.base.inspectTree(ctx, o.modPath, o.cfg, nil); err != nil {
		return nil, err
	}
	pg, err := live(context.WithValue(ctx, baseListKey{}, o.counts), c.base)
	if err != nil {
		return nil, fmt.Errorf("load BASE package graph: %w", err)
	}
	c.graph.union(pg)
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
	helperTests                      []string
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
		for _, owner := range slices.Sorted(maps.Keys(c.graph.embedOwner[repoRel])) {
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
			// A fixture can also be a compiled input of a configured binary.
			if strings.HasSuffix(modRelPath, ".go") || isPackageNativeSource(modRelPath) {
				users, err := c.dependentsOfDir(ctx, path.Dir(repoRel))
				if err != nil {
					return nil, err
				}
				for _, pkg := range users {
					addWide(pkg, repoRel, "linked testdata source changed: "+repoRel)
					matchedAsset = true
				}
			}
			module, local := c.modPath, modRelPath
			if w := workspace.From(ctx); w != nil {
				if m, ok := w.ModuleForFile(repoRel); ok {
					module, local = m.ModulePath, strings.TrimPrefix(repoRel, m.ModuleRel+"/")
				}
			}
			if owner := enclosingTestdataPkg(module, local, c.graph); owner != "" {
				cs.local = append(cs.local, cause{owner, repoRel, "testdata changed: " + repoRel})
				continue
			}
			if matchedAsset {
				continue
			}
			return nil, errors.New("unowned testdata file changed: " + repoRel)
		}

		pkgPath := importPathForFile(c.modPath, modRelPath)
		if w := workspace.From(ctx); w != nil {
			pkgPath = w.Import(path.Dir(repoRel))
			n := c.graph.nodes[pkgPath]
			if (strings.HasSuffix(repoRel, ".go") || isPackageNativeSource(repoRel)) && (n == nil || n.RelDir != path.Dir(repoRel)) {
				return nil, fmt.Errorf("source outside workspace packages: %s", repoRel)
			}
		}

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
	workspace.From(ctx).Configure(cmd)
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
	for _, name := range slices.Sorted(maps.Keys(headNames)) {
		p := headNames[name]
		old, existed := baseNames[name]
		if existed && old != p {
			return fmt.Sprintf("import name %s now means %s", name, p)
		}
		if !existed && (strings.HasPrefix(name, ".") || isPredeclared(name)) {
			return "import changes the meaning of existing names: " + p
		}
	}
	for _, name := range slices.Sorted(maps.Keys(baseNames)) {
		p := baseNames[name]
		if _, kept := headNames[name]; !kept && (strings.HasPrefix(name, ".") || isPredeclared(name)) {
			return "import changes the meaning of existing names: " + p
		}
	}
	for _, p := range slices.Sorted(maps.Keys(headPaths)) {
		if _, had := basePaths[p]; !had && p != "unsafe" && !base.links(pkg, p) {
			return "import newly links " + p
		}
	}
	for _, p := range slices.Sorted(maps.Keys(basePaths)) {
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
	files    map[string]*ast.File
	bindings map[string]map[string]bool
	dot      bool
	reached  map[string]bool
}

func readPackage(v *treeView, dir string) (packageSyntax, error) {
	p := packageSyntax{bindings: map[string]map[string]bool{}}
	files := map[string]*ast.File{}
	p.files = files
	sources, err := v.packageFiles(dir)
	if err != nil {
		return p, err
	}
	for _, filename := range slices.Sorted(maps.Keys(sources)) {
		// Preserve file-local bindings for testing callback receivers.
		file, err := parser.ParseFile(token.NewFileSet(), path.Join(dir, filename), sources[filename], parser.ParseComments)
		if err != nil {
			return p, err
		}
		files[path.Join(dir, filename)] = file
		bind := func(name, kind string) {
			if name == "_" {
				return
			}
			if p.bindings[name] == nil {
				p.bindings[name] = map[string]bool{}
			}
			p.bindings[name][filename+":"+kind] = true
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
	// Non-isolated test edits do not carry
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
	for _, name := range slices.Concat(e.result.ChangedHelpers, e.result.AddedFuncs, e.result.RemovedFuncs, e.result.AddedTests, e.result.RemovedTests) {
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
		var helpers *helperGraph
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
			if guard != "" && r.Isolated && !test && c.disjointInitMethods(ctx, base, head, e) {
				guard = ""
			}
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
			if len(r.ChangedHelpers) > 0 {
				if helpers == nil {
					helpers = newHelperGraph(base.files, head.files)
					if !c.base.helperSourcesSafe(pkg) || !c.head.helperSourcesSafe(pkg) {
						helpers.invalid = true
					}
				}
				tests, ok := helpers.callers(e, c.base.nodes[pkg], c.head.nodes[pkg])
				if !ok || c.cfg.IsNoSplitPackage(pkg, c.modPath) {
					cs.local = append(cs.local, cause{pkg, e.repoRel, "cannot isolate shared test helper in " + e.repoRel})
					continue
				}
				e.helperTests = tests
			}
			if r.Reordered || len(r.ChangedHelpers)+len(r.ChangedFuncs)+len(r.AddedFuncs)+len(r.RemovedFuncs)+len(r.AddedTests)+len(r.RemovedTests)+len(r.AddedDecls) > 0 {
				cs.edits = append(cs.edits, e)
			}
		}
	}
	return nil
}
