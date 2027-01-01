package main

import (
	"path/filepath"
	"testing"
)

func TestStandaloneDeclDiff(t *testing.T) {
	const src = "package p\n"
	for _, s := range []string{"type local int", "const local=3"} {
		r := classifyGoFileChange([]byte(src), []byte(src+s), "p.go")
		if !r.Isolated || len(r.AddedDecls) != 1 {
			t.Errorf("%s: %+v", s, r)
		}
	}
	for _, s := range []string{"type T int", "type a = int", "var a = 1", "const a = iota", "const (a = 1; b)", "const a=1+2", "type int string", "func (T) _() {}", "func (T) M() {}; func (*T) M() {}"} {
		if r := classifyGoFileChange([]byte(src), []byte(src+s), "p.go"); r.Isolated {
			t.Errorf("isolated: %s", s)
		}
	}
	if r := classifyGoFileChange([]byte(src+"func f(){}"), []byte(src+"type f float64"), "p.go"); r.Isolated {
		t.Fatal("cross-kind replacement")
	}
}

func TestLineDirectiveScreen(t *testing.T) {
	for _, line := range []string{"//line other.go:1", "/*line other.go:1*/"} {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "nested", "unused.go"), "package p\n"+line+"\nfunc F(){}")
		if screenLineDirectives(root) == nil {
			t.Fatal(line)
		}
	}
}

func TestPackageGuard(t *testing.T) {
	base := packageSyntax{bindings: map[string]map[string]bool{"helper": {"a.go:func": true}}}
	head := packageSyntax{bindings: map[string]map[string]bool{"helper": {"b.go:type": true}}}
	if packageGuard(base, head, goFileEdit{}) == "" {
		t.Fatal("missed cross-file func to type replacement")
	}
	head = packageSyntax{reached: map[string]bool{"p_test.go::T.M": true}}
	if packageGuard(base, head, goFileEdit{modRelPath: "p_test.go"}) == "" {
		t.Fatal("missed shared method reached by test initializer")
	}
}
