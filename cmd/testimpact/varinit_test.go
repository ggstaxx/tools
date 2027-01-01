package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/typeload"
)

func TestInitMethodOrigin(t *testing.T) {
	const pre = `package p
 type Inner[T any] struct{}
 func (Inner[T]) M() int{return 1}
 type Outer struct{Inner[int]}
 type Y struct{}
 func(Y) M() int{return 2}
 `
	for _, tc := range []struct {
		src      string
		disjoint bool
	}{
		{"var result=Outer{}.M()", true},
		{"var result=Outer{}.M(); var a [len([1]func()int{Y{}.M})]byte", false},
		{"var result=Outer{}.M(); var a [len(\"x\")]byte", false},
		{"var result=Outer{}.M(); var err=error(nil)", true},
		{"var result=Inner[int].M(Inner[int]{})", true},
		{"var result=Outer{}.M", false},
		{"var cb func(); var result=func()int{cb();return Outer{}.M()}()", false},
		{"var result=Y{}.M()", false},
		{"var result=Outer{}.M(); var boxed any=Y{}", false},
		{"var i interface{M()int}=Outer{}; var result=i.M()", false},
		{"type I interface{M()int}; var result=I.M(Outer{})", false},
		{"func f[T interface{M()int}](x T)int{return x.M()}; var result=f(Outer{})", false},
		{"var result=func(i interface{M()int})int{return i.M()}(Outer{})", false},
		{"func f(){}; var _=f; var result=Outer{}.M()", false},
	} {
		t.Run(tc.src, func(t *testing.T) {
			fs := token.NewFileSet()
			f, err := parser.ParseFile(fs, "p.go", pre+tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
			pkg, err := new(types.Config).Check("p", fs, []*ast.File{f}, info)
			if err != nil {
				t.Fatal(err)
			}
			lp := &typeload.LoadedPackage{Files: []*ast.File{f}, Pkg: pkg}
			cl := &typeload.Closure{Target: lp, PackagesByID: map[string]*typeload.LoadedPackage{"p": lp}, Info: info, Fset: fs}
			syntax := packageSyntax{files: map[string]*ast.File{"p.go": f}}
			syntax.reached, err = indexfmt.VarInitClosure(syntax.files)
			if err != nil || !syntax.reached["p.go::Y.M"] {
				t.Fatal(err, syntax.reached)
			}
			if differentInitReceiver(cl, syntax, "p.go::Y.M") != tc.disjoint {
				t.Fatal("wrong receiver decision")
			}
			if differentInitReceiver(cl, syntax, "p.go::Inner.M") != (tc.src == "var result=Y{}.M()") {
				t.Fatal("lost promoted or instantiated origin")
			}
			syntax.files["inactive.go"] = f
			if differentInitReceiver(cl, syntax, "p.go::Y.M") {
				t.Fatal("missing file")
			}
		})
	}
}
