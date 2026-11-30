#!/usr/bin/env bash
# issue-pr-pipeline 编排脚本
# 用法: ./run.sh [-c <config.json>] <stage> <issue-ref> [round]
#   issue-ref 支持： 123 | owner/repo#123 | owner/repo 123 | https://github.com/owner/repo/issues/123
#   带 repo 时自动解析：优先 config 的 repos 映射（指向本地检出），否则自动 clone 到 work_dir/repos/<name>
# 依赖: bash 4+, jq, gh, 以及 config.json 中配置的 agent CLI（默认 pi）
set -euo pipefail

# 防运行中偏移错位：首次执行时把自身快照到临时文件并 exec 快照，
# 之后原文件可被编辑（git pull/热修）而不影响在跑实例（bash 懒读取的是快照）
if [ "${PIPELINE_SNAPSHOT:-0}" != "1" ]; then
  _orig_dir="$(cd "$(dirname "$0")" && pwd)"
  _snap_dir="${TMPDIR:-/tmp}"
  _snap="$(mktemp "${_snap_dir}/ipp-snapshot.XXXXXX")"
  cat "${_orig_dir}/run.sh" > "${_snap}"
  chmod +x "${_snap}"
  PIPELINE_SNAPSHOT=1 PIPELINE_SKILL_DIR="${_orig_dir}" exec bash "${_snap}" "$@"
fi
trap 'rm -f "$0"' EXIT

SKILL_DIR="${PIPELINE_SKILL_DIR:-$(cd "$(dirname "$0")" && pwd)}"
SKILLS_DIR="$(dirname "$SKILL_DIR")"

# ---------- 配置（可用 -c 指定其他项目；默认本目录 config.json） ----------
CONFIG="${SKILL_DIR}/config.json"
if [ "${1:-}" = "-c" ]; then
  CONFIG="${2:?-c 需要路径}"
  shift 2
fi
if [ ! -f "$CONFIG" ]; then
  echo "ERROR: 缺少 ${CONFIG}；请复制 config.example.json 为 config.json 并填写（多项目可建多份，用 -c 选择）" >&2
  exit 1
fi
command -v jq >/dev/null || { echo "ERROR: 需要 jq" >&2; exit 1; }
command -v python3 >/dev/null || { echo "ERROR: 需要 python3（Issue 状态快照）" >&2; exit 1; }

WORK_ROOT="$(jq -r .work_dir "$CONFIG")"
AGENT_CLI="$(jq -r '.agent_cli // "pi"' "$CONFIG")"
MAX_ROUNDS="$(jq -r '.max_rounds // 3' "$CONFIG")"
MERGE_POLICY="$(jq -r '.merge_policy // "manual"' "$CONFIG")"
[ -n "${PIPELINE_MERGE_POLICY:-}" ] && MERGE_POLICY="$PIPELINE_MERGE_POLICY"
CLEANUP_AFTER_MERGE="$(jq -r '.cleanup_after_merge // false' "$CONFIG")"
SPEC_MODEL="$(jq -r '.spec_model // empty' "$CONFIG")"
CODING_MODEL="$(jq -r '.coding_model // empty' "$CONFIG")"
REVIEW_MODEL="$(jq -r '.review_model // empty' "$CONFIG")"
# Daemon RoleRouter (#191): per-role env overrides win over the config file;
# they are set per launch, so settings are hot at the next execution only.
# A set-but-empty override means "backend default model" (no --model flag);
# an unset variable keeps the legacy config file value.
[ "${PIPELINE_SPEC_MODEL+set}" = set ] && SPEC_MODEL="$PIPELINE_SPEC_MODEL"
[ "${PIPELINE_CODING_MODEL+set}" = set ] && CODING_MODEL="$PIPELINE_CODING_MODEL"
[ "${PIPELINE_REVIEW_MODEL+set}" = set ] && REVIEW_MODEL="$PIPELINE_REVIEW_MODEL"

GRILL_MD="${SKILLS_DIR}/grill/SKILL.md"
PR_ANALYZE_MD="${SKILLS_DIR}/pr-analyze/SKILL.md"
# AGENT_CLI 仅在走 legacy（未显式路由）分支时必需；显式角色路由不需要它存在。
for req in "$GRILL_MD" "$PR_ANALYZE_MD"; do
  [ -f "$req" ] || { echo "ERROR: 缺少兄弟 skill 文件: $req（需与 grill、pr-analyze 同处一个 daming-skills 检出）" >&2; exit 1; }
done

# ---------- 解析 issue-ref 与仓库 ----------
RAW="${2:?usage: run.sh <stage> <123 | owner/repo#123 | owner/repo 123 | URL> [round]}"
REPO_ARG=""
case "$RAW" in
  http*) REPO_ARG="$(printf '%s' "$RAW" | sed -E 's#https?://[^/]+/([^/]+)/([^/]+)/(issues|pull)/.*#\1/\2#')"; RAW="${RAW##*/}" ;;
  *\#*) REPO_ARG="${RAW%%#*}"; RAW="${RAW##*#}" ;;
  */*)   REPO_ARG="${RAW%%/*}"; RAW="${RAW##*/}" ;;
esac
issue="$RAW"
[[ "$issue" =~ ^[0-9]+$ ]] || { echo "ERROR: 无法从参数解析 issue 号: ${2}" >&2; exit 1; }

if [ -n "$REPO_ARG" ]; then
  REPO="$REPO_ARG"
  MAIN_REPO="$(jq -r --arg r "$REPO" '.repos[$r].main_repo_path // empty' "$CONFIG")"
  BASE="$(jq -r --arg r "$REPO" '.repos[$r].base_branch // empty' "$CONFIG")"
  PROJ_OVERRIDE="$(jq -r --arg r "$REPO" '.repos[$r].project // empty' "$CONFIG")"
  if [ -z "$MAIN_REPO" ]; then
    MAIN_REPO="${WORK_ROOT}/repos/${PIPELINE_WORK_KEY:-${REPO##*/}}"
    if [ ! -d "${MAIN_REPO}/.git" ]; then
      echo "CLONING ${REPO} -> ${MAIN_REPO}（首次自动 clone；已有本地检出可在 config 的 repos 映射指向它）" >&2
      mkdir -p "${MAIN_REPO%/*}"
      gh repo clone "$REPO" "$MAIN_REPO"
    fi
  fi
  if [ -z "$BASE" ]; then
    if git -C "$MAIN_REPO" ls-remote --heads origin dev 2>/dev/null | grep -q .; then BASE=dev
    else BASE="$(gh repo view "$REPO" --json defaultBranchRef --jq .defaultBranchRef.name)"; fi
  fi
else
  REPO="$(jq -r '.repo // empty' "$CONFIG")"
  BASE="$(jq -r '.base_branch // empty' "$CONFIG")"
  MAIN_REPO="$(jq -r '.main_repo_path // empty' "$CONFIG")"
  PROJ_OVERRIDE="$(jq -r '.project // empty' "$CONFIG")"
  [ -n "$REPO" ] && [ -n "$BASE" ] && [ -n "$MAIN_REPO" ] || {
    echo "ERROR: 裸 issue 号需要在 config.json 配 repo/base_branch/main_repo_path，或改用 owner/repo#${issue} 形式" >&2; exit 1; }
fi
[ -d "$WORK_ROOT" ] || { echo "ERROR: 目录不存在: $WORK_ROOT（检查 config 的 work_dir）" >&2; exit 1; }
[ -d "${MAIN_REPO}/.git" ] || { echo "ERROR: 本地主检出不是 git 仓库: $MAIN_REPO" >&2; exit 1; }

# 项目分组目录：避免多项目 issue 号冲突；仅保留 ASCII 安全字符
PROJECT="${PIPELINE_WORK_KEY:-${PROJ_OVERRIDE:-${REPO##*/}}}"
PROJECT="$(printf '%s' "$PROJECT" | sed -e 's/[^A-Za-z0-9._-]/-/g' -e 's/-\{2,\}/-/g' -e 's/^-*//' -e 's/-*$//')"
[ -n "$PROJECT" ] || PROJECT="project"

# ---------- 每期状态 ----------
ISSUE_REF="${REPO}#${issue}"
WORK="${WORK_ROOT}/${PROJECT}/issue-${issue}"
LOGS="${WORK}/logs"
STATE="${WORK}/state.env"
BRANCH="agent/issue-${issue}"
if [ -n "${PIPELINE_BRANCH_SUFFIX:-}" ]; then
  [[ "$PIPELINE_BRANCH_SUFFIX" =~ ^[0-9]+-[0-9]+$ ]] || { echo "ERROR: invalid branch suffix" >&2; exit 1; }
  BRANCH="${BRANCH}-r${PIPELINE_BRANCH_SUFFIX}"
fi
mkdir -p "${LOGS}"

emit_event() { # stage, status, detail
  [ -n "${PIPELINE_EVENT_FILE:-}" ] || return 0
  jq -nc --arg issue "$ISSUE_REF" --arg stage "$1" --arg status "$2" --arg detail "${3:-}" \
    --argjson ts "$(date +%s)" \
    '{version:1, ts:$ts, issue:$issue, stage:$stage, status:$status, detail:$detail}' >> "$PIPELINE_EVENT_FILE" || {
      echo "WARN: unable to record pipeline event" >&2; return 1; }
}

state_set() { echo "$@" >> "$STATE"; }
state_last() { grep -E "^$1=" "$STATE" 2>/dev/null | tail -1 | cut -d= -f2- || true; }

LOCK_DIR="${WORK}/.lock"
lock() {
  if mkdir "$LOCK_DIR" 2>/dev/null; then
    echo $$ > "${LOCK_DIR}/pid"
    trap 'rm -rf "${LOCK_DIR}"; [ "${PIPELINE_SNAPSHOT:-0}" = "1" ] && rm -f "$0"' EXIT
  else
    local pid; pid="$(cat "${LOCK_DIR}/pid" 2>/dev/null || echo '?')"
    if [ "$pid" != "?" ] && ! kill -0 "$pid" 2>/dev/null; then
      echo "WARN: 清理陈旧锁 (pid ${pid})" >&2; rm -rf "${LOCK_DIR}"; mkdir "$LOCK_DIR"; echo $$ > "${LOCK_DIR}/pid"
      trap 'rm -rf "${LOCK_DIR}"; [ "${PIPELINE_SNAPSHOT:-0}" = "1" ] && rm -f "$0"' EXIT
    else
      echo "ERROR: issue ${issue} 已有实例在运行 (pid ${pid})；如确认误锁请手动删除 ${LOCK_DIR}" >&2
      exit 9
    fi
  fi
}

render_prompt() { # $1=template $2=dest  占位符来自当前上下文
  sed -e "s#__ISSUE__#${issue}#g" \
      -e "s#__REPO__#${REPO}#g" \
      -e "s#__BASE__#${BASE}#g" \
      -e "s#__BASE_OID__#${CODING_BASE:-unknown}#g" \
      -e "s#__REMOTE_BRANCH_OID__#${CODING_REMOTE_BRANCH:-none}#g" \
      -e "s#__BRANCH__#${BRANCH}#g" \
      -e "s#__WORK__#${WORK}#g" \
      -e "s#__SKILLS_DIR__#${SKILLS_DIR}#g" \
      -e "s#__MAIN_REPO__#${MAIN_REPO}#g" \
      -e "s#__GRILL_MD__#${GRILL_MD}#g" \
      -e "s#__PR_ANALYZE_MD__#${PR_ANALYZE_MD}#g" \
      -e "s#__CONTRACT__#${WORK}/contract.md#g" \
      -e "s#__REVIEW_ROOT__#${REVIEW_ROOT:-${WORK}/review-worktrees}#g" \
      -e "s#__SNAPSHOT_META__#${WORK}/.restored-snapshot.json#g" \
      -e "s#__PR__#$(state_last PR)#g" \
      "$1" > "$2"
}

stream_filter() { # 从 JSONL 事件流中吐人读进度：工具调用 + 正文流式输出
  while IFS= read -r line; do
    local t; t="$(printf '%s' "$line" | jq -r '.type // empty' 2>/dev/null || true)"
    case "$t" in
      tool_execution_start)
        printf '\n[%s] 🔧 %s\n' "$(date +%H:%M:%S)" "$(printf '%s' "$line" | jq -r '.toolName' 2>/dev/null || true)"
        printf '%s' "$line" | jq -r '(.args // {}) | to_entries[] | if .key == "command" then "  command_json: \(.value|tostring|tojson)" elif .key == "content" then "  content_json: \(.value|tostring|tojson)" else "  \(.key): \(.value|tostring)" end' 2>/dev/null || true ;;
      message_update)
        local ev; ev="$(printf '%s' "$line" | jq -r '.assistantMessageEvent.type // empty' 2>/dev/null || true)"
        case "$ev" in
          text_start) printf '\n' ;;
          text_delta) printf '%s' "$line" | jq -j '.assistantMessageEvent.delta // empty' 2>/dev/null || true ;;
        esac ;;
    esac
  done
}

run_agent() { # $1=template $2=session $3=cwd $4=log
  local prompt="${WORK}/$(basename "$4" .md)-prompt.md"
  render_prompt "$1" "$prompt"
  if [ "$2" = spec ]; then
    local combined_prompt
    combined_prompt="$(mktemp "${WORK}/.spec-prompt.XXXXXX")"
    cat "${SKILL_DIR}/prompts/spec-common.md" "$prompt" > "$combined_prompt"
    mv "$combined_prompt" "$prompt"
  fi
  local evlog="${4}.events.jsonl"
  local model=""
  case "$2" in
    spec) model="$SPEC_MODEL" ;;
    coding) model="$CODING_MODEL" ;;
    review) model="$REVIEW_MODEL" ;;
  esac
  local -a model_args=()
  if [ -n "$model" ]; then model_args=(--model "$model"); fi
  # Explicit stage routing (#191): a non-pi PIPELINE_*_BACKEND routes through
  # pipeline/role_agent.py; unset or "pi" keeps the exact legacy pi argv.
  local -a routed_args=()
  local role_backend="" role_thinking=""
  case "$2" in
    spec)   role_backend="${PIPELINE_SPEC_BACKEND:-}";   role_thinking="${PIPELINE_SPEC_THINKING:-}" ;;
    coding) role_backend="${PIPELINE_CODING_BACKEND:-}"; role_thinking="${PIPELINE_CODING_THINKING:-}" ;;
    review) role_backend="${PIPELINE_REVIEW_BACKEND:-}"; role_thinking="${PIPELINE_REVIEW_THINKING:-}" ;;
  esac
  if [ -n "$role_backend" ]; then
    if [ "$role_backend" = "dsh" ]; then
      echo 'ERROR: 显式 dsh 角色在独立 daemon 上不可执行（需要宿主转发）；拒绝执行，不回退 legacy' >&2
      return 1
    fi
    local role_agent_py="${SKILL_DIR}/../../pipeline/role_agent.py"
    [ -f "$role_agent_py" ] || { echo "ERROR: 缺少角色路由适配器: $role_agent_py" >&2; return 1; }
    routed_args=(python3 "$role_agent_py" --backend "$role_backend")
    [ -n "$model" ] && routed_args+=(--model "$model")
    [ -n "$role_thinking" ] && routed_args+=(--thinking "$role_thinking")
    if [ "$role_backend" = "acp" ]; then
      [ -n "${PIPELINE_ACP_BRIDGE:-}" ] || { echo 'ERROR: acp 角色未配置 bridge（backends.acp.bridge）' >&2; return 1; }
      routed_args+=(--bridge "$PIPELINE_ACP_BRIDGE")
    fi
  fi
  local session_id="mm${issue}-$2"
  if [ -n "${PIPELINE_SESSION_SCOPE:-}" ]; then session_id="${PIPELINE_SESSION_SCOPE}-$2"; fi
  local invocation; invocation="$(mktemp "${TMPDIR:-/tmp}/ipp-agent-events.XXXXXX")"
  CURRENT_OUTPUT="${WORK}/.agent-current-output.md"
  : > "$CURRENT_OUTPUT"
  local agent_status=0
  if [ "${#routed_args[@]}" -gt 0 ]; then
    ( cd "$3" && "${routed_args[@]}" --prompt-file "$prompt" ) | tee "$invocation" | stream_filter || agent_status=$?
  else
    command -v "$AGENT_CLI" >/dev/null 2>&1 || { echo "ERROR: 找不到 agent CLI: ${AGENT_CLI}" >&2; return 1; }
    ( cd "$3" && "$AGENT_CLI" --mode json ${model_args[@]+"${model_args[@]}"} --session-id "$session_id" "$(cat "$prompt")" ) | tee "$invocation" | stream_filter || agent_status=$?
  fi
  printf '\n'  # 确保流结束后后续 echo 另起一行
  # 从事件流提取全部助手正文（含末尾输出契约行）写入日志
  cat "$invocation" >> "$evlog"
  # Emit per-call model usage evidence into the stage event stream (#192).
  # Real timestamp from the assistant message (Pi ms -> s) when known, else the
  # observed wall time; backend defaults to native Pi and is honored when the
  # runtime adapter communicates PIPELINE_BACKEND. Optional and best-effort:
  # missing or malformed telemetry never breaks the pipeline, and no usage
  # object means no event (nothing synthesized).
  jq -c --arg backend "${role_backend:-${PIPELINE_BACKEND:-pi}}" --arg launch_model "$model" --argjson now "$(date +%s)" '
    select(.type == "message_end" and .message.role == "assistant")
    | (.usage // .message.usage // null) as $u
    | select(($u|type) == "object")
    | (.message.timestamp // null) as $ms
    | (((.message.model // "") | select(type == "string" and length > 0))
       // (($u.model // "") | select(type == "string" and length > 0))
       // (if ($launch_model|type) == "string" then $launch_model else "" end)
       // "") as $m
    | {usage:$u, backend:$backend, model:$m,
       ts:(if ($ms|type) == "number" and $ms > 0 then ($ms/1000|floor) else $now end)}' "$invocation" 2>/dev/null \
    | while IFS= read -r usage_line; do emit_event usage "$2" "$usage_line" || true; done || true
  jq -r 'select(.type == "message_end" and .message.role == "assistant") | .message.content[]? | select(.type == "text") | .text, ""' "$invocation" > "$CURRENT_OUTPUT"
  cat "$CURRENT_OUTPUT" >> "$4"
  local model_error
  model_error="$(jq -rs '[.[] | select(.type == "message_end" and .message.role == "assistant") | .message] | last | select(.stopReason == "error") | .errorMessage // "模型服务返回错误"' "$invocation" 2>/dev/null || true)"
  rm -f "$invocation"
  if [ -n "$model_error" ]; then
    emit_event model error "$model_error" || true
    echo 'ERROR: 模型服务返回错误，详情见事件记录' >&2
    return 1
  fi
  return "$agent_status"
}

expect_line() { # $1=file $2=pattern
  grep -E "$2" "$1" | tail -1 || true
}
final_line() { awk 'NF {line=$0} END {print line}' "$1"; }

# ---------- 阶段 ----------
PIPELINE_LABELS="pipeline/hold pipeline/manual pipeline/decisions pipeline/ready pipeline/in-progress pipeline/blocked pipeline/merged"

ensure_pipeline_label() { # $1=标签名（不存在则建，带中文描述）
  gh label view "$1" --repo "$REPO" >/dev/null 2>&1 && return 0
  local desc color
  case "$1" in
    pipeline/hold) desc="流水线：不适用自动交付，原因见评论"; color=8b8680 ;;
    pipeline/manual) desc="流水线：维护者自行处理，不进入自动交付"; color=6f42c1 ;;
    pipeline/decisions) desc="流水线：待拍板，决策包见评论"; color=d93f0b ;;
    pipeline/ready) desc="流水线：契约就绪，待启动开发（./run.sh loop）"; color=00b8d9 ;;
    pipeline/in-progress) desc="流水线：自动交付进行中，包括开发和审查"; color=1d76db ;;
    pipeline/blocked) desc="流水线：中途受阻，需人工解锁，现场快照见评论"; color=b60205 ;;
    pipeline/merged) desc="流水线：已合并，待维护者验收后关单"; color=0e8a16 ;;
    *) return 0 ;;
  esac
  gh label create "$1" --repo "$REPO" --description "$desc" --color "$color" >/dev/null 2>&1 || true
}

set_pipeline_label() { # $1=目标标签（空串=清除）；一个 issue 同时只保留一个 pipeline/*
  local cur l
  cur="$(gh issue view "$issue" --repo "$REPO" --json labels --jq '[.labels[].name] | map(select(startswith("pipeline/"))) | .[]')" || { echo "WARN: 无法读取 issue 标签，未更新状态" >&2; return 1; }
  if printf '%s\n' "$cur" | grep -qx 'pipeline/manual'; then
    echo "ERROR: issue 已标记 pipeline/manual，停止更改流水线标签" >&2; return 1
  fi
  for l in $cur; do
    [ "$l" = "$1" ] && continue
    gh issue edit "$issue" --repo "$REPO" --remove-label "$l" >/dev/null 2>&1 || echo "WARN: 无法移除旧标签 ${l}" >&2
  done
  if [ -n "$1" ]; then
    ensure_pipeline_label "$1"
    gh issue edit "$issue" --repo "$REPO" --add-label "$1" >/dev/null 2>&1 \
      || echo "WARN: 标签 ${1} 设置失败（网络？）" >&2
  fi
}

file_hash() { [ -f "$1" ] && shasum "$1" | awk '{print $1}' || echo missing; }
decision_package_fingerprint() {
  { file_hash "${WORK}/decision-package.json"; file_hash "${WORK}/decision-package.md"; } | shasum | awk '{print $1}'
}
check_answer_package() {
  local recorded
  [ -f "${WORK}/decision-package.answers.md" ] || return 0
  [ -f "${WORK}/.answer-package-hash" ] || return 0 # 旧版手写答复由 Spec 结合历史判断
  recorded="$(cat "${WORK}/.answer-package-hash")"
  if [ "$recorded" != "$(decision_package_fingerprint)" ]; then
    echo "ERROR: 决策包已变化或答复来自旧版，请按当前决策包重新答题" >&2; return 1
  fi
}
contract_fingerprint() {
  { file_hash "${WORK}/contract.md"; file_hash "${WORK}/decision-package.md"; file_hash "${WORK}/decision-package.json"; file_hash "${WORK}/decision-package.answers.md"; [ ! -f "${WORK}/channel-conversation.md" ] || file_hash "${WORK}/channel-conversation.md"; } | shasum | awk '{print $1}'
}
require_contract() {
  if [ ! -s "${WORK}/contract.md" ] || [ "$(state_last CONTRACT_READY)" != "$(contract_fingerprint)" ]; then
    echo "SPEC_GATE: 契约未就绪或决策已变更，请完成答题并重新运行 spec" >&2; return 1
  fi
}
publish_snapshot() {
  python3 "${SKILL_DIR}/snapshots.py" publish --work "$WORK" --repo "$REPO" --issue "$issue" --stage "$1" --base "$BASE" --repo-path "$MAIN_REPO" --scope "${PIPELINE_WORK_KEY:-}" \
    || echo "WARN: Issue 快照回写失败，状态仍保留在本地；跨机器接续前请运行 ./run.sh snapshot ${ISSUE_REF} 补发" >&2
}
restore_snapshot() {
  python3 "${SKILL_DIR}/snapshots.py" restore --work "$WORK" --repo "$REPO" --issue "$issue" --scope "${PIPELINE_WORK_KEY:-}"
}
restore_if_missing() {
  if [ ! -s "$STATE" ] || [ ! -s "${WORK}/contract.md" ]; then
    restore_snapshot || echo "WARN: 未能从 Issue 恢复快照" >&2
  fi
}
require_not_manual() {
  local labels
  labels="$(gh issue view "$issue" --repo "$REPO" --json labels --jq '.labels[].name')" || { echo "ERROR: 无法读取 issue 标签" >&2; return 1; }
  if printf '%s\n' "$labels" | grep -qx 'pipeline/manual'; then
    echo "ERROR: issue #${issue} 标记 pipeline/manual，请先手动移除标签" >&2; return 1
  fi
}

# 回写 issue：带 🤖 徽标，幂等（内容哈希变了才重发）；回写失败只警告不中断
post_issue_trace() { # $1=阶段 $2=正文文件 $3=state键
  local stage="$1" body="$2" key="$3" h payload
  h="$(file_hash "$body")"
  [ "$(state_last "$key")" = "$h" ] && return 0
  payload="${WORK}/.trace-${key}.md"
  printf '🤖 流水线自动生成 · 阶段：%s\n\n---\n\n' "$stage" | cat - "$body" > "$payload"
  if gh issue comment "$issue" --repo "$REPO" --body-file "$payload" 2>/dev/null; then
    state_set "${key}=${h}"
    echo "已回写 issue（${stage}）"
    return 0
  fi
  echo "WARN: 回写失败（网络？），仅在本地 ${body}" >&2
  return 1
}

cmd_spec() {
  check_answer_package || return 1
  if [ -f "${WORK}/decision-package.answers.md" ] && grep -q '（未答）' "${WORK}/decision-package.answers.md"; then
    echo "ERROR: 决策包还有未回答的问题，请先完成答题" >&2; return 1
  fi
  # 护栏：维护者圈地的单（大重构/设计/亲手写）不进流水线；解除方式 = 亲手摘标签
  if gh issue view "$issue" --repo "$REPO" --json labels --jq '.labels[].name' 2>/dev/null | grep -qx 'pipeline/manual'; then
    echo "ERROR: issue #${issue} 已标记 pipeline/manual（维护者自行处理）。如确要进入流水线，请先手动移除该标签。" >&2
    exit 2
  fi
  state_set "CONTRACT_READY=invalid"
  if [ -f "${WORK}/.restored-snapshot.json" ]; then
    local meta_tmp
    meta_tmp="$(mktemp "${WORK}/.snapshot-meta.XXXXXX")"
    jq 'del(.spec_base_oid)' "${WORK}/.restored-snapshot.json" > "$meta_tmp" && mv "$meta_tmp" "${WORK}/.restored-snapshot.json"
  fi
  publish_snapshot spec-start
  local starting_package
  starting_package="$(decision_package_fingerprint)"
  run_agent "${SKILL_DIR}/prompts/spec-agent.md" spec "$MAIN_REPO" "${LOGS}/spec-output.md" || { echo "ERROR: Spec Agent 失败" >&2; return 1; }
  local verdict; verdict="$(final_line "$CURRENT_OUTPUT")"
  echo "SPEC => ${verdict:-缺失输出契约}"
  # 全程留痕：每个出口都在 issue 留下对应产物
  # 注意匹配顺序与锚定：NOT_READY 含 READY 子串，必须先判 NOT 分支，READY 用前缀锚定
  case "$verdict" in
    "SPEC_RESULT: DECISIONS_REQUIRED"*)
      [ -s "${WORK}/decision-package.md" ] || { echo "ERROR: 缺少决策包" >&2; return 1; }
      post_issue_trace spec-decisions "${WORK}/decision-package.md" DECISIONS_POSTED || return 1
      set_pipeline_label pipeline/decisions
      publish_snapshot spec-decisions
      emit_event spec waiting "${WORK}/decision-package.md"
      # 人在终端时：出了决策包直接进答题器，答完自动续跑 spec（防止追问死循环，最多链 3 次）
      if [ -t 0 ] && [ "${SPEC_CHAIN:-0}" -lt 3 ]; then
        export SPEC_CHAIN=$(( ${SPEC_CHAIN:-0} + 1 ))
        cmd_answer "$@"
      else
        echo "下一步： ./run.sh answer ${ISSUE_REF} 逐题拍板（非交互用： ./run.sh answer ${ISSUE_REF} 'Q1=B'）"
      fi ;;
    "SPEC_RESULT: CLOSE_RECOMMENDED="*|"SPEC_RESULT: NOT_READY="*)
      post_issue_trace spec-note "${LOGS}/spec-output.md" SPEC_NOTE_POSTED
      set_pipeline_label pipeline/hold
      publish_snapshot spec-hold
      emit_event spec blocked "$verdict"
      echo "spec 建议已回写 issue，等维护者确认" ;;
    "SPEC_RESULT: READY"*)
      # 契约回写 issue：作为 Coding/Review 的验收基线与审计留痕
      check_answer_package || return 1
      if [ -f "${WORK}/decision-package.answers.md" ] && [ "$starting_package" != "$(decision_package_fingerprint)" ]; then
        echo "ERROR: 生成契约时决策包发生变化，请先核对答复" >&2; return 1
      fi
      [ -s "${WORK}/contract.md" ] || { echo "ERROR: 缺少实施契约" >&2; return 1; }
      post_issue_trace spec-contract "${WORK}/contract.md" CONTRACT_POSTED || return 1
      state_set "CONTRACT_READY=$(contract_fingerprint)"
      set_pipeline_label pipeline/ready
      publish_snapshot spec-ready
      emit_event spec ready "${WORK}/contract.md"
      echo "契约已就绪，下一步： ./run.sh loop ${ISSUE_REF}" ;;
    *) echo "ERROR: Spec Agent 缺失有效结果" >&2; return 1 ;;
  esac
}

cmd_conversation() { # issue ref + UTF-8 transcript path
  local transcript="${3:-}" verdict previous backup
  [ -f "$transcript" ] || { echo "ERROR: 缺少对话记录文件" >&2; return 1; }
  state_set "CONTRACT_READY=invalid"
  cp "$transcript" "${WORK}/channel-conversation.md"
  for previous in "${WORK}/.dialogue-question.md" "${WORK}/.dialogue-contract.md"; do
    if [ -s "$previous" ]; then
      backup="$(mktemp "${previous%.md}.backup.XXXXXX")" || return 1
      cp -p "$previous" "$backup" || return 1
    fi
  done
  rm -f "${WORK}/.dialogue-question.md" "${WORK}/.dialogue-contract.md" "${WORK}/.dialogue-requester.json"
  run_agent "${SKILL_DIR}/prompts/spec-conversation.md" spec "$MAIN_REPO" "${LOGS}/conversation-output.md" || { echo "ERROR: Spec Agent 失败" >&2; emit_event spec retryable agent-failed || true; return 1; }
  verdict="$(final_line "$CURRENT_OUTPUT")"
  if [[ "$verdict" == "SPEC_RESULT: NOT_READY="* || "$verdict" == "SPEC_RESULT: CLOSE_RECOMMENDED="* ]]; then
    : # Explicit stop takes precedence over any intermediate artifact.
  elif [ -s "${WORK}/.dialogue-question.md" ] && [ -s "${WORK}/.dialogue-contract.md" ]; then
    echo "ERROR: Spec 同时生成问题和契约，需要核对" >&2; emit_event spec retryable ambiguous-artifacts || true; return 1
  elif [ -s "${WORK}/.dialogue-question.md" ]; then
    verdict="SPEC_RESULT: QUESTION"
  elif [ -s "${WORK}/.dialogue-contract.md" ]; then
    verdict="SPEC_RESULT: READY"
  fi
  if [ -s "${WORK}/.dialogue-requester.json" ]; then emit_event spec requester "${WORK}/.dialogue-requester.json"; fi
  case "$verdict" in
    "SPEC_RESULT: QUESTION")
      [ -s "${WORK}/.dialogue-question.md" ] || { echo "ERROR: Spec 问题缺失" >&2; emit_event spec retryable missing-question || true; return 1; }
      post_issue_trace spec-question "${WORK}/.dialogue-question.md" DIALOGUE_QUESTION_POSTED || return 1
      set_pipeline_label pipeline/decisions
      publish_snapshot spec-question
      emit_event spec waiting "${WORK}/.dialogue-question.md"
      ;;
    "SPEC_RESULT: READY")
      [ -s "${WORK}/.dialogue-contract.md" ] || { echo "ERROR: Spec 契约缺失" >&2; emit_event spec retryable missing-contract || true; return 1; }
      cp "${WORK}/.dialogue-contract.md" "${WORK}/contract.md"
      post_issue_trace spec-contract "${WORK}/contract.md" CONTRACT_POSTED || return 1
      state_set "CONTRACT_READY=$(contract_fingerprint)"
      set_pipeline_label pipeline/ready
      publish_snapshot spec-ready
      emit_event spec ready "${WORK}/contract.md"
      ;;
    "SPEC_RESULT: NOT_READY="*|"SPEC_RESULT: CLOSE_RECOMMENDED="*)
      post_issue_trace spec-note "$CURRENT_OUTPUT" SPEC_NOTE_POSTED || return 1
      set_pipeline_label pipeline/hold
      emit_event spec blocked "$verdict"
      ;;
    *) echo "ERROR: Spec Agent 缺失有效结果" >&2; emit_event spec retryable missing-result || true; return 1 ;;
  esac
}

cmd_init() {
  git -C "$MAIN_REPO" fetch --no-tags origin "$BASE"
  local wt="${WORK}/wt"
  if [ ! -d "$wt" ]; then
    local remote_branch
    remote_branch="$(git -C "$MAIN_REPO" ls-remote --heads origin "refs/heads/${BRANCH}")" || return 1
    if git -C "$MAIN_REPO" show-ref --verify --quiet "refs/heads/${BRANCH}"; then
      git -C "$MAIN_REPO" worktree add "$wt" "$BRANCH"
    elif [ -n "$remote_branch" ]; then
      git -C "$MAIN_REPO" fetch --no-tags origin "+refs/heads/${BRANCH}:refs/remotes/origin/${BRANCH}"
      git -C "$MAIN_REPO" worktree add "$wt" -b "$BRANCH" "origin/${BRANCH}"
    else
      git -C "$MAIN_REPO" worktree add "$wt" -b "$BRANCH" "origin/${BASE}"
    fi
    echo "CREATED worktree=${wt} branch=${BRANCH}"
  else
    echo "EXISTS worktree=${wt}"
  fi
}

current_round() { # 最近一个已完成 coding 的轮次（输出契约行存在才算）
  local f r max=0
  for f in "${LOGS}"/round*-coding-output.md; do
    [ -f "$f" ] || continue
    grep -qE '^PIPELINE_RESULT:' "$f" || continue
    r="${f##*/round}"; r="${r%%-*}"
    case "$r" in ''|*[!0-9]*) continue ;; esac
    [ "$r" -gt "$max" ] && max="$r"
  done
  echo "$max"
}

next_round() { # 下一轮 coding = 已打回次数 + 1
  local n=0 f
  for f in "${LOGS}"/round*-review-feedback.md; do [ -f "$f" ] && n=$((n+1)); done
  echo $(( n + 1 ))
}

cmd_coding() {
  require_contract || return 1
  local round="${3:-$(next_round)}"
  local template="${SKILL_DIR}/prompts/coding-round1.md"
  if [ "$round" -gt 1 ]; then
    local fb="${LOGS}/round$((round-1))-review-feedback.md"
    [ -f "$fb" ] || { echo "ERROR: 缺上轮反馈 ${fb}" >&2; exit 2; }
    template="${SKILL_DIR}/prompts/coding-fix.md"
    sed "s#__FEEDBACK__#${fb}#" "$template" > "${WORK}/.coding-fix-tpl.md"
    template="${WORK}/.coding-fix-tpl.md"
  fi
  CODING_RESULT=""
  state_set "VERDICT=MISSING"
  git -C "$MAIN_REPO" fetch --no-tags origin "+refs/heads/${BASE}:refs/remotes/origin/${BASE}" || { echo "ERROR: 获取最新主分支失败" >&2; return 1; }
  CODING_BASE="$(git -C "$MAIN_REPO" rev-parse "refs/remotes/origin/${BASE}")" || return 1
  local remote_branch_ref
  remote_branch_ref="$(git -C "$MAIN_REPO" ls-remote --heads origin "refs/heads/${BRANCH}")" || { echo "ERROR: 获取远端工作分支失败" >&2; return 1; }
  CODING_REMOTE_BRANCH="none"
  if [ -n "$remote_branch_ref" ]; then
    git -C "$MAIN_REPO" fetch --no-tags origin "+refs/heads/${BRANCH}:refs/remotes/origin/${BRANCH}" || { echo "ERROR: 获取远端工作分支失败" >&2; return 1; }
    CODING_REMOTE_BRANCH="$(git -C "$MAIN_REPO" rev-parse "refs/remotes/origin/${BRANCH}")" || return 1
  fi
  state_set "CODING_START_BASE=${CODING_BASE}"
  state_set "CODING_START_REMOTE=${CODING_REMOTE_BRANCH}"
  publish_snapshot "coding-round-${round}-start"
  CURRENT_OUTPUT="${LOGS}/round${round}-coding-output.md"
  if [ "${PIPELINE_WAVE_ENGINE:-0}" = "1" ] && [ "$round" = "1" ]; then
    # Wave 并发引擎 (#197)：接管 coding 阶段的实施（计划/并发 worker/确定性汇入）。
    # 锁、worktree、push/PR 创建契约与后续 review/merge 权威全部保持不变。
    # gh 命令使用规范仓库名 $REPO（不是本地路径）；config 模型回退随 env 传入。
    export PIPELINE_WAVE_CODING_BASE="$CODING_BASE"
    export PIPELINE_WAVE_REMOTE="$CODING_REMOTE_BRANCH"
    # #198: the Wave review gate inherits the same budget/model authority
    [ -n "$MAX_ROUNDS" ] && export PIPELINE_REVIEW_MAX_ROUNDS="$MAX_ROUNDS"
    [ -n "$REVIEW_MODEL" ] && export PIPELINE_REVIEW_MODEL="$REVIEW_MODEL"
    [ -n "$SPEC_MODEL" ] && export PIPELINE_SPEC_MODEL="$SPEC_MODEL"
    [ -n "$CODING_MODEL" ] && export PIPELINE_CODING_MODEL="$CODING_MODEL"
    # wave_agent.py 直接读取 PIPELINE_AGENT_CLI；显式后端路由不受影响。
    export PIPELINE_AGENT_CLI="$AGENT_CLI"
    PYTHONPATH="${PIPELINE_PYTHONPATH:-$(cd "$SKILL_DIR/../.." && pwd)}" \
    "${PIPELINE_PYTHON:-python3}" -m pipeline.wave_coding --work "$WORK" --wt "${WORK}/wt" \
      --git-repo "$MAIN_REPO" --gh-repo "$REPO" --branch "$BRANCH" \
      --base "$BASE" --issue "$ISSUE_REF" --output "$CURRENT_OUTPUT" \
      || { echo "ERROR: Wave engine 失败" >&2; return 1; }
  else
    run_agent "$template" coding "${WORK}/wt" "$CURRENT_OUTPUT" || { echo "ERROR: Coding Agent 失败" >&2; return 1; }
  fi
  CODING_RESULT="$(final_line "$CURRENT_OUTPUT")"
  local pr; pr="$(printf '%s\n' "$CODING_RESULT" | sed -nE 's/^PIPELINE_RESULT: PR=([0-9]+)[[:space:]]*$/\1/p')"
  if [ -n "$pr" ]; then state_set "PR=${pr}"; fi
  if [[ "$CODING_RESULT" =~ ^PIPELINE_RESULT:\ PR=[0-9]+$ || "$CODING_RESULT" = 'PIPELINE_RESULT: PUSHED' ]]; then
    if ! git -C "${WORK}/wt" merge-base --is-ancestor "$CODING_BASE" HEAD; then
      echo "ERROR: Coding 结果未包含已抓取的主分支，请同步并解决冲突后重试" >&2; return 8
    fi
    if [ "$CODING_REMOTE_BRANCH" != none ] && ! git -C "${WORK}/wt" merge-base --is-ancestor "$CODING_REMOTE_BRANCH" HEAD; then
      echo "ERROR: Coding 结果未包含已抓取的远端工作分支提交" >&2; return 8
    fi
    if [ -n "$(git -C "${WORK}/wt" diff --name-only --diff-filter=U)" ]; then
      echo "ERROR: Coding 工作区仍有未解决冲突" >&2; return 1
    fi
    local remote_pr_head local_head current_pr
    current_pr="${pr:-$(state_last PR)}"
    [ -n "$current_pr" ] || { echo "ERROR: Coding 未提供可验证的 PR" >&2; return 1; }
    local_head="$(git -C "${WORK}/wt" rev-parse HEAD)" || return 1
    remote_pr_head="$(gh pr view "$current_pr" --repo "$REPO" --json headRefOid --jq .headRefOid)" || return 1
    [[ "$remote_pr_head" =~ ^[0-9a-fA-F]{40}$ ]] || { echo "ERROR: 无法确定远端 PR head" >&2; return 1; }
    if [ "$local_head" != "$remote_pr_head" ]; then
      echo "ERROR: 本地 Coding 结果与 PR 的 head 不一致，请核对远端提交后重试" >&2; return 8
    fi
    state_set "CODING_BASE=${CODING_BASE}"
    state_set "CODING_HEAD=${local_head}"
  fi
  echo "CODING round ${round} => ${CODING_RESULT:-缺失输出契约}"
  [[ "$CODING_RESULT" =~ ^PIPELINE_RESULT:\ PR=[0-9]+$ || "$CODING_RESULT" = 'PIPELINE_RESULT: PUSHED' ]]
}

wave_pr_review() { # Wave-only final PR review gate (#198); $1=round $2=pr [$PR_REVIEW_RECOVER=1 → --recover]
  local round="$1" pr="$2"
  # #191 role env precedence: REVIEW_MODEL already reflects any explicit
  # PIPELINE_REVIEW_MODEL override applied at config load; MAX_ROUNDS is the
  # inherited review budget (no new settings).
  export PIPELINE_REVIEW_MAX_ROUNDS="$MAX_ROUNDS"
  [ -n "$REVIEW_MODEL" ] && export PIPELINE_REVIEW_MODEL="$REVIEW_MODEL"
  export PIPELINE_AGENT_CLI="$AGENT_CLI"
  CURRENT_OUTPUT="${LOGS}/round${round}-review-output.md"
  : > "$CURRENT_OUTPUT"
  local result_json="${WORK}/.pr-review-result.json"
  : > "$result_json"   # 旧机器结果必须先清空：失败进程绝不沿用旧 JSON 批准
  local recover_flag=""
  [ -n "${PR_REVIEW_RECOVER:-}" ] && recover_flag="--recover"
  unset PR_REVIEW_RECOVER || true
  local rc=0
  PYTHONPATH="${PIPELINE_PYTHONPATH:-$(cd "$SKILL_DIR/../.." && pwd)}" \
  "${PIPELINE_PYTHON:-python3}" -m pipeline.review_pr \
    --work "$WORK" --wt "${WORK}/wt" --git-repo "$MAIN_REPO" --gh-repo "$REPO" \
    --branch "$BRANCH" --base "$BASE" --issue "$ISSUE_REF" \
    --pr "$pr" --round "$round" --output "$result_json" \
    --output-md "$CURRENT_OUTPUT" ${recover_flag} || rc=$?
  if [ "$rc" -ne 0 ]; then
    state_set "VERDICT=WAIT"
    echo "ERROR: PR review 进程失败（rc=${rc}）；旧机器结果不予采纳" >&2
    return 1
  fi
  if [ ! -s "$result_json" ]; then
    state_set "VERDICT=WAIT"
    echo "ERROR: PR review 未产生机器结果（rc=${rc}）" >&2
    return 1
  fi
  # The JSON tuple is the exact frozen evidence from the persisted report;
  # run.sh never recomputes it.
  local jverdict jpr jbase jhead jcontract
  jverdict="$(jq -r '.VERDICT // empty' "$result_json")"
  jpr="$(jq -r '.REVIEW_PR // empty' "$result_json")"
  jbase="$(jq -r '.REVIEW_BASE // empty' "$result_json")"
  jhead="$(jq -r '.REVIEW_HEAD // empty' "$result_json")"
  jcontract="$(jq -r '.REVIEW_CONTRACT // empty' "$result_json")"
  # #198/#191 accepted-guard: ONE fresh typed live read-back immediately
  # before any state/approval publication — exact PR number, owned head
  # branch, target base name, 40-hex base/head OIDs, OPEN, same-repo — plus
  # the full accepted legacy contract. Any absent/different value = WAIT;
  # nothing is reused from an earlier call.
  local live_json live_live=0
  live_json="$(gh pr view "$pr" --repo "$REPO" --json number,baseRefName,baseRefOid,headRefName,headRefOid,state,isCrossRepository 2>/dev/null || true)"
  if [ -n "${live_json}" ] && jq -e \
      --arg pr "${jpr:-${pr}}" --arg head "${jhead}" --arg base_name "${BASE}" \
      --arg base "${jbase}" --arg branch "${BRANCH}" \
      'type=="object" and .number==($pr|tonumber) and (.state|ascii_upcase)=="OPEN"
         and .isCrossRepository==false and .headRefName==$branch
         and .baseRefName==$base_name and .headRefOid==$head and .baseRefOid==$base
         and (.headRefOid|test("^[0-9a-fA-F]{40}$")) and (.baseRefOid|test("^[0-9a-fA-F]{40}$"))' \
      <<<"${live_json}" >/dev/null; then
    live_live=1
  fi
  local live_contract
  live_contract="$(contract_fingerprint)"
  if [ "${live_live}" != 1 ]; then
    state_set "VERDICT=WAIT"
    echo "ERROR: PR 活读不一致或缺字段（number/base/head/state），不予采纳旧结论" >&2
    return 1
  fi
  if [ -n "${jcontract}" ] && [ "${jcontract}" != "${live_contract}" ]; then
    state_set "VERDICT=WAIT"
    echo "ERROR: 契约已变化（${jcontract} -> ${live_contract}）；不予采纳旧结论" >&2
    return 1
  fi
  state_set "REVIEW_PR=${jpr:-$pr}"
  state_set "REVIEW_BASE=${jbase}"
  state_set "REVIEW_HEAD=${jhead}"
  state_set "REVIEW_ROUND=${round}"
  state_set "REVIEW_CONTRACT=${jcontract}"
  [ -n "$jhead" ] && state_set "CODING_HEAD=${jhead}"
  state_set "VERDICT=${jverdict:-MISSING}"
  # Manual-policy approval evidence (#191): the exact reviewed tuple, and the
  # lowercase handoff is NOT a review round metric.
  if [ "$jverdict" = "APPROVE" ] && [ "$MERGE_POLICY" = manual ]; then
    emit_event review approved "$(jq -nc --arg pr "${jpr:-$pr}" --arg head "$jhead" --arg base "$jbase" --arg round "$round" --arg contract "$jcontract" '{pr:$pr,head:$head,base:$base,round:($round|tonumber),contract:$contract}')" || true
  fi
  post_issue_trace "review-round-${round}" "$CURRENT_OUTPUT" "REVIEW_${round}_POSTED" || true
  echo "REVIEW (wave) round ${round} => PIPELINE_VERDICT: ${jverdict:-缺失输出契约}"
  [ "$jverdict" = "APPROVE" ] || return 1
}

cmd_review() {
  require_contract || return 1
  local round="${3:-$(current_round)}"
  [ "$round" -gt 0 ] || { echo "ERROR: 没有已完成的 coding 轮次，先跑 coding" >&2; exit 2; }
  local pr; pr="$(state_last PR)"
  [ -n "$pr" ] || { echo "ERROR: state 无 PR 号，先跑 coding" >&2; exit 2; }
  state_set "VERDICT=MISSING"
  if [ "${PIPELINE_WAVE_ENGINE:-0}" = "1" ]; then
    # Wave-only final PR gate (#198): strong-model review + session-routed
    # hotfix in pipeline.review_pr; legacy standalone review path untouched.
    wave_pr_review "$round" "$pr"
    return
  fi
  local review_head final_head review_base final_base review_contract pr_base
  review_contract="$(contract_fingerprint)"
  pr_base="$(gh pr view "$pr" --repo "$REPO" --json baseRefName --jq .baseRefName)" || return 1
  [ "$pr_base" = "$BASE" ] || { echo "ERROR: PR 目标分支已变化，停止审查" >&2; return 1; }
  review_head="$(gh pr view "$pr" --repo "$REPO" --json headRefOid --jq .headRefOid)" || return 1
  review_base="$(gh pr view "$pr" --repo "$REPO" --json baseRefOid --jq .baseRefOid)" || return 1
  [[ "$review_head" =~ ^[0-9a-fA-F]{40}$ ]] || { echo "ERROR: 无法确定 PR head" >&2; return 1; }
  [[ "$review_base" =~ ^[0-9a-fA-F]{40}$ ]] || { echo "ERROR: 无法确定 PR 主分支版本" >&2; return 1; }
  if [ -n "$(state_last CODING_HEAD)" ] && [ "$(state_last CODING_HEAD)" != "$review_head" ]; then
    state_set "VERDICT=HEAD_MOVED"
    echo "PR 在 Coding 后更新，需要保留远端提交并重新验证" >&2
    return 0
  fi
  if [ -n "$(state_last CODING_BASE)" ] && [ "$(state_last CODING_BASE)" != "$review_base" ]; then
    state_set "VERDICT=BASE_MOVED"
    echo "主分支在 Coding 后更新，需要同步并重新验证" >&2
    return 0
  fi
  state_set "REVIEW_START_HEAD=${review_head}"
  state_set "REVIEW_START_BASE=${review_base}"
  publish_snapshot "review-round-${round}-start"
  mkdir -p "${WORK}/review-worktrees"
  local review_parent
  review_parent="$(cd "${WORK}/review-worktrees" && pwd -P)"
  REVIEW_ROOT="$(mktemp -d "${review_parent}/round${round}.XXXXXX")"
  run_agent "${SKILL_DIR}/prompts/review-agent.md" review "$MAIN_REPO" "${LOGS}/round${round}-review-output.md" || { echo "ERROR: Review Agent 失败" >&2; return 1; }
  local verdict; verdict="$(final_line "$CURRENT_OUTPUT" | sed -nE 's/^PIPELINE_VERDICT: (APPROVE|CHANGES_REQUIRED|WAIT)[[:space:]]*$/\1/p')"
  final_head="$(gh pr view "$pr" --repo "$REPO" --json headRefOid --jq .headRefOid)" || return 1
  final_base="$(gh pr view "$pr" --repo "$REPO" --json baseRefOid --jq .baseRefOid)" || return 1
  [[ "$final_head" =~ ^[0-9a-fA-F]{40}$ && "$final_base" =~ ^[0-9a-fA-F]{40}$ ]] || { echo "ERROR: 无法确定审查后的 PR 版本" >&2; return 1; }
  if [ "$review_head" != "$final_head" ]; then
    verdict=HEAD_MOVED
    printf '\n流水线：审查期间 PR head 已变化，原结论作废，需保留远端更新并重新审查。\n' >> "$CURRENT_OUTPUT"
  fi
  if [ "$review_head" = "$final_head" ] && [ "$review_base" != "$final_base" ]; then
    verdict=BASE_MOVED
    printf '\n流水线：审查期间主分支已变化，需要同步并重新验证。\n' >> "$CURRENT_OUTPUT"
  fi
  if [ "$review_contract" != "$(contract_fingerprint)" ] || [ "$(state_last CONTRACT_READY)" != "$review_contract" ]; then
    verdict=WAIT
    printf '\n流水线：审查期间契约或决策已变化，原结论作废，需重新确认并审查。\n' >> "$CURRENT_OUTPUT"
  fi
  state_set "REVIEW_HEAD=${review_head}"
  state_set "REVIEW_BASE=${review_base}"
  state_set "REVIEW_PR=${pr}"
  state_set "REVIEW_ROUND=${round}"
  state_set "REVIEW_CONTRACT=${review_contract}"
  state_set "VERDICT=${verdict:-MISSING}"
  # Manual-policy approval evidence (#191): machine-readable, captured from the
  # actual run (not from user body); the API verifies live values again later.
  # Only the manual policy arms an approval candidate; auto-if-green merges in
  # the same run and never registers one.
  if [ "$verdict" = APPROVE ] && [ "$MERGE_POLICY" = manual ]; then
    emit_event review approved "$(jq -nc --arg pr "$pr" --arg head "$review_head" --arg base "$review_base" --arg round "$round" --arg contract "$review_contract" '{pr:$pr,head:$head,base:$base,round:($round|tonumber),contract:$contract}')" || true
  fi
  case "$verdict" in
    CHANGES_REQUIRED) cp "$CURRENT_OUTPUT" "${LOGS}/round${round}-review-feedback.md" ;;
  esac
  [ -z "$verdict" ] || post_issue_trace "review-round-${round}" "$CURRENT_OUTPUT" "REVIEW_${round}_POSTED" || true
  echo "REVIEW round ${round} => PIPELINE_VERDICT: ${verdict:-缺失输出契约}"
  [ -n "$verdict" ]
}

cmd_finish() {
  require_contract || return 1
  local round="${3:-$(current_round)}"
  [ "$round" -gt 0 ] || { echo "ERROR: 没有已完成的 coding 轮次" >&2; exit 2; }
  local pr; pr="$(state_last PR)"
  [ -n "$pr" ] || { echo "ERROR: state 无 PR 号" >&2; exit 2; }
  local force="${FORCE:-0}"
  local verdict; verdict="$(state_last VERDICT)"
  # 使用本次任务授权范围内的审查结果，不假设目标仓库的 CI 状态。
  if [ "$force" != "1" ] && [ "$verdict" != "APPROVE" ]; then
    echo "NOT_APPROVED: 最近审查结论为 ${verdict:-无}；绿门=审查通过（本地验证）。强行合并需 FORCE=1" >&2
    exit 2
  fi
  local head reviewed_head current_base pr_base
  head="$(gh pr view "$pr" --repo "$REPO" --json headRefOid --jq .headRefOid)" || return 1
  [[ "$head" =~ ^[0-9a-fA-F]{40}$ ]] || { echo "ERROR: 无法确定 PR head" >&2; return 1; }
  reviewed_head="$(state_last REVIEW_HEAD)"
  pr_base="$(gh pr view "$pr" --repo "$REPO" --json baseRefName --jq .baseRefName)" || return 1
  [ "$pr_base" = "$BASE" ] || { echo "ERROR: PR 目标分支已变化，停止合并" >&2; return 1; }
  current_base="$(gh pr view "$pr" --repo "$REPO" --json baseRefOid --jq .baseRefOid)" || return 1
  [[ "$current_base" =~ ^[0-9a-fA-F]{40}$ ]] || { echo "ERROR: 无法确定当前主分支版本" >&2; return 1; }
  if [ -z "$(state_last REVIEW_BASE)" ] || [ "$current_base" != "$(state_last REVIEW_BASE)" ]; then
    echo "BASE_MOVED: 主分支自审查后已变化，需要重新同步和审查" >&2; return 7
  fi
  if [ "$force" != "1" ] && [ "$head" != "$reviewed_head" ]; then
    echo "HEAD_MOVED: PR 在审查后更新，需要协调远端提交并重新审查" >&2; return 8
  fi
  if [ "$force" != "1" ] && { [ "$(state_last REVIEW_PR)" != "$pr" ] || [ "$(state_last REVIEW_ROUND)" != "$round" ] || [ "$(state_last REVIEW_CONTRACT)" != "$(contract_fingerprint)" ]; }; then
    echo "ERROR: 当前 PR、head 或契约与审查结果不一致，请重新审查" >&2; return 1
  fi
  # API-approved manual merge (#191): the local reviewed evidence must still
  # exactly match the approved candidate captured at review time; updated local
  # evidence must never bypass the originally reviewed candidate.
  if [ -n "${PIPELINE_APPROVED_HEAD:-}" ]; then
    if [ "$(state_last REVIEW_PR)" != "${PIPELINE_APPROVED_PR:-}" ] \
       || [ "$(state_last REVIEW_HEAD)" != "$PIPELINE_APPROVED_HEAD" ] \
       || [ "$(state_last REVIEW_BASE)" != "${PIPELINE_APPROVED_BASE:-}" ] \
       || [ "$(state_last REVIEW_CONTRACT)" != "${PIPELINE_APPROVED_CONTRACT:-}" ] \
       || [ "$(state_last REVIEW_ROUND)" != "${PIPELINE_APPROVED_ROUND:-}" ]; then
      echo "ERROR: 本地审查记录与已批准证据不一致，拒绝合并" >&2; return 1
    fi
  fi
  require_not_manual || return 1
  # #191 extra CI guard: only for the explicitly routed auto-if-green policy
  # (env); legacy config-driven merges keep the prior path untouched. Accept
  # only a successfully parsed array with all buckets pass — including an
  # empty array, solely when gh itself succeeded; any gh failure or malformed
  # output is unknown and never green. Re-read exact head/base after success.
  if [ "$force" != "1" ] && [ "${PIPELINE_MERGE_POLICY:-}" = "auto-if-green" ]; then
    local checks_json gh_rc=0 ci_ok=0
    checks_json="$(gh pr checks "$pr" --repo "$REPO" --required --json name,state,bucket)" || gh_rc=$?
    if [ "$gh_rc" -ne 0 ]; then
      echo "CI_UNKNOWN: required checks 读取失败，按未知处理，不自动合并" >&2; return 9
    fi
    if ! jq -e 'type=="array"' <<<"$checks_json" >/dev/null; then
      echo "CI_UNKNOWN: required checks 输出无法解析，不自动合并" >&2; return 9
    fi
    if jq -e 'length>0 and all(.[]; .bucket=="pass")' <<<"$checks_json" >/dev/null; then
      ci_ok=1
    elif jq -e 'length==0' <<<"$checks_json" >/dev/null; then
      echo "CI_NONE: provider 明确无 required checks；继续本地绿门合并" >&2
      ci_ok=1
    else
      echo "CI_NOT_GREEN: required checks 未全部通过，不自动合并" >&2; return 10
    fi
    if [ "$ci_ok" = 1 ]; then
      local ci_head ci_base
      ci_head="$(gh pr view "$pr" --repo "$REPO" --json headRefOid --jq .headRefOid)" || return 1
      ci_base="$(gh pr view "$pr" --repo "$REPO" --json baseRefOid --jq .baseRefOid)" || return 1
      [ "$ci_head" = "$head" ] && [ "$ci_base" = "$current_base" ] || { echo "REFS_MOVED: CI 期间 PR head/base 已变化，重新同步审查" >&2; return 8; }
    fi
  fi
  local merge_status=0
  if [ -n "${PIPELINE_MERGE_GUARD:-}" ]; then
    "$PIPELINE_MERGE_GUARD" "$REPO" "$pr" "$head" || merge_status=$?
  else
    gh pr merge "$pr" --repo "$REPO" --merge --match-head-commit "$head" || merge_status=$?
  fi
  if [ "$merge_status" -ne 0 ]; then
    local after_head after_base
    after_head="$(gh pr view "$pr" --repo "$REPO" --json headRefOid --jq .headRefOid)" || return 1
    after_base="$(gh pr view "$pr" --repo "$REPO" --json baseRefOid --jq .baseRefOid)" || return 1
    [[ "$after_head" =~ ^[0-9a-fA-F]{40}$ && "$after_base" =~ ^[0-9a-fA-F]{40}$ ]] || return 1
    if [ "$after_head" != "$head" ]; then echo "HEAD_MOVED: PR 在合并请求期间更新" >&2; return 8; fi
    if [ "$after_base" != "$current_base" ]; then echo "BASE_MOVED: 主分支在合并请求期间更新" >&2; return 7; fi
    return 1
  fi
  state_set "MERGED=${pr}"
  cat > "${WORK}/.merged-comment.md" <<EOF
🤖 流水线自动生成 · 阶段：merge

PR #${pr} 已合并到 ${BASE}（head ${head}，审查轮次 ${round}，FORCE=${force}）。实际验证范围和结果见审查报告；需要真机/生产复核的验收点请维护者执行后关闭本单。
EOF
  gh issue comment "$issue" --repo "$REPO" --body-file "${WORK}/.merged-comment.md" || echo "WARN: 已合并，但 issue 评论回写失败" >&2
  set_pipeline_label pipeline/merged || echo "WARN: PR 已合并，但标签未更新" >&2
  publish_snapshot merged
  emit_event merge merged "$pr"
  echo "MERGED pr=${pr}"
  if [ "$CLEANUP_AFTER_MERGE" = "true" ]; then
    cmd_cleanup
  fi
}

handle_approve() { # $1=pr $2=round （verdict=APPROVE 时的共享处理：manual 等待 / auto-if-green 合并）
  local pr="$1" round="$2" finish_status
  if [ "$MERGE_POLICY" = "manual" ]; then
    set_pipeline_label pipeline/blocked || exit $?
    { printf '🤖 流水线自动生成 · 阶段：review\n\n审查通过（第 %s 轮）。按 manual 策略等维护者合并：`./run.sh finish %s %s`（带红合并 FORCE=1）。报告：issue-%s/logs/round%s-review-output.md\n' "$round" "$ISSUE_REF" "$round" "$issue" "$round" \
      | gh pr comment "$pr" --repo "$REPO" --body-file - 2>/dev/null \
      || echo "WARN: PR 回写失败，结论仅在本地" >&2; }
    echo "REVIEW_APPROVED: 审查通过。按 manual 策略等你拍板合并： ./run.sh finish ${ISSUE_REF} ${round}（带红合并 FORCE=1）" >&2
    exit 6
  fi
  emit_event merge started "$pr" || exit $?
  if cmd_finish loop "$issue" "$round"; then exit 0; else finish_status=$?; fi
  if [ "$finish_status" = 7 ] || [ "$finish_status" = 8 ]; then
    # Legacy bounded resync: surface drift to cmd_loop for the bounded retry;
    # Wave recovery reaches handle_approve separately and keeps its hold.
    if [ "${PIPELINE_WAVE_ENGINE:-0}" != "1" ]; then
      return "$finish_status"
    fi
    set_pipeline_label pipeline/blocked || exit $?
    printf '主分支或 PR 反复变化，保留现场；详情见本地日志。\n' > "${WORK}/.blocked.md" || exit $?
    post_issue_trace sync-blocked "${WORK}/.blocked.md" SYNC_BLOCKED_POSTED || true
    publish_snapshot sync-blocked || exit $?
    echo "主分支或 PR 已变化，保留现场；重新同步后重跑 loop" >&2
    exit 5
  fi
  set_pipeline_label pipeline/blocked || exit $?
  { printf '🤖 流水线自动生成 · 阶段：merge\n\n审查通过但门禁未绿，已挂起；带红合并需维护者拍板后 FORCE=1 ./run.sh finish %s %s。归因见审查报告。\n' "$ISSUE_REF" "$round" \
    | gh pr comment "$pr" --repo "$REPO" --body-file - 2>/dev/null \
    || echo "WARN: PR 回写失败" >&2; }
  echo "MERGE_GATE: 门禁未绿，已挂起；带红合并需用户拍板后 FORCE=1 重跑 finish" >&2
  exit 6
}

cmd_loop() {
  # 全自动循环：在两个人工关口自动停（决策包未决、合并红门）
  # 铁律：任何停机状态必须在 GitHub 留痕（无人值守时终端不可靠）；回写失败仅警告不中断
  require_contract || return 3
  post_issue_trace spec-contract "${WORK}/contract.md" CONTRACT_POSTED || { echo "ERROR: 契约未能回写 issue" >&2; return 1; }
  cmd_init
  if [ -s "${WORK}/.restored-snapshot.json" ]; then
    local historical_base current_base
    historical_base="$(jq -r '.spec_base_oid // .source_checkout_head // empty' "${WORK}/.restored-snapshot.json")"
    current_base="$(git -C "$MAIN_REPO" rev-parse "refs/remotes/origin/${BASE}")" || return 1
    if [ -n "$historical_base" ]; then
      echo "历史快照代码基线 ${historical_base}；当前 ${BASE} ${current_base}。Coding/Review 将结合当前代码核对契约。"
    fi
  fi
  # 开工留痕：标签 + 评论，让无人值守的观察者知道队列已启动
  set_pipeline_label pipeline/in-progress
  [ "$(state_last LOOP_STARTED)" != "1" ] && {
    printf '🤖 流水线自动生成 · 阶段：coding\n\n开始自动交付（目标 %s，最多 %s 轮，合并策略 %s）。后续每轮审查结论与合并结果都会回写本 issue。\n' "$BASE" "$MAX_ROUNDS" "$MERGE_POLICY" \
      | gh issue comment "$issue" --repo "$REPO" --body-file - 2>/dev/null \
      && state_set "LOOP_STARTED=1" || true
  }
  publish_snapshot loop-start
  local round pr verdict sync_attempts=0 coding_status
  round="$(next_round)"
  while [ "$round" -le "$MAX_ROUNDS" ]; do
    # Guarded resume (#198, Wave engine only): durable PR + CODING_HEAD +
    # CODING_BASE goes through the Python PR recovery gate BEFORE any Wave
    # republish (which would reject a current final repair head anyway).
    # Post-ready base/contract drift => blocked; never an unrelated legacy agent.
    local pr_state resume_verdict
    if [ "${PIPELINE_WAVE_ENGINE:-0}" = "1" ]; then
      pr_state="$(state_last PR)"
      if [ -n "$pr_state" ] && [ -n "$(state_last CODING_HEAD)" ] && [ -n "$(state_last CODING_BASE)" ]; then
        echo "=== ROUND ${round}: PR gate recovery (PR #${pr_state}) ==="
        PR_REVIEW_RECOVER=1 wave_pr_review "$round" "$pr_state" || true
        resume_verdict="$(state_last VERDICT)"
        if [ "$resume_verdict" = "APPROVE" ]; then
          publish_snapshot "review-round-${round}"
          handle_approve "$pr_state" "$round"
        fi
        set_pipeline_label pipeline/blocked
        printf 'PR gate recovery 未通过（%s），保留现场；报告见本地日志。\n' "${resume_verdict:-无}" > "${WORK}/.blocked.md"
        post_issue_trace pr-recovery-blocked "${WORK}/.blocked.md" PR_RECOVERY_BLOCKED_POSTED || true
        publish_snapshot pr-recovery-blocked
        echo "PR_RECOVERY_BLOCKED: 保留现场等人工" >&2
        exit 4
      fi
    fi
    emit_event coding started "$round"
    echo "=== ROUND ${round}: coding ==="
    if cmd_coding loop "$issue" "$round"; then coding_status=0; else coding_status=$?; fi
    publish_snapshot "coding-round-${round}"
    if [ "$coding_status" != 0 ]; then
      if [ "$coding_status" = 8 ]; then
        sync_attempts=$((sync_attempts+1))
        if [ "$sync_attempts" -lt "$MAX_ROUNDS" ]; then
          echo "Coding 基线或远端 PR 不一致，重新同步（${sync_attempts}/${MAX_ROUNDS}）"
          continue
        fi
      fi
      set_pipeline_label pipeline/blocked
      printf 'Coding 第 %s 轮未成功，保留现场；详情见本地日志。\n' "$round" > "${WORK}/.blocked.md"
      post_issue_trace coding-blocked "${WORK}/.blocked.md" CODING_BLOCKED_POSTED || true
      publish_snapshot coding-blocked
      echo "CODING_BLOCKED: 本次运行未成功，保留现场" >&2
      exit 3
    fi
    pr="$(state_last PR)"
    [ -n "$pr" ] || {
      echo "NO_PR: coding 未产出 PR，停机等人工" >&2
      set_pipeline_label pipeline/blocked
      { printf '🤖 流水线自动生成 · 阶段：coding\n\n第 %s 轮 Coding Agent 未产出 PR（BLOCKED 或输出契约缺失），已停机等人工。本地日志：issue-%s/logs/round%s-coding-output.md\n' "$round" "$issue" "$round" \
        | gh issue comment "$issue" --repo "$REPO" --body-file - 2>/dev/null \
        || echo "WARN: issue 回写失败，日志仅在本地" >&2; }
      publish_snapshot coding-blocked
      exit 3; }
    emit_event coding pr "$pr"
    echo "=== ROUND ${round}: review (PR #${pr}) ==="
    emit_event review started "$round"
    if ! cmd_review loop "$issue" "$round"; then
      publish_snapshot "review-round-${round}-failed"
      set_pipeline_label pipeline/blocked
      printf 'Review 第 %s 轮未成功，保留现场；详情见本地日志。\n' "$round" > "${WORK}/.blocked.md"
      post_issue_trace review-blocked "${WORK}/.blocked.md" REVIEW_BLOCKED_POSTED || true
      publish_snapshot review-blocked
      echo "REVIEW_BLOCKED: 本次审查未成功，保留现场" >&2
      exit 4
    fi
    publish_snapshot "review-round-${round}"
    verdict="$(state_last VERDICT)"
    # Wave route already emits dated per-attempt stage='review' verdict events
    # from the gate (#192); the generic shell-final event stays legacy-only.
    [ "${PIPELINE_WAVE_ENGINE:-0}" = "1" ] || emit_event review "$verdict" "$round"
    # Legacy APPROVE drift: map finish BASE/HEAD_MOVED onto the bounded sync
    # case below (retry + exhausted logging); handle_approve exits itself on
    # success (0), manual hold (6) and non-drift gate failures (6).
    if [ "$verdict" = "APPROVE" ]; then
      local approve_rc=0
      if handle_approve "$pr" "$round"; then :; else approve_rc=$?; fi
      if [ "$approve_rc" = 7 ]; then verdict=BASE_MOVED
      elif [ "$approve_rc" = 8 ]; then verdict=HEAD_MOVED; fi
    fi
    case "$verdict" in
      CHANGES_REQUIRED)
        echo "round ${round} 打回，反馈保存在本地，进入 round $((round+1))"
        round=$((round+1)) ;;
      BASE_MOVED|HEAD_MOVED)
        sync_attempts=$((sync_attempts+1))
        if [ "$sync_attempts" -ge "$MAX_ROUNDS" ]; then
          set_pipeline_label pipeline/blocked
          printf '主分支或 PR 反复变化，达到 %s 次同步尝试上限；保留现场。\n' "$MAX_ROUNDS" > "${WORK}/.blocked.md"
          post_issue_trace sync-blocked "${WORK}/.blocked.md" SYNC_BLOCKED_POSTED || true
          publish_snapshot sync-blocked
          echo "主分支或 PR 反复变化，达到重试上限；保留现场" >&2
          exit 5
        fi
        echo "主分支或 PR 已变化，重新同步并审查（${sync_attempts}/${MAX_ROUNDS}）" ;;
      *)
        set_pipeline_label pipeline/blocked
        { printf '🤖 流水线自动生成 · 阶段：review\n\n' | cat - "$CURRENT_OUTPUT" \
          | gh pr comment "$pr" --repo "$REPO" --body-file - 2>/dev/null \
          || echo "WARN: PR 回写失败，报告仅在本地 ${LOGS}/round${round}-review-output.md" >&2; }
        echo "verdict=${verdict}；停机等人工（报告已回写 PR，标签 pipeline/blocked）" >&2
        publish_snapshot review-blocked
        exit 4 ;;
    esac
  done
  set_pipeline_label pipeline/blocked
  { printf '🤖 流水线自动生成 · 阶段：review\n\n%s 轮内未获 APPROVE，按安全阀停机等人工；各轮反馈见本 issue 评论区与本地 logs。\n' "$MAX_ROUNDS" \
    | gh issue comment "$issue" --repo "$REPO" --body-file - 2>/dev/null \
    || echo "WARN: issue 回写失败" >&2; }
  publish_snapshot max-rounds-blocked
  echo "MAX_ROUNDS(${MAX_ROUNDS}) 未通过；停机等人工" >&2
  exit 5
}

remove_owned_worktree() {
  local target="$1" ignored_list
  ignored_list="$(mktemp "${WORK}/.ignored-files.XXXXXX")"
  if ! git -C "$target" ls-files --others --ignored --exclude-standard --directory --no-empty-directory > "$ignored_list"; then
    echo "WARN: 无法检查被忽略的文件，保留 ${target}" >&2
    rm -f "$ignored_list"
    return 0
  fi
  if [ -s "$ignored_list" ]; then
    echo "WARN: 工作区包含被 Git 忽略的文件，保留 ${target}；请核对后自行处理" >&2
    rm -f "$ignored_list"
    return 0
  fi
  rm -f "$ignored_list"
  if git -C "$MAIN_REPO" worktree remove "$target"; then
    echo "REMOVED worktree ${target}"
  else echo "WARN: 工作区有未保存内容或无法移除，保留 ${target}" >&2; fi
}

cmd_cleanup() {
  # 清理该 issue 的重量级产物：Coding worktree + Review 的 /tmp 审查工作树
  # 保留轻量证据：logs/、contract.md、decision-package*、state.env
  local merged; merged="$(state_last MERGED)"
  local force="${FORCE:-0}"
  if [ -z "$merged" ] && [ "$force" != "1" ]; then
    echo "ERROR: state 无 MERGED 记录，拒绝清理（防误删未合并/进行中的工作）；确认放弃用 FORCE=1 ./run.sh cleanup ${issue}" >&2
    exit 2
  fi
  local wt="${WORK}/wt"
  if [ -d "$wt" ]; then
    remove_owned_worktree "$wt"
  fi
  # Wave 执行的 run-*/w<digits>-… 与 assemble-w<digits>* 工作树（本 issue 自有）。
  # 仅通过 remove_owned_worktree 安全移除（拒绝脏/忽略文件，绝不 force），
  # 日志、patch、pi-sessions 等证据全部保留。
  local waves_parent wt_path
  if [ -d "${WORK}/waves" ]; then
    waves_parent="$(cd "${WORK}/waves" && pwd -P)"
    while IFS= read -r wt_path; do
      case "$wt_path" in
        "$waves_parent"/run-*/w[0-9]*-*) remove_owned_worktree "$wt_path" ;;
        "$waves_parent"/run-*/assemble-w[0-9]*) remove_owned_worktree "$wt_path" ;;
      esac
    done < <(git -C "$MAIN_REPO" worktree list --porcelain | sed -n 's/^worktree //p')
  fi
  local pr; pr="$(state_last PR)"
  if [ -n "$pr" ]; then
    local d wt_path review_parent
    if [ -d "${WORK}/review-worktrees" ]; then
      review_parent="$(cd "${WORK}/review-worktrees" && pwd -P)"
      while IFS= read -r wt_path; do
        case "$wt_path" in
          "$review_parent"/*/*)
            d="${wt_path%/*}"
            remove_owned_worktree "$wt_path"
            [ -d "$wt_path" ] || rmdir "$d" 2>/dev/null || true ;;
        esac
      done < <(git -C "$MAIN_REPO" worktree list --porcelain | sed -n 's/^worktree //p')
    fi
  fi
  rm -f "${WORK}/.coding-fix-tpl.md"
  echo "KEPT 证据文件：logs/ contract.md decision-package*.md state.env（体积小，可长期保留）"
}

cmd_answer() { # 交互答题：【问你】逐题拍板，【默认过】自动通过；非交互 ./run.sh answer <issue> "Q1=B;Q2=A"（显式答复可推翻默认）
  local answers="${WORK}/decision-package.answers.md"
  local pkg_json="${WORK}/decision-package.json"
  [ -f "$pkg_json" ] || { echo "ERROR: 缺少 ${pkg_json}；先跑 spec 出决策包（旧版决策包无 json，可手写 ${answers}，格式 Q1: B）" >&2; exit 2; }
  local answers_tmp="${WORK}/.answers-pending"
  : > "$answers_tmp"
  local inline="${3:-}"
  local ovr="${WORK}/.answer-overrides"; : > "$ovr"
  if [ -n "$inline" ]; then
    printf '%s\n' "$inline" | tr ';' '\n' | while IFS= read -r pair; do
      local q a; q="${pair%%=*}"; a="${pair#*=}"; q="${q// /}"
      if [ -n "$q" ] && [ -n "$a" ]; then printf '%s\t%s\n' "$q" "$a" >> "$ovr"; fi
    done
  fi
  local n id title rec tier ans opt_label auto_lines auto_cnt ask_cnt unanswered previous package_hash
  package_hash="$(decision_package_fingerprint)"
  n="$(jq '.questions | length' "$pkg_json")"
  local i=0; auto_cnt=0; ask_cnt=0; auto_lines=""; ask_ids=""; unanswered=""
  # 第一遍：显式答复 + 【默认过】自动通过（列出一行题面，让你知道过了什么）
  while [ "$i" -lt "$n" ]; do
    id="$(jq -r --argjson i "$i" '.questions[$i].id' "$pkg_json")"
    tier="$(jq -r --argjson i "$i" '.questions[$i].tier // "ask"' "$pkg_json")"
    rec="$(jq -r --argjson i "$i" '.questions[$i].recommendation // empty' "$pkg_json")"
    local ovr_val; ovr_val="$(awk -F'\t' -v q="$id" '$1==q{print $2; exit}' "$ovr")"
    previous=""
    if [ -f "$answers" ] && [ "$(cat "${WORK}/.answer-package-hash" 2>/dev/null || true)" = "$package_hash" ]; then
      previous="$(awk -v prefix="${id}: " 'index($0,prefix)==1 {print substr($0,length(prefix)+1); exit}' "$answers")"
      case "$previous" in *'（显式答复）') previous="${previous%（显式答复）}" ;; *) previous="" ;; esac
    fi
    if [ -n "$ovr_val" ]; then
      echo "${id}: ${ovr_val}（显式答复）" >> "$answers_tmp"
    elif [ -n "$previous" ]; then
      echo "${id}: ${previous}（显式答复）" >> "$answers_tmp"
    elif [ "$tier" = "auto" ]; then
      echo "${id}: ${rec}（默认通过）" >> "$answers_tmp"
      title="$(jq -r --argjson i "$i" '.questions[$i].title' "$pkg_json")"
      opt_label="$(jq -r --argjson i "$i" --arg k "$rec" '.questions[$i].options[] | select(.key == $k) | .label' "$pkg_json" 2>/dev/null || true)"
      auto_lines="${auto_lines}  ${id} ${title} → ${rec}）${opt_label}\n"
      auto_cnt=$((auto_cnt+1))
    else
      ask_ids="${ask_ids} ${i}"
    fi
    i=$((i+1))
  done
  if [ "$auto_cnt" -gt 0 ]; then
    echo "以下 ${auto_cnt} 题按推荐【默认通过】（完整背景与理由见决策包，随时可重新 answer 推翻）："
    printf '%b' "$auto_lines"
    echo
  fi
  # 第二遍：【问你】逐题拍板
  for i in $ask_ids; do
    id="$(jq -r --argjson i "$i" '.questions[$i].id' "$pkg_json")"
    title="$(jq -r --argjson i "$i" '.questions[$i].title' "$pkg_json")"
    rec="$(jq -r --argjson i "$i" '.questions[$i].recommendation // empty' "$pkg_json")"
    printf '\n%s %s 【问你】\n' "$id" "$title"
    jq -r --argjson i "$i" '.questions[$i].options[] | "  \(.key)) \(.label)"' "$pkg_json"
    [ -n "$rec" ] && printf '  （倾向 %s，但拿不准）\n' "$rec"
    printf '你的选择: '
    ans=""
    [ -t 0 ] && read -r ans
    if [ -z "$ans" ]; then
      if [ -t 0 ] && [ -n "$rec" ]; then ans="$rec"; else ans="（未答）"; unanswered="${unanswered} ${id}"; fi
    fi
    if [ "$ans" = '（未答）' ]; then echo "${id}: ${ans}" >> "$answers_tmp"
    else echo "${id}: ${ans}（显式答复）" >> "$answers_tmp"; fi
    ask_cnt=$((ask_cnt+1))
  done
  mv "$answers_tmp" "$answers"
  printf '%s\n' "$package_hash" > "${WORK}/.answer-package-hash"
  publish_snapshot answers
  echo
  echo "答复已保存：${answers}（问你 ${ask_cnt} 题，默认过 ${auto_cnt} 题）"
  sed 's/^/  /' "$answers"
  rm -f "$ovr"
  if [ -n "$unanswered" ]; then
    echo "ERROR:【问你】档未答复：${unanswered}；请补齐后再生成契约" >&2
    return 2
  fi
  if [ -t 0 ]; then
    printf '\n现在继续生成实施契约？[Y/n] '
    local go; read -r go
    if [ "${go:-Y}" = "Y" ] || [ "${go:-Y}" = "y" ]; then cmd_spec; fi
  fi
}

cmd_status() {
  echo "issue=${issue} repo=${REPO} base=${BASE} branch=${BRANCH}"
  echo "work=${WORK}"
  [ -f "$STATE" ] && cat "$STATE" || echo "(无状态)"
  echo "--- 最近机器行 ---"
  for f in "${LOGS}"/spec-output.md "${LOGS}"/round*-coding-output.md "${LOGS}"/round*-review-output.md; do
    [ -f "$f" ] && { echo "$(basename "$f"): $(grep -E '^(SPEC_RESULT|PIPELINE_RESULT|PIPELINE_VERDICT)' "$f" | tail -1)" || true; }
  done
}

cmd_check() {
  require_contract || return 1
  echo "契约与状态指纹一致：${ISSUE_REF}"
  if [ -s "${WORK}/.restored-snapshot.json" ]; then
    jq -r '"快照阶段：\(.stage)；历史 Spec 基线：\(.spec_base_oid // "未记录")；原工作区未提交状态：\(if .untransferred_source_status then "历史工作区有未转移内容" elif .coding_status == null then "未记录" elif .coding_status == "" then "干净" else "有未提交或未跟踪内容（快照未携带文件本体）" end)"' "${WORK}/.restored-snapshot.json"
  fi
  local live_base
  live_base="$(git -C "$MAIN_REPO" ls-remote --heads origin "refs/heads/${BASE}")" || return 1
  [ -n "$live_base" ] || { echo "ERROR: 无法获取当前目标分支" >&2; return 1; }
  echo "当前远端目标分支：${live_base}"
  if [ -s "${WORK}/.restored-snapshot.json" ]; then
    local historical_base current_oid
    historical_base="$(jq -r '.spec_base_oid // .source_checkout_head // empty' "${WORK}/.restored-snapshot.json")"
    current_oid="${live_base%%[[:space:]]*}"
    if [ -n "$historical_base" ]; then
      if [ "$historical_base" = "$current_oid" ]; then echo "代码基线：与历史快照一致"
      else echo "代码基线：已从 ${historical_base} 变化到 ${current_oid}，后续 Coding/Review 应核对影响"; fi
    fi
  fi
}

# ---------- 入口 ----------
stage="${1:?usage: run.sh [-c config.json] <spec|answer|init|coding|review|finish|loop|cleanup|status|snapshot|restore|check> <issue>}"
lock
case "$stage" in
  spec|conversation|answer|init|coding|review|finish|loop|restore|check)
    require_not_manual || exit 2 ;;
esac
case "$stage" in
  init|coding|review|finish|loop|check) restore_if_missing ;;
esac
case "$stage" in
  spec)   cmd_spec ;;
  conversation) cmd_conversation "$@" ;;
  init)   cmd_init ;;
  coding) if cmd_coding "$@"; then rc=0; else rc=$?; fi; publish_snapshot coding-manual; exit "$rc" ;;
  review) if cmd_review "$@"; then rc=0; else rc=$?; fi; publish_snapshot review-manual; exit "$rc" ;;
  finish) if cmd_finish "$@"; then rc=0; else rc=$?; publish_snapshot finish-blocked; fi; exit "$rc" ;;
  loop)   cmd_loop ;;
  answer) cmd_answer "$@" ;;
  cleanup) cmd_cleanup ;;
  status) cmd_status ;;
  snapshot) python3 "${SKILL_DIR}/snapshots.py" publish --work "$WORK" --repo "$REPO" --issue "$issue" --stage manual --base "$BASE" --repo-path "$MAIN_REPO" --scope "${PIPELINE_WORK_KEY:-}" ;;
  restore) restore_snapshot ;;
  check) cmd_check ;;
  *) echo "usage: run.sh [-c config.json] <spec|answer|init|coding|review|finish|loop|cleanup|status|snapshot|restore|check> <issue>"; exit 1 ;;
esac
