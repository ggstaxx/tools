package main

import (
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"path/filepath"
	"strings"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/typeload"
)

// Each view fixes the revision, module, tags and environment for the
// comparison. A single Load returns all variants. Cache failures too.
type varInitCache map[string]*typeload.Closure

func (v *treeView) initTypes(ctx context.Context, pkg string) *typeload.Closure {
	if cl, ok := v.typed[pkg]; ok {
		return cl
	}
	if v.typed == nil {
		v.typed = varInitCache{}
	}
	v.typed[pkg] = nil
	if v.ensureDir(ctx) != nil {
		return nil
	}
	if v.counts != nil {
		v.counts.lists++
	}
	cl, err := typeload.Load(ctx, typeload.Request{Env: v.work.Env(nil), BuildFlags: v.work.BuildFlags(), ModuleDir: v.modDir, Root: v.root, ImportPath: pkg, Tags: v.tags})
	if err != nil {
		return nil
	}
	v.typed[pkg] = cl
	return cl
}

// Only pay for type information if removing method hits would completely
// clear the guard. Keep the shared lexical closure intact for other edits.
func (c *comparison) disjointInitMethods(ctx context.Context, base, head packageSyntax, e goFileEdit) bool {
	var methods []string
	for _, key := range e.result.ChangedFuncs {
		if !base.reached[key] && !head.reached[key] {
			continue
		}
		_, name, _ := strings.Cut(key, "::")
		if !strings.Contains(name, ".") {
			return false
		}
		methods = append(methods, key)
	}
	e.result.ChangedFuncs = nil
	if len(methods) == 0 || packageGuard(base, head, e) != "" {
		return false
	}
	for i, v := range []*treeView{c.head, c.base} {
		syntax := []packageSyntax{head, base}[i]
		cl := v.initTypes(ctx, e.pkg)
		if cl == nil {
			return false
		}
		for _, key := range methods {
			if !differentInitReceiver(cl, syntax, key) {
				return false
			}
		}
	}
	return true
}

// Match by canonical source key across loads. In particular an instantiated
// or promoted method belongs to its origin, not the apparent receiver.
// Never infer anything from whether that receiver satisfies an interface.
func differentInitReceiver(cl *typeload.Closure, syntax packageSyntax, key string) bool {
	filename, method, _ := strings.Cut(key, "::")
	_, name, _ := strings.Cut(method, ".")
	if cl.Target == nil {
		return false
	}
	active := map[string]bool{}
	origins := map[*types.Func]string{}
	var roots []ast.Node
	found := false
	for _, pkg := range cl.PackagesByID {
		if pkg.Meta.Dir != cl.Target.Meta.Dir {
			continue
		}
		if pkg.Meta.HasNativeFiles {
			return false
		}
		for _, f := range pkg.Files {
			file := path.Join(path.Dir(filename), filepath.Base(cl.Fset.PositionFor(f.Package, false).Filename))
			if syntax.files[file] == nil {
				return false
			}
			active[file] = true
			funcs, err := indexfmt.Functions(file, f)
			if err != nil {
				return false
			}
			for _, fn := range funcs {
				if fn.Decl.Recv != nil && fn.Decl.Name.Name == name {
					obj, ok := cl.Info.Defs[fn.Decl.Name].(*types.Func)
					if !ok {
						return false
					}
					origins[obj.Origin()] = fn.Key
					found = found || fn.Key == key
				}
				if syntax.reached[fn.Key] {
					if fn.Decl.Body == nil {
						return false
					}
					roots = append(roots, fn.Decl.Body)
				}
			}
			for _, d := range f.Decls {
				if gen, ok := d.(*ast.GenDecl); ok && gen.Tok == token.VAR {
					for _, spec := range gen.Specs {
						v := spec.(*ast.ValueSpec)
						// Even unevaluated array bounds can introduce init-order
						// dependencies. Only simple type names are trivial.
						if v.Type != nil {
							if _, ok := v.Type.(*ast.Ident); !ok {
								return false
							}
							roots = append(roots, v.Type)
						}
						for _, rhs := range v.Values {
							roots = append(roots, rhs)
						}
					}
				}
			}
		}
	}
	// Inactive files have no type information. Keep the entire lexical result.
	if !found || len(active) != len(syntax.files) {
		return false
	}
	direct := map[*ast.Ident]bool{}
	for _, root := range roots {
		for node := range ast.Preorder(root) {
			switch x := node.(type) {
			case *ast.CallExpr:
				id := calleeIdent(x.Fun)
				direct[id] = true
				if _, literal := ast.Unparen(x.Fun).(*ast.FuncLit); !literal && !cl.Info.Types[x.Fun].IsType() {
					// A call through a variable or a returned closure can hide
					// method values even when no selector appears at the call.
					switch cl.Info.Uses[id].(type) {
					case *types.Func, *types.Builtin:
					default:
						return false
					}
				}
			case *ast.Ident:
				if _, ok := cl.Info.Uses[x].(*types.Func); ok && !direct[x] {
					return false
				}
			case *ast.SelectorExpr:
				if x.Sel.Name != name {
					continue
				}
				sel := cl.Info.Selections[x]
				if sel == nil || !direct[x.Sel] || (sel.Kind() != types.MethodVal && sel.Kind() != types.MethodExpr) || types.IsInterface(sel.Recv()) {
					return false
				}
				if _, param := types.Unalias(sel.Recv()).(*types.TypeParam); param {
					return false
				}
				fn, ok := sel.Obj().(*types.Func)
				if !ok || origins[fn.Origin()] == "" || origins[fn.Origin()] == key {
					return false
				}
			}
			// Overapproximate implicit interface conversions: every concrete value
			// in the closure may expose its entire method set, including promotions.
			// Check membership only for the declaration we are about to subtract.
			if expr, ok := node.(ast.Expr); ok {
				tv := cl.Info.Types[expr]
				if tv.IsValue() && exposesInitMethod(tv.Type, name, origins, key) {
					return false
				}
			}
		}
	}
	return true
}

func exposesInitMethod(t types.Type, name string, origins map[*types.Func]string, key string) bool {
	if tuple, ok := t.(*types.Tuple); ok {
		for i := 0; i < tuple.Len(); i++ {
			if exposesInitMethod(tuple.At(i).Type(), name, origins, key) {
				return true
			}
		}
		return false
	}
	if types.IsInterface(t) {
		// An interface result (for example error from x.Close()) isn't a
		// receiver. Actual dispatch is checked at the selector above.
		_, param := types.Unalias(t).(*types.TypeParam)
		return param
	}
	for sel := range types.NewMethodSet(t).Methods() {
		if sel.Obj().Name() == name {
			fn, ok := sel.Obj().(*types.Func)
			if !ok || origins[fn.Origin()] == key {
				return true
			}
		}
	}
	return false
}
