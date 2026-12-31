# ggstaxx/tools

Lightweight Go developer & CI acceleration tools for large multi-package Go repositories.

## Install

### GitHub Actions (Recommended for CI)
Downloads the matching prebuilt binary archive (`linux`/`darwin`/`windows`, `amd64`/`arm64`), verifies its SHA-256 against `checksums.txt`, and puts `testfast` and `testimpact` on `PATH`:

```yaml
- uses: ggstaxx/tools@v0.4.0
# Optional inputs:
#   with:
#     version: v0.4.0   # defaults to the action ref tag (if v*), otherwise latest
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

---

## Tools

### `cmd/testfast`
Runs Go package tests across multiple OS processes in parallel, compiling each package's test binary once and streaming compiled parts immediately into a Longest-Processing-Time priority pool while respecting OS command-line argument limits and smoothing historical durations with EMA.

Key flags:
- `-j <N>` / `-build-jobs <N>`: concurrent test processes (default `max(NumCPU/2, 2)`) and concurrent `go test -c` build workers
- `-part <duration>`: target duration per process partition (default `8s`, overrides `tests.part` in config)
- `-no-split <regexp>`: keep matching packages (e.g. heavy GPU/EGL `TestMain` suites) in a single process (additive with `tests.no_split` in config)
- `-retry <N>`: automatically retry failing tests up to `N` times and report passing retries as `flaky` (overrides `tests.retry` in config)
- `-failfast`: stop starting new builds and test parts after the first failure
- `-config <path>` / `-no-config`: repository config path (auto-discovers `.github/testtools.yaml` / `.testtools.yaml` if omitted)
- `-race`, `-short`, `-tags`, `-count`, `-timeout`, `-run`, `-slowest`, `-strict-wait`, `-version`
- `-summary <path>` / `-title <heading>`: append Markdown timing, failure & flaky table (e.g. `$GITHUB_STEP_SUMMARY`)
- `-junit <path>`: write JUnit XML test report grouped by package
- `-gha-annotations`: emit GitHub Actions `::error`/`::warning` workflow annotations
- `-plan <plan.json>`: execute an impact plan (`all` / `select` / `build_only`, failing open to `all` on any mismatch)
- `-events <jsonl>`: emit structured per-test events (`pass`, `fail`, `skip`, `flaky`, `build_fail`, `panic`, `timeout`, `no_event`)
- `-cache <path>` / `-no-cache`: control per-module EMA timing cache persistence (automatically prunes deleted tests on full runs)

### `cmd/testimpact`
Process-level cohort dynamic coverage inverted index & Test Impact Analysis (TIA) for Go PRs, supporting both root and subdirectory `go.mod` modules.

Subcommands:
- `testimpact index [-prev <prev.json.gz>] [-config <path>] [-no-config] [-shard <name>] [-j <N>] [-out <index.json.gz>] [pkgs...]`
  - Builds each package once with `-cover -covermode=count -coverpkg=./...`, partitions tests deterministically by `*_test.go` file into stable cohorts, runs each cohort in its own OS process with `-test.gocoverdir` (and an isolated scratch `GOCOVERDIR` for self-reexec child processes), and decodes nonzero blocks via `covdata textfmt` into enclosing AST declarations. Records `config_digest` over index-affecting config rules.
  - Passing `-prev <prev.json.gz>` enables sound incremental indexing: unchanged packages with no dirty transitive dependencies reuse their previous cohorts and symbol hits directly.
- `testimpact merge -out <merged.json.gz> <shard1.json.gz> ...`
  - Merges disjoint shard indexes for the same commit, build identity, config digest, and coverpkg, remapping local IDs and unioning cross-shard hits.
- `testimpact plan [-config <path>] [-no-config] -index <index.json.gz> -base <ref> -head <ref> [-max-stale-commits N] [-mode impact|shadow] -out <plan.json> [-summary <path>] [pkgs...]`
  - Requires `BuildIdentity` + `ConfigDigest` match and either exact `base` commit match or an ancestor index within `-max-stale-commits` (default `20`; `0` enforces exact match), bridging `index..head` soundly; fails open to `full` on any mismatch.
  - Uses `git diff -z --name-status --no-renames` and the union of `BASE ∪ HEAD` package graphs (`Imports ∪ TestImports ∪ XTestImports` + `EmbedFiles`/`TestEmbedFiles`/`XTestEmbedFiles`). Only proven isolated function/method body edits consult the inverted index; standalone test deletions stay `build_only`; package-local `.s`/`.c`/`.h` native sources widen via transitive reverse closure instead of global fallback.
  - Records estimated test reduction and top widening causes in `plan.json` and `-summary`.
- `testimpact explain -plan <plan.json> [-pkg <filter>]`
  - Prints a human-readable explanation of test reduction, top widening causes, and per-package modes/reasons.
- `testimpact shadow -plan <plan.json> -events <events.jsonl> [-summary <path>] [-fail-on-miss]`
  - Compares actual full test results from `testfast -events` against a shadow plan to detect any missed failures and optionally appends a Markdown report to `-summary`.
- `testimpact check-config [-config <path>] [-no-config] [-tags <tags>]`
  - Validates config syntax, globs, regexps, and checks that every referenced package pattern matches at least one package in the module (catching typos in CI).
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
  no_split:
    - internal/gpu/...
  part: 8s
  retry: 0
  strict_wait: false
```
