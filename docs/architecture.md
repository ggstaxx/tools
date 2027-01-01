# ggstaxx/tools — Concept & Design Architecture

`ggstaxx/tools` accelerates Go test suites in both local developer/AI-agent loops and CI pipelines without sacrificing soundness. It combines two complementary tools built over shared internal engines:

- **`testimpact`**: builds a dynamic, process-level cohort coverage index, diffs Git revisions (or uncommitted working trees), and computes minimal sound test plans.
- **`testfast`**: compiles each Go test binary once and schedules partitions across parallel OS processes using Longest-Processing-Time (LPT) priority queuing, EWMA duration prediction, exact Go `-run` branch semantics, and optional pass-only verdict caching.

---

## 1. Core Concept: Dual-Boundary Soundness

Most test accelerators fail in one of two directions: heuristic selection skips a test that would have failed, or aggressive caching replays a stale pass across an invisible dependency change.

`ggstaxx/tools` separates **selection** from **pass reuse** with opposite default failure directions:

| Boundary | Mechanism | Failure Mode | Guarantee |
|---|---|---|---|
| **Test Selection (TIA)** | `testimpact plan` + `testfast -plan` | **Fail-Open** | Any unknown, uncovered, ambiguous, or mismatched input widens to package `all` or repository `full`. |
| **Pass Reuse (Verdict Cache)** | `internal/capability` + `internal/verdict` | **Fail-Closed** | Disabled by default; requires a static purity proof, exact cone match, exact compiled binary digest, and no revocation tombstone. |
| **Diagnostic Verification** | `shadow`, `spot`, `-failed -subtests`, `-depth` | **Explicit Separation** | Partial/preflight runs never forge `complete: true`, never clear `FailureStore`, and never feed timing or verdict stores. |

### Explicit Soundness Assumptions

Static and dynamic analysis in Go operates under explicit, documented assumptions:

1. **Deterministic, independent tests**: tests do not depend on execution order, wall-clock races, or hidden external services unless declared in `.github/testtools.yaml` (`tests.always_all`, `tests.uncertain`, `tests.no_split`).
2. **Declared non-Go edges**: non-imported dependencies (external binaries executed by tests, non-embedded fixture files outside `testdata`) are declared via `deps.binaries` and `deps.assets` (discoverable via `testimpact check-config -audit -suggest` and `testimpact init`).
3. **Hermetic inputs**: any unprovable state — external modules, native/cgo/assembly code, `//go:linkname`, ambient `os.Getenv`, file reads, or map iteration — automatically falls out of selective or cacheable boundaries.

---

## 2. System Architecture & Acyclic Package Graph

The repository enforces a strict acyclic internal package graph so leaf analysis engines (`internal/typeload`, `internal/workspace`, `internal/capability`) remain reusable, testable, and free of circular dependencies.

```mermaid
flowchart TB
    subgraph CLIs["CLI Binaries"]
        TI["cmd/testimpact (index, plan, run, init, explain, affected, shadow, merge, check-config)"]
        TF["cmd/testfast (thin CLI wrapper)"]
    end

    subgraph Engine["Execution & Caching Engine"]
        RUN["internal/runner (LPT pool, RunFilter, FailureStore, EWMA timings, preflight)"]
        VER["internal/verdict (ConeDigest + BinaryDigest store, portable bundles, tombstones)"]
        PFMT["internal/planfmt (Schema v5 Plan, TestEvent, RunManifest, JUnit)"]
        IFMT["internal/indexfmt (Schema v5 Index, BaseGraph, BuildIdentity, v2/v3 symbols)"]
    end

    subgraph Core["Shared Core & Leaves"]
        CAP["internal/capability (Rules v2 allowlist, 6-tier lattice, audit collector)"]
        TYPE["internal/typeload (leaf: stdlib only, shared FileSet/Info closure)"]
        CFG["internal/config (YAML/JSON v1 config, globs, IndexDigest/PlanDigest)"]
        WT["internal/worktree (Git snapshot trees, ignored/embed input checks)"]
        WS["internal/workspace (leaf: stdlib only, go.work pinning, GOWORK env)"]
        LOCK["internal/cachelock (OS flock/LockFileEx sibling locks)"]
    end

    TF --> RUN
    TI --> RUN
    TI --> TYPE
    TI --> CAP
    TI --> IFMT
    TI --> PFMT
    TI --> CFG
    TI --> VER
    TI --> WT
    TI --> WS
    TI --> LOCK

    RUN --> PFMT
    RUN --> IFMT
    RUN --> CAP
    RUN --> VER
    RUN --> CFG
    RUN --> WT
    RUN --> WS
    RUN --> LOCK

    VER --> IFMT
    VER --> CAP
    VER --> CFG
    VER --> LOCK

    IFMT --> CAP
    CAP --> TYPE
```

Key structural invariants:
- `internal/typeload` and `internal/workspace` import the Go standard library only.
- `internal/capability` never imports `internal/indexfmt`.
- `internal/runner` has zero process globals, zero `os.Exit`, zero `os.Chdir`, and writes exclusively to injected `Stdout`/`Stderr` writers — enabling `testimpact run -json` to emit a single clean JSON object on stdout.

---

## 3. End-to-End Workflows

### 3.1 Single-Command Local & AI Agent Loop (`testimpact run`)

`testimpact run` manages a collision-free private index under the OS user cache directory (`<UserCacheDir>/ggstaxx-testimpact/<sha256>/index.json.gz`), keeping the Git repository completely clean of `.tia/` or `plan.json` artifacts.

```mermaid
sequenceDiagram
    participant Dev as "Developer / AI Agent"
    participant Run as "testimpact run"
    participant Lock as "Long-Wait Sibling OS Lock"
    participant WT as "Isolated HEAD Git Worktree"
    participant Plan as "In-Memory Planner"
    participant Exec as "internal/runner"

    Dev->>Run: "testimpact run [-depth N] [-json]"
    alt "Unsafe flags (-race, -short, -count!=1, unsafe GOFLAGS)"
        Run->>Exec: "Fast-path full uncached execution"
    else "Normal selective-eligible run"
        Run->>Lock: "Acquire private cache lock (re-check after lock)"
        alt "Cached index valid for requested BASE + BuildIdentity + ConfigDigest"
            Lock-->>Run: "Pin validated Index in memory (index_action=reused)"
        else "Missing/stale index and checkout is clean"
            Run->>WT: "Checkout immutable HEAD detached worktree"
            WT->>WT: "Build coverage index (+ -prev if compatible)"
            WT-->>Run: "Atomic publish via CreateTemp + rename"
            Note over WT: "Immune to transient A->B->A edits in live working tree"
        else "Dirty checkout or any indexing error"
            Run->>Exec: "Fail open to full current suite (never green empty run)"
        end
        Run->>Lock: "Release lock BEFORE running test subprocesses"
        Run->>Plan: "Compute in-memory Schema v5 Plan (BaseGraph fast path)"
        Plan->>Exec: "Validate Plan + CheckoutDigest + optional -depth N preflight"
        Exec-->>Dev: "Human summary or single JSON object on stdout"
    end
```

### 3.2 CI Pipeline & Continuous Verification (`index -> plan -> testfast -> shadow`)

```mermaid
flowchart LR
    PUSH["Push to main"] --> IDX["testimpact index -prev"]
    IDX --> CACHE["Cache Schema v5 Index (+ BaseGraph)"]

    PR["Pull Request"] --> RESTORE["Restore base/ancestor Index"]
    CACHE -.-> RESTORE
    RESTORE --> PLAN["testimpact plan -base HEAD^1"]
    PLAN -->|"impact / spot mode"| FAST["testfast -plan plan.json"]
    PLAN -->|"shadow mode"| SHADOWRUN["testfast (full suite) -events events.jsonl"]
    SHADOWRUN --> ORACLE["testimpact shadow -fail-on-miss"]
    FAST --> REPORT["JUnit XML / GHA Annotations / Step Summary"]
```

- **Stale-index bridging**: if `main` moved ahead before the latest index finished, `testimpact plan` bridges `index.BaseCommit..HEAD` up to `max_stale_commits` (default `20`) soundly.
- **Shadow oracle**: validates that a selective plan would have caught 100% of real failures, checking the final `RunManifest` digest, checkout identity, full discovered inventory, event counts, and rejecting incomplete, filtered, preflight, or cached runs.
- **Spot sampling (`-mode spot`)**: deterministically samples otherwise-skipped tests (tripling the sample rate for `nondet`, `host_effectful`, and `unknown` cohorts) in isolated processes so any missed failure surfaces immediately as a `SOUNDNESS CONTRADICTION`.

---

## 4. Zero-Worktree Fast Planning (`Index.BaseGraph`)

In earlier versions, every `testimpact plan` and `testimpact index -prev` checked out a full detached `BASE` git worktree on disk and ran `go list ./...` + `go list -deps -test ./...` on `BASE`.

In `v0.7.0` (`SchemaVersion = 5`), `testimpact index` embeds an interned, SHA-256-verified **`BaseGraph`** snapshot directly inside `index.json.gz` (using 1-based string-interned IDs with `0` as the absent sentinel, raw pre-merge `DepNode` records, and `-test`-resolved `EmbedFiles`/`TestEmbedFiles`/`XTestEmbedFiles`).

```mermaid
flowchart TD
    START["openComparison(baseRev, headRev)"] --> CHECK1{"BaseGraph present, valid, and -no-base-graph unset?"}
    CHECK1 -->|"No"| SLOW["Detached BASE git worktree + BASE go list"]
    CHECK1 -->|"Yes"| CHECK2{"Normalized deps.binaries root set at BASE == BaseGraph.Binaries?"}
    CHECK2 -->|"Mismatch (added/removed/retargeted)"| SLOW
    CHECK2 -->|"Match"| CHECK3{"Git-tree readPackage (ls-tree -z + cat-file --batch) clean?"}
    CHECK3 -->|"Symlink, submodule, gitattributes filter, ENOTDIR, or missing obj"| SLOW
    CHECK3 -->|"All clean blobs"| FAST["Hydrate basePkgGraph + baseDepGraph in memory (0 BASE checkouts, 0 BASE go lists)"]

    FAST --> GUARD{"Any non-std external local replace or GOMODCACHE inside checkout?"}
    SLOW --> GUARD
    GUARD -->|"Out-of-repo mutable replace"| FULL["Fail open to full plan"]
    GUARD -->|"Valid checkout inputs"| PARITY["Byte-identical plan.json"]
```

### Measured Performance (`BaseGraph` vs `BASE` Checkout)

Measured on Go `1.27.5` (`darwin/arm64`, Apple M5 Ultra, `BenchmarkPlanWithBaseGraph` vs `BenchmarkPlanWithoutBaseGraph`, `-count=3`, fixed nontrivial multi-package diff producing **byte-identical `plan.json`**):

| Metric | With `BaseGraph` | Without `BaseGraph` (`-no-base-graph`) | Delta |
|---|---:|---:|---:|
| **Warm plan median** | **272.42 ms/op** | 445.00 ms/op | **-38.8%** |
| **Cold plan** | **556.7 ms** | 704.9 ms | **-21.0%** |
| **Heap bytes / op** | **3,262,666 B/op** | 4,193,904 B/op | **-22.2%** |
| **Allocations / op** | **17,547 allocs/op** | 26,482 allocs/op | **-33.7%** |
| **`BASE` worktree checkouts** | **0** | 1 | **-100%** |
| **`BASE` `go list` calls** | **0** | 2 | **-100%** |
| **Gzipped index size overhead** | **+2,889 B (~2.8 KiB)** | baseline | minimal |
| **Warm snapshot capture overhead (`index`)** | **90.42 ms median** | — | one-time at index |

---

## 5. Change Classification & Soundness Proof Pipeline

Every file reported by `git diff -z --name-status --no-renames` passes through a multi-stage classifier over the union of `BASE ∪ HEAD` dependency graphs (`Imports ∪ TestImports ∪ XTestImports` plus `EmbedFiles`/`TestEmbedFiles`/`XTestEmbedFiles`):

```mermaid
flowchart TD
    DIFF["Git diff (BASE..HEAD or worktree)"] --> GLOBAL{"Global invalidation? (files.global, config, go.work, non-req go.mod)"}
    GLOBAL -->|"Yes"| FULL["Plan mode: full (all packages)"]
    GLOBAL -->|"No"| KIND{"Classify changed file"}

    KIND -->|"deps.assets / testdata / embed"| OWNER["Widen owning + consumer packages to all"]
    KIND -->|"vendor/ or local replace or .s/.c/.h"| REV["Widen transitive reverse closure to all"]
    KIND -->|"go.mod requirement delta"| MODDIFF["Compare BASE vs HEAD raw DepNodes (incl. ForTest variants) -> widen changed importers"]
    KIND -->|"Production *.go"| PRODAST["AST diff + packageGuard (name collisions, directives, var-init order)"]
    KIND -->|"Test *_test.go"| TESTAST["AST diff + standalone test / helper classification"]

    PRODAST -->|"Body-only edit"| VARINIT{"Lexical VarInitClosure hit?"}
    PRODAST -->|"Signature / type / var / init / collision"| REV

    VARINIT -->|"No"| SYMLOOK["Lookup inverted symbol index (covered -> select cohorts; uncovered -> widen reverse closure)"]
    VARINIT -->|"Method edit only"| TYPEDVAR["P2b: Optional typed var-init check (lazy BASE checkout; NO types.Implements pruning)"]
    VARINIT -->|"Non-method or complex ValueSpec.Type"| REV
    TYPEDVAR -->|"Proved disjoint concrete receivers on BASE and HEAD"| SYMLOOK
    TYPEDVAR -->|"Interface, type param, promoted embedded, or error"| REV

    TESTAST -->|"Standalone Test*/Fuzz*/Example*"| SELTEST["Select owning + uncertain cohorts (deletions -> build_only)"]
    TESTAST -->|"Shared helper body-only (ChangedHelpers)"| HELPER["P2a: Lexical closed-world joint graph over p + p_test (BASE union HEAD blobs)"]
    TESTAST -->|"TestMain, init, var, method, signature, directive"| PKGALL["Widen owning package to all"]

    HELPER -->|"Closed direct-call set (no escape, no global write, no linkname, no native, no no_split)"| SELHELP["Select reached cohorts + AddedTests + uncertain (HelperNarrowed=true)"]
    HELPER -->|"Any escape, global/imported write, dot-import ambiguity, bodyless/.s, linkname, or gap"| PKGALL
```

### Why `*_test.go` Helper Narrowing Is Lexical (and Zero-Checkout)

Go 1.27 skips `*_test.go` files during coverage instrumentation (`cmd/go/internal/work/exec.go`), so shared test helpers never appear in coverage profiles. Because every static reference to a package-level Go function must spell its identifier or selector name, a **lexical closed-world joint graph** over all files of `package p` and `package p_test` across `BASE ∪ HEAD` (read directly from Git blobs without checking out `BASE`) is a strict mathematical superset of the typed call graph:

- Matches identifiers and selectors by name across both `p` and `p_test`, capturing qualified `p.Bridge()`, `import . "mod/p"` dot-import calls, and tests calling other tests.
- Enforces strict direct-call-only rules (allowing inline `t.Run`/`b.Run`/`f.Fuzz` closures only on unshadowed parameters typed to the real `"testing"` package), rejects function-value escapes (`t.Cleanup(h)`, `fn := h`), scans forward callees and imported globals for shared-state mutation (`clear`, `delete`, `os.Clearenv`, implicit `Stringer` dispatch), rejects bodyless/`.s` files and incoming `//go:linkname` aliases from linked dependencies, and binds `tests.no_split` into `PlanDigest` (plus runtime CLI `-no-split` widening via `PackagePlan.HelperNarrowed`).

---

## 6. Capability Tiers (`Rules v2`) & Dual-Key Verdict Cache

During `testimpact index`, `internal/typeload` loads each test package's complete linked main-module closure into a shared `token.FileSet` and `types.Info`. `internal/capability` grades every cohort along a 6-tier lattice using a **strict allowlist** (unlisted functions and unproven hooks are always ineligible):

```mermaid
flowchart LR
    P["Pure (cache-eligible)"] --> TP["TargetPure (OS/arch-sensitive, cache-eligible)"]
    TP --> SB["Sandboxed (controlled effects, cache-eligible)"]
    SB --> ND["Nondet (map range, time, rand — NOT cacheable, 3x spot)"]
    ND --> HE["HostEffectful (fs, env, net, exec, globals — NOT cacheable, 3x spot)"]
    HE --> UNK["Unknown (load error / missing / zero-value — NOT cacheable, 3x spot)"]
```

- **`CapabilityRulesVersion = 2`** persists the complete un-truncated blocker reason list (`testimpact explain -tiers`) and expands the audited allowlist conservatively with immutable error sentinels (`var ErrX = errors.New("const")`, unwritten `io.EOF`), `time.Duration`, construction-site UTC-proven `time.Time` (explicitly blocking `time.Parse`, `time.ParseInLocation`, `time.Now`, bare `time.Unix*`, and JSON/text decoding into `time.Time`), explicit `net/netip`, closed-world `errors.Is/As/Unwrap/Join`, concrete-key `context.Background/TODO/WithValue`, and concrete non-interface `maps.Clone/Copy/Equal` (excluding `maps.EqualFunc` and NaN self/alias `maps.Copy`).

### Dual-Key Pass Caching & Revocation (`A -> B -> C` Immunity)

A stale coverage cone alone can produce a false cache hit when commit `B` edits `F` to call a previously uncovered `G` and commit `C` later breaks `G`. `internal/verdict` prevents this by requiring **fresh trace provenance AND dual-key equality** on both reads and writes:

```mermaid
stateDiagram-v2
    [*] --> EligibleCheck: "Cohort compiled cleanly (uninstrumented, count=1, default flags)"
    EligibleCheck --> ExecuteUncached: "Not Pure/TargetPure/Sandboxed, partial filter, preflight, workspace, or fallback"
    EligibleCheck --> DualKeyProbe: "Compute ConeDigest (pre-build == post-run) + BinaryDigest (exact .test bytes)"
    DualKeyProbe --> ExecuteUncached: "Miss or Tombstone exists (tombstone beats local & portable)"
    DualKeyProbe --> ShadowVerify: "Hit in shadow mode"
    DualKeyProbe --> SpotDecide: "Hit in spot mode"
    DualKeyProbe --> SkipCached: "Hit in trust mode"
    SpotDecide --> ShadowVerify: "Selected for verification"
    SpotDecide --> SkipCached: "Not sampled"
    ShadowVerify --> RecordPass: "Real execution passes cleanly"
    ShadowVerify --> Quarantine: "Real execution fails -> VERDICT CONTRADICTION"
    Quarantine --> [*]: "Write permanent OS-locked tombstone"
    ExecuteUncached --> RecordPass: "Clean isolated pass + pre/post stability match"
    RecordPass --> [*]
    SkipCached --> [*]
```

---

## 7. Parallel Execution, Exact Go `splitRegexp` & `-failed -subtests`

`internal/runner` compiles each selected package binary once with `go test -c` and streams runnable partitions directly into an LPT worker pool prioritized by historical failures and asymmetric EWMA durations (`slower` adopted immediately, `faster` weighted at 25%).

```mermaid
flowchart LR
    BUILD["go test -c (parallel build pool)"] --> LIST["Discover top-level tests via -test.list ."]
    LIST --> FILTER["RunFilter: exact Go testing.splitRegexp unanchored branches"]
    FILTER -->|"Group by matching tail set"| RENDER["Render ^TestA$/x|^TestB$/y (NO Cartesian product; trailing /[[] last)"]
    RENDER -->|"Normal packages"| LPT["LPT Partitioning (respecting MaxRunArgBytes)"]
    RENDER -->|"no_split packages"| SINGLE["Single OS Process (native | branch alternation)"]
    LPT --> EXEC["Execute + Retry Pool (preserves explicit spot failures & partial bit)"]
    SINGLE --> EXEC
    EXEC -->|"partial == true (-run tail or -failed -subtests)"| NOCLEAR["NEVER clear FailureStore, NEVER update timings, verify every targeted leaf"]
    EXEC -->|"partial == false (full top-level pass)"| UPDATE["Compare-on-clear FailureStore (gen lock) + EWMA timings"]
```

- **`-failed -subtests`**: stores only the **deepest (leaf)** failing subtest paths in backward-compatible `FailureStore` v1 (`subtests,omitempty`), renders independent full branches (`^Top$/^a$/^c$|^Top$/^b$/^d$`), flags every probe with `partial = true` so failures are never cleared prematurely, verifies that every targeted leaf emitted a real terminal event (exiting non-zero if renamed or missing), and skips all verdict I/O.

---

## 8. Multi-Module `go.work` Workspace Isolation (`-workspace`)

Single-module mode explicitly pins `GOWORK=off` on every tool-owned `go` command so an ambient `go.work` file never silently alters build identity or package graphs. Repositories using `go.work` opt in via `-workspace` or `workspace: true` in the repo-root `.github/testtools.yaml`:

```mermaid
flowchart TB
    ROOT["Repository Root (.github/testtools.yaml + go.work)"] --> ENV["Centralized GOWORK Control"]
    ENV -->|"Single mode"| OFF["Tool go cmds: GOWORK=off (hint -workspace if ambient go.work breaks build)"]
    ENV -->|"Workspace mode"| PIN["Tool go cmds: pinned & per-checkout rebased GOWORK + vendor/sum-overlay"]
    ENV -->|"Compiled test binaries"| INHERIT["Preserve caller GOWORK (strip only HEAD pin inside isolated BASE checkouts)"]

    PIN --> DISC["Per-Use-root enumeration (./modA/..., ./modB/...) deduped by exact ID"]
    DISC --> LOOK["Dual Longest-Prefix Resolvers: ModuleForFile (dir) & ModuleForImport (module path)"]
    DISC --> COV["Sorted multi-module -coverpkg + SymbolKeyVersion=3 (repo-relative keys)"]
    DISC --> VGATE["Pre-start Fail-Closed Verdict Gate (disabled + CacheEligible=false even for 1 member)"]
    COV --> CROSS["Cross-module BASE union HEAD reverse closure -> unified LPT runner"]
```

---

## 9. Schema, Versioning & Verification Gates

### On-Disk Contracts (`v0.7.0`)

| Artifact | Schema / Version | Compatibility & Binding |
|---|---|---|
| Coverage Index (`index.json.gz`) | `indexfmt.SchemaVersion = 5`, `GraphSnapshotVersion = 0\|1`, `WorkspaceVersion = 0\|1` | Hard boundary from v4; binds `Scope`, `BuildIdentity`, `ConfigDigest`, `BaseGraph.Digest`, and `SymbolKeyVersion` (`2` single / `3` workspace). |
| Impact Plan & Manifest (`plan.json`, `events.jsonl`) | `planfmt.SchemaVersion = 5` | Binds `Scope`, `WorkFileRel`, `WorkspaceModules`, `PlanDigest`, `CheckoutDigest`, `BuildIdentityDigest`, `Preflight`, `OmittedPackages`, and `DiscoveredInventory`. |
| Capability Rules | `capability.CurrentRulesVersion = 2` | Automatically invalidates v1 local and portable verdict traces. |
| Repository Config (`.github/testtools.yaml`) | `version: 1` (strict additive) | Validated 1:1 against [`schemas/testtools.schema.json`](../schemas/testtools.schema.json) by `TestConfigFieldsDrift`. |
| Failure Store (`*-failures.json`) | `SchemaVersion = 1` (additive `subtests`) | Backward-compatible with v0.6; generation-locked compare-on-clear; never resets on invalid schema. |

### Automated Verification Gates

- **Real-`testfast` Soundness Mutant Gate** (`cmd/testimpact/mutants_test.go` + `workspace_test.go`): executes real compiled `testfast` binaries against planted soundness mutants (production body/move/shadow/rebind, `cgo`, `-short`, `var`-init Astra/Opus/promoted-interface/`ValueSpec.Type`, 8+ `*_test.go` helper narrowing mutants including `export_test.go` + dot-import + forward-callee global mutation, `-mod=vendor`, out-of-repo `replace`, cross-module `go.work`, plus a validated negative control).
- **Drift Audits**: `TestEnvAndToolchainDrift` (AST-audits every `os.Getenv` / `go env` / `cmd.Env` across all 10 relevant packages) and `TestConfigFieldsDrift` (audits every config field classification and JSON Schema parity).
- **12 Anchored Fuzz Targets**: run in CI with an explicit guard failing if Go reports `"no fuzz tests to fuzz"`.
- **Self-Hosting Dogfood CI**: runs shadow `-fail-on-miss`, multi-commit stale `BaseGraph` vs `-no-base-graph` byte-parity (rejecting dual fallback), `-prev` vs fresh HEAD hits + canonical graph parity, `explain -tiers`, `check-config -audit -suggest`, `testimpact run -json`/`-depth 1`, portable verdict shadow check, and multi-module `go.work` mutant checks.
