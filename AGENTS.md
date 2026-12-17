# ClickVibe Agent Engineering Guide

Repository-level guardrails for all coding and review agents working in `ai-daming/clickvibe`.

## Design principles

- **Occam’s razor.** Minimize complexity across the whole system. Reuse or simplify existing concepts, workflows, and data. Use one concept when one suffices. Give each business fact and decision a single authoritative source. Local convenience alone never justifies added complexity elsewhere.
- **KISS.** Follow the user's natural workflow. Use conversation context, carry forward decisions that still apply, and ask again only when a material change, ambiguity, or missing authorization requires it. Keep internal bookkeeping out of the user's instructions.
- **YAGNI.** Remove redundant rules first. Before adding a concept, step, state, field, tool, or prompt constraint, ask which confirmed need would still go unmet after reusing or simplifying what exists. If none, leave it out. Verify the simplest solution against the actual user journey, including relevant failure and recovery paths.

## Requirement sources and decision authority

- Choose implementation details within the agreed scope. Each new product concept, state, workflow, permission, default, or acceptance criterion must follow from the requester’s stated needs, a confirmed business rule, or a condition essential to the requested outcome.
- An agent’s assumptions, drafts, Issues, and past implementations cannot establish a requirement on their own. Leave unconfirmed extensions out. Ask only when a material business decision remains unresolved and blocks the requested outcome.
- Check for omissions and additions during review. Compare the result with the original request and trace new behavior back to its source. If a design or Issue expands the scope without support, flag the discrepancy and reassess that part before implementing it.

## Authoritative Docs
- Product Issue contract (used by Feishu Intake, Lead, and Reviewer): `docs/issue-contract.md`. Developers can optionally use a local `$gh-issue` skill.
- Architecture & component designs: `docs/design/daemon.md`, `docs/design/feishu-bridge.md`, `docs/design/actor-orchestration.md`

## Engineering Invariants (Do Not Violate)

- Scope external queries to the lifecycle phase that needs them, including when adding shared readers. [Execution read-path guards](apps/daemon/internal/archtest/read_path_test.go) check direct discovery imports and dependency lookups. [GitHub issue reader tests](apps/daemon/internal/github/client_test.go) check that ordinary reads skip `blocked_by`.
- Preserve a bounded, single-line, secret-redacted cause for CLI and HTTP failures. Use bounded, context-aware retries only for transient failures on pure reads; task-level waits for external failures are a separate durable backoff profile (`docs/design/daemon.md` §5.1), not a read retry. Each remote write is a single attempt: on an uncertain outcome the system reconciles automatically by reading the remote first, re-executes only after the effect is proven absent and the existing gates pass, and pauses when evidence is missing or conflicting. [GitHub retry and diagnostic guards](apps/daemon/internal/github/retry_invariants_test.go) cover the CLI adapter.
- Name the phase and redacted cause in failure or pause messages. Offer only recovery actions valid for the current state and pending effect. The [Feishu recovery notice matrix](apps/feishu-bridge/internal/bridge/recovery_guidance_test.go) checks those command sets.
- Add failure-path tests when changing external I/O, error wrapping, retry logic, or user-facing failure notifications.
- Baseline failures are failures. A test that already fails before a change, on any platform the suite runs on, is a defect to fix: reproduce it, find the root cause, and fix the code, the fixture, or the synchronization. Do not excuse it as environmental or pre-existing, do not rely on another platform's green CI, and never make it pass by skipping or loosening an assertion.
- Hold on both platforms. The suite is developed on macOS and runs in production on Linux (Ubuntu). Platform-specific code sits behind a build tag, and a change specific to one platform leaves the other's behaviour unchanged unless the defect exists on both. Failure wording (curl, git) is matched against the production host's wording, not only the CI image's.
- An agent runs under a managed `TMPDIR` about 103 bytes long and inside a live worker environment, and the suite is run by agents. A test never hosts a Unix socket under `t.TempDir()`: it takes a short root (`shimtest.ShortSocketRoot`) or the product's own socket path. A test that applies a task environment to the process replaces the worker endpoint, socket and credential rather than merging over the ambient ones. A diagnostic keeps its trailing cause when a managed path fills the line.
- Make the load you start on purpose stop at a fixed time. On a machine the daemon, other agents and the person working on it share, a command you start in order to load that machine (a stress or soak run, a loop of busy processes, a suite run repeated in a loop) runs under `timeout` with a bound you state when you start it, or under a watchdog that was started before it and detached from the shell that runs the command. Either way the stop comes at a fixed time and reaches every process the command started. A `kill` at the end of the command or an `EXIT` trap does not count, because a command that is moved to the background, interrupted or cut off may never get to them. Write down the load's process group before it starts (or every process ID when the parts run in separate sessions), so that what does not stop can be found and stopped. One run of [the shard runner](.github/scripts/daemon-test-shards.py) is not such a command: it gives every shard it starts a `-test.timeout` of its own; repeating it in a loop is such a command.

## Verification Commands
- Daemon, the full suite: run it the way CI does, in parallel lanes under a production-length `TMPDIR`. A single-process `go test ./...` outruns the default per-package timeout of `internal/runner` on a development machine: `python3 .github/scripts/daemon-test-shards.py --fixture "$(mktemp -d)/clickvibe-daemon-fixture"`
- Daemon, one package while iterating: `cd apps/daemon && go test ./internal/<package>/`
- Feishu bridge: `cd apps/feishu-bridge && go test ./...`
