#!/usr/bin/env bash
set -euo pipefail

# A clean, deterministic module with one pure cohort, independent of the PR diff.
tmp=$(mktemp -d "$RUNNER_TEMP/fixture.XXXXXX")
git init -q "$tmp/repo"
cd "$tmp/repo"
go mod init example.test/fixture
echo 'package p
func F() int { return 1 }' > p.go
echo 'package p
import "testing"
func TestF(t *testing.T) { if F() != 1 { t.Fatal("broken") } }' > p_test.go
git add .
git -c user.name=CI -c user.email=ci@example.test commit -qm fixture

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
