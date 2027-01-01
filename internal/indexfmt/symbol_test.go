package indexfmt

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestFunctionsAndVarInitClosure(t *testing.T) {
	files := map[string]*ast.File{}
	for name, src := range map[string]string{
		"a.go": `package p
func init(){}
func (t *T[P,Q]) init(){}
func (t T[P,Q]) Read()int{return F()}
func (s S) Read()int{return 0}
func F()int{return 0}
func init(){}
`,
		"b_test.go": `package p
var A = pick
func pick()int{return i.Read()}
`,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = f
	}
	fns, err := Functions("a.go", files["a.go"])
	if err != nil || len(fns) != 6 || fns[0].Key != "a.go::init#0" || fns[1].Key != "a.go::T.init" || fns[5].Key != "a.go::init#1" {
		t.Fatalf("%v %v", fns, err)
	}
	closure, err := VarInitClosure(files)
	if err != nil || len(closure) != 4 || !closure["a.go::T.Read"] || !closure["a.go::S.Read"] || !closure["a.go::F"] || !closure["b_test.go::pick"] {
		t.Fatalf("%v %v", closure, err)
	}
}

func TestStableInactiveFileError(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "inactive.go", "//go:build inactive\n\npackage p\nfunc _(){}\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{"z.go": f, "a.go": f, "b.go": f}
	for range 100 {
		if _, err := VarInitClosure(files); err == nil || err.Error() != "a.go: blank function or method" {
			t.Fatal(err)
		}
		idx := validIndex()
		idx.Symbols = map[string][]int{"z": {-1}, "a": {-1}}
		if err := ValidateIndex(idx, ValidateOptions{}); err == nil || err.Error() != "invalid cohort IDs for symbol \"a\"" {
			t.Fatal(err)
		}
	}
}
