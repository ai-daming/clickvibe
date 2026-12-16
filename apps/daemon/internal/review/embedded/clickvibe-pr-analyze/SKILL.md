---
name: clickvibe-pr-analyze
description: ClickVibe 2.0 adapted PR & Delivery Review skill. Analyze a GitHub PR or ClickVibe delivery workspace against its frozen baseline and locked Contract. Produce an evidence-bound Chinese report (Decision Brief + Technical Appendix) with prior-finding closure ledger, invariant audit, circuit-breaker preflight, and strict LGTM gating.
metadata:
  origin: "Adapted from daming-skills/pr-analyze v0.14.0 by 大铭 (https://github.com/ai-daming)"
  compatibility: "Requires authenticated gh CLI and git for GitHub PR reviews; falls back to local git/workspace diff for ClickVibe pre-PR review."
---

# ClickVibe PR & Delivery Analyze

Analyze the current PR, delivery evidence and exact candidate. Write an evidence-based review report in Chinese. In a ClickVibe reviewer turn, submit the formal decision through the tool, command or structured result supplied by the daemon. The chat reply can explain the outcome in natural language.

Keep discovery and reporting read-only with respect to GitHub. GitHub review submission, commenting, approval, or merge require explicit policy/human authorization.

## 1. Report storage (ClickVibe default)

Unless overridden by project settings, save persistent Markdown reports under:

```text
~/.clickvibe/pr-reports/{owner}-{repo}/pr-{number}-{YYYYMMDD}-{HHMMSS}.md
```

For local pre-PR ClickVibe deliveries, save under `~/.clickvibe/pr-reports/local/{wishId}-round-{round}.md`.

## 2. Freeze the review baseline

- For standalone GitHub PR reviews: fetch live metadata via `gh pr view` and freeze exact `baseRefOid`, `headRefOid`, `mergeable`, `mergeStateStatus`, `isDraft`, `statusCheckRollup`, and linked Issues. Branch names alone are never a baseline.
- When invoked by the ClickVibe Daemon: use the GitHub snapshot it supplies for the exact candidate head/base — CI, merge gates, PR metadata, and linked Issues come from that snapshot instead of being re-fetched, and make no independent remote calls for metadata it already covers. Validate that the snapshot pins the exact reviewed head and base before relying on it.
- For ClickVibe local deliveries: freeze `contract.fingerprint` and current `git rev-parse HEAD` (if git repo).
- Treat these merge gates explicitly:
  - `CONFLICTING` / `DIRTY`: merge blocked
  - `isDraft`: not ready for approval or merge
  - `BLOCKED` / `UNSTABLE` / pending / failed / cancelled / missing required checks: not green
  - `UNKNOWN`: unresolved, never equivalent to clean
- If the candidate head or base moves mid-review, or the metadata source cannot be validated, never mix evidence across heads and never reuse coverage computed against stale refs: standalone reviews refresh live facts themselves; in Daemon mode report the stale/unverifiable evidence and leave refreshing and final gating to the Daemon.

### 2.1 Partial delivery（部分交付）

A PR description that starts with `Refs #<issue>` and carries the quoted `**部分交付 / Partial delivery**` statement is a human-agreed partial delivery: the merge intentionally leaves the source Issue open.

- Do not report the work listed under `剩余验收事项 / Remaining acceptance work`, or the source Issue staying open, as a defect or a missing result.
- Evidence the review prompt names as deferred（人已同意本轮不再必需的 `- CI:` / `- Manual:` 证据）must not be demanded this round; every other declared requirement is still required.
- Do report `CHANGES_REQUIRED` when the description misstates the scope — work the candidate does not deliver is missing from the remaining list, or work it does deliver is listed there — or when the description closes the source Issue with a closing keyword（`Closes/Fixes/Resolves #<issue>`）.

## 3. First-review vs Re-review & Circuit Breaker Preflight

Determine the mode explicitly:

- `first-review`: complete 5-pass review against the frozen Contract / PR baseline.
- `re-review` (**convergence-first**):
  1. Build a **Closure Ledger** for every prior finding (`finding`, `invariantId`, `contractAnchor`, original reproduction, claimed fix, current-head verified result).
  2. Rerun prior reproductions at exact current HEAD, then focus on regressions introduced by the new delta. Do **not** expand re-review by stacking progressively rarer external fault injections on unchanged or peripheral paths; any low-probability compound edge case noticed along the way goes to non-blocking `follow-up`.
  3. Run mandatory **Circuit Breaker Preflight** (see `references/circuit-breaker.md`):
     - `NORMAL`: no breaker tripped.
     - `DESIGN_TRIPPED`: same contract-anchored invariant has a second independently reachable **blocking-grade** (`CRITICAL` or single common failure) violating enforcement point, or a repair leaves another blocking point inside frozen scope unresolved. Non-blocking `WARNING` / compound rare-failure edge cases must **never** trip or sustain `DESIGN_TRIPPED`.
     - `EVIDENCE_TRIPPED`: closure claim is not supported by exact current HEAD, original reproduction, or claimed validation.
     - `RELEASED`: prior breaker cleanly closed with full evidence (remaining low-probability compound edge cases, if any, recorded as non-blocking follow-up).
  4. Record **Scope Audit** explicitly: `NOT_REQUIRED`, `INCOMPLETE`, or `COMPLETE` (`COMPLETE` is only allowed with row-level inventory/matrix evidence at exact HEAD).

## 4. Exact source & 5-pass review

Prepare detached worktree or exact current HEAD (never mutate/stash/reset user working tree). Use `references/checklist.md` and `references/invariant-audit.md` for stateful/concurrency/recovery changes.

### 4.0 Read the committed change on demand (ClickVibe daemon mode)

The daemon prompt attaches NO patch text; it names the frozen base and head. Read the change yourself with read-only Git commands only, always naming both explicit revisions and ending pathspecs with `--`; never use branch names or HEAD-relative ranges, and never fetch or discover remotes:

```bash
# Full changed-path inventory (covers renames: R lines list old and new path; deletions: D)
git diff --name-status -M <frozen-base> <frozen-head> --
# Bounded file or module traversal while judging specific paths
git diff -M --stat <frozen-base> <frozen-head> -- <path>
git diff -M <frozen-base> <frozen-head> -- <path>
# Exact candidate content
git show <frozen-head>:<path>
```

- Range semantics: the review gate proved the frozen base is an ancestor of the frozen head, so the two-dot form equals the old merge-base (triple-dot) range; with arbitrary endpoints triple-dot silently follows a different merge-base, so keep both revisions explicit.
- Re-review: first reproduce every prior finding at the frozen head and diff the prior delta's files before expanding scope.
- If a Git command fails or evidence is missing/unreadable, record the exact command with a bounded, single-line, redacted cause as MISSING evidence plus the effective next step. Never fabricate results, never treat missing evidence as verified, and never bypass an approval or merge gate because of it.

Perform all 5 passes:
1. Data-flow and roundtrip tracing
2. Correctness, safety, state, and concurrency invariants
3. Implementation completeness, Contract alignment, and architecture fit
4. Compatibility, migration, tests, operations, and scope drift (see the [Vacuous Test Audit](references/checklist.md#vacuous-test-audit))
5. Adversarial second pass for boundary conditions and failure paths. When external CLI/API calls, error wrapping, retries, or user notifications change, verify that errors retain the redacted `stderr` or root cause, execution hot paths exclude scheduling-only lookups, remote writes avoid unsafe retries, and recovery instructions match the current phase.

Treat CI checks and local commands as evidence, not verdicts:
- Overall green is gate state, not proof that tests, assertions, or coverage ran. A passing check counts as execution evidence only from this same candidate/base, when its workflow/job evidence shows the verification ran and covers the criterion; a green job name alone proves neither optional-step execution nor required coverage. Covered commands need not be rerun.
- Independently inspect the diff, relevant test assertions, and acceptance risks. Run targeted local verification only for evidence gaps, specific failures, required independent reproduction or real-entry acceptance, and prior blocking findings' reproductions plus the current delta. Local green never substitutes for required GitHub CI or stale, missing, pending, failed, or cancelled checks.
- Record per verification item in the existing B6 table: source/revision, actual check or command, result, and covered criterion or remaining gap.

Apply the **Occam gate** to any proposed new abstraction/layer: name the acceptance criterion it closes, its real consumer, and why existing mechanisms cannot express it.

## 5. Evidence-bound findings & Severity calibration

Every finding MUST record:
- `severity` & **Blocking bar (cost-benefit calibration)**:
  - `CRITICAL`: demonstrated runtime bug, security vulnerability, data loss/corruption, or correctness failure reachable in normal flow without safety net — **blocks approval** (`blocking: true`)
  - `WARNING`: meaningful abnormal behavior or operational risk — only set `blocking: true` when reachable via normal flow or a **single common failure** (e.g., network timeout, upstream 5xx, process crash/normal restart) without an adequate safety net. Edge cases that require **multiple independent rare external faults to coincide** (e.g., hot-upgrade timing combined with concurrent manual config deletion or a manually locked git worktree) and do not cause silent data corruption or security exposure MUST be non-blocking (`blocking: false`) and recorded as follow-up — being reproducible via fault injection does not by itself justify blocking merge.
  - `INFORMATIONAL`: clarity/maintainability improvement — non-blocking (`blocking: false`)
- `confidence`: `1`–`10` (omit below 5 unless exceptional)
- `summary`: plain-language statement of the finding
- verified location at the reviewed HEAD, when available
- `contractAnchor`: which Contract AC / invariant / requirement is violated
- `evidence`: observed code path, reproduction, or command output (strictly separate **Fact** vs **Inference** vs **Recommendation**)
- `impact`, `minimalClosure`, and `nonGoal`

In the Daemon verdict, use `findings` objects with a brief `summary`. For a verified anchor, add the repository-relative `path` and a single positive integer `line` on the right side of the diff at the reviewed HEAD. Omit both coordinates when unavailable or unverified. Keep `severity`, `blocking`, and `summary` in `structuredFindings`.

The optional `verification` string array records each command or CI check and its actual result. Record evidence gaps in the report.

## 6. Two-layer Chinese report & Strict LGTM gate

Follow `references/report-template.md`:
1. **Decision Brief（决策简报）**：让维护者一遍读懂当前结论、阻塞项、风险与下一步动作；
2. **Technical Evidence Appendix（技术证据附录）**：精确 SHA、Closure Ledger、不变量/熔断器状态、逐条 finding 证据与验证命令。

- Visible review identity: `**身份：Review Agent**`.
- Use `APPROVE` **ONLY** when exact current HEAD has no `CRITICAL` or blocking findings, is non-draft, has green required gates and a stable baseline, and has no approval-blocking `INCOMPLETE` breaker audit. Use `CHANGES_REQUIRED` for actionable defects and `WAIT` for blockers requiring external action or a human decision.
- `WAIT` 的 `decisionBrief` 用简短、通俗的中文写三部分。先说本次审查是否发现代码缺陷，或证据是否不足。紧接着写明具体阻断和已有数字，交代基准版本上同一检查的结果或说明未查。说清问题是本次新增、原本就有，还是暂时无法归因。最后列出当前真正可行的处理选项，每项附一条符合实际情况、可原样发在当前讨论中的回复。
- 将主要阻断放在简报前部，解释必要术语。精确 SHA、运行编号和详细日志放在 `summary` 的技术证据中。仅提供等待人工处理时可执行的动作。回复带着补充的证据或决定重新进入审查，仍须通过原有检查。
- Never bury skipped/failed checks: record the failed action, raw error, impact on confidence, and fallback used.
