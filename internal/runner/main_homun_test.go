package runner

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestHomunSplitInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		nTests := t.Draw("n_tests", gen.IntRange(0, 120))
		longNames := t.Draw("long_names", gen.BoolP(0.25))
		filtered := t.Draw("filtered", gen.Bool())
		noSplit := t.Draw("no_split", gen.BoolP(0.3))
		hasSub := t.Draw("has_sub", gen.BoolP(0.3))
		wantMs := t.Draw("want_ms", gen.IntRange(1, 15000))
		setupMs := t.Draw("setup_ms", gen.IntRange(0, 2000))

		t.CoverBool("filtered", 20, 20, filtered)
		t.CoverBool("no_split", 10, 30, noSplit)
		t.CoverBool("long_names", 10, 30, longNames)
		t.CoverBool("has_sub", 10, 30, hasSub)

		subSuffix := ""
		if hasSub {
			subSuffix = "/sub_" + t.Draw("sub_name", gen.StringAlphaNum(1, 16))
			filtered = true
		}

		tests := make([]string, nTests)
		took := map[string]time.Duration{
			planfmt.SetupTimingKey: time.Duration(setupMs) * time.Millisecond,
		}
		for i := range nTests {
			var name string
			if longNames {
				name = fmt.Sprintf("TestLongMeta_Case[v+%d]_%s_%04d", i, strings.Repeat("X", 240), i)
			} else {
				name = fmt.Sprintf("TestCase_%04d", i)
			}
			tests[i] = name
			if t.Draw("has_timing", gen.BoolP(0.7)) {
				took[name] = time.Duration(t.Draw("dur_ms", gen.IntRange(1, 4000))) * time.Millisecond
			}
		}

		p := &pkg{ImportPath: "example.com/mod/pkg", tests: tests}
		p.restricted = true
		filter, _ := ParseRunFilter(subSuffix)
		filter.selectNames(p, tests)
		want := time.Duration(wantMs) * time.Millisecond
		var parts []part
		if noSplit {
			p.filtered = filtered
			err := p.prepareSingle(Options{Run: "user filter"})
			if filtered && len(planfmt.AnchoredRunRegexp(tests))+len(subSuffix) > planfmt.MaxRunArgBytes {
				t.Always("oversize_filter_rejected", err != nil, "no_split cannot split an oversized user filter")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			parts = p.singlePart(took, filtered)
		} else {
			parts = p.split(took, want, filtered)
		}

		if nTests == 0 {
			t.Always("zero_tests_zero_parts", len(parts) == 0, "expected 0 parts, got %d", len(parts))
			return
		}

		var gotTests []string
		for i, pt := range parts {
			if len(pt.tests) == 0 {
				t.Fatalf("part %d is empty", i)
			}
			if pt.allTests {
				t.Always("allTests_only_when_single_unfiltered", len(parts) == 1 && !filtered,
					"allTests=true with len(parts)=%d filtered=%v", len(parts), filtered)
			} else {
				re := pt.runRegexp()
				if len(pt.tests) > 1 && len(re) > planfmt.MaxRunArgBytes {
					t.Fatalf("part %d runRegexp len %d > MaxRunArgBytes (%d)", i, len(re), planfmt.MaxRunArgBytes)
				}
				if subSuffix != "" && !strings.HasSuffix(re, subSuffix) {
					t.Fatalf("part %d runRegexp %q missing subSuffix %q", i, re, subSuffix)
				}
				topRe, gotSub := splitRunFilter(re)
				if gotSub != subSuffix {
					t.Fatalf("part %d splitRunFilter(%q) sub=%q want %q", i, re, gotSub, subSuffix)
				}
				compiled, err := regexp.Compile(topRe)
				if err != nil {
					t.Fatalf("part %d invalid regexp %q: %v", i, topRe, err)
				}
				for _, tn := range pt.tests {
					if !compiled.MatchString(tn) {
						t.Fatalf("part %d regexp %q failed to match %q", i, topRe, tn)
					}
				}
			}
			gotTests = append(gotTests, pt.tests...)
		}

		if len(parts) == 1 && !filtered {
			t.Always("single_unfiltered_sets_allTests", parts[0].allTests, "expected allTests=true")
		}
		if noSplit && !filtered {
			t.Always("noSplit_unfiltered_single_part", len(parts) == 1, "noSplit unfiltered produced %d parts", len(parts))
		}

		slices.Sort(gotTests)
		wantSorted := slices.Clone(tests)
		slices.Sort(wantSorted)
		t.Always("exact_partition", slices.Equal(gotTests, wantSorted), "partition mismatch")
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunSplitRunFilterInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		topKind := t.Draw("top_kind", gen.OneOf("plain", "grouped_slash", "bracket_slash", "escaped_slash"))
		hasSub := t.Draw("has_sub", gen.Bool())
		nestedSub := t.Draw("nested_sub", gen.BoolP(0.4))

		t.CoverOneOf("top_kind", 10, topKind, "plain", "grouped_slash", "bracket_slash", "escaped_slash")
		t.CoverBool("has_sub", 25, 25, hasSub)

		stem := t.Draw("stem", gen.StringAlphaNum(1, 8))
		var wantTop string
		switch topKind {
		case "plain":
			wantTop = "Test" + stem
		case "grouped_slash":
			wantTop = "Test(" + stem + "/alt)"
		case "bracket_slash":
			wantTop = "Test[a/b]" + stem
		case "escaped_slash":
			wantTop = `Test` + stem + `\/x`
		}

		var wantSub string
		if hasSub {
			sub1 := t.Draw("sub1", gen.StringAlphaNum(1, 6))
			wantSub = "/" + sub1
			if nestedSub {
				sub2 := t.Draw("sub2", gen.StringAlphaNum(1, 6))
				wantSub += "/" + sub2
			}
		}

		expr := wantTop + wantSub
		gotTop, gotSub := splitRunFilter(expr)
		t.Always("reconstructs_expr", gotTop+gotSub == expr, "gotTop=%q gotSub=%q expr=%q", gotTop, gotSub, expr)
		t.Always("exact_split", gotTop == wantTop && gotSub == wantSub,
			"expr=%q got=(%q, %q) want=(%q, %q)", expr, gotTop, gotSub, wantTop, wantSub)
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunPartQueueLPTInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		costs := t.Draw("costs", gen.SliceOf(gen.IntRange(0, 10000), 0, 40))
		t.CoverBool("non_empty", 70, 2, len(costs) > 0)

		q := newPartQueue()
		parts := make([]part, len(costs))
		for i, c := range costs {
			parts[i] = part{cost: time.Duration(c) * time.Millisecond}
		}
		q.Push(parts...)
		q.Close()

		var popped []int
		for {
			p, ok := q.Pop(context.Background())
			if !ok {
				break
			}
			popped = append(popped, int(p.cost/time.Millisecond))
		}
		want := slices.Clone(costs)
		slices.SortFunc(want, func(a, b int) int { return b - a })
		t.Always("lpt_descending_order", slices.Equal(popped, want), "got=%v want=%v", popped, want)
	}, homun.WithChecks(150), homun.WithStrictCoverage())
}

func TestHomunMergeTimingCacheEMAInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		oldDur := time.Duration(t.Draw("old_ms", gen.IntRange(10, 5000))) * time.Millisecond
		newDur := time.Duration(t.Draw("new_ms", gen.IntRange(10, 5000))) * time.Millisecond
		prune := t.Draw("prune", gen.Bool())
		t.CoverBool("prune", 25, 25, prune)

		prev := map[string]time.Duration{
			planfmt.SetupTimingKey: 100 * time.Millisecond,
			"TestShared":           oldDur,
			"TestDeleted":          500 * time.Millisecond,
		}
		cur := map[string]timingSample{
			planfmt.SetupTimingKey: {Duration: 200 * time.Millisecond},
			"TestShared":           {Duration: newDur},
			"TestBrandNew":         {Duration: 300 * time.Millisecond},
		}
		var keep []string
		if prune {
			keep = []string{"TestShared", "TestBrandNew"}
		}

		merged := mergeTimingCache(prev, prev, cur, keep)
		next := merged["TestShared"]
		t.Always("immediate_rise", newDur <= oldDur || next == newDur, "got %v", next)
		t.Always("smooth_decay", newDur >= oldDur || (newDur <= next && next < oldDur), "got %v", next)
		cur["TestShared"] = timingSample{Duration: newDur, OnlyIfSlower: true}
		protected := mergeTimingCache(prev, prev, cur, keep)["TestShared"]
		t.Always("crash_immunity", newDur >= oldDur || protected == oldDur, "got %v", protected)
		lo, hi := min(oldDur, newDur), max(oldDur, newDur)
		t.Always("ema_within_bounds", merged["TestShared"] >= lo && merged["TestShared"] <= hi,
			"EMA %v outside [%v, %v]", merged["TestShared"], lo, hi)
		t.Always("new_test_stored", merged["TestBrandNew"] == 300*time.Millisecond, "missing TestBrandNew")
		t.Always("setup_preserved", merged[planfmt.SetupTimingKey] == 130*time.Millisecond, "setup lost")
		_, hasDeleted := merged["TestDeleted"]
		t.Always("prune_behavior_exact", hasDeleted != prune, "prune=%v hasDeleted=%v", prune, hasDeleted)
	}, homun.WithChecks(150), homun.WithStrictCoverage())
}

func splitRunFilter(expr string) (string, string) {
	top := splitRegexp(expr)[0][0]
	return top, expr[len(top):]
}
