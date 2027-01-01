// Package capability defines the advisory risk tiers of test cohorts.
package capability

type Tier string

const (
	TierUnknown       Tier = ""
	TierPure          Tier = "pure"
	TierTargetPure    Tier = "target_pure"
	TierSandboxed     Tier = "sandboxed"
	TierNonDet        Tier = "nondet"
	TierHostEffectful Tier = "host_effectful"
)

func (t Tier) Valid() bool { return t == TierUnknown || t.Rank() <= 5 }

// Cacheable is a necessary condition. A separate eligibility proof is required.
func (t Tier) Cacheable() bool { return t.Rank() <= 3 }

// Rank orders unknown and unrecognized tiers conservatively above all known risks.
func (t Tier) Rank() int {
	switch t {
	case TierPure:
		return 1
	case TierTargetPure:
		return 2
	case TierSandboxed:
		return 3
	case TierNonDet:
		return 4
	case TierHostEffectful:
		return 5
	default:
		return 6
	}
}

func Worst(a, b Tier) Tier {
	if !a.Valid() || !b.Valid() {
		return TierUnknown
	}
	if a.Rank() >= b.Rank() {
		return a
	}
	return b
}
