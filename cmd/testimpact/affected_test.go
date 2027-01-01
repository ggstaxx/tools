package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/indexfmt"
)

func TestAffected(t *testing.T) {
	idx := &Index{ModulePath: "ex.test/m", BaseCommit: "abc", Packages: []string{"ex.test/m/use"}, Symbols: map[string][]int{"lib/lib.go::T.F": {0}, "other.go::G": {0}}, Cohorts: []Cohort{{Name: "use_test.go", Tests: []string{"TestF"}, Uncertain: true}}, UnindexedPackages: []string{"ex.test/m/ignored"}}
	graph := &depGraph{rev: map[string]map[string]struct{}{"ex.test/m/lib": {"ex.test/m/use": {}}}}
	for _, q := range []string{"lib/lib.go::T.F", "./lib/lib.go", "./lib", "ex.test/m/lib", "T.F"} {
		r := queryAffected(idx, graph, []string{q}, "")
		if len(r.Symbols) != 1 || len(r.Symbols["lib/lib.go::T.F"]) != 1 || len(r.Reverse) != 1 || len(r.Uncertain) != 1 || len(r.Unindexed) != 1 {
			t.Fatalf("%s: %+v", q, r)
		}
		for _, asJSON := range []bool{false, true} {
			var b bytes.Buffer
			if err := r.write(&b, asJSON); err != nil || asJSON && !json.Valid(b.Bytes()) || !strings.Contains(b.String(), "not a complete safe test set") || !strings.Contains(b.String(), "TestF") {
				t.Fatalf("%v: %s", err, b.String())
			}
		}
	}
	if r := queryAffected(idx, graph, []string{"lib/lib.go::T"}, ""); len(r.Symbols) != 0 {
		t.Fatal("inexact symbol")
	}
	if r := queryAffected(idx, graph, []string{"T.F"}, "ignored"); len(r.Symbols)+len(r.Uncertain) != 0 || len(r.Unindexed) != 1 {
		t.Fatalf("filter: %+v", r)
	}
}

func TestAffectedBuildMismatch(t *testing.T) {
	r := newDemoRepo(t, map[string]string{
		"go.mod":     "module ex.test/m\n\ngo 1.25\n",
		"lib/lib.go": demoLib, "use/f_test.go": demoUse,
	})
	idx, err := indexfmt.ReadIndex(r.index)
	if err != nil {
		t.Fatal(err)
	}
	const sym = "lib/lib.go::F"
	query := func() affectedReport { return localAffected(context.Background(), idx, r.index, []string{sym}, "") }
	if got := query(); got.Warning != "" || len(got.Reverse) != 1 {
		t.Fatalf("matching checkout: %+v", got)
	}
	if idx.BuildIdentity.GOOS == "linux" {
		idx.BuildIdentity.GOOS = "darwin"
	} else {
		idx.BuildIdentity.GOOS = "linux"
	}
	if got := query(); !strings.Contains(got.Warning, "build identity mismatch") || len(got.Reverse) != 0 || len(got.Symbols[sym]) != 1 || got.Symbols[sym][0].Tests[0] != "TestF" {
		t.Fatalf("different GOOS: %+v", got)
	}
}
