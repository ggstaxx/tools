package main

import (
	"context"
	"flag"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/indexfmt"
)

func runMergeCmd(args []string) error {
	fs := flag.NewFlagSet("merge", flag.ContinueOnError)
	outPath := fs.String("out", "tia-index.json.gz", "output path for merged gzipped index")
	expect := fs.String("expect-shards", "", "comma-separated shard names that must all be present")
	scope := artifactFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	w, err := scope.open(context.Background())
	if err != nil {
		return err
	}
	defer w.Close()
	inputs := fs.Args()
	if len(inputs) == 0 {
		return fmt.Errorf("merge requires at least one shard index path")
	}

	shards := make([]*Index, 0, len(inputs))
	for _, path := range inputs {
		idx, err := indexfmt.ReadIndex(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if !w.Matches(idx.Scope, idx.WorkFileRel, idx.WorkspaceModules) {
			return fmt.Errorf("shard workspace scope mismatch")
		}
		shards = append(shards, idx)
	}

	merged, err := mergeIndexes(shards)
	if err != nil {
		return err
	}
	if err := checkExpectedShards(merged.Shards, *expect); err != nil {
		return err
	}
	if err := indexfmt.WriteIndex(*outPath, merged); err != nil {
		return fmt.Errorf("write merged index: %w", err)
	}
	fmt.Printf("testimpact merge: %d shards -> %d pkgs (%d unindexed), %d cohorts, %d symbols\n",
		len(shards), len(merged.Packages), len(merged.UnindexedPackages), len(merged.Cohorts), len(merged.Symbols))
	fmt.Println(tierSummary(merged.Cohorts))
	return nil
}

// checkExpectedShards fails when a shard of the comma-separated list expect is
// missing. An empty list accepts anything.
func checkExpectedShards(got []string, expect string) error {
	var missing []string
	for name := range strings.SplitSeq(expect, ",") {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(got, name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing shard(s) %s (have %s)", strings.Join(missing, ", "), strings.Join(got, ", "))
	}
	return nil
}

// mergeIndexes combines disjoint shard indexes produced from the same commit
// and build identity, remapping local package and cohort IDs deterministically
// and unioning cross-shard symbol hits.
func mergeIndexes(inputs []*Index) (*Index, error) {
	if len(inputs) == 0 {
		return nil, fmt.Errorf("no indexes to merge")
	}
	ref := inputs[0]
	if ref == nil {
		return nil, fmt.Errorf("missing reference shard")
	}
	policy := indexfmt.ValidateOptions{CoverPkg: ref.CoverPkg, CoverMode: ref.CoverMode, MaxCohortTests: ref.MaxCohortTests}
	reuseGen := map[string]int{}
	pkgSeen := make(map[string]int)
	unindexedSet := make(map[string]struct{})
	shardNamesSet := make(map[string]struct{})

	var mergedPkgs []string
	var mergedCohorts []Cohort
	pkgAllTests := make(map[string][]string)
	symSets := make(map[string]map[int]struct{})

	var graph *indexfmt.GraphSnapshot
	missingGraph := false
	for si, in := range inputs {
		if err := indexfmt.ValidateIndex(in, policy); err != nil {
			return nil, fmt.Errorf("shard %d: %w", si, err)
		}
		switch {
		case in.BaseGraph == nil:
			missingGraph = true
		case graph == nil:
			graph = in.BaseGraph
		default:
			a, ad := hydrateGraph(graph, ref.ModulePath, ref.ModuleRel)
			b, bd := hydrateGraph(in.BaseGraph, ref.ModulePath, ref.ModuleRel)
			if !slices.Equal(graph.Binaries, in.BaseGraph.Binaries) || !reflect.DeepEqual(a.nodes, b.nodes) || !reflect.DeepEqual(ad.raw, bd.raw) {
				return nil, fmt.Errorf("shard %d base graph mismatch", si)
			}
		}
		if in.Scope != ref.Scope || in.WorkFileRel != ref.WorkFileRel || !slices.Equal(in.WorkspaceModules, ref.WorkspaceModules) {
			return nil, fmt.Errorf("shard %d workspace scope mismatch", si)
		}
		if in.ModulePath != ref.ModulePath || in.ModuleRel != ref.ModuleRel {
			return nil, fmt.Errorf("shard %d module mismatch", si)
		}
		if in.BaseCommit != ref.BaseCommit {
			return nil, fmt.Errorf("shard %d base_commit %q != %q", si, in.BaseCommit, ref.BaseCommit)
		}
		if in.BuildIdentity != ref.BuildIdentity {
			return nil, fmt.Errorf("shard %d build_identity mismatch: %s", si, ref.BuildIdentity.Diff(in.BuildIdentity))
		}
		if in.ConfigDigest != ref.ConfigDigest {
			return nil, fmt.Errorf("shard %d config_digest %q != %q", si, in.ConfigDigest, ref.ConfigDigest)
		}
		for _, sn := range in.Shards {
			if _, dup := shardNamesSet[sn]; dup {
				return nil, fmt.Errorf("duplicate shard %q", sn)
			}
			shardNamesSet[sn] = struct{}{}
		}
		for _, up := range in.UnindexedPackages {
			if _, dup := unindexedSet[up]; dup {
				return nil, fmt.Errorf("duplicate unindexed package %q across shards", up)
			}
			unindexedSet[up] = struct{}{}
		}

		pkgRemap := make(map[int]int, len(in.Packages))
		for localPkgID, pkgPath := range in.Packages {
			if _, dup := pkgSeen[pkgPath]; dup {
				return nil, fmt.Errorf("duplicate indexed package %q across shards", pkgPath)
			}
			newPkgID := len(mergedPkgs)
			pkgSeen[pkgPath] = newPkgID
			if gen, ok := in.ReuseGen[pkgPath]; ok {
				reuseGen[pkgPath] = gen
			}
			mergedPkgs = append(mergedPkgs, pkgPath)
			pkgRemap[localPkgID] = newPkgID

			tests := slices.Clone(in.PkgAllTests[strconv.Itoa(localPkgID)])
			slices.Sort(tests)
			pkgAllTests[strconv.Itoa(newPkgID)] = tests
		}

		cohortRemap := make(map[int]int, len(in.Cohorts))
		for _, c := range in.Cohorts {
			cohortRemap[c.ID] = len(mergedCohorts)
			c.ID, c.PkgID = len(mergedCohorts), pkgRemap[c.PkgID]
			mergedCohorts = append(mergedCohorts, c)
		}

		for sym, localCIDs := range in.Symbols {
			set := symSets[sym]
			if set == nil {
				set = make(map[int]struct{})
				symSets[sym] = set
			}
			for _, oldCID := range localCIDs {
				newCID, ok := cohortRemap[oldCID]
				if !ok {
					return nil, fmt.Errorf("shard %d symbol %q references unknown cohort id %d", si, sym, oldCID)
				}
				set[newCID] = struct{}{}
			}
		}
	}

	for up := range unindexedSet {
		if _, indexed := pkgSeen[up]; indexed {
			return nil, fmt.Errorf("package %q is both indexed and unindexed across shards", up)
		}
	}

	symbols := make(map[string][]int, len(symSets))
	for sym, set := range symSets {
		ids := make([]int, 0, len(set))
		for id := range set {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		symbols[sym] = ids
	}

	shardNames := make([]string, 0, len(shardNamesSet))
	for sn := range shardNamesSet {
		shardNames = append(shardNames, sn)
	}
	slices.Sort(shardNames)

	unindexed := make([]string, 0, len(unindexedSet))
	for up := range unindexedSet {
		unindexed = append(unindexed, up)
	}
	slices.Sort(unindexed)

	merged := *ref
	merged.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	merged.Shards, merged.Packages, merged.Cohorts = shardNames, mergedPkgs, mergedCohorts
	merged.Symbols, merged.PkgAllTests, merged.UnindexedPackages = symbols, pkgAllTests, unindexed
	merged.ReuseGen = reuseGen
	if missingGraph {
		merged.BaseGraph = nil
		merged.GraphSnapshotVersion = 0
	}
	if err := indexfmt.ValidateIndex(&merged, policy); err != nil {
		return nil, err
	}
	return &merged, nil
}
