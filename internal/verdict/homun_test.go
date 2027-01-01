package verdict

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestHomunKeyAndSpot(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		seed := t.Draw("seed", gen.StringFrom("abc:012", 0, 30))
		r := example(seed)
		tr := r.Trace()
		tr.Tests = []string{"TestA" + seed, "TestB"}
		tr.CoveredSymbols = []string{"a.go::A", "b.go::B" + seed}
		key := ComputeVerdictKey(tr, r.BinaryDigest)
		slices.Reverse(tr.Tests)
		slices.Reverse(tr.CoveredSymbols)
		if key != ComputeVerdictKey(tr, r.BinaryDigest) {
			t.Fatal("key depends on permutation")
		}
		tr.ExecFlags.Race = true
		if key == ComputeVerdictKey(tr, r.BinaryDigest) {
			t.Fatal("lane collision")
		}
		selected := false
		for p := 0; p <= 100; p++ {
			next := IsVerdictSpotSelected(seed, key, p)
			if selected && !next || p == 0 && next || p == 100 && !next {
				t.Fatal("non-monotone sampling")
			}
			selected = next
		}
	}, homun.WithChecks(150))
}

func TestHomunEnvelope(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		path := filepath.Join(t.TempDir(), "bundle")
		r := example("a")
		rows := []PassRow{r}
		digest, err := envelope(rows)
		must(t.TB(), err)
		// Duration is outside the verdict key and protected only by the envelope.
		rows[0].DurationMs = float64(t.Draw("duration", gen.IntRange(1, 100000)))
		data, err := json.Marshal(PortableBundle{SchemaVersion, FormatVersion, KeyDomain, rows, digest})
		must(t.TB(), err)
		must(t.TB(), os.WriteFile(path, gzipBytes(t.TB(), data), 0600))
		if _, err := LoadPortable(path); err == nil {
			t.Fatal("accepted corrupt envelope")
		}
	}, homun.WithChecks(40))
}

func TestHomunTombstone(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		ctx := t.Context()
		s := Store{t.TempDir(), ModeReadWrite}
		r := example("a")
		bundle := &PortableBundle{Rows: []PassRow{r}}
		revoked, local := false, false
		for i := range 10 {
			op := t.Draw(fmt.Sprint(i), gen.OneOf("write", "revoke", "prune", "read"))
			switch op {
			case "write":
				err := s.WritePass(ctx, r)
				if revoked {
					if !errors.Is(err, ErrRevoked) {
						t.Fatal("revoked write", err)
					}
				} else {
					must(t.TB(), err)
					local = true
				}
			case "revoke":
				must(t.TB(), s.Revoke(ctx, r.Key, "failure"))
				revoked, local = true, false
			case "prune":
				s.prune(ctx, 0)
				local = false
			}
			row, blocked, err := s.Lookup(ctx, r.Key, r.BinaryDigest)
			must(t.TB(), err)
			if (row != nil) != local || blocked != revoked {
				t.Fatal("local state diverged")
			}
			result, err := Probe(ctx, &s, bundle, CheckTrust, 0, "", r.Trace(), r.BinaryDigest)
			must(t.TB(), err)
			if result.Skip == revoked || result.Revoked != revoked {
				t.Fatal("portable state diverged")
			}
		}
	}, homun.WithChecks(40))
}
