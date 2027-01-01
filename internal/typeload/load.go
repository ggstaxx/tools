// Package typeload loads the source and type information for one Go test binary.
package typeload

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

type Request struct {
	ModuleDir, Root, ImportPath, Tags string
	LinkedPackages                    []string
	Env                               []string // nil defaults to single-module mode
	BuildFlags                        []string
}

// PackageMeta retains the exact go list ImportPath as ID. ImportPath is the
// path used in source, without the validated test binary qualifier.
type PackageMeta struct {
	ID, ImportPath, Name, Dir, ForTest                             string
	Standard                                                       bool
	ModulePath, ModuleVersion, ModuleDir, ModuleReplace, GoVersion string
	ModuleMain                                                     bool
	Module                                                         *Module
	CompiledGoFiles, OrigGoFiles                                   []string // aligned, empty original if generated
	Imports                                                        []string
	ImportMap                                                      map[string]string
	Export                                                         string
	HasNativeFiles                                                 bool
}

type Module struct {
	Path, Version, Dir, GoVersion string
	Main                          bool
	Replace                       *Module
}

type LoadedPackage struct {
	Meta  PackageMeta
	Files []*ast.File
	Pkg   *types.Package
}

type Closure struct {
	Fset            *token.FileSet
	Info            *types.Info
	Target          *LoadedPackage
	PackagesByID    map[string]*LoadedPackage
	AllMetaByID     map[string]PackageMeta
	LinkedByPath    map[string]PackageMeta // effective variants, excluding generated main
	MissingLinked   []string
	ModuleDir, Root string
}

type listed struct {
	PackageMeta
	GoFiles, CgoFiles, CFiles, SFiles, SysoFiles, CXXFiles, MFiles, FFiles, SwigFiles, SwigCXXFiles []string
}

// Load uses the same directory and environment for target discovery and listing.
// GOARCH can come from GOENV, so the host architecture is not a safe default.
func Load(ctx context.Context, req Request) (*Closure, error) {
	if req.ImportPath == "" || strings.HasPrefix(req.ImportPath, "-") {
		return nil, fmt.Errorf("invalid import path %q", req.ImportPath)
	}
	args := []string{"list", "-compiled", "-export", "-deps", "-test", "-json=ImportPath,Name,Dir,Export,ForTest,Module,Standard,Imports,ImportMap,GoFiles,CompiledGoFiles,CgoFiles,CFiles,SFiles,SysoFiles,CXXFiles,MFiles,FFiles,SwigFiles,SwigCXXFiles"}
	if req.Tags != "" {
		args = append(args, "-tags", req.Tags)
	}
	args = append(args, req.BuildFlags...)
	args = append(args, req.ImportPath)
	// Production callers pass a pinned environment. Standalone users of
	// this stdlib-only package also default to single-module isolation.
	if req.Env == nil {
		req.Env = append(os.Environ(), "GOWORK=off")
	}
	listCmd := exec.CommandContext(ctx, "go", args...)
	listCmd.Dir = req.ModuleDir
	listCmd.Env = req.Env
	out, err := listCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", req.ImportPath, err)
	}
	envCmd := exec.CommandContext(ctx, "go", "env", "GOARCH")
	envCmd.Dir = req.ModuleDir
	envCmd.Env = req.Env
	arch, err := envCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go env GOARCH: %w", err)
	}
	sizes := types.SizesFor("gc", strings.TrimSpace(string(arch)))
	if sizes == nil {
		return nil, fmt.Errorf("unknown GOARCH %q", arch)
	}
	return load(req, out, sizes)
}

func load(req Request, out []byte, sizes types.Sizes) (*Closure, error) {
	moduleDir, err := canonicalDir(req.ModuleDir)
	if err != nil {
		return nil, err
	}
	root := moduleDir
	if req.Root != "" {
		root, err = canonicalDir(req.Root)
		if err != nil {
			return nil, err
		}
	}
	c := &Closure{
		ModuleDir: moduleDir, Root: root,
		Fset: token.NewFileSet(),
		Info: &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Defs:       map[*ast.Ident]types.Object{},
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
			Instances:  map[*ast.Ident]types.Instance{},
		},
		PackagesByID: map[string]*LoadedPackage{},
		AllMetaByID:  map[string]PackageMeta{},
		LinkedByPath: map[string]PackageMeta{},
	}
	for d := json.NewDecoder(bytes.NewReader(out)); ; {
		var p listed
		if err := d.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		if err := c.add(req.ImportPath, p); err != nil {
			return nil, err
		}
	}
	target := c.LinkedByPath[req.ImportPath]
	if !target.ModuleMain {
		return nil, fmt.Errorf("missing main module package %s", req.ImportPath)
	}
	for _, id := range req.LinkedPackages {
		if _, ok := c.AllMetaByID[id]; !ok && c.LinkedByPath[id].ID == "" {
			c.MissingLinked = append(c.MissingLinked, id)
		}
	}
	source := c.sourcePackages()
	gc := importer.ForCompiler(c.Fset, "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(c.LinkedByPath[path].Export)
	})
	for _, p := range c.AllMetaByID {
		if !p.ModuleMain || c.LinkedByPath[p.ImportPath].ID == "" {
			continue
		}
		// A test-only package can have an empty ordinary record.
		if p.ID != c.LinkedByPath[p.ImportPath].ID && len(p.CompiledGoFiles) == 0 {
			continue
		}
		if _, err := c.check(p, gc, sizes, source); err != nil {
			return nil, err
		}
	}
	c.Target = c.PackagesByID[target.ID]
	return c, nil
}

func (c *Closure) add(root string, p listed) error {
	p.ID = p.ImportPath
	if _, ok := c.AllMetaByID[p.ID]; ok {
		return fmt.Errorf("duplicate package ID %q", p.ID)
	}
	path, qualifier, variant := strings.Cut(p.ID, " [")
	if path == "" || (variant && (p.ForTest != root || qualifier != root+".test]")) || (!variant && p.ForTest != "") {
		return fmt.Errorf("ambiguous test variant %q for %q", p.ID, p.ForTest)
	}
	p.ImportPath = path
	if m := p.Module; m != nil {
		p.ModulePath, p.ModuleVersion, p.ModuleDir, p.ModuleMain, p.GoVersion = m.Path, m.Version, m.Dir, m.Main, m.GoVersion
		if m.Replace != nil {
			p.ModuleReplace = m.Replace.Path
		}
		if m.Main {
			if real, e := filepath.EvalSymlinks(p.Dir); e == nil {
				p.Dir = real
			}
		}
	}
	p.HasNativeFiles = len(p.CgoFiles)+len(p.CFiles)+len(p.SFiles)+len(p.SysoFiles)+len(p.CXXFiles)+len(p.MFiles)+len(p.FFiles)+len(p.SwigFiles)+len(p.SwigCXXFiles) > 0
	p.OrigGoFiles = make([]string, len(p.CompiledGoFiles))
	for i, name := range p.CompiledGoFiles {
		if slices.Contains(p.GoFiles, name) || slices.Contains(p.CgoFiles, name) {
			p.OrigGoFiles[i] = name
		}
	}
	c.AllMetaByID[p.ID] = p.PackageMeta
	if p.ID == root+".test" && p.Name == "main" && len(p.CompiledGoFiles) == 0 {
		return nil
	}
	// A real dependency can have the same path as the synthetic external
	// test package. Do not silently replace an unrelated package.
	prev := c.LinkedByPath[path]
	if prev.ID != "" && (prev.Dir != p.Dir || prev.Name != p.Name || prev.ModulePath != p.ModulePath) {
		return fmt.Errorf("conflicting packages %q and %q", prev.ID, p.ID)
	}
	if variant || prev.ID == "" {
		c.LinkedByPath[path] = p.PackageMeta
	}
	return nil
}

// The archive importer has its own package cache. Any importer of a
// source-checked package must share our type objects, even across module
// boundaries. Walk reverse edges by exact go list ID to preserve variants.
func (c *Closure) sourcePackages() map[string]bool {
	importers := make(map[string][]string)
	source := make(map[string]bool)
	var queue []string
	for id, p := range c.AllMetaByID {
		if p.ModuleMain {
			source[id] = true
			queue = append(queue, id)
			continue
		}
		for _, dep := range p.Imports {
			importers[dep] = append(importers[dep], id)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, parent := range importers[id] {
			if !source[parent] {
				source[parent] = true
				queue = append(queue, parent)
			}
		}
	}
	return source
}

type importFunc func(string) (*types.Package, error)

func (f importFunc) Import(path string) (*types.Package, error) { return f(path) }

func (c *Closure) check(p PackageMeta, gc types.Importer, sizes types.Sizes, source map[string]bool) (*types.Package, error) {
	if !source[p.ID] {
		return gc.Import(p.ImportPath)
	}
	if prev, ok := c.PackagesByID[p.ID]; ok {
		if prev == nil {
			return nil, fmt.Errorf("import cycle at %s", p.ID)
		}
		return prev.Pkg, nil
	}
	c.PackagesByID[p.ID] = nil
	var files []*ast.File
	for i, name := range p.CompiledGoFiles {
		if !filepath.IsAbs(name) {
			name = filepath.Join(p.Dir, name)
		}
		f, err := parser.ParseFile(c.Fset, name, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		// cgo outputs can identify the original source via a //line directive.
		if p.HasNativeFiles && p.OrigGoFiles[i] == "" {
			if orig := c.Fset.Position(f.Package).Filename; orig != name {
				p.OrigGoFiles[i] = orig
			}
		}
		files = append(files, f)
	}
	cfg := types.Config{Sizes: sizes, Importer: importFunc(func(path string) (*types.Package, error) {
		id := path
		if mapped, ok := p.ImportMap[path]; ok {
			id = mapped
		}
		dep, ok := c.AllMetaByID[id]
		linked := c.LinkedByPath[p.ImportPath].ID == p.ID
		if !ok || (linked && c.LinkedByPath[dep.ImportPath].ID != id) || (dep.ForTest != "" && path != dep.ImportPath) {
			return nil, fmt.Errorf("missing or inconsistent import %q (%q) in %s", path, id, p.ID)
		}
		return c.check(dep, gc, sizes, source)
	})}
	if p.GoVersion != "" {
		cfg.GoVersion = "go" + p.GoVersion
	}
	pkg, err := cfg.Check(p.ImportPath, c.Fset, files, c.Info)
	if err != nil {
		return nil, err
	}
	c.PackagesByID[p.ID] = &LoadedPackage{Meta: p, Files: files, Pkg: pkg}
	return pkg, nil
}

func canonicalDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	return abs, nil
}
