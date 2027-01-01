package typeload

import (
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const root = "example.org/m"

func fixture(t *testing.T, files map[string]string) Request {
	t.Helper()
	dir := t.TempDir()
	if files["go.mod"] == "" {
		files["go.mod"] = "module " + root + "\n\ngo 1.22\n"
	}
	for name, src := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return Request{ModuleDir: dir, ImportPath: root}
}

func TestLinkedTestVariants(t *testing.T) {
	const augmented = root + " [" + root + ".test]"
	const external = root + "_test [" + root + ".test]"
	req := fixture(t, map[string]string{
		"dep/dep.go": `package dep
 type T struct{ N int }
 func Identity[A any](a A) A {return a}`,
		"p.go": `package p
 import "example.org/m/dep"
 func Value() int {return dep.Identity(dep.T{}).N}`,
		"export_test.go": `package p
 var Bridge=Value`,
		"external_test.go": `package p_test
 import "example.org/m"
 var _ = p.Bridge()`,
	})
	req.LinkedPackages = []string{root, augmented, external, root + "_test", "absent"}
	c, err := Load(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	ordinary, target, xtest, dep := c.PackagesByID[root], c.PackagesByID[augmented], c.PackagesByID[external], c.PackagesByID[root+"/dep"]
	if ordinary == nil || target == nil || xtest == nil || dep == nil || c.Target != target || len(c.PackagesByID) != 4 {
		t.Fatalf("wrong closure: %v", c.PackagesByID)
	}
	if c.AllMetaByID[root+".test"].Name != "main" || c.LinkedByPath[root+".test"].ID != "" || !c.AllMetaByID["testing"].Standard || !slices.Equal(c.MissingLinked, []string{"absent"}) {
		t.Fatalf("bad closure metadata, missing %v", c.MissingLinked)
	}
	if ordinary.Meta.ForTest != "" || ordinary.Pkg.Scope().Lookup("Bridge") != nil || target.Meta.ForTest != root || xtest.Meta.ForTest != root || xtest.Meta.ImportMap[root] != augmented || !slices.Contains(xtest.Meta.Imports, augmented) {
		t.Fatalf("incorrect test variants: %+v", xtest.Meta)
	}
	if target.Meta.ModulePath != root || !target.Meta.ModuleMain || target.Meta.ModuleDir == "" || target.Meta.Export == "" || target.Pkg.GoVersion() != "go1.22" {
		t.Fatalf("bad target metadata: %+v", target.Meta)
	}
	for _, p := range c.PackagesByID {
		if len(p.Files) == 0 || !slices.Equal(p.Meta.CompiledGoFiles, p.Meta.OrigGoFiles) {
			t.Fatalf("file mapping: %+v", p.Meta)
		}
		for i, f := range p.Files {
			if got := c.Fset.Position(f.Pos()).Filename; got != filepath.Join(p.Meta.Dir, p.Meta.OrigGoFiles[i]) {
				t.Fatalf("bad source position: %s", got)
			}
		}
	}
	// Check actual identifier bindings, not just matching package path strings.
	for _, tc := range []struct {
		from, to *LoadedPackage
		name     string
	}{
		{xtest, target, "Bridge"}, {target, dep, "Identity"}, {ordinary, dep, "T"},
	} {
		obj := tc.to.Pkg.Scope().Lookup(tc.name)
		found := false
		for _, file := range tc.from.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == tc.name && obj != nil && c.Info.Uses[id] == obj {
					found = true
				}
				return true
			})
		}
		if !found || !slices.Contains(tc.from.Pkg.Imports(), tc.to.Pkg) {
			t.Errorf("missing shared object %s in %s", tc.name, tc.from.Meta.ID)
		}
	}
	if len(c.Info.Instances) == 0 || len(c.Info.Selections) == 0 || len(c.Info.Types) == 0 || len(c.Info.Defs) == 0 {
		t.Fatal("incomplete shared type information")
	}
}

func TestExternalBridgeReturnsLocalType(t *testing.T) {
	req := fixture(t, map[string]string{
		"go.mod":         "module example.org/m\ngo 1.22\nrequire example.org/q v0.0.0\nreplace example.org/q => ./q\n",
		"p.go":           "package p; type T struct{}",
		"export_test.go": "package p; var Extra T",
		"p_test.go": `package p_test
import ("example.org/m"; "example.org/q")
var _ p.T = q.Make()`,
		"q/go.mod":           "module example.org/q\ngo 1.22\n",
		"q/q.go":             `package q; import "example.org/q/helper"; func Make() helper.T {return helper.T{}}`,
		"q/helper/helper.go": `package helper; import "example.org/m"; type T = p.T`,
	})
	c, err := Load(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"example.org/q", "example.org/q/helper"} {
		m := c.LinkedByPath[path]
		if m.ModuleMain || c.PackagesByID[m.ID] == nil {
			t.Fatalf("missing external source package: %+v", m)
		}
	}
	q := c.PackagesByID[c.LinkedByPath["example.org/q"].ID]
	got := q.Pkg.Scope().Lookup("Make").Type().(*types.Signature).Results().At(0).Type()
	if !types.Identical(got, c.Target.Pkg.Scope().Lookup("T").Type()) {
		t.Fatal("distinct local types")
	}
}

func TestTargetEnvironment(t *testing.T) {
	req := fixture(t, map[string]string{
		"p_linux_386.go": `//go:build enabled
 package p
 import "unsafe"
 const Width=unsafe.Sizeof(int(0))`,
	})
	req.Env = append(os.Environ(), "GOWORK=off", "GOOS=linux", "GOARCH=386", "CGO_ENABLED=0")
	req.Tags = "enabled"
	c, err := Load(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Target.Pkg.Scope().Lookup("Width").(*types.Const).Val().String(); got != "4" {
		t.Fatalf("int width = %s", got)
	}
}

func TestInvalidMetadata(t *testing.T) {
	const ordinary = `{"ImportPath":"p","Module":{"Main":true}}`
	const variant = `{"ImportPath":"p [p.test]","ForTest":"p","Module":{"Main":true}}`
	req := Request{ModuleDir: t.TempDir(), ImportPath: "p"}
	for name, input := range map[string]string{
		"missing target":       `{"ImportPath":"q"}`,
		"duplicate":            ordinary + ordinary,
		"duplicate variant":    ordinary + variant + variant,
		"other root":           ordinary + `{"ImportPath":"p [q.test]","ForTest":"q"}`,
		"missing ForTest":      ordinary + `{"ImportPath":"p [p.test]"}`,
		"wrong qualifier":      ordinary + `{"ImportPath":"p [q.test]","ForTest":"p"}`,
		"conflicting packages": ordinary + variant + `{"ImportPath":"p_test","Dir":"elsewhere"}{"ImportPath":"p_test [p.test]","ForTest":"p"}`,
		"truncated":            ordinary + "{",
	} {
		t.Run(name, func(t *testing.T) {
			if c, err := load(req, []byte(input), types.SizesFor("gc", "amd64")); err == nil || c != nil {
				t.Fatalf("accepted %s", input)
			}
		})
	}
}

func TestRejectOrdinaryImportFromXTest(t *testing.T) {
	req := fixture(t, map[string]string{"x.go": `package p_test
 import _ "p"`})
	req.ImportPath = "p"
	const input = `{"ImportPath":"p","Module":{"Main":true}}
 {"ImportPath":"p [p.test]","ForTest":"p","Module":{"Main":true}}
 {"ImportPath":"p_test [p.test]","ForTest":"p","Module":{"Main":true},"Dir":%q,"CompiledGoFiles":["x.go"]}`
	_, err := load(req, []byte(fmt.Sprintf(input, req.ModuleDir)), types.SizesFor("gc", "amd64"))
	if err == nil || !strings.Contains(err.Error(), "inconsistent import") {
		t.Fatalf("expected invalid import error, got %v", err)
	}
}

func TestGeneratedFilesAndReplacement(t *testing.T) {
	req := fixture(t, map[string]string{
		"generated":   "//line original.go:1\npackage p\nconst Generated = true\n",
		"ordinary.go": "package p\n",
		"original.go": "package p\nimport \"C\"\n",
	})
	req.ImportPath = "p"
	input := fmt.Sprintf(`{"ImportPath":"p","Module":{"Main":true},"Dir":%q,
 "GoFiles":["ordinary.go"],"CgoFiles":["original.go"],"CompiledGoFiles":["generated","ordinary.go"]}
 {"ImportPath":"p.test","Name":"library","Module":{"Path":"other","Version":"v1.0.0","Replace":{"Path":"../other","Dir":"replacement"}}}`, req.ModuleDir)
	c, err := load(req, []byte(input), types.SizesFor("gc", "amd64"))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Target.Meta
	if !m.HasNativeFiles || c.Target.Pkg.Scope().Lookup("Generated") == nil || filepath.Base(m.OrigGoFiles[0]) != "original.go" || m.OrigGoFiles[1] != "ordinary.go" {
		t.Fatalf("compiled source mapping: %+v", m)
	}
	other := c.LinkedByPath["p.test"]
	if other.ModulePath != "other" || other.ModuleVersion != "v1.0.0" || other.ModuleReplace != "../other" || other.Module.Replace.Dir != "replacement" {
		t.Fatalf("lost dependency metadata: %+v", other)
	}
}
