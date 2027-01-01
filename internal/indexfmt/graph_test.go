package indexfmt

import (
	"encoding/json"
	"reflect"
	"testing"
)

func graphFixture() *GraphSnapshot {
	g := &GraphSnapshot{
		Paths:   []string{"C", "m/pkg", "m/pkg [m/pkg.test]", "unsafe"},
		Modules: []string{"main:m"}, Binaries: []string{"m/pkg"},
		PkgNodes: []PkgNodeSnap{{ImportPath: 2, RelDir: "pkg", TestGoFiles: []string{"x_test.go"}, TestEmbedFiles: []string{"data/a.txt"}}},
		DepNodes: []DepNodeSnap{{ID: 2, RelDir: "pkg", Module: 1, Imports: []int{1, 4}}, {ID: 3, RelDir: "pkg", Module: 1, ForTest: 2, Imports: []int{2}}},
	}
	g.Digest = g.ComputeDigest()
	return g
}

var graphCorruptions = []func(*GraphSnapshot){
	func(g *GraphSnapshot) { g.DepNodes[1].RelDir = "" },
	func(g *GraphSnapshot) { g.DepNodes[1].RelDir = ""; g.Modules[0] = "ex.test/lib@v1.0.0 => ./lib" },
	func(g *GraphSnapshot) { g.PkgNodes[0].RelDir = "wrong" },
	func(g *GraphSnapshot) { g.Paths[0] = g.Paths[1] },
	func(g *GraphSnapshot) { g.Modules = nil },
	func(g *GraphSnapshot) { g.Binaries = []string{"missing"} },
	func(g *GraphSnapshot) { g.PkgNodes[0].RelDir = "/abs" },
	func(g *GraphSnapshot) { g.PkgNodes[0].TestEmbedFiles = []string{"a/../b"} },
	func(g *GraphSnapshot) { g.PkgNodes[0].XTestImports = []int{0} },
	func(g *GraphSnapshot) { g.DepNodes[1].ForTest = 1 },
	func(g *GraphSnapshot) { g.DepNodes[1].ForTest = 3 },
	func(g *GraphSnapshot) { g.DepNodes[1].ID = 2 },
	func(g *GraphSnapshot) { g.DepNodes[1].Imports = []int{-1} },
	func(g *GraphSnapshot) { g.DepNodes[1].Module = 2 },
	func(g *GraphSnapshot) { g.DepNodes[0].RelDir = "C:\\abs" },
	func(g *GraphSnapshot) { g.Paths[3] = "unresolved" },
	func(g *GraphSnapshot) { g.PkgNodes = append(g.PkgNodes, g.PkgNodes[0]) },
}

func TestGraphSnapshot(t *testing.T) {
	idx := validIndex()
	idx.GraphSnapshotVersion = CurrentGraphSnapshotVersion
	check := func(valid bool) {
		t.Helper()
		if err := ValidateIndex(idx, ValidateOptions{}); (err == nil) != valid {
			t.Fatalf("want valid=%v, got %v", valid, err)
		}
	}
	check(false)
	idx.BaseGraph = graphFixture()
	check(true)
	for _, version := range []int{0, 2, -1} {
		idx.GraphSnapshotVersion = version
		check(false)
	}
	idx.GraphSnapshotVersion = 1
	idx.Scope = "workspace"
	check(false)
	idx.Scope = "single"
	idx.UnindexedPackages = []string{"missing"}
	check(false)
	idx.UnindexedPackages = nil
	idx.BaseGraph.Digest = "bad"
	check(false)
	for _, corrupt := range graphCorruptions {
		idx.BaseGraph = graphFixture()
		corrupt(idx.BaseGraph)
		idx.BaseGraph.Digest = idx.BaseGraph.ComputeDigest()
		check(false)
	}
}

func FuzzGraphSnapshotDecode(f *testing.F) {
	seed := func(g *GraphSnapshot) {
		data, err := json.Marshal(g)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	g := graphFixture()
	seed(g)
	g.Digest = "bad"
	seed(g)
	for _, corrupt := range graphCorruptions {
		g := graphFixture()
		corrupt(g)
		g.Digest = g.ComputeDigest()
		seed(g)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 1<<20 {
			return
		}
		var g GraphSnapshot
		if json.Unmarshal(b, &g) != nil {
			return
		}
		idx := validIndex()
		idx.BaseGraph = &g
		idx.GraphSnapshotVersion = CurrentGraphSnapshotVersion
		if ValidateIndex(idx, ValidateOptions{}) != nil {
			g.Digest = g.ComputeDigest()
			if ValidateIndex(idx, ValidateOptions{}) != nil {
				return
			}
		}
		data, err := json.Marshal(&g)
		if err != nil {
			t.Fatal(err)
		}
		var decoded GraphSnapshot
		if err = json.Unmarshal(data, &decoded); err != nil || decoded.ComputeDigest() != g.Digest {
			t.Fatal("unstable graph digest", err)
		}
		idx.BaseGraph = &decoded
		if err = ValidateIndex(idx, ValidateOptions{}); err != nil {
			t.Fatal(err)
		}
		again, _ := json.Marshal(&decoded)
		if !reflect.DeepEqual(again, data) {
			t.Fatal("unstable graph encoding")
		}
	})
}
