package capability

import (
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"testing"
)

func TestTierLattice(t *testing.T) {
	tiers := []Tier{TierPure, TierTargetPure, TierSandboxed, TierNonDet, TierHostEffectful, TierUnknown}
	for i, a := range tiers {
		if !a.Valid() || a.Rank() != i+1 || a.Cacheable() != (i < 3) {
			t.Fatalf("invalid boundary for %q", a)
		}
	}
	if bad := Tier("future"); bad.Valid() || bad.Cacheable() || Worst(bad, TierPure) != TierUnknown {
		t.Fatal("invalid tier accepted")
	}
	homun.Check(t, func(t *homun.T) {
		g := gen.OneOf(tiers...)
		a, b, c := t.Draw("a", g), t.Draw("b", g), t.Draw("c", g)
		if Worst(a, a) != a || Worst(a, b) != Worst(b, a) || Worst(a, TierUnknown) != TierUnknown || Worst(Worst(a, b), c) != Worst(a, Worst(b, c)) || Worst(a, b).Rank() != max(a.Rank(), b.Rank()) || Worst(a, b).Cacheable() != (a.Cacheable() && b.Cacheable()) {
			t.Fatalf("join failed for %q %q %q", a, b, c)
		}
	})
}
