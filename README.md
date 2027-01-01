# ggstaxx/tools

Lightweight Go developer & CI acceleration tools for large multi-package Go repositories.

For a visual deep dive into the core mental model, soundness guarantees, zero-worktree `BaseGraph` planning, closed-world helper narrowing, capability tiers, verdict caching, and `go.work` workspace isolation, see **[Concept & Architecture Guide (`docs/architecture.md`)](docs/architecture.md)**.

## v0.7.0 Migration Note

Upgrade both tools together. `indexfmt.SchemaVersion = 5` and `planfmt.SchemaVersion = 5` cover indexes, plans and run manifests. Move old artifacts aside, change your CI cache key to `tia-v5-`, re-index a clean base checkout and regenerate plans. Version 4 indexes cannot be merged or reused with `-prev`.

`CapabilityRulesVersion = 2` invalidates v1 verdict traces. Run `testimpact index -record-traces` again if you use verdict caching. Config remains at version 1. FailureStore v1 stays backward compatible and adds optional `subtests` hints.

### Single modules and multi-module workspaces

Both tools set `GOWORK=off` on their own Go commands by default. Compiled tests inherit the caller’s environment, except that isolated checkouts drop an absolute `GOWORK` pointing back to the original checkout. Repositories that rely on an ambient `go.work` should opt in with `-workspace` on both tools or add `workspace: true` to the repository’s `.github/testtools.yaml`. An explicit `-workspace=false` overrides that setting. Unset a conflicting `GOWORK` before opting in.

```sh
testimpact check-config -workspace
testimpact index -workspace -out ../base.gz
# After committing changes
testimpact plan -workspace -index ../base.gz -out ../plan.json
testfast -workspace -plan ../plan.json
```

The checkout must contain the workfile, all member modules and all local replacements. Use portable relative paths and prepare dependency checksums before running the tools. Workspace builds follow Go’s vendor selection and use an overlay to prevent updates to `go.work.sum`. Remove any `-overlay` from `GOFLAGS` before enabling workspace mode. A root `go.mod` is optional. The default `./...` includes every member. In config, use full import paths or repository-relative package selectors such as `./services/api/...`.

Workspace mode discovers configuration only at the repository root. A workspace plan requires workspace mode in `testfast`, even when invoked from a member.

Workspace symbols use repository-relative paths. Workspace or module metadata changes trigger a full run. Workspace indexes mark every cohort ineligible for verdict caching. Both tools disable verdict reads, writes, probes and traces even for a single member.

## Install

### GitHub Actions (Recommended for CI)
Downloads the matching prebuilt binary archive (`linux`/`darwin`/`windows`, `amd64`/`arm64`), verifies its SHA-256 against `checksums.txt`, and puts `testfast` and `testimpact` on `PATH`:

```yaml
- uses: ggstaxx/tools@v0.7.0
# Optional inputs:
#   with:
#     version: v0.7.0   # defaults to the action ref tag (if v*), otherwise latest
#     token: ${{ github.token }}
```

### Prebuilt Release Binaries (Linux, macOS, Windows — `amd64` & `arm64`)
Download the archive for your platform from [GitHub Releases](https://github.com/ggstaxx/tools/releases):
- `ggstaxx-tools_<version>_linux_{amd64,arm64}.tar.gz`
- `ggstaxx-tools_<version>_darwin_{amd64,arm64}.tar.gz`
- `ggstaxx-tools_<version>_windows_{amd64,arm64}.zip`

Each archive contains both `testfast` and `testimpact`.

### From Source (`go install`)
```bash
go install github.com/ggstaxx/tools/cmd/testfast@latest
go install github.com/ggstaxx/tools/cmd/testimpact@latest
```

### Complete CI Setup
Index every push to `main`, then let pull requests run only what they can affect. A pull request reuses the newest index from `main`, even when it is a few commits old.

```yaml
name: test
on:
  push:
    branches: [main]
  pull_request:

jobs:
  index:
    if: github.event_name == 'push'
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
        with: { fetch-depth: 0 }
      - uses: actions/setup-go@v7
        with: { go-version-file: go.mod }
      - uses: ggstaxx/tools@v0.7.0
      - uses: actions/cache/restore@v6
        with:
          path: .tia/index.json.gz
          key: tia-v5-${{ runner.os }}-${{ github.sha }}
          restore-keys: tia-v5-${{ runner.os }}-
      - run: |
          prev=()
          if [ -f .tia/index.json.gz ]; then
            mv .tia/index.json.gz "$RUNNER_TEMP/prev.json.gz"
            prev=(-prev "$RUNNER_TEMP/prev.json.gz")
          fi
          testimpact index "${prev[@]}" -out .tia/index.json.gz
      - uses: actions/cache/save@v6
        with:
          path: .tia/index.json.gz
          key: tia-v5-${{ runner.os }}-${{ github.sha }}

  test:
    if: github.event_name == 'pull_request'
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
        with: { fetch-depth: 0 }
      - uses: actions/setup-go@v7
        with: { go-version-file: go.mod }
      - uses: ggstaxx/tools@v0.7.0
      - uses: actions/cache/restore@v6
        with:
          path: .tia/index.json.gz
          key: tia-v5-${{ runner.os }}-${{ github.event.pull_request.base.sha }}
          restore-keys: tia-v5-${{ runner.os }}-
      # HEAD is the merge commit, so HEAD^1 is the base branch.
      - run: testimpact plan -index .tia/index.json.gz -base HEAD^1 -out "$RUNNER_TEMP/plan.json" -summary "$GITHUB_STEP_SUMMARY"
      - run: testfast -plan "$RUNNER_TEMP/plan.json" -gha-annotations -summary "$GITHUB_STEP_SUMMARY"
```

To check for missed failures before enabling skips, run the full suite with a shadow plan. Keep the artifacts outside the checkout.

```bash
tmp=$(mktemp -d)
testimpact plan -mode shadow -index .tia/index.json.gz -base HEAD^1 -out "$tmp/plan.json"
testfast -plan "$tmp/plan.json" -retry 0 -no-cache -events "$tmp/events.jsonl"
testimpact shadow -plan "$tmp/plan.json" -events "$tmp/events.jsonl" -fail-on-miss
```

### Local Development

Start with `testimpact run` on a clean checkout. It builds a private index under the OS user cache (`ggstaxx-testimpact`), keyed by checkout, build inputs and configuration. Subsequent runs include local edits and untracked files by default. Without a usable index on a dirty checkout it runs the full suite. Pass `-index <path>` to supply a read-only index or add `-refresh` to permit updates.

```bash
testimpact run
testimpact run -json
testimpact run -depth 1 -json
```

`-json` writes one summary object to stdout and diagnostics to stderr. Test failures return a nonzero exit status. Check both `ok` and `complete`. The optional `-depth N` preflight omits packages beyond the dependency depth limit, retains packages of unknown depth, disables verdict writes and reports `complete: false` with `omitted_packages`. Full runs ignore the depth limit. Use the separate shadow workflow above to check for missed failures.

To manage the artifacts yourself, use separate commands with `-worktree` to include local edits. Add `.tia/` and `plan.json` to `.gitignore`.

```bash
testimpact index -out .tia/index.json.gz      # once, on a clean checkout
testimpact plan -worktree -index .tia/index.json.gz -out plan.json && testfast -plan plan.json
```

---

## Tools

### `cmd/testfast`
Runs Go package tests across multiple OS processes in parallel, compiling each package's test binary once and streaming compiled parts immediately into a Longest-Processing-Time priority pool while respecting OS command-line argument limits and estimating durations from previous runs.

Key flags:
- `-j <N>` / `-build-jobs <N>`: concurrent test processes (default `max(NumCPU/2, 2)`) and concurrent `go test -c` build workers
- `-part <duration>`: target duration per process partition (default `8s`, overrides `tests.part` in config)
- `-no-split <regexp>`: keep matching packages (e.g. heavy GPU/EGL `TestMain` suites) in a single process (additive with `tests.no_split` in config)
- `-retry <N>`: automatically retry failing tests up to `N` times and report passing retries as `flaky` (overrides `tests.retry` in config). When a crash or timeout ends a process early, the tests that never reported a result are rerun as well
- `-failfast`: stop starting new builds and test parts after the first failure
- `-config <path>` / `-no-config`: repository config path (auto-discovers `.github/testtools.yaml` / `.testtools.yaml` if omitted)
- `-race`, `-short`, `-tags`, `-count`, `-timeout`, `-run`, `-slowest`, `-strict-wait`, `-version`
- `-summary <path>` / `-title <heading>`: append Markdown timing, failure & flaky table (e.g. `$GITHUB_STEP_SUMMARY`)
- `-junit <path>`: write JUnit XML test report grouped by package, with the error message and log of each failure
- `-gha-annotations`: emit GitHub Actions `::error`/`::warning` workflow annotations on the failing file and line
- `-plan <plan.json>`: execute an impact plan (`all` / `select` / `build_only`, failing open to `all` on any mismatch, including a plan made for another commit or working tree)
- `-events <jsonl>`: emit structured per-test events (`pass`, `fail`, `skip`, `flaky`, `build_fail`, `panic`, `timeout`, `no_event`)
- `-cache <path>` / `-no-cache`: control the per-module timing cache. An asymmetric EWMA adopts slower samples immediately and gives faster samples 25% weight. Setup uses a symmetric 30% weight. Atomic replacement protects the file and the OS releases the lock on process death.
- `-failed` reruns recorded failures for this checkout and build variant. It requires the cache and is incompatible with `-plan`. Normal runs prioritize previous failures without filtering the suite.
- `testfast -failed -subtests` probes recorded subtest paths. This partial diagnostic run never clears failures or updates timing samples. Follow up with `testfast -failed` to verify whole tests and clear resolved failures. Use `-slowest` for subtest timings.
- Spot plans run sampled tests in separate parts from impacted tests unless `-no-split` keeps the package together. A spot failure reports `SOUNDNESS CONTRADICTION` as a possible missed failure.

#### Experimental verdict cache (opt-in)

This pass-only cache primarily accelerates runs **without `-plan`**, such as rebases, branch switches and edit-revert loops. Record verifying traces during fresh indexing. Reuse requires an eligible cohort, matching inputs and the same test binary digest.

```bash
tmp=$(mktemp -d)
testimpact index -record-traces -out "$tmp/index.json.gz"
testfast -verdict-cache -verdicts-out "$tmp/passes.gz"
testfast -verdicts-in "$tmp/passes.gz" -verdict-dir "$tmp/fresh" -verdict-check shadow
```

- `-verdict-cache` enables local caching. Set `-verdict-dir` on both tools to share a custom store. `-no-verdict-cache` disables recording and reuse while allowing revocation.
- `-verdict-check shadow` (default) executes every hit for verification. `spot` verifies a deterministic sample (`-verdict-spot-percent`, default 5, and `-verdict-spot-seed`). `trust` skips execution on hits. A failing verification reports `VERDICT CONTRADICTION` and writes a permanent local tombstone for the key.
- `-verdicts-out` exports newly executed clean passes. `-verdicts-in` imports a portable gzip bundle. **Use trusted producers only.** SHA-256 detects corruption only. Anyone can recompute the checksum, so never import artifacts from untrusted pull requests.

### `cmd/testimpact`
Process-level cohort dynamic coverage inverted index & Test Impact Analysis (TIA) for Go PRs, supporting both root and subdirectory `go.mod` modules.

Subcommands:
- `testimpact index [-prev <prev.json.gz>] [-max-reuse-gen N] [-record-traces] [-config <path>] [-no-config] [-shard <name>] [-j <N>] [-out <index.json.gz>] [pkgs...]`
  - Builds each package once with `-cover -covermode=count -coverpkg=./...`, partitions tests deterministically by `*_test.go` file into stable cohorts, runs each cohort in its own OS process with `-test.gocoverdir` (and an isolated scratch `GOCOVERDIR` for self-reexec child processes), and decodes nonzero blocks via `covdata textfmt` into enclosing AST declarations. Records `config_digest` over index-affecting config rules.
  - `-prev` reuses cohorts using position-independent symbol keys and facet-aware invalidation. Formatting alone can retain hits. Isolated test edits refresh the owning package. Isolated production body edits also refresh packages with recorded hits and uncertain dependents. Wider changes invalidate reverse dependencies. `-max-reuse-gen` caps consecutive reuses per package (default 20, 0 disables the cap).
  - The allowlist-based `CohortTier` classification distinguishes `pure`, `target_pure`, `sandboxed`, `nondet`, `host_effectful` and unknown. Only the first three can qualify for verdict caching, subject to further eligibility checks.
  - Coverage of child processes built with coverage counts too, such as a test binary that runs itself. A child that is killed, or started without `GOCOVERDIR` in its environment, leaves no trace: list such tests under `tests.uncertain`.
- `testimpact merge -out <merged.json.gz> [-expect-shards a,b,c] <shard1.json.gz> ...`
  - Merges disjoint shard indexes for the same commit, build identity, config digest, and coverpkg, remapping local IDs and unioning cross-shard hits. `-expect-shards` fails the merge when a named shard is absent; packages missing from an index always run in full.
- `testimpact plan [-config <path>] [-no-config] -index <index.json.gz> -base <ref> -head <ref> [-max-stale-commits N] [-worktree] [-mode impact|shadow|spot] [-spot-percent N] [-spot-seed S] -out <plan.json> [-summary <path>] [pkgs...]`
  - `-mode spot` samples otherwise skipped indexed tests deterministically. `-spot-percent` ranges from 0 (impact only) to 100 and defaults to 5 in explicit spot mode unless configured. A positive config value enables spot sampling by default. The rate triples for nondeterministic, host-effectful and unknown cohorts, capped at 100%. `-spot-seed` defaults to the worktree tree ID or HEAD commit.
  - `BuildIdentity` tracks the toolchain, target and architecture level, build tags, cgo settings, Go experiments, FIPS/debug settings, GOFLAGS and workspace inputs. Unsafe flags prevent selective reuse.
  - Requires `BuildIdentity` + `ConfigDigest` match and either exact `base` commit match or an ancestor index within `-max-stale-commits` (default `20`; `0` enforces exact match), bridging `index..head` soundly; fails open to `full` on any mismatch.
  - A validated `BaseGraph` snapshot and Git blobs let eligible plans avoid the BASE worktree and both BASE `go list` calls. HEAD still uses Go tooling. Missing snapshots, changed binary roots or ambiguous Git inputs can require checkout. Use `-no-base-graph` to force checkout for comparison.
  - Uses `git diff -z --name-status --no-renames` and the union of `BASE ∪ HEAD` package graphs (`Imports ∪ TestImports ∪ XTestImports` + `EmbedFiles`/`TestEmbedFiles`/`XTestEmbedFiles`).
  - Edits of function and method bodies consult the inverted index. Uncovered changes widen to reverse dependents. The planner checks declaration name collisions across functions, constants, types and variables and guards package initialization order.
  - For shared `*_test.go` helper edits, the planner uses a closed-world lexical analysis of direct calls across internal and external tests in both revisions, including exported bridges and tests called by tests. It can select just the reachable tests when the caller set is closed. Production references, methods, escaping function values, initialization or `TestMain` references, package-global writes, `go:linkname` or unresolved callers widen selection to the whole package.
  - **Tests must be independent.** This analysis bounds possible callers within the test sources. It cannot prove independence from test order, shared files, environment changes or external services. Put packages with hidden interactions in `tests.always_all`.
  - Standalone test deletions stay `build_only`; package-local `.s`/`.c`/`.h` native sources widen via transitive reverse closure instead of global fallback.
  - Requirement changes in the module's `go.mod`/`go.sum` widen only to packages linking a module whose version changed. Other `go.mod` changes run everything, as does any change once `go.mod` is listed under `files.global`.
  - Nested modules (`replace => ./nested`) and vendored Go files widen the packages that link them.
  - `-worktree` plans for the working tree on top of `HEAD`, without writing to the repository.
  - Records estimated test reduction and top widening causes in `plan.json` and `-summary`.
- `testimpact affected -index <index.json.gz> [-pkg <filter>] [-json] <query> ...`
  - Look up historical coverage by package, file, symbol or name (for example `internal/planfmt/planfmt.go::ReadPlan`). Results include uncertain and unindexed cases. Use `plan` for safe selection.
- `testimpact explain -tiers -index <index.json.gz>` shows cohort counts by tier, static cache eligibility and top blockers before runtime checks.
- `testimpact explain -plan <plan.json> [-pkg <filter>] [-index <index.json.gz>]`
  - Prints a human-readable explanation of test reduction, top widening causes, per-package modes and reasons, uncovered changed symbols and vacuous (zero-coverage) cohorts. Supply `-index` for tier counts.
- `testimpact shadow -plan <plan.json> -events <events.jsonl> [-summary <path>] [-fail-on-miss]`
  - Compares actual full test results from `testfast -events` against a shadow plan to detect any missed failures and optionally appends a Markdown report to `-summary`. The final `RunManifest` must match the plan digest, checkout, build identity, inventory and event counts. Incomplete, filtered or cached runs cannot validate a plan.
- `testimpact init` prints starter YAML. Add `-write` to create `.github/testtools.yaml` and `-force` to replace an existing file.
- `testimpact check-config -audit -suggest` prints suggested YAML for undeclared dependencies and process effects. Review it before merging into your config. Validate a saved suggestion with `testimpact check-config -config suggested.yaml`.
- `testimpact check-config [-config <path>] [-no-config] [-tags <tags>] [-audit [-strict] [-index <index.json.gz>]]`
  - Validates config syntax, globs, regexps, and checks that every referenced package pattern matches at least one package in the module. `-audit` reports undeclared capabilities such as subprocesses, file reads and process-global effects. Add `-strict` to fail on high-confidence findings.
- `testimpact version`

### Shared Repository Configuration (`.github/testtools.yaml`)
Both `testfast` and `testimpact` auto-discover `.github/testtools.yaml` (`.yml`), then `.testtools.yaml` (`.yml`) at the repository root unless `-config <path>` or `-no-config` is passed. Both YAML and JSON are accepted via [`goccy/go-yaml`](https://github.com/goccy/go-yaml) with strict unknown-field rejection. Built-in defaults (`files.default_ignore: true`, `tests.default_uncertain: true`) are **merged** unless explicitly disabled.

An editor JSON Schema is available at [`schemas/testtools.schema.json`](schemas/testtools.schema.json).

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/ggstaxx/tools/main/schemas/testtools.schema.json
version: 1

files:
  global:
    - .github/workflows/ci.yml
    - .github/actions/**
  ignore:
    - docs/**
    - "**/*.md"
  default_ignore: true

deps:
  binaries:
    cmd/helper:
      - internal/app/daemon
  assets:
    - match:
        - docs/plugins.md
        - testdata/shared/**
      packages:
        - internal/plugin
        - pkg/parser/...

tests:
  always_all:
    - e2e/...
    - internal/sys/makoenv
  uncertain:
    - "Homun"
    - "^TestFlaky"
  default_uncertain: true
  max_stale_commits: 20
  spot_percent: 5
  verdict_cache: false
  no_split:
    - internal/gpu/...
  part: 8s
  retry: 0
  strict_wait: false
```

## License
[MIT](LICENSE)
