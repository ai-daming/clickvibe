---
name: clickvibe-pr-analyze
description: ClickVibe 2.0 adapted PR & Delivery Review skill. Analyze a GitHub PR or ClickVibe delivery workspace against its frozen baseline and locked Contract. Produce an evidence-bound Chinese report (Decision Brief + Technical Appendix) with prior-finding closure ledger, invariant audit, circuit-breaker preflight, and strict LGTM gating.
metadata:
  origin: "Adapted from daming-skills/pr-analyze v0.14.0 by 大铭 (https://github.com/ai-daming)"
  compatibility: "Requires authenticated gh CLI and git for GitHub PR reviews; falls back to local git/workspace diff for ClickVibe pre-PR review."
---

# ClickVibe PR & Delivery Analyze

Analyze the current PR or ClickVibe delivery facts and the exact reviewed code, then produce a structured, evidence-bound Chinese review report (and structured ClickVibe `ReviewVerdict` JSON when invoked by ClickVibe's `reviewer` role).

Keep discovery and reporting read-only with respect to GitHub. GitHub review submission, commenting, approval, or merge require explicit policy/human authorization.

## 1. Report storage (ClickVibe default)

Unless overridden by project settings, save persistent Markdown reports under:

```text
~/.clickvibe/pr-reports/{owner}-{repo}/pr-{number}-{YYYYMMDD}-{HHMMSS}.md
```

For local pre-PR ClickVibe deliveries, save under `~/.clickvibe/pr-reports/local/{wishId}-round-{round}.md`.

## 2. Freeze the review baseline

- For GitHub PRs: fetch live metadata via `gh pr view` and freeze exact `baseRefOid`, `headRefOid`, `mergeable`, `mergeStateStatus`, `isDraft`, `statusCheckRollup`, and linked Issues. Branch names alone are never a baseline.
- For ClickVibe local deliveries: freeze `contract.fingerprint` and current `git rev-parse HEAD` (if git repo).
- Treat these merge gates explicitly:
  - `CONFLICTING` / `DIRTY`: merge blocked
  - `isDraft`: not ready for approval or merge
  - `BLOCKED` / `UNSTABLE` / pending / failed / cancelled / missing required checks: not green
  - `UNKNOWN`: unresolved, never equivalent to clean
- If HEAD changes mid-review, refresh live facts and re-assess against the exact new HEAD; never mix evidence across heads.

## 3. First-review vs Re-review & Circuit Breaker Preflight

Determine the mode explicitly:

- `first-review`: complete 5-pass review against the frozen Contract / PR baseline.
- `re-review`:
  1. Build a **Closure Ledger** for every prior finding (`finding`, `invariantId`, `contractAnchor`, original reproduction, claimed fix, current-head verified result).
  2. Rerun prior reproductions at exact current HEAD, then review the delta and every affected invariant.
  3. Run mandatory **Circuit Breaker Preflight** (see `references/circuit-breaker.md`):
     - `NORMAL`: no breaker tripped.
     - `DESIGN_TRIPPED`: same contract-anchored invariant has a second independently reachable violating enforcement point, or a repair leaves another point inside frozen scope unresolved.
     - `EVIDENCE_TRIPPED`: closure claim is not supported by exact current HEAD, original reproduction, or claimed validation.
     - `RELEASED`: prior breaker cleanly closed with full evidence.
  4. Record **Scope Audit** explicitly: `NOT_REQUIRED`, `INCOMPLETE`, or `COMPLETE` (`COMPLETE` is only allowed with row-level inventory/matrix evidence at exact HEAD).

## 4. Exact source & 5-pass review

Prepare detached worktree or exact current HEAD (never mutate/stash/reset user working tree). Use `references/checklist.md` and `references/invariant-audit.md` for stateful/concurrency/recovery changes.

Perform all 5 passes:
1. Data-flow and roundtrip tracing
2. Correctness, safety, state, and concurrency invariants
3. Implementation completeness, Contract alignment, and architecture fit
4. Compatibility, migration, tests, operations, and scope drift
5. Adversarial second pass for boundary conditions and failure paths (when external CLI/API calls, error wrapping, retries, or user notifications change, explicitly verify: no swallowed `stderr`/root cause, no scheduling-only lookups coupled into execution hot paths, no unsafe retries on remote writes, phase-appropriate recovery instructions, and failure-path test coverage)

Apply the **Occam gate** to any proposed new abstraction/layer: name the acceptance criterion it closes, its real consumer, and why existing mechanisms cannot express it.

## 5. Evidence-bound findings & Severity calibration

Every finding MUST record:
- `severity`:
  - `CRITICAL`: demonstrated runtime bug, security vulnerability, data loss/corruption, or correctness failure reachable in normal flow without safety net — **blocks approval**
  - `WARNING`: meaningful abnormal behavior or operational risk — normally fix, does not automatically block unless policy/contract requires
  - `INFORMATIONAL`: clarity/maintainability improvement — non-blocking
- `confidence`: `1`–`10` (omit below 5 unless exceptional)
- `location`: exact file path and line at reviewed HEAD
- `contractAnchor`: which Contract AC / invariant / requirement is violated
- `evidence`: observed code path, reproduction, or command output (strictly separate **Fact** vs **Inference** vs **Recommendation**)
- `impact`, `minimalClosure`, and `nonGoal`

## 6. Two-layer Chinese report & Strict LGTM gate

Follow `references/report-template.md`:
1. **Decision Brief（决策简报）**：让维护者一遍读懂当前结论、阻塞项、风险与下一步动作；
2. **Technical Evidence Appendix（技术证据附录）**：精确 SHA、Closure Ledger、不变量/熔断器状态、逐条 finding 证据与验证命令。

- Visible review identity: `**身份：Review Agent**`.
- Use `APPROVE` **ONLY** when exact current HEAD has no `CRITICAL` or blocking findings, is non-draft, has green required gates and a stable baseline, and has no approval-blocking `INCOMPLETE` breaker audit. Use `CHANGES_REQUIRED` for actionable defects and `WAIT` for blockers requiring external action or a human decision.
- Never bury skipped/failed checks: record the failed action, raw error, impact on confidence, and fallback used.
