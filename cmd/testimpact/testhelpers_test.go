package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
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
		"//go:linkname other other\nfunc other()", "func h(){}", "func invoke()",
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
	files := map[string]string{"go.mod": "module ex.test/m\n\ngo 1.25\n", "p/p.go": "package p;func A()int{return 1};func B()int{return 1}", "p/p_test.go": "package p;import \"testing\";func h()int{return A()};func TestA(t *testing.T){if h()!=1{t.Fail()}}"}
	r := newDemoRepo(t, files)
	r.write(map[string]string{"p/p_test.go": "package p;import \"testing\";func h()int{return B()};func TestA(t *testing.T){if h()!=1{t.Fail()}}"})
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

	// The passing helper edit changed coverage. The next commit must
	// select TestA from the refreshed -prev index when B breaks.
	r.base, r.index = r.git("rev-parse", "HEAD"), o.outPath
	edit := map[string]string{"p/p.go": strings.Replace(files["p/p.go"], "B()int{return 1}", "B()int{return 2}", 1)}
	r.write(edit)
	r.commit()
	m := mutant{"dependent", "p", "TestA", edit}
	m.checkFull(t)
	if got := modes(r.plan(nil)); got != "p=select:TestA" {
		t.Fatal(got)
	}
}

func TestHelperStateAndCallbacks(t *testing.T) {
	for _, tc := range []struct {
		src  string
		safe bool
	}{
		{`import "q";func h(){q.Flag=true}`, false},
		{`import "q";func h(){q.N++}`, false},
		{`import "q";func h(){for q.N = range 3 {}}`, false},
		{`import "q";func h(){q.Ch<-1}`, false},
		{`import "q";func h(){q.M[0]=1}`, false},
		{`import "q";func h(){clear(q.M)}`, false},
		{`import "q";func h(){_= &q.Flag}`, false},
		{`import . "q";func h(){Flag=true}`, false},
		{`import "os";func h(){os.Clearenv()}`, false},
		{`import "fmt";var shared bool;type V struct{};func(V) String()string{shared=true;return ""};func h(){g()};func g(){fmt.Sprint(V{})}`, false},
		{`import ts "testing";func h(){};func TestA(t *ts.T){t.Run("sub",func(t *ts.T){h()})}`, true},
		{`import "testing";import "q";func h(){};func TestA(t *testing.T){{t:=q.T{}; t.Run("sub",func(){h()})}}`, false},
		{`import "testing";import "q";func h(){};func TestA(t *testing.T){for _,t:=range []q.T{{}}{t.Run("sub",func(){h()})}}`, false},
		{`import "testing";import "q";func h(){};func TestA(t *testing.T){func(t *q.T){t.Run("sub",func(){h()})}(nil)}`, false},
		{`import "q";func h(){};func run(t *q.T){t.Run("sub",func(){h()})}`, false},
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "h_test.go", "package p;"+tc.src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]*ast.File{"h_test.go": f}
		meta := &pkgGraphNode{TestGoFiles: []string{"h_test.go"}}
		e := goFileEdit{modRelPath: "h_test.go", result: GoDiffResult{ChangedHelpers: []string{"h"}}}
		if _, ok := newHelperGraph(files, files).callers(e, meta, meta); ok != tc.safe {
			t.Error(tc.src)
		}
	}
}

func TestHelperHiddenCallers(t *testing.T) {
	for _, name := range []string{"assembly", "linkname", "nativeOnly", "ordinary"} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{
				"go.mod":      "module ex.test/m\n\ngo 1.25\n",
				"p/p.go":      "package p; func Count()int{return 1}",
				"p/h_test.go": "package p;func h(){panicIf(false)};func panicIf(b bool){if b{panic(1)}}",
			}
			prefix, call := "package p;import \"testing\";", "h()"
			switch name {
			case "assembly":
				if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
					t.Skip("assembly fixture")
				}
				files["p/p.go"] += ";func invoke()"
				files["p/invoke.s"] = "TEXT ·invoke(SB),$0-0\n CALL ·h(SB)\n RET\n"
				call = "invoke()"
			case "nativeOnly":
				files["p/empty.s"] = "\n"
			case "linkname", "ordinary":
				prefix += `import "ex.test/m/q";`
				files["q/q.go"] = "package q;func V(){}"
				call = "q.V();h()"
				if name == "linkname" {
					files["q/q.go"] = "package q\nimport _ \"unsafe\"\n//go:linkname V ex.test/m/p.h\nfunc V()"
					call = "q.V()"
				}
			}
			files["p/a_test.go"] = prefix + "func TestA(t *testing.T){_=Count();" + call + "}"
			files["p/z_test.go"] = "package p;import \"testing\";func TestOther(t *testing.T){_=Count()}"
			r := newDemoRepo(t, files, "./p")
			r.write(map[string]string{"p/h_test.go": strings.Replace(files["p/h_test.go"], "false", "true", 1)})
			r.commit()
			want := "all"
			if name == "ordinary" {
				want = "select"
			}
			p := r.plan(nil)
			if p.Packages["ex.test/m/p"].Mode != want {
				t.Fatal(modes(p))
			}
		})
	}
}
