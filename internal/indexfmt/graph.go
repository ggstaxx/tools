package indexfmt

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

const CurrentGraphSnapshotVersion = 1

// GraphSnapshot interns exact go list IDs and module identities in sorted tables.
// References are one-based. Zero denotes an absent optional field.
type GraphSnapshot struct {
	Digest   string        `json:"digest,omitempty"`   // SHA-256 over canonical payload (excluding Digest)
	Paths    []string      `json:"paths"`              // sorted unique 1-indexed package/ID strings
	Modules  []string      `json:"modules"`            // sorted unique 1-indexed module identity strings
	Binaries []string      `json:"binaries,omitempty"` // sorted normalized deps.binaries roots present at BASE
	PkgNodes []PkgNodeSnap `json:"pkg_nodes"`          // sorted by ImportPath ID
	DepNodes []DepNodeSnap `json:"dep_nodes"`          // sorted by ID; raw records BEFORE mergeList mutation
}

type PkgNodeSnap struct {
	ImportPath      int      `json:"p"` // 1-based index into Paths
	RelDir          string   `json:"d"` // repo-relative slash path ("." for root)
	TestGoFiles     []string `json:"tf,omitempty"`
	XTestGoFiles    []string `json:"xtf,omitempty"`
	Imports         []int    `json:"i,omitempty"` // 1-based indices into Paths
	TestImports     []int    `json:"ti,omitempty"`
	XTestImports    []int    `json:"xti,omitempty"`
	EmbedFiles      []string `json:"e,omitempty"`
	TestEmbedFiles  []string `json:"te,omitempty"`
	XTestEmbedFiles []string `json:"xte,omitempty"`
}

type DepNodeSnap struct {
	EmbedFiles []string `json:"e,omitempty"`
	ID         int      `json:"id"` // 1-based exact go list ImportPath ID
	Name       string   `json:"n,omitempty"`
	ForTest    int      `json:"ft,omitempty"` // 0 = absent; 1..len(Paths) = index into Paths
	Module     int      `json:"m,omitempty"`  // 0 = std/nil; 1..len(Modules) = index into Modules
	RelDir     string   `json:"d,omitempty"`  // repo-relative slash path if inside checkout (incl. vendor/); "" if outside
	Standard   bool     `json:"s,omitempty"`
	Imports    []int    `json:"i,omitempty"` // 1-based exact raw go list Forward import IDs (pre-mergeList)
}

// ComputeDigest excludes Digest itself. The wire representation has no maps.
func (g GraphSnapshot) ComputeDigest() string {
	g.Digest = ""
	data, _ := json.Marshal(g)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func relative(s string) bool {
	return len(s) <= 4096 && fs.ValidPath(s) && !strings.ContainsAny(s, "\\:\x00")
}

// An external source must resolve to a version, including after replacement.
var versionedModule = regexp.MustCompile(`^[^@ \t\\:]+@v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?( h1:\S+){0,2}$`)

func immutableModule(id string) bool {
	original, replacement, ok := strings.Cut(id, " => ")
	return versionedModule.MatchString(original) && (!ok || versionedModule.MatchString(replacement) && !strings.HasPrefix(replacement, ".") && !strings.HasPrefix(replacement, "/"))
}

func validateGraph(idx *Index) error {
	g := idx.BaseGraph
	if g == nil && idx.GraphSnapshotVersion == 0 {
		return nil
	}
	if g == nil || idx.GraphSnapshotVersion != CurrentGraphSnapshotVersion {
		return fmt.Errorf("unsupported or mismatched version %d", idx.GraphSnapshotVersion)
	}
	const maxNodes = 1 << 20
	for _, table := range [][]string{g.Paths, g.Modules, g.Binaries} {
		if len(table) > maxNodes {
			return fmt.Errorf("oversized table")
		}
		for i, s := range table {
			if strings.TrimSpace(s) == "" || len(s) > 8192 || strings.ContainsRune(s, 0) || i > 0 && s <= table[i-1] {
				return fmt.Errorf("invalid or unsorted table entry %d", i)
			}
		}
	}
	if len(g.Paths) == 0 || len(g.Modules) == 0 || len(g.PkgNodes) == 0 || len(g.DepNodes) == 0 || len(g.PkgNodes) > len(g.Paths) || len(g.DepNodes) > len(g.Paths) {
		return fmt.Errorf("invalid table sizes")
	}
	for _, p := range g.Paths {
		if !relative(p) || p == "." {
			return fmt.Errorf("invalid path %q", p)
		}
	}
	valid := func(id int) bool { return id > 0 && id <= len(g.Paths) }
	deps := make([]*DepNodeSnap, len(g.Paths)+1)
	last := 0
	for i := range g.DepNodes {
		n := &g.DepNodes[i]
		if n.ID <= last || !valid(n.ID) || n.Module < 0 || n.Module > len(g.Modules) || n.RelDir != "" && !relative(n.RelDir) || len(n.Name) > 4096 {
			return fmt.Errorf("invalid dependency node %d", n.ID)
		}
		if !n.Standard && n.RelDir == "" && (n.Module == 0 || !immutableModule(g.Modules[n.Module-1])) {
			return fmt.Errorf("missing checkout directory for dependency %d", n.ID)
		}
		deps[n.ID] = n
		last = n.ID
	}
	budget := 16 << 20
	for _, n := range g.DepNodes {
		if n.ForTest != 0 && (!valid(n.ForTest) || deps[n.ForTest] == nil || deps[n.ForTest].ForTest != 0) {
			return fmt.Errorf("missing test owner %d", n.ForTest)
		}
		budget -= len(n.EmbedFiles)
		for _, file := range n.EmbedFiles {
			if n.RelDir == "" || !relative(file) || file == "." {
				return fmt.Errorf("invalid embedded dependency file %q", file)
			}
		}
		budget -= len(n.Imports)
		if budget < 0 {
			return fmt.Errorf("too many graph edges")
		}
		for _, id := range n.Imports {
			if !valid(id) || deps[id] == nil && g.Paths[id-1] != "C" && g.Paths[id-1] != "unsafe" {
				return fmt.Errorf("unresolved dependency %d", id)
			}
		}
	}
	pkgs := map[string]bool{}
	last = 0
	for _, n := range g.PkgNodes {
		if n.ImportPath <= last || !valid(n.ImportPath) || deps[n.ImportPath] == nil || deps[n.ImportPath].ForTest != 0 || !relative(n.RelDir) || n.RelDir != deps[n.ImportPath].RelDir {
			return fmt.Errorf("invalid package node %d", n.ImportPath)
		}
		last = n.ImportPath
		pkgs[g.Paths[last-1]] = true
		for _, ids := range [][]int{n.Imports, n.TestImports, n.XTestImports} {
			budget -= len(ids)
			if budget < 0 {
				return fmt.Errorf("too many graph edges")
			}
			for _, id := range ids {
				if !valid(id) {
					return fmt.Errorf("invalid package import %d", id)
				}
			}
		}
		for _, files := range [][]string{n.TestGoFiles, n.XTestGoFiles, n.EmbedFiles, n.TestEmbedFiles, n.XTestEmbedFiles} {
			budget -= len(files)
			if budget < 0 {
				return fmt.Errorf("too many graph files")
			}
			for _, f := range files {
				if !relative(f) || f == "." {
					return fmt.Errorf("invalid file %q", f)
				}
			}
		}
	}
	for _, list := range [][]string{idx.Packages, idx.UnindexedPackages, g.Binaries} {
		for _, pkg := range list {
			if !pkgs[pkg] {
				return fmt.Errorf("missing package %q", pkg)
			}
		}
	}
	if len(g.Digest) != 64 || g.ComputeDigest() != g.Digest {
		return fmt.Errorf("digest mismatch")
	}
	return nil
}
