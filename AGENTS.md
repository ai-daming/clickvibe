# ClickVibe Agent Engineering Guide

Repository-level guardrails for all coding and review agents working in `ai-daming/clickvibe`.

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
- Make the load you start on purpose stop at a fixed time. The machines the suite runs on are shared with the daemon, other agents and the person at the machine, so a command started to load one on purpose (a stress or soak run, a loop of busy processes, a suite run repeated in a loop) runs under `timeout` with a duration taken from the time the run needs, or under a watchdog started before it that stops it at a fixed time, and the stop reaches every process the command started. A `kill` at the end of the command or an `EXIT` trap does not count, because a command that is moved to the background, interrupted or cut off may never get to them. The command records what it started, every process ID or the one process group, so that what does not stop can be found and stopped. One run of [the shard runner](.github/scripts/daemon-test-shards.py) is not such a command: it bounds every shard it runs by itself.

## Verification Commands
- Daemon, the full suite: run it the way CI does, in parallel lanes under a production-length `TMPDIR`. A single-process `go test ./...` outruns the default per-package timeout of `internal/runner` on a development machine: `python3 .github/scripts/daemon-test-shards.py --fixture "$(mktemp -d)/clickvibe-daemon-fixture"`
- Daemon, one package while iterating: `cd apps/daemon && go test ./internal/<package>/`
- Feishu bridge: `cd apps/feishu-bridge && go test ./...`
