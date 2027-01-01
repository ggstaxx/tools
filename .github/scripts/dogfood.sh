#!/usr/bin/env bash
set -euo pipefail

commit_fixture() {
  git add .
  git -c user.name=CI -c user.email=ci@example.test commit -qm "$1"
}

# A clean, deterministic module with one pure cohort, independent of the PR diff.
tmp=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/fixture.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}"
export GOPATH="${GOPATH:-$(go env GOPATH)}"
export HOME="$tmp/home"
export XDG_CACHE_HOME="$tmp/xdg"
mkdir -p "$HOME" "$XDG_CACHE_HOME"
unset GOWORK
git init -q "$tmp/repo"
cd "$tmp/repo"
go mod init example.test/fixture
echo 'package p
func F() int { return 1 }' > p.go
echo 'package p
import "testing"
func TestF(t *testing.T) { if F() != 1 { t.Fatal("broken") } }' > p_test.go
commit_fixture fixture

testimpact index -record-traces -verdict-dir "$tmp/local" -out "$tmp/index.gz"
testimpact affected -index "$tmp/index.gz" -json p.go > "$tmp/affected.json"
jq -e 'any(.symbols[][]; .tests == ["TestF"])' "$tmp/affected.json"
testimpact plan -index "$tmp/index.gz" -base HEAD -mode spot -spot-percent 100 -spot-seed fixture -out "$tmp/spot.json"
jq -e '.mode == "spot" and .spot_total_tests == 1' "$tmp/spot.json"
testfast -plan "$tmp/spot.json" -no-cache -events "$tmp/spot.jsonl"
jq -es 'any(.[]; .test == "TestF" and .spot_check and .status == "pass")' "$tmp/spot.jsonl"

testfast -cache "$tmp/export-times" -verdict-cache -verdict-dir "$tmp/local" -verdicts-out "$tmp/bundle.gz"
testfast -cache "$tmp/import-times" -verdicts-in "$tmp/bundle.gz" -verdict-dir "$tmp/fresh" \
  -verdict-check shadow -events "$tmp/import.jsonl" 2>&1 | tee "$tmp/import.log"
grep -F '1 cohort hits' "$tmp/import.log"
jq -es 'any(.[]; .test == "TestF" and .status == "pass" and (.cached | not))' "$tmp/import.jsonl"

testimpact explain -tiers -index "$tmp/index.gz" > "$tmp/tiers"
grep -Fx 'Total cohorts: 1' "$tmp/tiers"
grep -Fx 'tiers: 1 pure, 0 target_pure, 0 sandboxed, 0 nondet, 0 host_effectful, 0 unknown (1 cache-eligible)' "$tmp/tiers"
grep -Fx 'Top blockers (blocked cohorts):' "$tmp/tiers"

# The private index is keyed by checkout. A dirty first run must run everything.
echo 'package p
func F() int { return 1 + 0 }' > p.go
testimpact run -json > "$tmp/dirty.json"
jq -es 'length == 1 and (.[0] | .ok and .passed == 1 and .effective_mode == "full"
  and .index_action == "fallback" and (.fallback_reason | contains("dirty checkout")))' "$tmp/dirty.json"

# Build a two-edge dependency chain and an independent test for selection checks.
mkdir leaf mid far
echo 'package leaf
const X = 1' > leaf/l.go
echo 'package mid
import "example.test/fixture/leaf"
const Y = leaf.X' > mid/m.go
echo 'package far
import ("example.test/fixture/mid"; "testing")
func TestFar(t *testing.T) { if mid.Y != 1 { t.Fatal("broken") } }' > far/f_test.go
commit_fixture chain
testimpact index -out "$tmp/chain.gz"
gzip -dc "$tmp/chain.gz" | jq -e '.graph_snapshot_version == 1 and (.base_graph.pkg_nodes | length) > 0'
echo 'package p
func F() int { return 2 - 1 }' > p.go
commit_fixture edit
echo 'package p
func F() int { return 3 - 2 }' > p.go
commit_fixture rewrite

# HEAD is the requested base, two commits newer than the index.
testimpact plan -index "$tmp/chain.gz" -base HEAD -mode impact -out "$tmp/graph.json"
testimpact plan -index "$tmp/chain.gz" -base HEAD -mode impact -no-base-graph -out "$tmp/checkout.json"
cmp "$tmp/graph.json" "$tmp/checkout.json"
jq -e '.mode == "impact" and .stale_commits == 2 and .selected_total_tests == 1
  and .packages["example.test/fixture"].tests == ["TestF"]
  and .packages["example.test/fixture/far"].mode == "build_only"' "$tmp/graph.json"

testimpact run -json -index "$tmp/chain.gz" > "$tmp/pass.json"
jq -es 'length == 1 and (.[0] | .ok and .complete and .effective_mode == "impact" and .passed == 1)' "$tmp/pass.json"
echo 'package leaf
const X = 2' > leaf/l.go
testimpact run -json -index "$tmp/chain.gz" -depth 1 > "$tmp/depth.json"
jq -es 'length == 1 and (.[0] | .ok and .preflight and .complete == false
  and .omitted_count == 1 and .omitted_packages[0].package == "example.test/fixture/far")' "$tmp/depth.json"
if testimpact run -json -index "$tmp/chain.gz" > "$tmp/fail.json"; then
  echo 'TestFar mutant survived' >&2
  exit 1
fi
jq -es 'length == 1 and (.[0] | .ok == false and .effective_mode == "impact" and .failed == 1
  and any(.failures[]; .test == "TestFar" and .status == "fail"))' "$tmp/fail.json"

# Require a real asset suggestion, then feed it through the strict decoder.
echo hello > input.txt
echo 'package p
import ("os"; "testing")
func TestData(t *testing.T) { _, _ = os.ReadFile("input.txt") }' > audit_test.go
testimpact check-config -audit -suggest > "$tmp/suggested.yaml"
grep -F 'input.txt' "$tmp/suggested.yaml"
testimpact check-config -config "$tmp/suggested.yaml"

# Mutate the provider and require a real failure in the other workspace member.
git init -q "$tmp/work"
cd "$tmp/work"
mkdir provider consumer
(cd provider && go mod init example.test/provider)
(cd consumer && go mod init example.test/consumer)
go work init ./provider ./consumer
echo 'package provider
func Value() int { return 1 }' > provider/p.go
echo 'package consumer
import ("example.test/provider"; "testing")
func TestAcross(t *testing.T) { if provider.Value() != 1 { t.Fatal("broken") } }' > consumer/c_test.go
commit_fixture workspace
testimpact index -workspace -out "$tmp/work.gz"
gzip -dc "$tmp/work.gz" | jq -e '.scope == "workspace" and (.workspace_modules | length) == 2
  and (.cohorts | length) == 1 and all(.cohorts[]; .cache_eligible == false)'
echo 'package provider
func Value() int { return 2 }' > provider/p.go
commit_fixture mutant
testimpact plan -workspace -index "$tmp/work.gz" -base HEAD^1 -out "$tmp/work.json"
jq -e '.scope == "workspace" and .mode == "impact" and .selected_total_tests == 1' "$tmp/work.json"
if testfast -workspace -plan "$tmp/work.json" -no-cache -retry 0 -events "$tmp/work.jsonl"; then
  echo 'Cross-module mutant survived' >&2
  exit 1
fi
jq -es 'any(.[]; .status == "run_manifest" and .plan_mode == "impact" and .completed)
  and any(.[]; .package == "example.test/consumer" and .test == "TestAcross" and .status == "fail")' "$tmp/work.jsonl"
