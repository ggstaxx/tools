package capability

import (
	"context"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/typeload"
	"github.com/ggstaxx/tools/internal/workspace"
)

// Analyzer holds the type information for one test binary.
type Analyzer struct {
	root, moduleDir, dir, path string
	specs                      map[*types.TypeName]*ast.TypeSpec
	fs                         *token.FileSet
	info                       *types.Info
	local                      map[*types.Package]bool
	funcs                      map[*types.Func]*ast.FuncDecl
	symbols                    map[string][]ast.Node
	direct                     map[*ast.Ident]bool
	roots                      []ast.Node
	risks                      []string
	sentinels                  map[*types.Var]bool
	utcArgs                    map[*ast.Ident]bool
	initial                    map[*types.Var]ast.Expr
	changed                    map[*types.Var]bool
	cloneLocal                 map[*ast.CallExpr]*types.Var // nil for directly consumed results
	escapes                    map[*types.Var]bool
	hooks                      []*ast.FuncDecl
	unprovenHook               bool
}

// Load asks Go for a single binary's complete forward closure. With one
// -test root, variants replace ordinary packages of the same import path
// throughout this binary, including imports from the external test package.
// On load or type errors the returned nil analyzer grades all cohorts Unknown.
func Load(ctx context.Context, in PackageInput) (*Analyzer, error) {
	c, err := typeload.Load(ctx, typeload.Request{
		ModuleDir: in.ModuleDir, Root: in.Root, ImportPath: in.ImportPath, Tags: in.Tags,
		LinkedPackages: in.LinkedPackages, Env: workspace.From(ctx).Env(nil), BuildFlags: workspace.From(ctx).BuildFlags(),
	})
	if err != nil {
		return nil, err
	}
	a := &Analyzer{
		moduleDir: c.ModuleDir, root: c.Root, dir: c.Target.Meta.Dir, path: in.ImportPath,
		fs: c.Fset, info: c.Info,
		sentinels:  map[*types.Var]bool{},
		utcArgs:    map[*ast.Ident]bool{},
		initial:    map[*types.Var]ast.Expr{},
		changed:    map[*types.Var]bool{},
		cloneLocal: map[*ast.CallExpr]*types.Var{},
		escapes:    map[*types.Var]bool{},
		specs:      map[*types.TypeName]*ast.TypeSpec{},
		direct:     map[*ast.Ident]bool{},
		local:      map[*types.Package]bool{},
		funcs:      map[*types.Func]*ast.FuncDecl{},
		symbols:    map[string][]ast.Node{},
	}
	for name, p := range c.LinkedByPath {
		if p.Standard {
			continue
		}
		if !p.ModuleMain {
			a.risks = append(a.risks, "external:"+name)
			continue
		}
		if p.HasNativeFiles {
			a.risks = append(a.risks, "native:"+name)
		}
		a.local[c.PackagesByID[p.ID].Pkg] = true
	}
	for _, id := range c.MissingLinked {
		a.risks = append(a.risks, "unreviewed:"+id)
	}
	var files []*ast.File
	for _, p := range c.PackagesByID {
		if a.local[p.Pkg] {
			for _, f := range p.Files {
				files = append(files, f)
				a.declarations(f)
			}
		}
	}
	// Resolve all declarations before checking uses in other files or packages.
	for _, f := range files {
		a.index(f)
	}
	a.indexHooks()
	return a, nil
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
	ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			// Even a value copy (including a composite literal element) can
			// share mutable storage with a global.
			v, ok := a.info.Uses[x].(*types.Var)
			if !ok {
				break
			}
			if !global(v) {
				if _, ok := v.Type().Underlying().(*types.Map); ok && !a.localMapUse(x, stack) {
					a.escapes[v] = true
				}
				break
			}
			if isUTC(v) && !a.utcArgs[x] {
				// Even copying this pointer could permit a write through an alias.
				a.risks = append(a.risks, "time.UTC:escape")
			}
			if a.local[v.Pkg()] && !a.sentinels[v] && mutableReference(v.Type()) {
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
				a.change(e)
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
			a.change(x.Key)
			a.change(x.Value)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				a.change(x.X)
			}
		case *ast.SelectorExpr:
			// A method value captures its receiver at selection time, even
			// when the call is parenthesized, instantiated or deferred.
			if sel := a.info.Selections[x]; sel != nil && sel.Kind() == types.MethodVal {
				fn := sel.Obj().(*types.Func)
				if _, ptr := types.Unalias(fn.Signature().Recv().Type()).(*types.Pointer); ptr {
					a.escapeReceiver(x.X)
				} else {
					a.escape(x.X)
				}
			}
		case *ast.CallExpr:
			if packageObject(a.info.Uses[targetIdent(x.Fun)], "maps", "Clone") && a.localMapUse(x, stack) {
				a.cloneLocal[x] = nil
			}
			for _, arg := range x.Args {
				a.escape(arg)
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
	// An implicit &v lets the method replace v itself.
	if v := a.localVar(e); v != nil && a.info.Types[e].Addressable() {
		if _, ptr := types.Unalias(v.Type()).(*types.Pointer); !ptr {
			a.escapes[v] = true
			a.changed[v] = true
		}
		return
	}
	if id := targetIdent(e); id != nil {
		if v, ok := a.info.Uses[id].(*types.Var); ok && global(v) && safeVar(v.Pkg().Path(), v.Name()) {
			return
		}
	}
	a.write(e)
}

func (a *Analyzer) change(e ast.Expr) {
	if e == nil {
		return
	}
	if id, ok := ast.Unparen(e).(*ast.Ident); ok {
		if v, ok := a.info.Uses[id].(*types.Var); ok {
			a.changed[v] = true
		}
	}
	a.write(e)
}

func (a *Analyzer) escape(e ast.Expr) {
	// Copying an immutable error value cannot replace the variable.
	// Actual assignments and address-taking still go through write.
	if id := plainIdent(e); id != nil {
		if v, ok := a.info.Uses[id].(*types.Var); ok && (a.sentinel(v) || a.utcArgs[id]) {
			return
		}
	}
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
	result       Result
	seen         map[ast.Node]bool
	reasons      map[string]bool
	always       bool
	utcUnix      map[*ast.CallExpr]bool
	hooksChecked bool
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
	r.Reasons = slices.Clone(r.AllReasons)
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
					} else if !safeVar(path, name) && !s.sentinel(o) && !s.utcArgs[x] {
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
	if s.audited(c, fn, recv) {
		return
	}
	s.classify(c, path, recv, fn.Name())
}

// plainIdent deliberately excludes indexing and dereferencing. A proof about
// a variable does not automatically extend to its contents.
func plainIdent(e ast.Expr) *ast.Ident {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return x
	case *ast.SelectorExpr:
		return x.Sel
	}
	return nil
}

func packageObject(o types.Object, path, name string) bool {
	return o != nil && o.Pkg() != nil && o.Pkg().Path() == path && o.Pkg().Scope().Lookup(name) == o
}

func isUTC(v *types.Var) bool { return packageObject(v, "time", "UTC") }

func (a *Analyzer) sentinel(v *types.Var) bool {
	if a.sentinels[v] {
		return true
	}
	if !global(v) || a.local[v.Pkg()] {
		return false
	}
	switch v.Pkg().Path() {
	case "io":
		return contains("EOF ErrUnexpectedEOF ErrShortWrite ErrShortBuffer", v.Name())
	case "context":
		return contains("Canceled DeadlineExceeded", v.Name())
	}
	return false
}

func (a *Analyzer) declarations(f *ast.File) {
	record := func(id *ast.Ident, e ast.Expr) {
		v, ok := a.info.Defs[id].(*types.Var)
		if !ok {
			return
		}
		c, _ := ast.Unparen(e).(*ast.CallExpr)
		if global(v) {
			if c != nil && len(c.Args) == 1 && packageObject(a.info.Uses[plainIdent(c.Fun)], "errors", "New") {
				if val := a.info.Types[c.Args[0]].Value; val != nil && val.Kind() == constant.String {
					a.sentinels[v] = true
				}
			}
			return
		}
		switch v.Type().Underlying().(type) {
		case *types.Pointer, *types.Map:
			a.initial[v] = e
		}
		if c != nil && packageObject(a.info.Uses[targetIdent(c.Fun)], "maps", "Clone") {
			if _, ok := v.Type().Underlying().(*types.Map); ok {
				a.cloneLocal[c] = v
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ValueSpec:
			if len(x.Names) == len(x.Values) {
				for i, id := range x.Names {
					record(id, x.Values[i])
				}
			}
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE && len(x.Lhs) == len(x.Rhs) {
				for i, lhs := range x.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						record(id, x.Rhs[i])
					}
				}
			}
		case *ast.CallExpr:
			if len(x.Args) == 8 && packageObject(a.info.Uses[plainIdent(x.Fun)], "time", "Date") {
				id := plainIdent(x.Args[7])
				if v, ok := a.info.Uses[id].(*types.Var); ok && isUTC(v) {
					a.utcArgs[id] = true
				}
			}
		}
		return true
	})
}

// A clone may be indexed or used by known consumers, but never returned,
// captured by an escaping closure, aliased or passed to an unknown callee.
func (a *Analyzer) localMapUse(e ast.Expr, stack []ast.Node) bool {
	if id, ok := e.(*ast.Ident); ok {
		for _, parent := range stack {
			if lit, ok := parent.(*ast.FuncLit); ok && a.info.Uses[id].Pos() < lit.Pos() {
				return false
			}
		}
	}
	for _, n := range slices.Backward(stack) {
		switch p := n.(type) {
		case *ast.ParenExpr:
			e = p
		case *ast.IndexExpr:
			return p.X == e
		case *ast.ExprStmt:
			return true
		case *ast.AssignStmt:
			for i, rhs := range p.Rhs {
				if rhs == e && i < len(p.Lhs) {
					id, ok := p.Lhs[i].(*ast.Ident)
					return ok && id.Name == "_"
				}
			}
			return false
		case *ast.CallExpr:
			obj := a.info.Uses[targetIdent(p.Fun)]
			if b, ok := obj.(*types.Builtin); ok {
				return contains("len delete clear", b.Name())
			}
			return packageObject(obj, "maps", "Equal") || packageObject(obj, "maps", "Copy") || packageObject(obj, "maps", "Clone")
		default:
			return false
		}
	}
	return false
}

// Include uncalled declarations in every linked package. Look up promoted
// hooks too, since embedding can introduce an interface or external method
// with no local declaration to inspect.
func (a *Analyzer) indexHooks() {
	const names = "Is As Unwrap Error"
	for fn, d := range a.funcs {
		if fn.Signature().Recv() != nil && contains(names, fn.Name()) {
			a.hooks = append(a.hooks, d)
		}
	}
	for expr, tv := range a.info.Types {
		if _, ok := expr.(*ast.StructType); !ok {
			continue
		}
		for _, name := range strings.Fields(names) {
			o, _, _ := types.LookupFieldOrMethod(tv.Type, true, nil, name)
			if fn, ok := o.(*types.Func); ok && a.funcs[fn.Origin()] == nil {
				a.unprovenHook = true
			}
		}
	}

	// Hooks must be pure even if a lower-confidence tier (such as sandboxed)
	// would otherwise still permit caching. Break recursive errors.* calls.
	if len(a.hooks) > 0 {
		proof := &scan{Analyzer: a, seen: map[ast.Node]bool{}, reasons: map[string]bool{}, result: Result{Tier: TierPure}, hooksChecked: true}
		for _, d := range a.hooks {
			proof.visit(d)
		}
		if proof.result.Tier != TierPure {
			a.unprovenHook = true
		}
	}
}
