# ggstaxx/tools Blood-Inspired Testing & Verification Architecture Plan

- **Target Release**: `v0.6.0` (from `v0.5.0`, commit `c992705`)
- **Scope**: `cmd/testimpact`, `cmd/testfast`, `internal/config`, `internal/planfmt`, `internal/indexfmt` (new), `internal/cachelock` (new), `internal/capability` (new), `internal/verdict` (new), `schemas/testtools.schema.json`, `.github/testtools.yaml` (new), `.github/workflows/ci.yml`, `.github/workflows/release.yml`, `README.md`
- **Design Inspiration**: Epistemic test-selection, verifying-trace verdict caching, allowlist purity classification, asymmetric EWMA scheduling, and self-auditing architecture of `anomalyco/blood` (K2), translated soundly to external Go 1.27 tooling (`go/ast`, `go/types`, `go test -c`, `covdata`, `git`, `homun`).

---

## 1. Epistemic Model & Non-Negotiable Invariants

Go does not enforce purity, hermeticity, or deterministic test isolation in the language. All guarantees in `ggstaxx/tools` are therefore stated explicitly as **soundness under named assumptions**:

> **TIA Assumptions**: clean base snapshot (or explicit verified worktree snapshot), matching build/toolchain/runtime identity and test execution semantics, deterministic and order-independent tests within cohorts, complete coverage of executed dependencies (including covered children), and no observation of undeclared external state, source line positions, coverage mode, or process layout. Outside these assumptions, the tool **widens, executes uncached, and records why**.

Every phase in `P0`–`P6` MUST preserve all six invariants:

1. **Fail-Open Soundness for TIA (`testimpact`)**: Any ambiguity, parse/validation error, corrupt/partial index, unknown schema/feature version, build/config/checkout/snapshot mismatch, or unclassified change widens safely to `all` or `full` (including before any `build_only` shortcut). Never silently skip a potentially failing test.
2. **Fail-Closed Eligibility for Verdict Caching (`internal/verdict`)**: Only cohorts passing a **positive per-function allowlist eligibility proof** (`go/types`-resolved, no `map range`/indirect iteration, `!Uncertain`, whole-cohort isolated execution, verifying-trace cone match, current `deps.assets`/`deps.binaries` check) may participate. Missing/unknown tiers (`TierUnknown`, zero value) are **never** cacheable. Failures and flaky runs are never cached and always write **permanent domain tombstones** (`<key>.revoked`, never pruned within the active key domain) under shard lock that override both local and imported rows.
3. **Separate Verification Semantics**:
   - `shadow` = full uncached real execution oracle validated by a final `run_manifest` record bound to plan/checkout/build digests and discovered package inventories (never declares truncated, filtered, cached, wrong-plan, or 0-event logs `PASS`).
   - `spot` = deterministic diagnostic sample over TIA-skipped tests to detect possible TIA misses (`SoundnessContradiction`), never proof of completeness.
4. **Config v1 Strict Additive Compatibility**: `.github/testtools.yaml` stays `version: 1` with purely additive optional keys (`tests.spot_percent`, `tests.verdict_cache`). Neither belongs in `IndexDigest`. Document that `v0.5.0` binaries strictly reject unknown config keys.
5. **Independent Versioned Contracts & Acyclic Package Graph**:
   - `planfmt.SchemaVersion = 4` versions plans and run-event manifests.
   - `indexfmt.SchemaVersion = 4` versions indexes independently and carries explicit `SymbolKeyVersion`, `AnalysisVersion`, `CapabilityRulesVersion`, `CoverMode`, and `MaxCohortTests` fields so incompatible index generations can NEVER mix during `index -prev` or `merge`.
   - Package dependency direction is strictly acyclic: `internal/capability` (leaf, never imports `internal/indexfmt`) ← `internal/indexfmt` ← `internal/verdict` ← `cmd/{testimpact,testfast}`.
6. **Cross-Platform Parity**: All features compile with `CGO_ENABLED=0` and pass tests on `darwin`, `linux`, and `windows` (native OS locks via `syscall`, zero third-party lock dependencies).

---

## 2. Phase Roadmap (`P0` – `P6`)

| Phase | Doc | Theme | Primary Packages | Depends On |
|---|---|---|---|---|
| **P0** | [p0.md](p0.md) | Shared `internal/indexfmt` & Plan v4 + Run Manifest Contracts, `(*Plan).Selective()`, Mandatory Build/Snapshot Verification, `testfast` Prep Refactor, Repo `.github/testtools.yaml`, AST/`go env` Drift Audit & Soundness Mutant Gate | `internal/planfmt`, `internal/indexfmt`, `internal/capability` (Tier stub), `internal/config`, `cmd/testimpact`, `cmd/testfast`, `.github/testtools.yaml` | — |
| **P1** | [p1.md](p1.md) | `testfast` Asymmetric EWMA (Symmetric Setup), Crash-Immune OS-Locked Cache (`internal/cachelock`), Checkout-Scoped Generation-Checked Failure Store (`-failed`) & Failure-First Scheduling | `internal/cachelock`, `cmd/testfast` | P0 |
| **P2** | [p2.md](p2.md) | Probabilistic Soundness Verification (`-mode spot`), Isolated Spot Parts, `SoundnessContradiction`, Run-Manifest Shadow Validation & Explain/Vacuous Diagnostics | `internal/planfmt`, `internal/config`, `cmd/testimpact`, `cmd/testfast`, `schemas/` | P0, P1 |
| **P3** | [p3.md](p3.md) | Position-Independent Symbol Keys (`relPath::Recv.Name`), Go Lexical Var-Init Guard, Full `-deps -test` Re-Entry, Facet-Aware `index -prev` + Reuse Generation Cap, Unified All-Kinds Name Collision Diff, `testimpact affected` & Scheduling `Depth` | `internal/indexfmt`, `cmd/testimpact`, `cmd/testfast` | P0, P1, P2 |
| **P4** | [p4.md](p4.md) | `go/types` Per-Function Allowlist Capability Classification (`internal/capability`), `TierUnknown`-Default Lattice, Advisory `check-config -audit` & Tier-Weighted Spot Sampling | `internal/capability`, `internal/indexfmt`, `cmd/testimpact` | P0, P2, P3 |
| **P5** | [p5.md](p5.md) | Experimental Verifying-Trace Pass-Only Verdict Cache (`internal/verdict`), Permanent Tombstones, Single Full-Identity Lane, Shadow-Default Opt-In & Portable Verdict Bundles (`-verdicts-in/out`) | `internal/verdict`, `internal/indexfmt`, `internal/config`, `cmd/testfast`, `cmd/testimpact`, `schemas/` | P0, P2, P3, P4 |
| **P6** | [p6.md](p6.md) | End-to-End Integration, Dogfood CI Upgrade (`-prev` Parity, Audit, Spot, Portable Shadow), Fuzz Targets, Docs/Schema Sync & `v0.6.0` Release | `.github/workflows/ci.yml`, `.github/workflows/release.yml`, `README.md`, `schemas/`, `action.yml` | P0–P5 |

---

## 3. Sequencing & Parallel Execution Strategy

```text
P0 (Contracts, indexfmt, testfast refactor, Drift Audit, Mutants)
  ├──► P1 (cachelock + testfast EWMA/lock/-failed) ──┐
  └──► P2a (testimpact spot planner + explain/shadow) ├──► P2b (testfast spot exec) ──► P3 (pos-indep keys, var-init guard, -prev, affected, depth) ──► P4 (go/types capability + audit) ──► P5 (verifying-trace verdict cache) ──► P6 (dogfood, fuzz, docs, v0.6.0 release)
```

- **Per-Phase Worker Loop**: Every phase executes **Implement (`codex:implement` in isolated git worktree) → Automated Verification (`gofmt`, `go vet`, `go test -race`, `homun`, mutants, cross-build) → Independent Code Review → Fix → Clean Commit to `main`**.
- **Release Gate**: Individual implementation workers NEVER push or tag. Only the coordinator pushes `main`, verifies CI green, and publishes `v0.6.0` under the user's explicit authorization.

---

## 4. Verification Gates (Every Phase Commit)

1. `gofmt -l .` produces zero output.
2. `go vet ./...` passes cleanly.
3. `go test -race -count=1 ./...` passes cleanly (including `homun` tests, `config_drift_test.go`, `env_drift_test.go`, and `mutants_test.go`).
4. Cross-compile succeeds for `linux/amd64` and `windows/amd64` with `CGO_ENABLED=0`.
5. Relevant fuzz targets pass `-run '^$' -fuzz '^Fuzz...$' -fuzztime=3s`.
6. No unaddressed High/Medium review findings.

---

## 5. Final Consensus Decisions (Agreed with Opus 5.6 High & Astra High)

1. **Release version**: **`v0.6.0`** (with migration note: re-index & regenerate plans; `v0.5.0` binaries reject new config keys).
2. **Symbol key format (P3)**: `relPath::Recv.Name` and `relPath::init#k` (0-based per-file ordinal); synthetic package init uses `relPath::#pkginit`. Index carries independent `SchemaVersion`, `SymbolKeyVersion`, `AnalysisVersion`, `CapabilityRulesVersion`, `CoverMode`, `MaxCohortTests`.
3. **Verdict cache soundness (P5)**: **Verifying-trace model** — only freshly executed covered cohorts mint traces (`-prev` preserves matching original rows unchanged, never rehashes old hits into a new trace); NO cross-lane adoption (`-short`/`-race` never adopt a different coverage trace); lookup recomputes full target-bound `BuildIdentity` + full linked main-module structure + **all functions/methods lexically reachable from package `var` initializers (covered or not)** + cohort full test files + covered bodies + external module identities (local replace/vendor/gowork hashed or refused); **pre-build `ConeDigest` == post-run `ConeDigest`**; exact test-set equality; permanent domain `.revoked` tombstones serialized under shard lock; opt-in experimental (`tests.verdict_cache: false`) defaulting `-verdict-check` to **`shadow`** for BOTH local and portable `-verdicts-in` (explicit `-verdict-check spot` or `trust` required to skip).
4. **Config v1 keys**: Only `tests.spot_percent` (`*int`, `0..100`, `plan_affecting`) and `tests.verdict_cache` (`*bool`, default `false`, `exec_only`). Neither enters `IndexDigest`. Drop `tests.spot_effectful_percent`.
5. **Cross-platform locking (P1)**: Permanent sibling `.lock` file (never unlinked) using OS locks (`syscall.Flock` on Unix, `LockFileEx`/`UnlockFileEx` via `syscall.NewLazyDLL("kernel32.dll")` on Windows) with cancelable 2s poll, same-dir `os.CreateTemp`, and brief Windows rename retry.
