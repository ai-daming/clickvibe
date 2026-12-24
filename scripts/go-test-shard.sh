#!/usr/bin/env bash
set -euo pipefail

# Usage: scripts/go-test-shard.sh <shard_index> <shard_total> <pkg> [go test flags...]
# Deterministically partitions top-level tests of <pkg> into <shard_total>
# disjoint shards whose union equals the full top-level test set.

shard_index="${1:?shard_index required (0-based)}"
shard_total="${2:?shard_total required}"
pkg="${3:?package required}"
shift 3

if ! [[ "$shard_index" =~ ^[0-9]+$ && "$shard_total" =~ ^[0-9]+$ ]] || (( shard_total < 1 || shard_index >= shard_total )); then
  echo "invalid shard: index=$shard_index total=$shard_total" >&2
  exit 2
fi

all_tests=()
while IFS= read -r name; do
  if [[ -n "$name" ]]; then
    all_tests+=("$name")
  fi
done < <(go test -list '^(Test|Example|Fuzz)' "$pkg" | grep -E '^(Test|Example|Fuzz)[A-Za-z0-9_]*$' | LC_ALL=C sort -u)

total="${#all_tests[@]}"
if (( total == 0 )); then
  echo "no tests discovered in $pkg" >&2
  exit 1
fi

selected=()
for (( i = shard_index; i < total; i += shard_total )); do
  selected+=("${all_tests[$i]}")
done

if (( ${#selected[@]} == 0 )); then
  echo "shard $((shard_index + 1))/$shard_total of $pkg has 0 tests (total=$total); skipping"
  exit 0
fi

pattern="^($(IFS='|'; echo "${selected[*]}"))$"
echo "Running shard $((shard_index + 1))/$shard_total of $pkg: ${#selected[@]}/$total top-level tests"
exec go test "$@" -run "$pattern" "$pkg"
