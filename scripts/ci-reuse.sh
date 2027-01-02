#!/usr/bin/env bash
# Decide whether a dev/main push CI job may reuse the fully successful
# result of the verifiably equivalent pre-merge PR run (#1211).
#
# Usage: scripts/ci-reuse.sh <exact-job-name> <probe-file>
#
# Trust chain — every reusable fact is anchored in GitHub's own platform
# records, not in anything a PR can forge:
#
#   A. Landing attribution. The pushed sha is fetched from the commits API;
#      it must be a two-parent merge whose subject names PR #N (a discovery
#      hint only), and the pulls API must confirm for that exact N:
#      merged=true, merge_commit_sha == pushed sha (GitHub's own binding of
#      the PR to this landing commit), head.sha == second parent,
#      head/base repo == this repository and base.ref == the pushed branch.
#   B. Platform anchor via referenced_workflows. The exact attempt of the
#      selected source run must carry exactly one entry in its
#      referenced_workflows — computed by GitHub from the caller file's
#      actual uses: at the event commit and therefore not self-reportable:
#        path == "<repo>/.github/workflows/witness.yml@<synthetic sha>"
#        sha  == <synthetic sha>
#        ref  == refs/pull/<N>/merge
#      The anchor's sha is the SYNTHETIC merge commit GitHub created for
#      that exact PR (the commit its refs/pull/<N>/merge ref pointed at
#      when the run executed) — never assumed to be the landing commit.
#      The synthetic commit is then verified through the commits API: a
#      two-parent merge whose second parent is the PR head and whose tree
#      equals the landing commit's tree, so a same-path call from another
#      repo, an external or fixed-SHA call, a ref of another PR, a
#      manual/branch invocation, or a re-merge that produced different
#      content is rejected. Three SHAs stay distinct facts throughout:
#      PR_HEAD_SHA (landing second parent), SYNTHETIC_SHA (anchor sha) and
#      LANDING_SHA (the pushed commit); the anchor sha is never compared
#      with the landing sha.
#   C. Caller and callee content binding. The landing checkout's own
#      ci.yml must invoke the witness relatively (uses: ./…, no other
#      witness reference anywhere), and both the caller ci.yml and the
#      callee witness.yml fetched from the API at the SYNTHETIC sha — the
#      exact commit the historical run executed — must be byte-identical
#      to the landing checkout's own files. Only then does the platform
#      anchor prove that the run's caller content is exactly this landing
#      tree's caller content.
#   D. Exact run/attempt. Only the latest run (highest id) of
#      event=pull_request, path=ci.yml, head_sha == PR head is considered;
#      it must be completed, successful, on the PR head branch and this
#      repository. Older successful runs are never scanned; the synthetic
#      merge commit must be exactly the pushed sha with the PR head as its
#      second parent, so a PR re-merged onto another base cannot match.
#   E. Exact job/shard identity. The attempt's job listing must contain
#      the job name exactly once, bound to run id, attempt and head sha,
#      completed and successful with every step concluded success and no
#      empty step list.
#   F. Historical checkout + environment. The probe step is bound first
#      through the structured jobs API of the exact attempt: exactly one
#      step named "Record CI reuse probe", concluded success, with a
#      unique step number. Only that step's own log is fetched from the
#      official /actions/jobs/{job}/steps/{step}/logs endpoint — never the
#      whole job log — and must carry exactly one canonical
#      ci-reuse-probe v1 line whose run/attempt/event match the bound
#      attempt, whose head field is the SYNTHETIC merge commit (what a
#      pull_request checkout actually contains) and whose tree field —
#      the tree git actually checked out — equals the landing commit's
#      API tree and the current job's own probe tree. The consuming job
#      then compares its own measured probe with the historical probe on
#      every environment field.
#
# The script never exits nonzero: any query failure, timeout, missing
# evidence or unexpected shape falls back to running the heavy steps
# normally (skip=false), with the reason on stderr, in the step outputs
# and in the job summary. A fallback that then fails makes the job — and
# the run — genuinely fail.
set -uo pipefail

job_name=${1:?usage: ci-reuse.sh <job-name> <probe-file>}
probe_file=${2:?usage: ci-reuse.sh <job-name> <probe-file>}
repo=${GITHUB_REPOSITORY:-}
sha=${GITHUB_SHA:-}
branch=${GITHUB_REF_NAME:-}
event=${GITHUB_EVENT_NAME:-}
api=${GITHUB_API_URL:-https://api.github.com}
token=${GITHUB_TOKEN:-}
out_file=${GITHUB_OUTPUT:-}
summary_file=${GITHUB_STEP_SUMMARY:-}
workflow_path=.github/workflows/ci.yml
callee_path=.github/workflows/witness.yml
probe_prefix='ci-reuse-probe v1 '
root_dir=${GITHUB_WORKSPACE:-$(cd "$(dirname "$0")/.." && pwd)}
tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/ci-reuse.XXXXXX") || tmpdir=""
trap 'rm -rf "$tmpdir"' EXIT

skip=false
reason=''

emit() {
  # $1 = reason (single line, bounded)
  reason=$1
  if [ -n "$out_file" ]; then
    {
      printf 'skip=%s\n' "$skip"
      printf 'reason=%s\n' "$reason"
    } >>"$out_file" || true
  fi
  echo "ci-reuse: decision for [$job_name]: skip=$skip reason: $reason" >&2
  echo "ci-reuse: pushed-sha=$sha branch=$branch event=$event" >&2
  if [ -n "$summary_file" ]; then
    {
      printf '\n### CI reuse decision: %s\n\n' "$job_name"
      if [ "$skip" = true ]; then
        printf -- '- Decision: **reused** a verified pre-merge check (heavy steps skipped with evidence).\n'
        printf -- '- Source run: [%s (attempt %s)](%s/attempts/%s) — job `%s` (id %s)\n' \
          "$src_run_id" "$src_attempt" "$src_run_url" "$src_attempt" "$src_job_name" "$src_job_id"
        printf -- '- Platform anchor: `referenced_workflows` = `%s` on `refs/pull/%s/merge` — the caller content is byte-bound to this landing tree.\n' \
          "$anchor_path" "$src_pr_number"
        printf -- '- Verified: PR #%s merged into %s (merge_commit_sha == %s), checkout tree `%s`, environment probe equal, all steps successful.\n' \
          "$src_pr_number" "$branch" "$sha" "$src_tree"
        printf -- '- The skipped steps carry no new test records; the conclusions above point at the original run.\n'
      else
        printf -- '- Decision: **fallback** — ran the real checks (no reuse). Reason: %s\n' "$reason"
      fi
    } >>"$summary_file" || true
  fi
}

src_run_id='' ; src_attempt='' ; src_run_url='' ; src_job_name='' ; src_job_id=''
src_pr_number='' ; src_tree='' ; anchor_path=''
# Three distinct facts (see B): never collapsed into one variable.
landing_sha=$sha
pr_head_sha=''
synthetic_sha=''
probe_step_name='Record CI reuse probe'

# Bail out with a fallback reason. Never exits nonzero.
fallback() { emit "$1"; exit 0; }

# --- Guard: only push runs on dev/main may consume reuse -------------------
case "$event" in
  push) ;;
  *) fallback "event is $event, not push; reuse is push-only" ;;
esac
case "$branch" in
  dev|main) ;;
  *) fallback "branch $branch is not dev/main" ;;
esac
[ -n "$repo" ] && [ -n "$sha" ] || fallback "GITHUB_REPOSITORY/GITHUB_SHA unset"

# --- Probe of the current job (measured here, in this very job) ------------
[ -r "$probe_file" ] || fallback "own probe file $probe_file missing or unreadable"
own_probe_line=$(grep -F "$probe_prefix" "$probe_file" 2>/dev/null | head -n1)
[ -n "$own_probe_line" ] || fallback "own probe file carries no canonical probe line"
json_probe() { # extract the json object from a probe line
  python3 - "$1" <<'PY'
import json, sys
line = sys.argv[1].strip()
prefix = "ci-reuse-probe v1 "
if not line.startswith(prefix) or line.count(prefix) != 1:
    sys.exit(1)
print(json.dumps(json.loads(line[len(prefix):]), sort_keys=True, separators=(",", ":")))
PY
}

own_probe=$(json_probe "$own_probe_line") || fallback "own probe line unparseable"

env_probe() { # print the environment subset of a probe json
  python3 - "$1" <<'PY'
import json, sys
d = json.loads(sys.argv[1])
env = {k: d.get(k) for k in (
    "runner_os", "runner_arch", "runner_environment", "image_os",
    "image_version", "kernel", "os", "go", "node", "npm", "git", "bwrap")}
print(json.dumps(env, sort_keys=True, separators=(",", ":")))
PY
}

# --- HTTP helper: bounded retries, never leaks the token -------------------
http() { # http <path> <outfile> -> prints http_code, '' on hard failure
  local path=$1 out=$2 code='' attempt_num=0
  while [ $attempt_num -lt 3 ]; do
    attempt_num=$((attempt_num + 1))
    code=$(curl -sS -L --max-time 20 -o "$out" \
      ${token:+-H "Authorization: Bearer $token"} \
      -H 'Accept: application/vnd.github+json' \
      -H 'X-GitHub-Api-Version: 2022-11-28' \
      -w '%{http_code}' "$api$path" 2>"$tmpdir/curl.err") || code=''
    case "$code" in
      200) printf '%s' "$code"; return 0 ;;
      000|5??)
        sleep 1
        ;;
      *)
        printf '%s' "$code"
        return 1
        ;;
    esac
  done
  printf '%s' "$code"
  return 1
}

# --- A. Landing attribution -------------------------------------------------
code=$(http "/repos/$repo/commits/$sha" "$tmpdir/landing.json") || {
  fallback "landing commit query failed (http $code)"
}
landing_parents=$(python3 -c '
import json,sys
c=json.load(open(sys.argv[1]))
p=[x["sha"] for x in c["parents"]]
print(c["commit"]["tree"]["sha"]); print(len(p))
print("\n".join(p))
' "$tmpdir/landing.json" 2>/dev/null) || fallback "landing commit json unparseable"
landing_tree=$(printf '%s\n' "$landing_parents" | sed -n '1p')
parent_count=$(printf '%s\n' "$landing_parents" | sed -n '2p')
pr_head_sha=$(printf '%s\n' "$landing_parents" | sed -n '4p')
landing_second_parent=$pr_head_sha
case "$parent_count" in
  2) ;;
  *) fallback "pushed commit has $parent_count parents; only two-parent merge commits of merged PRs may reuse" ;;
esac

subject=$(python3 -c '
import json,sys
print(json.load(open(sys.argv[1]))["commit"]["message"].splitlines()[0])
' "$tmpdir/landing.json" 2>/dev/null) || fallback "landing commit subject unreadable"
pr_number=$(printf '%s' "$subject" | sed -n 's/^Merge pull request #\([0-9][0-9]*\) from .*/\1/p')
[ -n "$pr_number" ] || fallback "pushed commit subject does not name a merged PR (hint only, but required for discovery)"

code=$(http "/repos/$repo/pulls/$pr_number" "$tmpdir/pr.json") || {
  fallback "PR #$pr_number query failed (http $code)"
}
pr_verdict=$(python3 -c '
import json,sys
p=json.load(open(sys.argv[1]))
def s(k): return p.get(k) or ""
h=p.get("head") or {}; b=p.get("base") or {}
print(p.get("number",""))
print("merged" if p.get("merged") is True else "not-merged")
print(p.get("merge_commit_sha") or "")
print((h.get("sha") or ""))
print(((h.get("repo") or {}).get("full_name") or ""))
print((b.get("ref") or ""))
print(((b.get("repo") or {}).get("full_name") or ""))
print((h.get("ref") or ""))
' "$tmpdir/pr.json" 2>/dev/null) || fallback "PR json unparseable"
IFS=$'\t' read -r v_num v_merged v_merge_sha v_head_sha v_head_repo v_base_ref v_base_repo v_head_ref <<EOF2
$(printf '%s\n' "$pr_verdict" | python3 -c 'import sys; print("\t".join(sys.stdin.read().splitlines()[:8]))')
EOF2
[ "$v_num" = "$pr_number" ] || fallback "PR record mismatch (number)"
[ "$v_merged" = "merged" ] || fallback "PR #$pr_number is not merged"
[ "$v_merge_sha" = "$sha" ] || fallback "PR #$pr_number merge_commit_sha ($v_merge_sha) is not the pushed sha"
[ "$v_head_sha" = "$pr_head_sha" ] || fallback "PR #$pr_number head.sha is not the landing second parent"
src_pr_number=$pr_number
[ "$v_head_repo" = "$repo" ] && [ "$v_base_repo" = "$repo" ] || fallback "PR #$pr_number is not fully inside this repository"
[ "$v_base_ref" = "$branch" ] || fallback "PR #$pr_number targeted $v_base_ref, not $branch"

# --- D. Latest PR run for this head sha --------------------------------------
code=$(http "/repos/$repo/actions/runs?head_sha=$pr_head_sha&event=pull_request&per_page=100" \
  "$tmpdir/runs.json") || fallback "run listing query failed (http $code)"
run_pick=$(python3 -c '
import json,sys
d=json.load(open(sys.argv[1]))
runs=d.get("workflow_runs") or []
best=None
for r in runs:
    if r.get("path") != sys.argv[2]:
        continue
    if best is None or (r.get("id") or 0) > best["id"]:
        best={"id":r.get("id"),"path":r.get("path"),"event":r.get("event"),
              "status":r.get("status"),"conclusion":r.get("conclusion"),
              "run_attempt":r.get("run_attempt"),"head_branch":r.get("head_branch"),
              "head_sha":r.get("head_sha"),
              "head_repo":((r.get("head_repository") or {}).get("full_name") or ""),
              "html_url":r.get("html_url") or "",
              "prs":[p.get("number") for p in (r.get("pull_requests") or [])]}
print(json.dumps(best, sort_keys=True))
' "$tmpdir/runs.json" "$workflow_path" 2>/dev/null) || fallback "run listing json unparseable"
[ "$run_pick" != "null" ] || fallback "no $workflow_path run with event=pull_request for head $pr_head_sha"
IFS=$'\t' read -r src_run_id src_attempt r_status r_conclusion r_head_branch r_head_sha r_head_repo src_run_url r_event <<EOF2
$(python3 -c '
import json,sys
r=json.loads(sys.argv[1])
for k in ("id","run_attempt","status","conclusion","head_branch","head_sha","head_repo","html_url","event"):
    v=r.get(k)
    if k=="html_url":
        print((v or "").replace(" ","%20"))
    else:
        print(v if v is not None else "-")
' "$run_pick" | python3 -c 'import sys; print("\t".join(sys.stdin.read().splitlines()))')
EOF2
r_prs=$(python3 -c '
import json,sys
r=json.loads(sys.argv[1])
print(",".join(str(n) for n in (r.get("prs") or []) if n is not None))
' "$run_pick")
[ "$r_status" = "completed" ] || fallback "latest PR run $src_run_id is $r_status, not completed"
[ "$r_conclusion" = "success" ] || fallback "latest PR run $src_run_id concluded $r_conclusion (no reuse of older runs)"
[ "$r_head_branch" = "$v_head_ref" ] || fallback "latest PR run head_branch $r_head_branch is not the PR head ref"
[ "$r_head_sha" = "$pr_head_sha" ] || fallback "latest PR run head_sha mismatch"
[ "$r_head_repo" = "$repo" ] || fallback "latest PR run came from $r_head_repo"
# Cheap consistency check only: post-merge runs normally carry
# pull_requests=[]. Attribution itself comes from the platform anchor below.
if [ -n "$r_prs" ]; then
  case ",$r_prs," in
    *",$pr_number,"*) ;;
    *) fallback "latest PR run attributes itself to PRs [$r_prs], not #$pr_number" ;;
  esac
fi

# --- B. Platform anchor: referenced_workflows on the exact attempt -----------
code=$(http "/repos/$repo/actions/runs/$src_run_id/attempts/$src_attempt" \
  "$tmpdir/runattempt.json") || fallback "source run attempt query failed (http $code)"
anchor_verdict=$(python3 - "$tmpdir/runattempt.json" "$repo" "$pr_number" "$callee_path" "$src_run_id" "$src_attempt" <<'PY'
import json, sys, re
try:
    d = json.load(open(sys.argv[1]))
except Exception:
    print("source run attempt json unparseable"); sys.exit(0)
try:
    rid = int(d.get("id")); att = int(d.get("run_attempt"))
except Exception:
    print("source run attempt record lacks id/run_attempt"); sys.exit(0)
if rid != int(sys.argv[5]) or att != int(sys.argv[6]):
    print(f"attempt record names run {rid} attempt {att}, not the bound {sys.argv[5]}/{sys.argv[6]}")
    sys.exit(0)
rw = d.get("referenced_workflows")
if rw is None:
    print("run carries no referenced_workflows field; this anchor requires a witness reusable workflow"); sys.exit(0)
if not isinstance(rw, list):
    print("referenced_workflows is not a list"); sys.exit(0)
if len(rw) != 1:
    print(f"referenced_workflows has {len(rw)} entries; exactly one relative callee is required")
    sys.exit(0)
e = rw[0]
if not isinstance(e, dict) or not e.get("path") or not e.get("sha") or not e.get("ref"):
    print("referenced_workflows entry lacks path/sha/ref"); sys.exit(0)
repo, pr, callee = sys.argv[2], sys.argv[3], sys.argv[4]
# path is "<repo>/<callee>@<sha of the commit the callee resolved at>";
# that sha is the PR's synthetic merge commit, NOT the landing commit.
m = re.fullmatch(re.escape(repo) + r"/" + re.escape(callee) + r"@([0-9a-f]{40})", e["path"])
if not m:
    print(f"anchor path {e['path']} is not {repo}/{callee}@<40-hex sha> (same-path call from another repo, external or non-commit form)")
    sys.exit(0)
if e["sha"] != m.group(1):
    print("anchor sha field disagrees with the sha embedded in anchor path")
    sys.exit(0)
if e["ref"] != f"refs/pull/{pr}/merge":
    print(f"anchor ref {e['ref']} is not refs/pull/{pr}/merge (not this PR's synthetic merge)")
    sys.exit(0)
print("ok")
print(m.group(1))
PY
) || anchor_verdict="anchor validator failed"
[ "$(printf '%s\n' "$anchor_verdict" | sed -n '1p')" = "ok" ] || \
  fallback "referenced_workflows anchor rejected: $(printf '%s\n' "$anchor_verdict" | sed -n '1p')"
synthetic_sha=$(printf '%s\n' "$anchor_verdict" | sed -n '2p')
anchor_path="$repo/$callee_path@$synthetic_sha"

# --- B2. The synthetic commit is real, this PR's merge, same content ------
code=$(http "/repos/$repo/commits/$synthetic_sha" "$tmpdir/synthetic.json") || {
  fallback "synthetic anchor commit query failed (http $code)"
}
synthetic_verdict=$(python3 - "$tmpdir/synthetic.json" <<'PY'
import json, sys
try:
    c = json.load(open(sys.argv[1]))
except Exception:
    print("synthetic commit json unparseable"); sys.exit(0)
p = [x["sha"] for x in (c.get("parents") or [])]
print(c["commit"]["tree"]["sha"])
print(len(p))
print("\n".join(p))
PY
) || synthetic_verdict="synthetic commit parse failed"
synthetic_tree=$(printf '%s\n' "$synthetic_verdict" | sed -n '1p')
syn_parent_count=$(printf '%s\n' "$synthetic_verdict" | sed -n '2p')
syn_parents2=$(printf '%s\n' "$synthetic_verdict" | sed -n '4p')
[ "$syn_parent_count" = "2" ] || fallback "anchor sha $synthetic_sha resolves to a $syn_parent_count-parent commit, not this PR's synthetic merge"
[ "$syn_parents2" = "$pr_head_sha" ] || fallback "anchor sha $synthetic_sha is not a merge of PR head $pr_head_sha"
[ "$synthetic_tree" = "$landing_tree" ] || fallback "anchor synthetic commit tree $synthetic_tree differs from landing tree $landing_tree (the run executed different content)"

# --- C. Caller and callee content binding ------------------------------------
caller_file="$root_dir/$workflow_path"
callee_file="$root_dir/$callee_path"
[ -r "$caller_file" ] || fallback "caller ci.yml not readable at $root_dir"
caller_verdict=$(python3 - "$caller_file" <<'PY'
import sys
try:
    lines = open(sys.argv[1], encoding="utf-8").read().splitlines()
except Exception:
    print("caller ci.yml unreadable"); sys.exit(0)
hits = [l.strip() for l in lines if l.strip().startswith("uses:") and "witness.yml" in l]
if len(hits) != 1:
    print(f"caller references witness.yml {len(hits)} times; exactly one relative uses: required"); sys.exit(0)
if hits[0] != "uses: ./.github/workflows/witness.yml":
    print(f"caller invokes the witness as [{hits[0]}]; only the relative same-commit form ./ is acceptable")
    sys.exit(0)
print("ok")
PY
) || caller_verdict="caller validator failed"
[ "$caller_verdict" = "ok" ] || fallback "caller content binding rejected: $caller_verdict"
[ -r "$callee_file" ] || fallback "local callee witness.yml not readable at $root_dir"
for bound_path in "$workflow_path" "$callee_path"; do
  code=$(http "/repos/$repo/contents/$bound_path?ref=$synthetic_sha" "$tmpdir/bound.json") || {
    fallback "$bound_path at anchor sha $synthetic_sha query failed (http $code)"
  }
  python3 - "$tmpdir/bound.json" "$tmpdir/bound.remote" <<'PY' || fallback "$bound_path content json unparseable"
import base64, json, sys
d = json.load(open(sys.argv[1]))
if d.get("encoding") != "base64" or not isinstance(d.get("content"), str):
    sys.exit(1)
open(sys.argv[2], "wb").write(base64.b64decode("".join(d["content"].split())))
PY
  cmp -s "$root_dir/$bound_path" "$tmpdir/bound.remote" || \
    fallback "$bound_path at anchor sha $synthetic_sha differs from the landing checkout's own file"
done

# --- E. Exact job on the exact attempt ---------------------------------------
code=$(http "/repos/$repo/actions/runs/$src_run_id/attempts/$src_attempt/jobs?per_page=100" \
  "$tmpdir/jobs.json") || fallback "attempt jobs query failed (http $code)"
job_pick=$(python3 -c '
import json,sys
name=sys.argv[2]
d=json.load(open(sys.argv[1]))
hits=[j for j in (d.get("jobs") or []) if j.get("name")==name]
out=[]
for j in hits:
    out.append({"id":j.get("id"),"run_id":j.get("run_id"),"run_attempt":j.get("run_attempt"),
                "head_sha":j.get("head_sha"),"status":j.get("status"),"conclusion":j.get("conclusion"),
                "steps":[(s.get("number"),s.get("name"),s.get("conclusion")) for s in (j.get("steps") or [])]})
print(json.dumps(out, sort_keys=True))
' "$tmpdir/jobs.json" "$job_name" 2>/dev/null) || fallback "attempt jobs json unparseable"
job_count=$(python3 -c 'import json,sys; print(len(json.loads(sys.argv[1])))' "$job_pick")
[ "$job_count" = "1" ] || fallback "attempt has $job_count jobs named [$job_name]; exactly one required"
job_bad=$(python3 -c '
import json,sys
j=json.loads(sys.argv[1])[0]
run_id=int(sys.argv[3]); attempt=int(sys.argv[4]); hs=sys.argv[5]
bad=[]
if j.get("run_id")!=run_id: bad.append("run_id")
if j.get("run_attempt")!=attempt: bad.append("run_attempt")
if j.get("head_sha")!=hs: bad.append("head_sha")
if j.get("status")!="completed": bad.append("status="+str(j.get("status")))
if j.get("conclusion")!="success": bad.append("conclusion="+str(j.get("conclusion")))
steps=j.get("steps") or []
if not steps: bad.append("job carries an empty step list")
for n,name,c in steps:
    if c!="success": bad.append("step %s (%s)=%s"%(n,name,c))
print(";".join(bad))
' "$job_pick" x "$((src_run_id))" "$((src_attempt))" "$pr_head_sha" 2>/dev/null) || job_bad="parse"
[ -z "$job_bad" ] || fallback "source job not acceptable: $job_bad"
src_job_id=$(python3 -c 'import json,sys; print(json.loads(sys.argv[1])[0]["id"])' "$job_pick")
src_job_name=$job_name

# --- F. Historical checkout + environment via the official step log ---------
# Bind the probe step structurally first: exactly one step of the bound job
# carries the required name, concluded success, with a unique step number.
probe_step_num=$(python3 -c '
import json,sys
j=json.loads(sys.argv[1])[0]
name=sys.argv[2]
hits=[s for s in (j.get("steps") or []) if len(s)>1 and s[1]==name]
if len(hits)!=1:
    print("%d steps named [%s]; exactly one required"%(len(hits),name))
elif hits[0][2]!="success":
    print("probe step concluded %s"%hits[0][2])
else:
    n=hits[0][0]
    if not isinstance(n,int) or n<1:
        print("probe step has no usable number")
    else:
        print("ok"); print(n)
' "$job_pick" "$probe_step_name" 2>/dev/null) || probe_step_num="probe step binding failed"
[ "$(printf '%s\n' "$probe_step_num" | sed -n '1p')" = "ok" ] || \
  fallback "probe step not acceptable: $(printf '%s\n' "$probe_step_num" | sed -n '1p')"
probe_step_number=$(printf '%s\n' "$probe_step_num" | sed -n '2p')
code=$(http "/repos/$repo/actions/jobs/$src_job_id/steps/$probe_step_number/logs" \
  "$tmpdir/step.log") || {
  fallback "probe step $probe_step_number log unavailable (http $code); historical checkout cannot be proven"
}
probe_section=$(python3 - "$tmpdir/step.log" <<'PY'
import re, sys
try:
    log = open(sys.argv[1], encoding="utf-8", errors="replace").read().splitlines()
except Exception:
    print("step log unreadable"); sys.exit(0)
# The step log carries that step's stdout. Hosted shapes vary (with or
# without timestamps, with or without runner group markers); accept any
# line whose timestamp-stripped form starts with the canonical prefix.
prefix = "ci-reuse-probe v1 "
ts = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z\s")
hits = []
for ln in log:
    c = ts.sub("", ln, count=1)
    if c.startswith(prefix):
        hits.append(c)
if len(hits) != 1:
    print(f"probe step log carries {len(hits)} canonical probe lines; exactly one required")
    sys.exit(0)
print("ok")
print(hits[0])
PY
) || probe_section="probe log reader failed"
if [ "$(printf '%s\n' "$probe_section" | sed -n '1p')" != "ok" ]; then
  fallback "source probe step log rejected: $(printf '%s\n' "$probe_section" | sed -n '1p')"
fi
src_probe_line=$(printf '%s\n' "$probe_section" | sed -n '2p')
src_probe=$(json_probe "$src_probe_line") || fallback "source probe line unparseable"

src_tree=$(python3 -c '
import json,sys
print(json.loads(sys.argv[1]).get("tree") or "")
' "$src_probe") || fallback "source probe unparseable"
src_probe_run=$(python3 -c '
import json,sys
d=json.loads(sys.argv[1])
print(d.get("run") or "", d.get("attempt") or "", d.get("head") or "", d.get("event") or "")
' "$src_probe") || fallback "source probe unparseable"
set -- $src_probe_run
probe_run=$1 probe_attempt=$2 probe_head=$3 probe_event=$4
[ "$probe_run" = "$src_run_id" ] || fallback "source probe names run $probe_run, not the bound run $src_run_id"
[ "$probe_attempt" = "$src_attempt" ] || fallback "source probe names attempt $probe_attempt, not $src_attempt"
# A pull_request checkout contains the synthetic merge commit, never the
# PR head: the probe head binds the historical checkout to the anchor sha.
[ "$probe_head" = "$synthetic_sha" ] || fallback "source probe head $probe_head is not the anchor synthetic commit $synthetic_sha"
[ "$probe_event" = "pull_request" ] || fallback "source probe event is $probe_event, not pull_request"
[ -n "$src_tree" ] || fallback "source probe carries no checkout tree"
[ "$src_tree" = "$landing_tree" ] || fallback "historical checkout tree $src_tree differs from landing tree $landing_tree"
own_verdict=$(python3 -c '
import json,sys
d=json.loads(sys.argv[1])
print(d.get("tree") or ""); print(d.get("head") or "")
' "$own_probe") || fallback "own probe unparseable"
own_tree=$(printf '%s\n' "$own_verdict" | sed -n '1p')
own_head=$(printf '%s\n' "$own_verdict" | sed -n '2p')
[ "$own_tree" = "$landing_tree" ] || fallback "own checkout tree $own_tree differs from landing tree $landing_tree"
[ "$own_head" = "$landing_sha" ] || fallback "own probe head $own_head is not the pushed commit $landing_sha"

src_env=$(env_probe "$src_probe") || fallback "source probe env unreadable"
own_env=$(env_probe "$own_probe") || fallback "own probe env unreadable"
env_diff=$(python3 -c '
import json,sys
a=json.loads(sys.argv[1]); b=json.loads(sys.argv[2])
print(" ".join("%s: %r != %r"%(k,a[k],b[k]) for k in sorted(a) if a.get(k)!=b.get(k)))
' "$src_env" "$own_env" 2>/dev/null) || env_diff="env-parse"
[ -z "$env_diff" ] || fallback "environment differs: $env_diff"

skip=true
fallback "all evidence verified: PR #$pr_number merged (merge_commit_sha == pushed sha), referenced_workflows anchors $anchor_path (refs/pull/$pr_number/merge) whose commit is a merge of PR head $pr_head_sha with tree equal to landing tree $landing_tree, caller/callee content byte-identical at the anchor sha, latest successful run $src_run_id attempt $src_attempt, job [$job_name] (id $src_job_id) bound to that attempt with every step successful, historical checkout $probe_head at tree $src_tree equal and environment equal"
