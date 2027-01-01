package indexfmt

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strconv"
)

// Function binds a declaration to its position-independent coverage key.
type Function struct {
	Decl *ast.FuncDecl
	Key  string
}

// Functions enumerates a module-relative file in source order.
func Functions(path string, f *ast.File) ([]Function, error) {
	var list []Function
	seen := map[string]bool{}
	initIndex := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fn.Name.Name
		if name == "_" {
			return nil, fmt.Errorf("%s: blank function or method", path)
		}
		if fn.Recv != nil {
			if len(fn.Recv.List) != 1 {
				return nil, fmt.Errorf("%s: invalid receiver", path)
			}
			recv := receiverBaseName(fn.Recv.List[0].Type)
			if recv == "_" {
				return nil, fmt.Errorf("%s: unknown receiver", path)
			}
			name = recv + "." + name
		} else if name == "init" {
			name += "#" + strconv.Itoa(initIndex)
			initIndex++
		}
		if seen[name] {
			return nil, fmt.Errorf("%s: duplicate function key %s", path, name)
		}
		seen[name] = true
		list = append(list, Function{fn, path + "::" + name})
	}
	return list, nil
}

// VarInitClosure returns functions lexically reachable from package variable
// initializers, including references that are never called. All variable RHSs
// are roots, so following a variable reference cannot add another root.
func VarInitClosure(files map[string]*ast.File) (map[string]bool, error) {
	funcs, methods := map[string][]Function{}, map[string][]Function{}
	var queue []ast.Node
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file := files[path]
		entries, err := Functions(path, file)
		if err != nil {
			return nil, err
		}
		for _, fn := range entries {
			byName := funcs
			if fn.Decl.Recv != nil {
				byName = methods
			}
			name := fn.Decl.Name.Name
			byName[name] = append(byName[name], fn)
		}
		for _, decl := range file.Decls {
			if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.VAR {
				for _, spec := range g.Specs {
					for _, rhs := range spec.(*ast.ValueSpec).Values {
						queue = append(queue, rhs)
					}
				}
			}
		}
	}
	reached := map[string]bool{}
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		ast.Inspect(node, func(n ast.Node) bool {
			var targets []Function
			switch x := n.(type) {
			case *ast.Ident:
				targets = funcs[x.Name]
			case *ast.SelectorExpr:
				targets = methods[x.Sel.Name]
			}
			for _, fn := range targets {
				if !reached[fn.Key] {
					reached[fn.Key] = true
					if fn.Decl.Body != nil {
						queue = append(queue, fn.Decl.Body)
					}
				}
			}
			return true
		})
	}
	return reached, nil
}

func receiverBaseName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		default:
			return "_"
		}
	}
}
