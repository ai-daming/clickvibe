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

- [apps/README.md](apps/README.md)
- [docs/design/standalone.md](docs/design/standalone.md)
- [docs/design/standalone-team.md](docs/design/standalone-team.md)
- [docs/issue-contract.md](docs/issue-contract.md)

## Responsibilities and Engineering Invariants (Do Not Violate)

- **Responsibility split.** `clickvibe-server` handles Web Console and Feishu integration, projects and delivery, and does not call models. `clickvibe-runner` actively claims work and hosts the team: Lead coordinates Worker implementation and Reviewer independent review. Optional `clickvibe-intake` discusses requirements before issue creation.
- **Approval is bound to a candidate.** An approval applies only to the exact candidate it was given for; a changed candidate requires fresh approval.
- **Conditional approval inheritance on conflict-free queue re-verification.** When a candidate that already received a human approval enters the merge queue solely because the target branch advanced, and the queue completes a pure conflict-free machine synthesis (no conflict-return to Lead for code rework), the original approval is inherited and the merge proceeds without a second human approval only if all of the following hold: (1) the original approval is recorded with its exact head, baseline and audit credentials matching the issuing channel's authenticated entry contract; (2) the requirement body, project delivery policy and human-feedback digest are unchanged; (3) the protected-path diff of the synthesized head against the new baseline is item-for-item identical to the approved candidate's diff against its original baseline (no addition, deletion or content change; for globally manual projects or protected target branches, the whole business change matches the approved candidate beyond the pure baseline merge); (4) local checks and hosted CI are green on the new baseline. Any unmet condition, a failed or unverifiable protected-path diff comparison, an invalid or missing approval credential, or a legacy queue record lacking the original approval evidence fails closed to fresh human approval. The audit trail preserves the full derivation: the original approval (Origin head and approval credentials) and the queue synthesis (Synth head) with the protected-path no-difference verdict.
- **Re-verify on baseline or requirement changes.** When the baseline or requirements change, prior verification is invalid and must be re-run.
- **Credential isolation.** `CV_SERVER_TOKEN` is shared by Server and Runner. `CV_INTAKE_TOKEN` is shared by Server and Intake. Only Server uses `CV_ADMIN_PASSWORD`. All three values must be distinct when configured.
- **Single writer per project repository.** A project repository has at most one Server writer.
- **External operation results.** When the outcome of an external operation is unknown, check the project facts first instead of blindly repeating the write. Keep the phase and redacted cause in a bounded, single-line diagnostic. Reads happen only when needed, with bounded retries on transient errors.
- **Issue contract sync.** From the repository root, run `scripts/sync-embedded-protocols.sh` after changing `docs/issue-contract.md`; it syncs the contract to `apps/internal/intake/issue-contract.md`.
- **Small, independently mergeable Issues (soft guidance).** Prefer splitting work into minimal independently mergeable Issues chained with `Depends-on: #N` when each earlier merge leaves compilation, existing behavior, and system invariants intact; keep a single atomic Issue only when an intermediate state would break the system or an external contract. See [docs/issue-contract.md](docs/issue-contract.md).
- **Single-responsibility files (soft guidance).** Keep each file focused on one responsibility. When a non-test source file exceeds roughly 400–500 lines, check during implementation or self-review whether it mixes independent concerns (such as protocol/transport, core state machines, external command wrappers, or prompt/copy rendering); prefer splitting it into multiple files in the same package by responsibility. Do not mechanically fragment cohesive logic or compress formatting just to meet a line count. Test files have no line limit.
- Add failure-path tests when changing external I/O, error wrapping, retry logic, or user-facing failure notifications.
- Baseline failures are failures. A test that already fails before a change, on any platform the suite runs on, is a defect to fix: reproduce it, find the root cause, and fix the code, the fixture, or the synchronization. Do not excuse it as environmental or pre-existing, do not rely on another platform's green CI, and never make it pass by skipping or loosening an assertion.
- Hold on both platforms. The suite is developed on macOS and runs in production on Linux (Ubuntu). Platform-specific code sits behind a build tag, and a change specific to one platform leaves the other's behaviour unchanged unless the defect exists on both. Failure wording (curl, git) is matched against the production host's wording, not only the CI image's.
- An agent runs under a managed `TMPDIR` about 103 bytes long and inside a live worker environment, and the suite is run by agents. A test never hosts a Unix socket under `t.TempDir()`: it uses a short isolated root or the product's own socket path. A test that applies a task environment to the process replaces the worker endpoint, socket and credential rather than merging over the ambient ones. A diagnostic keeps its trailing cause when a managed path fills the line.
- Make the load you start on purpose stop at a fixed time. On a machine that other agents and the person working on it share, a command you start in order to load that machine (a stress or soak run, a loop of busy processes, a suite run repeated in a loop) runs under `timeout` with a bound you state when you start it, or under a watchdog that was started before it and detached from the shell that runs the command. Either way the stop comes at a fixed time and reaches every process the command started. A `kill` at the end of the command or an `EXIT` trap does not count, because a command that is moved to the background, interrupted or cut off may never get to them. Write down the load's process group before it starts (or every process ID when the parts run in separate sessions), so that what does not stop can be found and stopped.

## Verification

The [CI workflow](.github/workflows/ci.yml) defines automated checks. The [acceptance goals](docs/design/standalone.md#验收重点) describe observable outcomes. Implementers and reviewers choose how to verify them. Report what passed, failed, or remains unverified. Partial results cannot establish end-to-end success.
