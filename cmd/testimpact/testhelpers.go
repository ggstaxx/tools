package main

import (
	"bytes"
	"go/ast"
	"go/doc"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
)

// The test binary can call an unexported helper without a Go reference
// in this package. Require inspectable sources for every non-std dependency.
func (v *treeView) helperSourcesSafe(pkg string) bool {
	meta := v.nodes[pkg]
	if meta == nil || v.deps == nil || v.native[meta.RelDir] {
		return false
	}
	seen := map[string]bool{meta.RelDir: true}
	for _, id := range v.deps.linkedPackages(pkg) {
		d, ok := v.deps.raw[id]
		if !ok {
			return false
		}
		if id == pkg+".test" || d.standard {
			continue
		}
		if d.dir == "" {
			return false
		}
		if seen[d.dir] {
			continue
		}
		seen[d.dir] = true
		files, err := v.repoFiles(d.dir)
		if err != nil || len(files) == 0 {
			return false
		}
		for _, src := range files {
			if bytes.Contains(src, []byte("//go:linkname")) {
				return false
			}
		}
	}
	return true
}

// As with coverage selection, tests must be deterministic and independent.
// We reject visible shared state, but cannot detect undeclared side effects
// hidden behind external APIs. no_split opts a package out of this inference.
type helperID struct {
	external bool
	name     string
}

type helperNode struct {
	callers, callees                   []helperID
	escaped, varInitRef, mutatesGlobal bool
	boundary, runnable                 bool
	method, opaqueCall                 bool
}

type helperGraph struct {
	nodes                   map[helperID]*helperNode
	byName                  map[string][]helperID
	files                   [2]map[string]*ast.File
	globals                 map[string]bool
	invalid, mutatingMethod bool
}

func helperKey(f *ast.File, name string) helperID {
	return helperID{strings.HasSuffix(f.Name.Name, "_test"), name}
}

func newHelperGraph(base, head map[string]*ast.File) *helperGraph {
	g := &helperGraph{nodes: map[helperID]*helperNode{}, byName: map[string][]helperID{}, files: [2]map[string]*ast.File{base, head}, globals: map[string]bool{}}
	// Collect declarations first so newly introduced and deleted references
	// both see the union of possible targets.
	for _, files := range g.files {
		tests := map[string]bool{}
		for file, f := range files {
			for _, group := range f.Comments {
				for _, c := range group.List {
					if strings.HasPrefix(c.Text, "//go:linkname") {
						g.invalid = true
					}
				}
			}
			for _, d := range f.Decls {
				switch x := d.(type) {
				case *ast.GenDecl:
					if x.Tok == token.VAR {
						for _, s := range x.Specs {
							for _, id := range s.(*ast.ValueSpec).Names {
								if id.Name != "_" {
									g.globals[id.Name] = true
								}
							}
						}
					}
				case *ast.FuncDecl:
					name := x.Name.Name
					k := helperKey(f, name)
					n := g.nodes[k]
					if n == nil {
						n = &helperNode{}
						g.nodes[k] = n
						g.byName[name] = append(g.byName[name], k)
					}
					if x.Body == nil {
						g.invalid = true
					}
					if x.Recv != nil {
						n.method = true
					}
					if x.Recv != nil || name == "TestMain" || name == "init" || x.Body == nil || !strings.HasSuffix(file, "_test.go") {
						n.boundary = true
					}
					if isStandaloneTestDecl(x) {
						if strings.HasPrefix(name, "Example") && !slices.ContainsFunc(doc.Examples(f), func(ex *doc.Example) bool {
							return "Example"+ex.Name == name && (ex.Output != "" || ex.EmptyOutput)
						}) {
							n.boundary = true
						}
						if tests[name] {
							n.boundary = true
						}
						tests[name] = true
						n.runnable = true
					} else if hasGoTestPrefix(name, "Test") || hasGoTestPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example") {
						n.boundary = true
					}
				}
			}
		}
	}
	for _, files := range g.files {
		for file, f := range files {
			g.scan(file, f)
		}
	}
	// An opaque call can dispatch to a local method implicitly (e.g.
	// fmt.Sprint). Include methods that mutate through local callees.
	var queue []helperID
	for k, n := range g.nodes {
		if n.method {
			queue = append(queue, k)
		}
	}
	g.mutatingMethod = g.unsafeCalls(queue)
	return g
}

// A selector's Sel is itself an Ident. Mark only that exact occurrence,
// never the qualifier or a type argument.
func calleeIdent(expr ast.Expr) *ast.Ident {
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return x
	case *ast.SelectorExpr:
		return x.Sel
	case *ast.IndexExpr:
		return calleeIdent(x.X)
	case *ast.IndexListExpr:
		return calleeIdent(x.X)
	}
	return nil
}

// Do not treat an arbitrary object's Run method as a synchronous callback.
func inlineTestCallback(testing string, sel *ast.SelectorExpr, argc int, stack []ast.Node) bool {
	id, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok || id.Obj == nil || testing == "" {
		return false
	}
	for _, parent := range slices.Backward(stack) {
		var sig *ast.FuncType
		switch x := parent.(type) {
		case *ast.FuncDecl:
			sig = x.Type
		case *ast.FuncLit:
			sig = x.Type
		default:
			continue
		}
		for _, param := range sig.Params.List {
			for _, p := range param.Names {
				// Require the actual parameter binding, including inside
				// nested blocks, ranges and function literals.
				if p.Obj != id.Obj || len(param.Names) != 1 {
					continue
				}
				star, ok := param.Type.(*ast.StarExpr)
				if !ok {
					return false
				}
				typ, ok := star.X.(*ast.SelectorExpr)
				if !ok {
					return false
				}
				qualifier, ok := typ.X.(*ast.Ident)
				if !ok || qualifier.Name != testing || qualifier.Obj != nil {
					return false
				}
				switch sel.Sel.Name {
				case "Run":
					return argc == 2 && (typ.Sel.Name == "T" || typ.Sel.Name == "B")
				case "Fuzz":
					return argc == 1 && typ.Sel.Name == "F"
				}
				return false
			}
		}
	}
	return false
}

func (g *helperGraph) scan(file string, f *ast.File) {
	flags := map[string]bool{}
	testing := ""
	dot := false
	for _, imp := range fileImports(f) {
		dot = dot || imp.name == "."
		if imp.path == "testing" {
			testing = imp.name
			if testing == "" {
				testing = "testing"
			}
		}
		if imp.path == "flag" {
			name := imp.name
			if name == "" {
				name = "flag"
			}
			flags[name] = true
		}
	}
	prod := !strings.HasSuffix(file, "_test.go")
	for _, decl := range f.Decls {
		fn, isFunc := decl.(*ast.FuncDecl)
		var caller helperID
		var node *helperNode
		if isFunc {
			caller = helperKey(f, fn.Name.Name)
			node = g.nodes[caller]
		}
		direct := map[*ast.Ident]bool{}
		inline := map[*ast.FuncLit]bool{}
		ast.PreorderStack(decl, nil, func(n ast.Node, stack []ast.Node) bool {
			if node != nil && !node.mutatesGlobal && importedMutation(n, dot) {
				node.mutatesGlobal = true
			}
			switch x := n.(type) {
			case *ast.CallExpr:
				id := calleeIdent(x.Fun)
				direct[id] = true
				if node != nil {
					fn, named := ast.Unparen(x.Fun).(*ast.Ident)
					if !named || dot || len(g.byName[fn.Name]) == 0 || (fn.Obj != nil && fn.Obj.Kind != ast.Fun) {
						node.opaqueCall = true
					}
				}
				if lit, ok := ast.Unparen(x.Fun).(*ast.FuncLit); ok {
					inline[lit] = true
				}
				if sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok {
					if inlineTestCallback(testing, sel, len(x.Args), stack) {
						if lit, ok := ast.Unparen(x.Args[len(x.Args)-1]).(*ast.FuncLit); ok {
							inline[lit] = true
						}
					}
				}
			case *ast.Ident:
				if isFunc && x == fn.Name {
					return true
				}
				// Any use includes writes, aliases, addresses, builtin mutations and
				// arguments to opaque code. Shadowing only makes this more conservative.
				if node != nil && (g.globals[x.Name] || flags[x.Name] || flags["."] || x.Name == "Setenv" || x.Name == "Unsetenv" || x.Name == "Chdir" || x.Name == "Clearenv") {
					node.mutatesGlobal = true
				}
				for _, k := range g.byName[x.Name] {
					target := g.nodes[k]
					if prod {
						target.escaped = true
					}
					if !isFunc {
						if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.VAR {
							target.varInitRef = true
						} else {
							target.escaped = true
						}
						continue
					}
					target.callers = append(target.callers, caller)
					node.callees = append(node.callees, k)
					if !direct[x] {
						target.escaped = true
					}
					for _, parent := range stack {
						switch p := parent.(type) {
						case *ast.GoStmt:
							target.escaped = true
						case *ast.FuncLit:
							if !inline[p] {
								target.escaped = true
							}
						}
					}
				}
			}
			return true
		})
	}
}

func importedMutation(n ast.Node, dot bool) bool {
	switch x := n.(type) {
	case *ast.AssignStmt:
		for _, lhs := range x.Lhs {
			if importedWrite(lhs, dot) {
				return true
			}
		}
	case *ast.RangeStmt:
		return x.Tok == token.ASSIGN && (importedWrite(x.Key, dot) || x.Value != nil && importedWrite(x.Value, dot))
	case *ast.IncDecStmt:
		return importedWrite(x.X, dot)
	case *ast.UnaryExpr:
		return x.Op == token.AND && importedWrite(x.X, dot)
	case *ast.SendStmt:
		return importedWrite(x.Chan, dot)
	case *ast.CallExpr:
		if id, ok := ast.Unparen(x.Fun).(*ast.Ident); ok && len(x.Args) > 0 {
			switch id.Name {
			case "clear", "delete", "copy", "append", "close":
				return importedWrite(x.Args[0], dot)
			}
		}
	}
	return false
}

// An exported selector in a mutation target may name an imported
// variable, even if the package name differs from the import path.
func importedWrite(expr ast.Expr, dot bool) bool {
	for n := range ast.Preorder(expr) {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if x.Sel.IsExported() {
				return true
			}
		case *ast.Ident:
			if dot && x.IsExported() {
				return true
			}
		}
	}
	return false
}

func (g *helperGraph) root(file, name string, base, head *pkgGraphNode) (helperID, bool) {
	var key helperID
	var sig string
	for i, meta := range []*pkgGraphNode{base, head} {
		f := g.files[i][file]
		if meta == nil || f == nil {
			return key, false
		}
		internal, external := slices.Contains(meta.TestGoFiles, path.Base(file)), slices.Contains(meta.XTestGoFiles, path.Base(file))
		if internal == external {
			return key, false
		}
		k := helperKey(f, name)
		count := 0
		for filename, src := range g.files[i] {
			for _, decl := range src.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != name || fn.Recv != nil {
					continue
				}
				count++
				if filename != file || fn.Body == nil || isStandaloneTestDecl(fn) {
					return key, false
				}
				s := canonicalNode(fn.Type)
				if i == 1 && (key != k || sig != s || external != slices.Contains(base.XTestGoFiles, path.Base(file))) {
					return key, false
				}
				key, sig = k, s
			}
		}
		if count != 1 {
			return key, false
		}
	}
	return key, true
}

func (g *helperGraph) callers(e goFileEdit, base, head *pkgGraphNode) ([]string, bool) {
	if g.invalid {
		return nil, false
	}
	var queue []helperID
	for _, name := range e.result.ChangedHelpers {
		k, ok := g.root(e.modRelPath, name, base, head)
		if !ok {
			return nil, false
		}
		queue = append(queue, k)
	}
	tests := map[string]bool{}
	reached := map[helperID]bool{}
	var forward []helperID
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if reached[k] {
			continue
		}
		reached[k] = true
		n := g.nodes[k]
		if n.boundary || n.escaped || n.varInitRef {
			return nil, false
		}
		if n.runnable {
			if len(g.byName[k.name]) != 1 {
				return nil, false
			}
			tests[k.name] = true
		}
		queue = append(queue, n.callers...)
		forward = append(forward, k)
	}
	if g.unsafeCalls(forward) {
		return nil, false
	}
	return slices.Sorted(maps.Keys(tests)), true
}

func (g *helperGraph) unsafeCalls(forward []helperID) bool {
	// Keep the walks separate: other callers of a common pure callee are
	// unaffected. Production callees can still mutate package state.
	seen := map[helperID]bool{}
	for len(forward) > 0 {
		k := forward[0]
		forward = forward[1:]
		if seen[k] {
			continue
		}
		seen[k] = true
		n := g.nodes[k]
		if n.mutatesGlobal || g.mutatingMethod && n.opaqueCall {
			return true
		}
		forward = append(forward, n.callees...)
	}
	return false
}
