package main

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func genRelPath() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		parts := s.Draw(gen.SliceOf(gen.StringFrom("abcdefghijklmnopqrstuvwxyz0123456789_-", 1, 8), 1, 4))
		return strings.Join(parts, "/") + ".go"
	})
}

func TestHomunParseNameStatusZRoundTrip(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		n := t.Draw("n", gen.IntRange(0, 12))
		var buf bytes.Buffer
		var want []FileChange
		sawRenameOrCopy := false
		sawSingle := false

		for range n {
			status := t.Draw("status", gen.OneOf("A", "M", "D", "T", "R100", "C090"))
			if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
				sawRenameOrCopy = true
				p1 := t.Draw("p1", genRelPath())
				p2 := t.Draw("p2", genRelPath())
				buf.WriteString(status)
				buf.WriteByte(0)
				buf.WriteString(p1)
				buf.WriteByte(0)
				buf.WriteString(p2)
				buf.WriteByte(0)
				want = append(want, FileChange{Status: "D", Path: p1}, FileChange{Status: "A", Path: p2})
			} else {
				sawSingle = true
				p := t.Draw("p", genRelPath())
				buf.WriteString(status)
				buf.WriteByte(0)
				buf.WriteString(p)
				buf.WriteByte(0)
				want = append(want, FileChange{Status: status, Path: p})
			}
		}
		t.CoverBool("has_rename_or_copy", 20, 10, sawRenameOrCopy)
		t.CoverBool("has_single_status", 20, 5, sawSingle)

		got, err := parseNameStatusZ(buf.Bytes())
		if err != nil {
			t.Fatalf("parseNameStatusZ failed on valid input: %v", err)
		}
		t.Always("round_trip_exact", slices.Equal(got, want), "got=%+v want=%+v", got, want)
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunClassifyGoFileChangeSoundness(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		mutation := t.Draw("mutation", gen.OneOf(
			"no_change",
			"isolated_prod_body",
			"isolated_test_body",
			"added_test",
			"removed_standalone_test",
			"removed_test_helper",
			"iota_reorder",
			"var_init_reorder",
			"embed_directive_swap",
			"example_multiline_output",
			"example_lowercase_output",
			"sig_change",
			"helper_with_test_prefix",
			"init_body_edit",
		))
		t.CoverOneOf("mutation", 2, mutation,
			"no_change", "isolated_prod_body", "isolated_test_body", "added_test",
			"removed_standalone_test", "removed_test_helper",
			"iota_reorder", "var_init_reorder", "embed_directive_swap",
			"example_multiline_output", "example_lowercase_output",
			"sig_change", "helper_with_test_prefix", "init_body_edit",
		)

		delta := t.Draw("delta", gen.IntRange(1, 999))
		extraLines := strings.Repeat("\n", t.Draw("shift", gen.IntRange(0, 4)))

		switch mutation {
		case "no_change":
			src := fmt.Sprintf("package p\n\nfunc Foo(x int) int {\n\treturn x + %d\n}\n", delta)
			res := classifyGoFileChange([]byte(src), []byte(src), "pkg/p.go")
			t.Always("no_change_isolated_empty", res.Isolated && len(res.ChangedFuncs) == 0, "got %+v", res)

		case "isolated_prod_body":
			base := fmt.Sprintf("package p\n\nfunc Foo(x int) int {\n\treturn x + %d\n}\n\nfunc Bar() int { return 1 }\n", delta)
			head := fmt.Sprintf("package p\n%s\nfunc Foo(x int) int {\n\t// comment\n\treturn x + %d\n}\n\nfunc Bar() int { return 1 }\n", extraLines, delta+1)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p.go")
			t.Always("prod_body_isolated", res.Isolated && !res.TestOnly && slices.Equal(res.ChangedFuncs, []string{"pkg/p.go::Foo"}),
				"got %+v", res)

		case "isolated_test_body":
			base := fmt.Sprintf("package p\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {\n\t_ = %d\n}\n", delta)
			head := fmt.Sprintf("package p\n\nimport \"testing\"\n%s\nfunc TestAlpha(t *testing.T) {\n\t_ = %d\n}\n", extraLines, delta+1)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p_test.go")
			t.Always("test_body_isolated", res.Isolated && res.TestOnly && slices.Equal(res.ChangedFuncs, []string{"TestAlpha"}) && len(res.AddedTests) == 0,
				"got %+v", res)

		case "added_test":
			base := "package p\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n"
			head := fmt.Sprintf("package p\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\nfunc TestAdded_%d(t *testing.T) {}\n", delta)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p_test.go")
			wantAdded := fmt.Sprintf("TestAdded_%d", delta)
			t.Always("added_test_isolated", res.Isolated && res.TestOnly && len(res.ChangedFuncs) == 0 && slices.Equal(res.AddedTests, []string{wantAdded}),
				"got %+v", res)

		case "removed_standalone_test":
			base := fmt.Sprintf("package p\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\nfunc TestRemoved_%d(t *testing.T) {}\n", delta)
			head := "package p\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n"
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p_test.go")
			wantRemoved := fmt.Sprintf("TestRemoved_%d", delta)
			t.Always("removed_standalone_test_isolated", res.Isolated && res.TestOnly && len(res.ChangedFuncs) == 0 && len(res.AddedTests) == 0 && slices.Equal(res.RemovedTests, []string{wantRemoved}),
				"got %+v", res)

		case "removed_test_helper":
			base := "package p\n\nimport \"testing\"\n\nfunc helper() {}\nfunc TestAlpha(t *testing.T) {}\n"
			head := "package p\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n"
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p_test.go")
			t.Always("removed_helper_not_isolated", !res.Isolated && res.TestOnly, "got %+v", res)

		case "iota_reorder":
			base := "package p\n\nconst (\n\tA = iota\n\tB\n\tC\n)\n"
			head := "package p\n\nconst (\n\tA = iota\n\tC\n\tB\n)\n"
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p.go")
			t.Always("iota_reorder_not_isolated", !res.Isolated, "iota reorder must not be isolated: %+v", res)

		case "var_init_reorder":
			base := fmt.Sprintf("package p\n\nvar a = %d\nvar b = %d\n", delta, delta+1)
			head := fmt.Sprintf("package p\n\nvar b = %d\nvar a = %d\n", delta+1, delta)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p.go")
			t.Always("var_reorder_not_isolated", !res.Isolated, "var reorder must not be isolated: %+v", res)

		case "embed_directive_swap":
			base := "package p\n\nimport _ \"embed\"\n\n//go:embed a.txt\nvar A string\n\n//go:embed b.txt\nvar B string\n"
			head := "package p\n\nimport _ \"embed\"\n\n//go:embed b.txt\nvar A string\n\n//go:embed a.txt\nvar B string\n"
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p.go")
			t.Always("embed_swap_not_isolated", !res.Isolated, "embed directive swap must not be isolated: %+v", res)

		case "example_multiline_output":
			base := fmt.Sprintf("package p\n\nimport \"fmt\"\n\nfunc ExampleDemo() {\n\tfmt.Println(%d)\n\t// Output:\n\t// %d\n}\n", delta, delta)
			head := fmt.Sprintf("package p\n\nimport \"fmt\"\n\nfunc ExampleDemo() {\n\tfmt.Println(%d)\n\t// Output:\n\t// %d\n}\n", delta, delta+1)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p_test.go")
			t.Always("example_multiline_not_isolated", !res.Isolated && res.TestOnly, "multiline Output change must not be isolated: %+v", res)

		case "example_lowercase_output":
			base := fmt.Sprintf("package p\n\nimport \"fmt\"\n\nfunc ExampleDemo() {\n\tfmt.Println(%d)\n\t// output: %d\n}\n", delta, delta)
			head := fmt.Sprintf("package p\n\nimport \"fmt\"\n\nfunc ExampleDemo() {\n\tfmt.Println(%d)\n\t// output: %d\n}\n", delta, delta+1)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p_test.go")
			t.Always("example_lowercase_not_isolated", !res.Isolated && res.TestOnly, "lowercase output change must not be isolated: %+v", res)

		case "sig_change":
			base := "package p\n\nfunc Foo(x int) int { return x }\n"
			head := "package p\n\nfunc Foo(x int64) int64 { return x }\n"
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p.go")
			t.Always("sig_change_not_isolated", !res.Isolated, "sig change must not be isolated: %+v", res)

		case "helper_with_test_prefix":
			base := fmt.Sprintf("package p\n\nimport \"testing\"\n\nfunc TestHelper(t *testing.T, v int) int { return v + %d }\n", delta)
			head := fmt.Sprintf("package p\n\nimport \"testing\"\n\nfunc TestHelper(t *testing.T, v int) int { return v + %d }\n", delta+1)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p_test.go")
			t.Always("test_prefix_helper_not_isolated", !res.Isolated && res.TestOnly, "helper with Test prefix must not be isolated: %+v", res)

		case "init_body_edit":
			base := fmt.Sprintf("package p\n\nfunc init() { _ = %d }\n", delta)
			head := fmt.Sprintf("package p\n\nfunc init() { _ = %d }\n", delta+1)
			res := classifyGoFileChange([]byte(base), []byte(head), "pkg/p.go")
			t.Always("init_body_not_isolated", !res.Isolated, "init body edit must not be isolated: %+v", res)
		}
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunBuildStableCohortsInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		dir := t.TempDir()
		numFiles := t.Draw("num_files", gen.IntRange(1, 3))
		maxTests := t.Draw("max_tests", gen.IntRange(1, 8))
		addDup := t.Draw("add_dup", gen.BoolP(0.4))
		addOther := t.Draw("add_other", gen.BoolP(0.4))

		t.CoverBool("add_dup", 15, 25, addDup)
		t.CoverBool("add_other", 15, 25, addOther)

		var testFiles []string
		var uniqueTests []string
		idx := 0
		for fi := range numFiles {
			fname := fmt.Sprintf("f%d_test.go", fi)
			testFiles = append(testFiles, fname)
			count := t.Draw("tests_in_file", gen.IntRange(1, 6))
			var sb strings.Builder
			sb.WriteString("package p\nimport \"testing\"\n")
			for range count {
				name := fmt.Sprintf("TestN_%02d", idx)
				idx++
				uniqueTests = append(uniqueTests, name)
				fmt.Fprintf(&sb, "func %s(t *testing.T) {}\n", name)
			}
			writeFile(t.TB(), filepath.Join(dir, fname), sb.String())
		}
		if addOther {
			uniqueTests = append(uniqueTests, "TestGeneratedOnly")
		}

		discovered := slices.Clone(uniqueTests)
		if addDup && len(uniqueTests) > 0 {
			discovered = append(discovered, uniqueTests[0])
		}
		permA := t.Draw("permA", gen.Permutation(discovered))
		permB := t.Draw("permB", gen.Permutation(discovered))

		cohortsA, err := buildStableCohorts(dir, testFiles, nil, permA, maxTests)
		if err != nil {
			t.Fatalf("buildStableCohorts A: %v", err)
		}
		cohortsB, err := buildStableCohorts(dir, testFiles, nil, permB, maxTests)
		if err != nil {
			t.Fatalf("buildStableCohorts B: %v", err)
		}

		t.Always("deterministic_across_permutations", slices.EqualFunc(cohortsA, cohortsB, func(a, b CohortSpec) bool {
			return a.Name == b.Name && slices.Equal(a.Tests, b.Tests)
		}), "cohort mismatch across permutations")

		var collected []string
		for _, c := range cohortsA {
			if len(c.Tests) == 0 || len(c.Tests) > maxTests {
				t.Fatalf("cohort %s has invalid size %d (max %d)", c.Name, len(c.Tests), maxTests)
			}
			if len(planfmt.AnchoredRunRegexp(c.Tests)) > planfmt.MaxRunArgBytes {
				t.Fatalf("cohort %s exceeds MaxRunArgBytes", c.Name)
			}
			collected = append(collected, c.Tests...)
		}
		slices.Sort(collected)
		want := slices.Clone(uniqueTests)
		slices.Sort(want)
		t.Always("exact_deduped_coverage", slices.Equal(collected, want), "got=%v want=%v", collected, want)
	}, homun.WithChecks(120), homun.WithStrictCoverage())
}

func TestHomunMergeIndexesInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		numShards := t.Draw("num_shards", gen.IntRange(1, 4))
		t.CoverBool("multi_shard", 40, 10, numShards > 1)

		ident := BuildIdentity{GoVersion: "go1.27.5", GOOS: "linux", GOARCH: "amd64", CGOEnabled: "0", GoWorkDigest: "off"}
		sharedSyms := []string{"shared/a.go::FnA", "shared/b.go::FnB", "shared/c.go::FnC"}

		shards := make([]*Index, numShards)
		for si := range numShards {
			nPkgs := t.Draw("n_pkgs", gen.IntRange(1, 3))
			pkgs := make([]string, nPkgs)
			pkgAll := make(map[string][]string, nPkgs)
			var cohorts []Cohort
			syms := make(map[string][]int)

			for pi := range nPkgs {
				pkgName := fmt.Sprintf("example.com/mod/s%d_p%d", si, pi)
				pkgs[pi] = pkgName
				cid := len(cohorts)
				tname := fmt.Sprintf("TestS%dP%d", si, pi)
				pkgAll[strconv.Itoa(pi)] = []string{tname}
				cohorts = append(cohorts, Cohort{
					ID:    cid,
					PkgID: pi,
					Name:  "a_test.go",
					Tests: []string{tname},
				})
				for _, sym := range sharedSyms {
					if t.Draw("hit", gen.BoolP(0.5)) {
						syms[sym] = append(syms[sym], cid)
					}
				}
			}

			shards[si] = &Index{
				Scope: "single", SchemaVersion: indexfmt.SchemaVersion,
				ModulePath:             "mod",
				SymbolKeyVersion:       indexfmt.CurrentSymbolKeyVersion,
				AnalysisVersion:        indexfmt.CurrentAnalysisVersion,
				CapabilityRulesVersion: indexfmt.CurrentCapabilityRulesVersion,
				CoverPkg:               "./...",
				CoverMode:              "count",
				MaxCohortTests:         10,
				BuildIdentity:          ident,
				BaseCommit:             "deadbeef",
				Shards:                 []string{fmt.Sprintf("shard-%d", si)},
				Packages:               pkgs,
				Cohorts:                cohorts,
				Symbols:                syms,
				PkgAllTests:            pkgAll,
				UnindexedPackages:      []string{fmt.Sprintf("example.com/mod/e2e%d", si)},
			}
		}

		mergedA, err := mergeIndexes(shards)
		if err != nil {
			t.Fatalf("mergeIndexes A: %v", err)
		}
		perm := t.Draw("perm", gen.Permutation(shards))
		mergedB, err := mergeIndexes(perm)
		if err != nil {
			t.Fatalf("mergeIndexes B: %v", err)
		}

		t.Always("order_invariant_unindexed", len(mergedA.UnindexedPackages) == numShards && slices.Equal(mergedA.UnindexedPackages, mergedB.UnindexedPackages), "A=%v B=%v", mergedA.UnindexedPackages, mergedB.UnindexedPackages)

		// Semantic symbol -> set of "pkg::cohortName" must be invariant to shard order.
		resolveSymMap := func(idx *Index) map[string][]string {
			out := make(map[string][]string, len(idx.Symbols))
			for sym, cids := range idx.Symbols {
				var labels []string
				for _, cid := range cids {
					c := idx.Cohorts[cid]
					labels = append(labels, idx.Packages[c.PkgID]+"::"+c.Name)
				}
				slices.Sort(labels)
				out[sym] = labels
			}
			return out
		}
		mapA := resolveSymMap(mergedA)
		mapB := resolveSymMap(mergedB)
		t.Always("order_invariant_symbol_mapping", maps.EqualFunc(mapA, mapB, slices.Equal[[]string]),
			"A=%v B=%v", mapA, mapB)

		// Duplicate package across shards must fail.
		if _, err := mergeIndexes([]*Index{shards[0], shards[0]}); err == nil {
			t.Fatalf("expected duplicate package error")
		}
	}, homun.WithChecks(150), homun.WithStrictCoverage())
}

type graphCase struct {
	nodes []pkgGraphNode
	seeds []string
}

func (g graphCase) Clone() graphCase {
	nodes := make([]pkgGraphNode, len(g.nodes))
	for i, n := range g.nodes {
		nodes[i] = pkgGraphNode{
			ImportPath:   n.ImportPath,
			Imports:      slices.Clone(n.Imports),
			TestImports:  slices.Clone(n.TestImports),
			XTestImports: slices.Clone(n.XTestImports),
		}
	}
	return graphCase{nodes: nodes, seeds: slices.Clone(g.seeds)}
}

func referenceReverseClosure(in graphCase) []string {
	reach := make(map[string]struct{}, len(in.seeds))
	for _, s := range in.seeds {
		if s != "" {
			reach[s] = struct{}{}
		}
	}
	for {
		changed := false
		for _, n := range in.nodes {
			if _, ok := reach[n.ImportPath]; ok {
				continue
			}
			allDeps := slices.Concat(n.Imports, n.TestImports, n.XTestImports)
			for _, dep := range allDeps {
				if _, ok := reach[dep]; ok {
					reach[n.ImportPath] = struct{}{}
					changed = true
					break
				}
			}
		}
		if !changed {
			break
		}
	}
	out := make([]string, 0, len(reach))
	for k := range reach {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestHomunPkgGraphReverseClosureDiff(t *testing.T) {
	t.Parallel()

	graphGen := homun.Custom(func(s *homun.Source) graphCase {
		n := s.Draw(gen.IntRange(1, 8))
		names := make([]string, n)
		for i := range n {
			names[i] = fmt.Sprintf("example.com/m/p%d", i)
		}
		nodes := make([]pkgGraphNode, n)
		for i := range n {
			node := pkgGraphNode{ImportPath: names[i]}
			for j := range n {
				if i == j {
					continue
				}
				if s.Draw(gen.BoolP(0.25)) {
					node.Imports = append(node.Imports, names[j])
				}
				if s.Draw(gen.BoolP(0.15)) {
					node.TestImports = append(node.TestImports, names[j])
				}
				if s.Draw(gen.BoolP(0.15)) {
					node.XTestImports = append(node.XTestImports, names[j])
				}
			}
			nodes[i] = node
		}
		seeds := s.Draw(gen.Subsequence(names, 0, n))
		return graphCase{nodes: nodes, seeds: seeds}
	})

	homun.CheckDiff(t, homun.DiffSpec[graphCase, []string]{
		Gen: graphGen,
		Reference: func(in graphCase) ([]string, error) {
			return referenceReverseClosure(in), nil
		},
		Candidate: func(in graphCase) ([]string, error) {
			g := buildPkgGraph("example.com/m", in.nodes)
			return g.transitiveReverseClosure(in.seeds), nil
		},
		Equal: slices.Equal[[]string],
	}, homun.WithChecks(250))
}

func TestHomunEvaluateShadowInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		planMode := t.Draw("plan_mode", gen.OneOf("full", "shadow", "impact"))
		pkgMode := t.Draw("pkg_mode", gen.OneOf("all", "select", "build_only"))
		t.CoverOneOf("plan_mode", 15, planMode, "full", "shadow", "impact")
		t.CoverOneOf("pkg_mode", 15, pkgMode, "all", "select", "build_only")

		plan := &planfmt.Plan{
			SchemaVersion: planfmt.SchemaVersion,
			Mode:          planMode,
			Packages: map[string]planfmt.PackagePlan{
				"mod/p": {Mode: pkgMode, Tests: []string{"TestHit"}},
			},
		}

		nEvs := t.Draw("n_evs", gen.IntRange(1, 10))
		events := make([]planfmt.TestEvent, 0, nEvs)
		for range nEvs {
			kind := t.Draw("kind", gen.OneOf("pass", "skip", "fail_hit", "fail_hit_sub", "fail_miss", "build_fail", "panic", "timeout", "no_event"))
			switch kind {
			case "pass":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Test: "TestHit", Parent: "TestHit", Status: "pass"})
			case "skip":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Test: "TestHit", Parent: "TestHit", Status: "skip"})
			case "fail_hit":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Test: "TestHit", Parent: "TestHit", Status: "fail"})
			case "fail_hit_sub":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Test: "TestHit/sub", Parent: "TestHit", Status: "fail"})
			case "fail_miss":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Test: "TestMiss", Parent: "TestMiss", Status: "fail"})
			case "build_fail":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Status: "build_fail"})
			case "panic":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Status: "panic"})
			case "timeout":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Status: "timeout"})
			case "no_event":
				events = append(events, planfmt.TestEvent{Package: "mod/p", Status: "no_event"})
			}
		}

		rep := evaluateShadow(plan, events)
		t.Always("totals_consistent", rep.TotalFailures == rep.CaughtFailures+len(rep.MissedFailures),
			"inconsistent report: %+v", rep)
		if planMode == "full" || pkgMode == "all" {
			t.Always("full_or_all_never_misses", len(rep.MissedFailures) == 0,
				"full/all plan missed failures: %+v", rep.MissedFailures)
		}
		for _, missed := range rep.MissedFailures {
			t.Always("build_fail_never_missed", missed.Status != "build_fail",
				"build_fail should always be caught by compile barrier: %+v", missed)
			t.Always("subtest_fail_deduped", !(missed.Status == "fail" && missed.Test != missed.Parent),
				"subtest fail should be deduped: %+v", missed)
		}

		// Shadow summary markdown must always reflect pass/miss verdict cleanly.
		md := formatShadowSummaryMarkdown(plan, rep)
		if len(rep.MissedFailures) == 0 {
			t.Always("shadow_md_pass", strings.Contains(md, "PASS (0 misses)"), "unexpected md: %s", md)
		} else {
			t.Always("shadow_md_miss", strings.Contains(md, "MISS ("), "unexpected md: %s", md)
		}
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunSpotSampling(t *testing.T) {
	t.Parallel()
	homun.Check(t, func(t *homun.T) {
		seed := t.Draw("seed", gen.StringFrom("abcdef0123456789", 1, 24))
		p1 := t.Draw("low", gen.IntRange(0, 100))
		p2 := t.Draw("high", gen.IntRange(p1, 100))
		mode := t.Draw("mode", gen.OneOf("build_only", "select", "all"))
		t.CoverOneOf("mode", 15, mode, "build_only", "select", "all")
		names := []string{"TestA", "TestB", "TestC", "TestD"}
		lookup := &indexLookup{idx: &Index{AnalysisVersion: indexfmt.CurrentAnalysisVersion}, tests: map[string][]string{"p": names}, cohorts: map[string][]Cohort{"p": {
			{Tests: names[:1], Tier: capability.TierPure}, {Tests: names[1:2], Tier: capability.TierNonDet}, {Tests: names[2:3], Tier: capability.TierHostEffectful}, {Tests: names[3:], Tier: capability.TierUnknown},
		}}}
		pp := planfmt.PackagePlan{Mode: mode}
		want := names
		switch mode {
		case "select":
			pp.Tests = names[:1]
			want = names[1:]
		case "all":
			want = nil
		}
		sample := func(n int) []string {
			plan := &planfmt.Plan{Mode: "spot", Packages: map[string]planfmt.PackagePlan{"p": pp}}
			sampleSpot(plan, lookup, &selection{}, n, seed)
			return plan.Packages["p"].SpotTests
		}
		low, high := sample(p1), sample(p2)
		t.Always("zero", len(sample(0)) == 0, "nonempty zero")
		t.Always("all eligible", slices.Equal(sample(100), want), "want %v", want)
		t.Always("deterministic", slices.Equal(low, sample(p1)), "changed sample")
		for _, name := range low {
			t.Always("monotone", slices.Contains(high, name), "lost %s", name)
		}
		for _, name := range high {
			t.Always("eligible", mode != "all" && !slices.Contains(pp.Tests, name) && slices.Contains(names, name), "ineligible %s", name)
		}
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}
