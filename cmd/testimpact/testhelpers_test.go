package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"testing"
)

func TestHelperClosure(t *testing.T) {
	parse := func(src string) *ast.File {
		f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	const pre = "package p\nfunc h(){}\n"
	meta := &pkgGraphNode{TestGoFiles: []string{"h_test.go"}}
	e := goFileEdit{modRelPath: "h_test.go", result: GoDiffResult{ChangedHelpers: []string{"h"}}}
	for _, extra := range []string{
		"func init(){h()}", "func TestMain(m *testing.M){h()}", "func(T) method(){h()}",
		"func ExampleNoOutput(){h()}", "func f(){x.Run(1,func(){h()})}",
		"func f(){go h()}", "func f(){go func(){h()}()}", "func f(){t.Cleanup(h)}",
		"func f(){fn:=func(){h()};fn()}", "func f(){apply(func(){h()})}",
		"var value=func(){h()}", "func f(){h();os.Chdir(dir)}", "func f(){h();t.Setenv(k,v)}",
		"func f(){h();g()}; func g(){q()};func q(){clear(m)}; var m map[int]int",
		"func f(){h();g()}; func g(){alias:=&x};var x int",
		"//go:linkname other other\nfunc other()", "func h(){}",
	} {
		base := map[string]*ast.File{"h_test.go": parse(pre + extra)}
		head := map[string]*ast.File{"h_test.go": parse(pre)}
		for _, g := range []*helperGraph{newHelperGraph(base, head), newHelperGraph(head, base)} {
			if _, ok := g.callers(e, meta, meta); ok {
				t.Error(extra)
			}
		}
	}
	files := map[string]*ast.File{"h_test.go": parse(pre + "func TestA(t *testing.T){func(){(h)()}()}"), "x_test.go": parse("package p_test;func TestB(t *testing.T){p.TestA(t)}")}
	g := newHelperGraph(files, files)
	if got, ok := g.callers(e, meta, meta); !ok || !slices.Equal(got, []string{"TestA", "TestB"}) {
		t.Fatalf("%v %v", got, ok)
	}
	if _, ok := g.callers(e, &pkgGraphNode{}, meta); ok {
		t.Fatal("inactive helper")
	}
	for file, src := range map[string]string{"h_test.go": "package p;func h(i int){}", "p.go": "package p;func p(){h()}", "other_test.go": "package p;func h(){}"} {
		head := map[string]*ast.File{"h_test.go": files["h_test.go"]}
		head[file] = parse(src)
		if _, ok := newHelperGraph(files, head).callers(e, meta, meta); ok {
			t.Fatal(file)
		}
	}
}

func TestHelperPrevDirty(t *testing.T) {
	files := map[string]string{"go.mod": "module ex.test/m\n\ngo 1.25\n", "p/p.go": "package p;func A()int{return 1};func B()int{return 1}", "p/p_test.go": "package p;import \"testing\";func h()int{return A()};func TestA(t *testing.T){_=h()}"}
	r := newDemoRepo(t, files)
	r.write(map[string]string{"p/p_test.go": "package p;import \"testing\";func h()int{return B()};func TestA(t *testing.T){_=h()}"})
	r.commit()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	writeFile(t, cfg, "version: 1\ntests: {no_split: [./p]}\n")
	if got := modes(r.plan(func(o *planOptions) { o.configPath = cfg })); got != "p=all" {
		t.Fatal(got)
	}
	o := graphIndexOptions(t)
	o.prevPath = r.index
	o.counts = &comparisonCounts{}
	if err := buildIndex(t.Context(), o, []string{"./..."}); err != nil {
		t.Fatal(err)
	}
	idx := readGraphIndex(t, o.outPath)
	if *o.counts != (comparisonCounts{}) || len(idx.Symbols["p/p.go::B"]) != 1 || idx.ReuseGen["ex.test/m/p"] != 0 {
		t.Fatalf("%+v %+v", o.counts, idx.Symbols)
	}
}
