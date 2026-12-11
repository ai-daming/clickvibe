# ClickVibe Agent Engineering Guide

Repository-level guardrails for all coding and review agents working in `ai-daming/clickvibe`.

## Authoritative Docs
- Product Issue contract (used by Feishu Intake, Lead, and Reviewer): `docs/issue-contract.md`. Developers can optionally use a local `$gh-issue` skill.
- Architecture & component designs: `docs/design/daemon.md`, `docs/design/feishu-bridge.md`, `docs/design/actor-orchestration.md`, `docs/design/external-failure-handling.md`

## Engineering Invariants (Do Not Violate)

- Scope external queries to the lifecycle phase that needs them, including when adding shared readers. [Execution read-path guards](apps/daemon/internal/archtest/read_path_test.go) check direct discovery imports and dependency lookups. [GitHub issue reader tests](apps/daemon/internal/github/client_test.go) check that ordinary reads skip `blocked_by`.
- Preserve a bounded, single-line, secret-redacted cause for CLI and HTTP failures. Never blind-replay a remote write: each write attempt runs exactly once, and an uncertain outcome is reconciled against the remote state before any replay. [GitHub retry and diagnostic guards](apps/daemon/internal/github/retry_invariants_test.go) cover the CLI adapter.
- Target policy for external failures (`docs/design/external-failure-handling.md`, tracked by #453, #454 and #455): a waitable Git or GitHub failure, read or write, must not pause a task for human input. Retry, park and resume the task automatically with backoff, and pause only when the reconcile is inconclusive for a non-network reason, a human must fix credentials or access, or a decision is required. Until #454 ships, keep the implemented behavior: bounded in-place retries on pure reads, then a reconcile pause. Explicit recovery authorizations (`/resume --confirm`, `/retry-merge`, `/resolve-unmerged`) stay human-only.
- Name the phase and redacted cause in failure or pause messages. Offer only recovery actions valid for the current state and pending effect. Under the target policy a parked task offers `/cancel` only, never `/resume`. The [Feishu recovery notice matrix](apps/feishu-bridge/internal/bridge/recovery_guidance_test.go) checks those command sets.
- Add failure-path tests when changing external I/O, error wrapping, retry, auto-wait or recovery logic, or user-facing failure notifications.

## Verification Commands
- Daemon: `cd apps/daemon && go test ./...`
- Feishu bridge: `cd apps/feishu-bridge && go test ./...`
