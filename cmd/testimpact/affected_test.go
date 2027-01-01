package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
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
