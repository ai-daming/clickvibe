#!/usr/bin/env bash
# Emit the canonical single-line CI reuse probe (#1211).
#
# Usage: scripts/ci-probe.sh <probe-file>
#
# The probe is recorded by every reusable CI job immediately after checkout,
# before any setup step mutates the environment. One line
#
#   ci-reuse-probe v1 <compact json with sorted keys>
#
# binds the facts a later push run must re-verify before it may skip its
# own heavy steps:
#   - tree/head/event/run/attempt: which checkout and which exact run
#     attempt recorded the line (the log is fetched per exact job id, and
#     these fields must match the run the decision re-fetched, so a probe
#     line can never be attributed to a different run);
#   - image_os/image_version/kernel/os/runner_os/runner_arch/runner_environment:
#     the runner environment identity;
#   - go/node/npm/git/bwrap: the tool versions the image ambiently ships
#     (redundant with image_version equality, kept as a cross-check).
#
# The tree field is the git tree of the actual checkout, obtained from git
# itself: it is the direct evidence of what the historical run tested, not
# a reconstruction from SHAs or branch names.
#
# Output goes to stdout and, when a file argument is given, to that file.
# The script fails loudly if the checkout tree cannot be read: a probe
# without the checkout tree is worthless as evidence.
set -uo pipefail

usage() {
  echo "usage: $0 <probe-file>" >&2
  exit 2
}

[ $# -eq 1 ] || usage
probe_file=$1

tree=$(git rev-parse 'HEAD^{tree}' 2>/dev/null) || {
  echo "ci-probe: cannot read the checkout tree; probe not recorded" >&2
  exit 1
}
head_sha=$(git rev-parse HEAD 2>/dev/null) || head_sha=""

kernel=$(uname -r 2>/dev/null) || kernel=""
os_pretty=$(sed -n 's/^PRETTY_NAME="\{0,1\}\(.*[^"]\)"\{0,1\}$/\1/p' /etc/os-release 2>/dev/null | head -n1) || os_pretty=""
go_version=$(go version 2>/dev/null) || go_version=""
go_version=${go_version#go version } ; go_version=${go_version%% *}
node_version=$(node --version 2>/dev/null) || node_version=""
npm_version=$(npm --version 2>/dev/null) || npm_version=""
git_version=$(git --version 2>/dev/null) || git_version=""
git_version=${git_version#git version } ; git_version=${git_version%% *}
bwrap_version=$(/usr/bin/bwrap --version 2>/dev/null) || bwrap_version=""
bwrap_version=${bwrap_version#* } ; bwrap_version=${bwrap_version%% *}

line=$(python3 - "$tree" "$head_sha" "$kernel" "$os_pretty" \
  "$go_version" "$node_version" "$npm_version" "$git_version" \
  "$bwrap_version" \
  "${RUNNER_OS:-}" "${RUNNER_ARCH:-}" "${RUNNER_ENVIRONMENT:-}" \
  "${ImageOS:-}" "${ImageVersion:-}" \
  "${GITHUB_EVENT_NAME:-}" "${GITHUB_RUN_ID:-}" "${GITHUB_RUN_ATTEMPT:-}" \
  <<'PY'
import json, sys
keys = ("tree", "head", "kernel", "os", "go", "node", "npm", "git", "bwrap",
        "runner_os", "runner_arch", "runner_environment", "image_os",
        "image_version", "event", "run", "attempt")
d = dict(zip(keys, (v.strip() for v in sys.argv[1:])))
print(json.dumps(d, sort_keys=True, separators=(",", ":")))
PY
) || {
  echo "ci-probe: canonical probe line unavailable (python3 failed)" >&2
  exit 1
}

printf 'ci-reuse-probe v1 %s\n' "$line"
printf 'ci-reuse-probe v1 %s\n' "$line" >"$probe_file" || {
  echo "ci-probe: cannot write probe file $probe_file" >&2
  exit 1
}
