package capability

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type listed struct {
	ImportPath, Dir, Export, ForTest                                                                        string
	Module                                                                                                  *struct{ Main bool }
	Standard                                                                                                bool
	CompiledGoFiles, CgoFiles, CFiles, SFiles, SysoFiles, CXXFiles, MFiles, FFiles, SwigFiles, SwigCXXFiles []string
}

// Analyzer holds the type information for one test binary.
type Analyzer struct {
	root, moduleDir, dir, path string
	specs                      map[*types.TypeName]*ast.TypeSpec
	fs                         *token.FileSet
	info                       types.Info
	local                      map[*types.Package]bool
	funcs                      map[*types.Func]*ast.FuncDecl
	symbols                    map[string][]ast.Node
	direct                     map[*ast.Ident]bool
	roots                      []ast.Node
	risks                      []string
}

// Load asks Go for a single binary's complete forward closure. With one
// -test root, variants replace ordinary packages of the same import path
// throughout this binary, including imports from the external test package.
// On load or type errors the returned nil analyzer grades all cohorts Unknown.
func Load(ctx context.Context, in PackageInput) (*Analyzer, error) {
	if in.ImportPath == "" || strings.HasPrefix(in.ImportPath, "-") {
		return nil, fmt.Errorf("invalid import path %q", in.ImportPath)
	}
	args := []string{"list", "-compiled", "-export", "-deps", "-test", "-json=ImportPath,Dir,Export,ForTest,Module,Standard,CompiledGoFiles,CgoFiles,CFiles,SFiles,SysoFiles,CXXFiles,MFiles,FFiles,SwigFiles,SwigCXXFiles"}
	if in.Tags != "" {
		args = append(args, "-tags", in.Tags)
	}
	cmd := exec.CommandContext(ctx, "go", append(args, in.ImportPath)...)
	cmd.Dir = in.ModuleDir
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", in.ImportPath, err)
	}
	moduleDir, err := canonicalDir(in.ModuleDir)
	if err != nil {
		return nil, err
	}
	root := moduleDir
	if in.Root != "" {
		root, err = canonicalDir(in.Root)
		if err != nil {
			return nil, err
		}
	}
	a := &Analyzer{
		specs:     map[*types.TypeName]*ast.TypeSpec{},
		moduleDir: moduleDir, root: root, path: in.ImportPath, fs: token.NewFileSet(),
		direct:  map[*ast.Ident]bool{},
		local:   map[*types.Package]bool{},
		funcs:   map[*types.Func]*ast.FuncDecl{},
		symbols: map[string][]ast.Node{},
		info: types.Info{
			Types: map[ast.Expr]types.TypeAndValue{},
			Defs:  map[*ast.Ident]types.Object{},
			Uses:  map[*ast.Ident]types.Object{},
		},
	}
	pkgs := map[string]listed{}
	ids := map[string]bool{}
	for d := json.NewDecoder(bytes.NewReader(out)); d.More(); {
		var p listed
		if err := d.Decode(&p); err != nil {
			return nil, err
		}
		ids[p.ImportPath] = true
		if p.Module != nil && p.Module.Main {
			if real, e := filepath.EvalSymlinks(p.Dir); e == nil {
				p.Dir = real
			}
		}
		name, _, _ := strings.Cut(p.ImportPath, " [")
		if p.ForTest != "" || pkgs[name].ForTest == "" {
			pkgs[name] = p
		}
	}
	for name, p := range pkgs {
		if p.Standard || name == in.ImportPath+".test" {
			continue
		}
		if p.Module == nil || !p.Module.Main {
			a.risks = append(a.risks, "external:"+name)
			continue
		}
		if len(p.CgoFiles)+len(p.CFiles)+len(p.SFiles)+len(p.SysoFiles)+len(p.CXXFiles)+len(p.MFiles)+len(p.FFiles)+len(p.SwigFiles)+len(p.SwigCXXFiles) > 0 {
			a.risks = append(a.risks, "native:"+name)
		}
	}
	for _, id := range in.LinkedPackages {
		if !ids[id] && pkgs[id].ImportPath == "" {
			a.risks = append(a.risks, "unreviewed:"+id)
		}
	}
	p := pkgs[in.ImportPath]
	if p.Module == nil || !p.Module.Main {
		return nil, fmt.Errorf("missing main module package %s", in.ImportPath)
	}
	a.dir = p.Dir
	gc := importer.ForCompiler(a.fs, "gc", func(path string) (io.ReadCloser, error) { return os.Open(pkgs[path].Export) })
	checked := map[string]*types.Package{}
	var check importFunc
	check = func(path string) (*types.Package, error) {
		p := pkgs[path]
		if p.Standard || p.Module == nil || !p.Module.Main {
			return gc.Import(path)
		}
		if pkg, ok := checked[path]; ok {
			if pkg == nil {
				return nil, fmt.Errorf("import cycle at %s", path)
			}
			return pkg, nil
		}
		checked[path] = nil
		var files []*ast.File
		for _, name := range p.CompiledGoFiles {
			if !filepath.IsAbs(name) {
				name = filepath.Join(p.Dir, name)
			}
			f, err := parser.ParseFile(a.fs, name, nil, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			files = append(files, f)
		}
		cfg := types.Config{Importer: check}
		pkg, err := cfg.Check(path, a.fs, files, &a.info)
		if err != nil {
			return nil, err
		}
		checked[path] = pkg
		a.local[pkg] = true
		for _, f := range files {
			a.index(f)
		}
		return pkg, nil
	}
	for name, p := range pkgs {
		if name != in.ImportPath+".test" && p.Module != nil && p.Module.Main {
			if _, err := check(name); err != nil {
				return nil, err
			}
		}
	}
	return a, nil
}

type importFunc func(string) (*types.Package, error)

func (f importFunc) Import(path string) (*types.Package, error) { return f(path) }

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

func relativePath(base, path string) string {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

func (a *Analyzer) index(f *ast.File) {
	file := relativePath(a.moduleDir, a.fs.PositionFor(f.Pos(), false).Filename)
	for _, g := range f.Comments {
		for _, c := range g.List {
			if strings.HasPrefix(c.Text, "//go:linkname") {
				a.risks = append(a.risks, "linkname:"+file)
			}
		}
	}
	initIndex := 0
	pkgInit := file + "::#pkginit"
	for _, d := range f.Decls {
		switch n := d.(type) {
		case *ast.FuncDecl:
			fn := a.info.Defs[n.Name].(*types.Func)
			a.funcs[fn] = n
			name := fn.Name()
			if n.Recv != nil {
				name = receiverBaseName(n.Recv.List[0].Type) + "." + name
			} else if name == "init" {
				a.roots = append(a.roots, n)
				a.symbols[pkgInit] = append(a.symbols[pkgInit], n)
				name += "#" + strconv.Itoa(initIndex)
				initIndex++
			}
			key := file + "::" + name
			a.symbols[key] = append(a.symbols[key], n)
			if strings.HasSuffix(file, "_test.go") {
				a.roots = append(a.roots, n)
			}
			if name == "TestMain" && strings.HasSuffix(file, "_test.go") {
				a.risks = append(a.risks, "TestMain")
			}
			if n.Body == nil {
				a.risks = append(a.risks, "missing-body:"+name)
			}
		case *ast.GenDecl:
			switch n.Tok {
			case token.TYPE:
				for _, spec := range n.Specs {
					ts := spec.(*ast.TypeSpec)
					a.specs[a.info.Defs[ts.Name].(*types.TypeName)] = ts
				}
			case token.VAR, token.CONST:
				a.symbols[pkgInit] = append(a.symbols[pkgInit], n)
			}
			if n.Tok == token.VAR || n.Tok == token.CONST || strings.HasSuffix(file, "_test.go") {
				a.roots = append(a.roots, n)
			}
		}
	}
	// A write anywhere in a linked package can invalidate assumptions about
	// its initial state, even when that writer was absent from the trace.
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			// Even a value copy (including a composite literal element) can
			// share mutable storage with a global.
			if v, ok := a.info.Uses[x].(*types.Var); ok && global(v) && a.local[v.Pkg()] && mutableReference(v.Type()) {
				a.risks = append(a.risks, "mutable-global:"+v.Name())
			}
		case *ast.CompositeLit:
			for _, elem := range x.Elts {
				if pair, ok := elem.(*ast.KeyValueExpr); ok {
					a.escape(pair.Key)
					elem = pair.Value
				}
				a.escape(elem)
			}
		case *ast.AssignStmt:
			for _, e := range x.Lhs {
				a.write(e)
			}
			for _, e := range x.Rhs {
				a.escape(e)
			}
		case *ast.ValueSpec:
			for _, e := range x.Values {
				a.escape(e)
			}
		case *ast.ReturnStmt:
			for _, e := range x.Results {
				a.escape(e)
			}
		case *ast.IncDecStmt:
			a.write(x.X)
		case *ast.RangeStmt:
			a.write(x.Key)
			a.write(x.Value)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				a.write(x.X)
			}
		case *ast.CallExpr:
			for _, arg := range x.Args {
				a.escape(arg)
			}
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				if f, ok := a.info.Uses[sel.Sel].(*types.Func); ok && f.Signature().Recv() != nil {
					if _, ptr := f.Signature().Recv().Type().(*types.Pointer); ptr {
						a.escapeReceiver(sel.X)
					} else {
						a.escape(sel.X)
					}
				}
			}
			if id := targetIdent(x.Fun); id != nil {
				a.direct[id] = true
			}
			if id, ok := x.Fun.(*ast.Ident); ok && len(x.Args) > 0 {
				if b, ok := a.info.Uses[id].(*types.Builtin); ok && contains("copy clear delete append", b.Name()) {
					a.write(x.Args[0])
				}
			}
		}
		return true
	})
}

// Coverage uses the receiver spelling in the declaration, even for aliases.
func receiverBaseName(e ast.Expr) string {
	e = ast.Unparen(e)
	if p, ok := e.(*ast.StarExpr); ok {
		e = p.X
	}
	return targetIdent(e).Name
}

// Value recursion ends at indirections, so recursive types terminate here.
func mutableReference(t types.Type) bool {
	switch x := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Interface:
		return true
	case *types.Basic:
		return x.Kind() == types.UnsafePointer
	case *types.Array:
		return mutableReference(x.Elem())
	case *types.Struct:
		for i := 0; i < x.NumFields(); i++ {
			if mutableReference(x.Field(i).Type()) {
				return true
			}
		}
	}
	return false
}

// Conservatively treat escaping mutable references as possible writes.
// Following arbitrary pointer aliases requires a whole-program analysis.
func (a *Analyzer) escapeReceiver(e ast.Expr) {
	if id := targetIdent(e); id != nil {
		if v, ok := a.info.Uses[id].(*types.Var); ok && global(v) && safeVar(v.Pkg().Path(), v.Name()) {
			return
		}
	}
	a.write(e)
}

func (a *Analyzer) escape(e ast.Expr) {
	if t := a.info.TypeOf(e); t != nil && mutableReference(t) {
		a.write(e)
	}
}

func (a *Analyzer) write(e ast.Expr) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		a.write(x.X)
	case *ast.SliceExpr:
		a.write(x.X)
	case *ast.IndexExpr:
		a.write(x.X)
	case *ast.StarExpr:
		a.write(x.X)
	case *ast.SelectorExpr:
		a.write(x.Sel)
		a.write(x.X)
	case *ast.Ident:
		if v, ok := a.info.Uses[x].(*types.Var); ok && global(v) {
			a.risks = append(a.risks, "global-write:"+v.Name())
		}
	}
}
func global(v *types.Var) bool { return v.Pkg() != nil && v.Parent() == v.Pkg().Scope() }

type scan struct {
	*Analyzer
	result  Result
	seen    map[ast.Node]bool
	reasons map[string]bool
	always  bool
}

func (s *scan) mark(t Tier, reason string) {
	s.result.Tier = Worst(s.result.Tier, t)
	s.reasons[reason] = true
}

// Analyze joins the shared test and initialization closure with this trace.
// AlwaysAll suppresses file and binary diagnostics only. The caller can
// filter remaining findings by individual asset, binary or no_split rules.
func (a *Analyzer) Analyze(c CohortInput) Result {
	if a == nil || a.fs == nil {
		return Result{}
	}
	s := &scan{Analyzer: a, seen: map[ast.Node]bool{}, reasons: map[string]bool{}, always: c.AlwaysAll, result: Result{Tier: TierPure}}
	for _, r := range a.risks {
		s.mark(TierHostEffectful, r)
	}
	if c.Uncertain {
		s.mark(TierNonDet, "uncertain")
	}
	if c.AssetOrBinaryConsumer {
		s.mark(TierHostEffectful, "asset-or-binary")
	}
	for _, n := range a.roots {
		s.visit(n)
	}
	for _, key := range c.CoveredSymbols {
		nodes := a.symbols[key]
		if len(nodes) == 0 {
			s.mark(TierUnknown, "missing:"+key)
		}
		for _, n := range nodes {
			s.visit(n)
		}
	}
	r := s.result
	r.CacheEligible = r.Tier.Cacheable()
	for reason := range s.reasons {
		r.AllReasons = append(r.AllReasons, reason)
	}
	slices.Sort(r.AllReasons)
	r.Reasons = slices.Clone(r.AllReasons[:min(8, len(r.AllReasons))])
	slices.SortFunc(r.AuditFindings, func(a, b AuditFinding) int {
		if a.File != b.File {
			return strings.Compare(a.File, b.File)
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return strings.Compare(a.Detail, b.Detail)
	})
	return r
}

func (s *scan) audit(c *ast.CallExpr, fn *types.Func) {
	path, name := fn.Pkg().Path(), fn.Name()
	pos := s.fs.PositionFor(c.Pos(), false)
	f := AuditFinding{Package: s.path, File: relativePath(s.root, pos.Filename), Line: pos.Line, Detail: path + "." + name, Confidence: "high"}
	switch {
	case path == "os/exec" && !s.always:
		f.Kind = "exec"
		f.Confidence = "advisory"
	case path == "os" && (name == "Chdir" || name == "Setenv"):
		f.Kind = "process_global"
	case path == "os" && fn.Signature().Recv() == nil && (name == "ReadFile" || name == "Open") && !s.always && len(c.Args) > 0:
		val := s.info.Types[c.Args[0]].Value
		if val == nil || val.Kind() != constant.String {
			return
		}
		file := constant.StringVal(val)
		if file == "" {
			return
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(s.dir, file)
		}
		rel := relativePath(s.root, file)
		if !filepath.IsLocal(rel) || slices.Contains(strings.Split(rel, "/"), "testdata") {
			return
		}
		f.Kind = "file_read"
		f.Path = rel
		f.Detail += " " + rel
	default:
		return
	}
	s.result.AuditFindings = append(s.result.AuditFindings, f)
}

func (s *scan) visit(root ast.Node) {
	if s.seen[root] {
		return
	}
	s.seen[root] = true
	ast.Inspect(root, func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok {
			if t := s.info.TypeOf(e); t != nil {
				switch u := types.Unalias(t).Underlying().(type) {
				case *types.Chan:
					s.mark(TierNonDet, "channel")
				case *types.Basic:
					if u.Kind() == types.UnsafePointer {
						s.mark(TierHostEffectful, "unsafe.Pointer")
					}
				}
			}
		}
		switch x := n.(type) {
		case *ast.GoStmt:
			s.mark(TierNonDet, "go")
		case *ast.SelectStmt:
			if len(x.Body.List) > 1 {
				s.mark(TierNonDet, "select")
			}
		case *ast.SendStmt, *ast.ChanType:
			s.mark(TierNonDet, "channel")
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				s.mark(TierNonDet, "channel")
			}
		case *ast.RangeStmt:
			switch s.info.TypeOf(x.X).Underlying().(type) {
			case *types.Map:
				s.mark(TierNonDet, "map-range")
			case *types.Chan:
				s.mark(TierNonDet, "channel")
			case *types.Signature, *types.Interface:
				s.mark(TierNonDet, "indirect-range")
			}
		case *ast.CallExpr:
			s.call(x)
		case *ast.Ident:
			obj := s.info.Uses[x]
			if obj == nil || obj.Pkg() == nil {
				return true
			}
			path, name := obj.Pkg().Path(), obj.Name()
			switch o := obj.(type) {
			case *types.Func:
				if d := s.funcs[o.Origin()]; d != nil {
					s.visit(d)
				} else if !s.direct[x] && (o.Signature().Recv() != nil || !contains(pure[path], name)) {
					s.mark(TierHostEffectful, "function-value:"+path+"."+name)
				}
			case *types.Const:
				if target(path, name) {
					s.mark(TierTargetPure, path+"."+name)
				}
			case *types.TypeName:
				if spec := s.specs[o]; spec != nil {
					s.visit(spec)
				}
				switch path {
				case "testing/fstest":
					if name == "MapFS" || name == "MapFile" {
						s.mark(TierSandboxed, path+"."+name)
					}
				case "unsafe", "reflect", "net/http", "net", "os", "syscall", "plugin":
					s.mark(TierHostEffectful, path+"."+name)
				case "hash/maphash", "math/rand", "math/rand/v2", "crypto/rand":
					s.mark(TierNonDet, path+"."+name)
				}
			case *types.Var:
				if global(o) && !s.local[o.Pkg()] {
					if random(path) {
						s.mark(TierNonDet, path+"."+name)
					} else if !safeVar(path, name) {
						s.mark(TierHostEffectful, path+"."+name)
					}
				}
			}
		}
		return true
	})
}

// Resolve direct instantiations as well as plain identifiers and methods.
// Function-valued fields, variables and interface calls have no proven body.
func (s *scan) targetObject(e ast.Expr) types.Object {
	return s.info.Uses[targetIdent(e)]
}
func targetIdent(e ast.Expr) *ast.Ident {
	switch x := ast.Unparen(e).(type) {
	case *ast.IndexExpr:
		return targetIdent(x.X)
	case *ast.IndexListExpr:
		return targetIdent(x.X)
	case *ast.SelectorExpr:
		return x.Sel
	case *ast.Ident:
		return x
	}
	return nil
}

func (s *scan) call(c *ast.CallExpr) {
	if s.info.Types[c.Fun].IsType() {
		return
	}
	if _, ok := ast.Unparen(c.Fun).(*ast.FuncLit); ok {
		return
	}
	obj := s.targetObject(c.Fun)
	if b, ok := obj.(*types.Builtin); ok {
		if b.Pkg() != nil {
			s.classify(c, b.Pkg().Path(), "", b.Name())
		} else if contains("print println", b.Name()) {
			s.mark(TierHostEffectful, b.Name())
		}
		return
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil {
		s.mark(TierHostEffectful, "indirect-call")
		return
	}
	if d := s.funcs[fn.Origin()]; d != nil {
		s.visit(d)
		return
	}
	recv := ""
	if r := fn.Signature().Recv(); r != nil {
		if types.IsInterface(r.Type()) {
			s.mark(TierHostEffectful, "interface-call")
			return
		}
		recv = receiver(r.Type())
	}
	path := fn.Pkg().Path()
	s.audit(c, fn)
	s.classify(c, path, recv, fn.Name())
}
