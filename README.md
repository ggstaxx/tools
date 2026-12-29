# ggstaxx/tools

Zero-dependency Go developer & CI acceleration tools for large multi-package Go repositories.

## Tools

### `cmd/testfast`
Runs Go package tests across multiple OS processes in parallel, compiling each package's test binary once and partitioning tests by historical duration while respecting OS command-line argument limits.

```bash
go install github.com/ggstaxx/tools/cmd/testfast@latest
```

Key flags:
- `-j <N>`: concurrent test processes (default `max(NumCPU/2, 2)`)
- `-part <duration>`: target duration per process partition (default `8s`)
- `-no-split <regexp>`: keep matching packages (e.g. heavy GPU/EGL `TestMain` suites) in a single process
- `-race`, `-short`, `-tags`, `-count`, `-timeout`, `-run`
- `-summary <path>` / `-title <heading>`: append Markdown timing & failure table (e.g. `$GITHUB_STEP_SUMMARY`)
- `-plan <plan.json>`: execute an impact plan (`all` / `select` / `build_only`, failing open to `all` on any mismatch)
- `-events <jsonl>`: emit structured per-test events (`pass`, `fail`, `skip`, `build_fail`, `panic`, `timeout`, `no_event`)
- `-cache <path>` / `-no-cache`: control per-module timing cache persistence

### `cmd/testimpact`
Process-level cohort dynamic coverage inverted index & Test Impact Analysis (TIA) for Go PRs.

```bash
go install github.com/ggstaxx/tools/cmd/testimpact@latest
```

Subcommands:
- `testimpact index [-config testimpact.json] [-shard <name>] [-j <N>] [-out <index.json.gz>] [pkgs...]`
  - Builds each package once with `-cover -covermode=count -coverpkg=./...`, partitions tests deterministically by `*_test.go` file into stable cohorts, runs each cohort in its own OS process with `-test.gocoverdir` (and an isolated scratch `GOCOVERDIR` for self-reexec child processes), and decodes nonzero blocks via `covdata textfmt` into enclosing AST declarations.
- `testimpact merge -out <merged.json.gz> <shard1.json.gz> ...`
  - Merges disjoint shard indexes for the same commit and build identity, remapping local IDs and unioning cross-shard hits.
- `testimpact plan [-config testimpact.json] -index <index.json.gz> -base <ref> -head <ref> [-mode impact|shadow] -out <plan.json> [pkgs...]`
  - Requires exact base commit + `BuildIdentity` match (`GOVERSION`, `GOOS`, `GOARCH`, `CGO_ENABLED`, `BuildTags`, `GOEXPERIMENT`, `GOWORK`); fails open to `full` on any mismatch.
  - Uses `git diff -z --name-status --no-renames` and the union of `BASE ∪ HEAD` package graphs (`Imports ∪ TestImports ∪ XTestImports` + `EmbedFiles`/`TestEmbedFiles`/`XTestEmbedFiles`). Only proven isolated function/method body edits consult the inverted index; structural changes widen via transitive reverse closure.
- `testimpact shadow -plan <plan.json> -events <events.jsonl> [-fail-on-miss]`
  - Compares actual full test results from `testfast -events` against a shadow plan to detect any missed failures.

### Repository Configuration (`-config testimpact.json`)
All repository-specific rules are configured declaratively via JSON (optional; defaults apply when omitted):

```json
{
  "unindexed_packages": ["e2e/core", "internal/sys/makoenv"],
  "executable_consumers": [
    {
      "binary": "cmd/helper",
      "consumers": ["internal/app/daemon"]
    }
  ],
  "non_import_assets": [
    {
      "exact": "docs/plugins.md",
      "consumers": ["internal/plugin"]
    },
    {
      "prefix": "testdata/shared/",
      "consumers": ["pkg/parser"]
    }
  ],
  "global_invalidation_exact": [".github/workflows/ci.yml"],
  "global_invalidation_prefixes": [".github/actions/"],
  "doc_only_exact": ["README.md", "CHANGELOG.md"],
  "doc_only_prefixes": ["docs/"],
  "uncertain_test_substrings": ["Homun"]
}
```
