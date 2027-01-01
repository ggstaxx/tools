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

// Worst joins valid tiers by maximum rank. Unknown is absorbing, and invalid
// inputs normalize to Unknown. The join is associative, commutative and
// idempotent over valid tiers.
func Worst(a, b Tier) Tier {
	if !a.Valid() || !b.Valid() {
		return TierUnknown
	}
	if a.Rank() >= b.Rank() {
		return a
	}
	return b
}

// CurrentRulesVersion changes whenever the eligibility rules change.
const CurrentRulesVersion = 1

// PackageInput identifies one test binary. ModuleDir anchors coverage
// symbols. Root anchors audit paths (default ModuleDir). LinkedPackages can supplement
// the graph from go list with exact test variant IDs or ordinary import paths.
type PackageInput struct {
	ModuleDir, Root, ImportPath, Tags string
	LinkedPackages                    []string
}

type CohortInput struct {
	CoveredSymbols                              []string // slash-separated relPath::Name or relPath::Recv.Name
	Uncertain, AssetOrBinaryConsumer, AlwaysAll bool
}

type Result struct {
	Tier                Tier
	CacheEligible       bool
	Reasons, AllReasons []string
	AuditFindings       []AuditFinding
}

type AuditFinding struct {
	Kind          string // exec, file_read or process_global
	Confidence    string // high or advisory
	Package, File string
	Path          string // repository-relative target of a literal file_read
	Line          int
	Detail        string
}
