package config

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func genSeg() homun.Gen[string] {
	return gen.StringFrom("abc012_-", 1, 5)
}

func TestHomunGlobInvariants(t *testing.T) {
	t.Parallel()

	homun.Check(t, func(t *homun.T) {
		kind := t.Draw("kind", gen.OneOf(
			"exact",
			"dir_doublestar",
			"leading_doublestar_ext",
			"middle_doublestar",
			"single_star",
			"question_mark",
			"char_class",
		))
		t.CoverOneOf("kind", 6, kind,
			"exact", "dir_doublestar", "leading_doublestar_ext",
			"middle_doublestar", "single_star", "question_mark", "char_class",
		)

		s1 := t.Draw("s1", genSeg())
		s2 := t.Draw("s2", genSeg())
		ext := t.Draw("ext", gen.OneOf("md", "go", "txt", "json"))

		switch kind {
		case "exact":
			target := s1 + "/" + s2 + "." + ext
			g, err := CompileGlob(target)
			if err != nil {
				t.Fatalf("CompileGlob(%q): %v", target, err)
			}
			t.Always("exact_self", g.Match(target), "failed to match self")
			t.Always("exact_no_prefix", !g.Match("pre/"+target), "matched prefixed path")
			t.Always("exact_no_suffix", !g.Match(target+".bak"), "matched suffixed path")

		case "dir_doublestar":
			g, err := CompileGlob(s1 + "/**")
			if err != nil {
				t.Fatalf("CompileGlob: %v", err)
			}
			t.Always("dir_matches_direct_child", g.Match(s1+"/"+s2+"."+ext), "missed direct child")
			t.Always("dir_matches_nested_child", g.Match(s1+"/"+s2+"/deep/f."+ext), "missed nested child")
			t.Always("dir_rejects_sibling_prefix", !g.Match(s1+"x/"+s2+"."+ext), "false prefix match")
			t.Always("dir_rejects_bare_dir_file", !g.Match(s1), "matched bare name without slash")

		case "leading_doublestar_ext":
			g, err := CompileGlob("**/*." + ext)
			if err != nil {
				t.Fatalf("CompileGlob: %v", err)
			}
			t.Always("lead_matches_root", g.Match(s1+"."+ext), "missed root file")
			t.Always("lead_matches_nested", g.Match(s1+"/"+s2+"/file."+ext), "missed nested file")
			t.Always("lead_rejects_other_ext", !g.Match(s1+"/"+s2+"/file."+ext+"x"), "matched wrong ext")

		case "middle_doublestar":
			g, err := CompileGlob(s1 + "/**/" + s2 + "." + ext)
			if err != nil {
				t.Fatalf("CompileGlob: %v", err)
			}
			t.Always("mid_matches_zero_dirs", g.Match(s1+"/"+s2+"."+ext), "missed zero intermediate dirs")
			t.Always("mid_matches_multi_dirs", g.Match(s1+"/x/y/"+s2+"."+ext), "missed multi intermediate dirs")
			t.Always("mid_rejects_glued", !g.Match(s1+s2+"."+ext), "matched glued segment")

		case "single_star":
			g, err := CompileGlob(s1 + "/*." + ext)
			if err != nil {
				t.Fatalf("CompileGlob: %v", err)
			}
			t.Always("star_matches_one_level", g.Match(s1+"/"+s2+"."+ext), "missed 1-level file")
			t.Always("star_rejects_nested", !g.Match(s1+"/sub/"+s2+"."+ext), "single * crossed '/'")

		case "question_mark":
			g, err := CompileGlob(s1 + "/?.go")
			if err != nil {
				t.Fatalf("CompileGlob: %v", err)
			}
			t.Always("qmark_matches_one_char", g.Match(s1+"/a.go"), "missed 1-char match")
			t.Always("qmark_rejects_slash", !g.Match(s1+"//.go"), "? matched '/'")
			t.Always("qmark_rejects_two_chars", !g.Match(s1+"/ab.go"), "? matched 2 chars")

		case "char_class":
			g, err := CompileGlob(s1 + "/[^x].go")
			if err != nil {
				t.Fatalf("CompileGlob: %v", err)
			}
			t.Always("class_matches_allowed", g.Match(s1+"/a.go"), "missed allowed char")
			t.Always("class_rejects_excluded", !g.Match(s1+"/x.go"), "matched excluded char")
			t.Always("class_rejects_slash", !g.Match(s1+"//.go"), "negated class crossed '/'")
		}
	}, homun.WithChecks(250), homun.WithStrictCoverage())
}

type singleSegGlobCase struct {
	pattern string
	target  string
}

// TestHomunSingleSegmentGlobMatchesStdPathMatch verifies differential parity
// between CompileGlob and stdlib path.Match on single-segment patterns without '**'.
func TestHomunSingleSegmentGlobMatchesStdPathMatch(t *testing.T) {
	t.Parallel()

	caseGen := homun.Custom(func(s *homun.Source) singleSegGlobCase {
		nParts := s.Draw(gen.IntRange(1, 3))
		patParts := make([]string, nParts)
		tgtParts := make([]string, nParts)
		for i := range nParts {
			pkind := s.Draw(gen.OneOf("lit", "star", "qmark", "class"))
			seg := s.Draw(genSeg())
			switch pkind {
			case "lit":
				patParts[i] = seg
			case "star":
				patParts[i] = seg[:1] + "*"
			case "qmark":
				patParts[i] = seg[:1] + "?"
			case "class":
				patParts[i] = "[a-c]*"
			}
			if s.Draw(gen.BoolP(0.6)) {
				tgtParts[i] = seg
			} else {
				tgtParts[i] = s.Draw(genSeg())
			}
		}
		return singleSegGlobCase{
			pattern: strings.Join(patParts, "/"),
			target:  strings.Join(tgtParts, "/"),
		}
	})

	homun.CheckDiff(t, homun.DiffSpec[singleSegGlobCase, bool]{
		Gen: caseGen,
		Reference: func(in singleSegGlobCase) (bool, error) {
			return path.Match(in.pattern, in.target)
		},
		Candidate: func(in singleSegGlobCase) (bool, error) {
			g, err := CompileGlob(in.pattern)
			if err != nil {
				return false, err
			}
			return g.Match(in.target), nil
		},
		Equal: func(a, b bool) bool { return a == b },
	}, homun.WithChecks(250))
}

func TestHomunPkgPatternInvariants(t *testing.T) {
	t.Parallel()

	const mod = "example.com/org/repo"

	homun.Check(t, func(t *homun.T) {
		kind := t.Draw("kind", gen.OneOf("root", "all", "sub_exact", "sub_recursive", "full_recursive"))
		t.CoverOneOf("kind", 10, kind, "root", "all", "sub_exact", "sub_recursive", "full_recursive")

		seg1 := t.Draw("seg1", genSeg())
		seg2 := t.Draw("seg2", genSeg())

		switch kind {
		case "root":
			p, err := ParsePkgPattern(".")
			if err != nil {
				t.Fatalf("ParsePkgPattern(.): %v", err)
			}
			t.Always("root_matches_mod", p.Match(mod, mod), "root failed to match mod")
			t.Always("root_rejects_child", !p.Match(mod+"/"+seg1, mod), "root matched child")

		case "all":
			spec := t.Draw("all_spec", gen.OneOf("...", "./..."))
			p, err := ParsePkgPattern(spec)
			if err != nil {
				t.Fatalf("ParsePkgPattern(%q): %v", spec, err)
			}
			t.Always("all_matches_root", p.Match(mod, mod), "all failed to match root")
			t.Always("all_matches_nested", p.Match(mod+"/"+seg1+"/"+seg2, mod), "all failed to match nested")
			t.Always("all_rejects_other_mod", !p.Match("example.com/org/repo2/"+seg1, mod), "all matched sibling module")

		case "sub_exact":
			p, err := ParsePkgPattern(seg1)
			if err != nil {
				t.Fatalf("ParsePkgPattern: %v", err)
			}
			t.Always("exact_matches_self", p.Match(mod+"/"+seg1, mod), "exact missed self")
			t.Always("exact_rejects_child", !p.Match(mod+"/"+seg1+"/"+seg2, mod), "exact matched child")

		case "sub_recursive":
			p, err := ParsePkgPattern(seg1 + "/...")
			if err != nil {
				t.Fatalf("ParsePkgPattern: %v", err)
			}
			t.Always("rec_matches_base", p.Match(mod+"/"+seg1, mod), "recursive missed base pkg")
			t.Always("rec_matches_child", p.Match(mod+"/"+seg1+"/"+seg2, mod), "recursive missed child pkg")
			t.Always("rec_rejects_prefix_collision", !p.Match(mod+"/"+seg1+"x/"+seg2, mod), "recursive false prefix match")

		case "full_recursive":
			p, err := ParsePkgPattern(mod + "/" + seg1 + "/...")
			if err != nil {
				t.Fatalf("ParsePkgPattern: %v", err)
			}
			t.Always("full_rec_matches_child", p.Match(mod+"/"+seg1+"/"+seg2, mod), "full recursive missed child")
			t.Always("full_rec_canonical", p.Canonical(mod) == mod+"/"+seg1+"/...", "unexpected canonical %q", p.Canonical(mod))
		}
	}, homun.WithChecks(200), homun.WithStrictCoverage())
}

func TestHomunConfigDigestAndDefaultsInvariants(t *testing.T) {
	t.Parallel()

	const mod = "example.com/mod"

	homun.Check(t, func(t *homun.T) {
		defaultIgnore := t.Draw("default_ignore", gen.Bool())
		defaultUncertain := t.Draw("default_uncertain", gen.Bool())
		alwaysAll := t.Draw("always_all", gen.UniqueSliceOf(genSeg(), 0, 4))
		uncertain := t.Draw("uncertain", gen.UniqueSliceOf(genSeg().Map(func(s string) string { return "^Test" + s }), 0, 4))
		ignores := t.Draw("ignores", gen.UniqueSliceOf(genSeg().Map(func(s string) string { return s + "/**" }), 0, 3))

		t.CoverBool("default_ignore", 25, 25, defaultIgnore)
		t.CoverBool("default_uncertain", 25, 25, defaultUncertain)

		buildYAML := func(aa, unc, ign []string, partSec int) string {
			var b strings.Builder
			fmt.Fprintf(&b, "version: 1\nfiles:\n  default_ignore: %t\n", defaultIgnore)
			if len(ign) > 0 {
				b.WriteString("  ignore:\n")
				for _, x := range ign {
					fmt.Fprintf(&b, "    - %q\n", x)
				}
			}
			fmt.Fprintf(&b, "tests:\n  default_uncertain: %t\n  part: %ds\n", defaultUncertain, partSec)
			if len(aa) > 0 {
				b.WriteString("  always_all:\n")
				for _, x := range aa {
					fmt.Fprintf(&b, "    - %q\n", x+"/...")
				}
			}
			if len(unc) > 0 {
				b.WriteString("  uncertain:\n")
				for _, x := range unc {
					fmt.Fprintf(&b, "    - %q\n", x)
				}
			}
			return b.String()
		}

		aaPerm := t.Draw("aa_perm", gen.Permutation(alwaysAll))
		uncPerm := t.Draw("unc_perm", gen.Permutation(uncertain))

		cfgA, err := DecodeBytes([]byte(buildYAML(alwaysAll, uncertain, ignores, 4)))
		if err != nil {
			t.Fatalf("DecodeBytes A: %v", err)
		}
		cfgB, err := DecodeBytes([]byte(buildYAML(aaPerm, uncPerm, []string{"other/**"}, 20)))
		if err != nil {
			t.Fatalf("DecodeBytes B: %v", err)
		}

		t.Always("digest_order_and_nonindex_invariant", cfgA.IndexDigest(mod) == cfgB.IndexDigest(mod),
			"digests differed: %s vs %s", cfgA.IndexDigest(mod), cfgB.IndexDigest(mod))
		t.Always("fuzz_always_uncertain", cfgA.IsUncertainTestName("FuzzAnything"), "Fuzz must always be uncertain")
		t.Always("builtin_ignore_respects_flag", cfgA.IsIgnoredFile("README.md") == defaultIgnore,
			"README.md ignore mismatch for default_ignore=%t", defaultIgnore)
		if !slices.Contains(uncertain, "Homun") {
			t.Always("builtin_uncertain_respects_flag", cfgA.IsUncertainTestName("TestHomunCheck") == defaultUncertain,
				"Homun uncertain mismatch for default_uncertain=%t", defaultUncertain)
		}
	}, homun.WithChecks(150), homun.WithStrictCoverage())
}
