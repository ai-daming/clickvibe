# ClickVibe Agent Engineering Guide

Repository-level guardrails for all coding and review agents working in `ai-daming/clickvibe`.

## Authoritative Docs
- Product Issue contract (used by Feishu Intake, Lead, and Reviewer): `docs/issue-contract.md`. Developers can optionally use a local `$gh-issue` skill.
- Architecture & component designs: `docs/design/daemon.md`, `docs/design/feishu-bridge.md`, `docs/design/actor-orchestration.md`

## Engineering Invariants (Do Not Violate)

1. **Lifecycle & Read-Path Isolation**
   - Keep external queries scoped to the lifecycle phase that actually needs them.
   - Do not bundle scheduling-only lookups (such as issue `blocked_by` dependencies) into generic entity readers used on execution hot paths (`lead`, `review`, `merge`).
2. **Never Swallow Underlying Error Causes**
   - When wrapping CLI or HTTP failures (`gh`, git, external APIs), preserve a single-line, length-bounded, secret-redacted summary of the underlying `stderr` / HTTP error.
   - Never surface bare exit codes (e.g., `exited with status 1`) without actionable diagnostic context.
3. **Retry Only Idempotent Reads; Never Blindly Retry Writes**
   - Transient network/5xx errors on pure read-only (`GET`) external calls may use bounded short backoff retries that respect `ctx.Done()`.
   - Any remote write or side-effecting mutation (`POST`, `PUT`, `PATCH`, `DELETE`, PR creation, branch push, PR merge, notifications) must never be blindly retried; uncertain write outcomes must enter explicit reconciliation.
4. **Actionable Failure UX**
   - User-facing failure/pause notifications (e.g., Feishu bridge, GitHub comments) must clearly indicate the human-readable phase, redacted cause, and **only** the recovery actions valid for the current state / `pending_effect` (e.g., only show `/resolve-unmerged` when a `merge:` effect is pending).
5. **Test Failure Paths, Not Just Happy Paths**
   - Any change touching external I/O, error wrapping, retry logic, or user-facing failure notifications must include unit tests asserting failure-path behavior (redacted error surfacing, retry vs. non-retry boundaries, and phase-appropriate user prompts).

## Verification Commands
- Daemon: `cd apps/daemon && go test ./...`
- Feishu bridge: `cd apps/feishu-bridge && go test ./...`
