# team — standalone execution team

`team.Run(ctx, job, models, dir, sink)` runs one job: a Lead model assigns
Workers, each Worker develops in its own detached git worktree, the harness
integrates their commits into a candidate, runs the project checks and asks an
independent Reviewer to decide. An approved, clean candidate is published to
the job's stable branch with a compare-and-swap `git update-ref`.

`clickvibe-runner` requests work from Server and starts one Team per active
claim. Runner capacity counts Teams. Each Lead chooses how to use that Team’s
Worker slots within `models.max_workers`.

## Conversation and operations

After setup the Team reports its start once. The Lead reads Issue comments
between turns and while waiting. Use `cv_comment` to reply to the user,
including progress questions. Project status changes require explicit
operations in the channel. The Intake model is never part of the Team.

Each turn starts a CLI in the member's checkout. The input is readable Markdown with
the assignment, issue, checkout, roster, history, inbox and check evidence.
Standard output is free text and is logged. A sentence, a code block or a JSON
example can never submit a change or approve it. Send messages explicitly to
deliver them to teammates. The Lead decides how to split, integrate and rework
the job within the configured capacity. A new task gets a branch off the latest project
target when the Lead starts. A resumed task keeps its previous work. Both `cv_integrate` and `cv_review` refresh that
branch and combine it with the selected work. Running Workers keep their
own checkouts. Pass an empty list to sync without consuming any results.
Omit the list for all finished work on integration, or to wait for all on review.
A selected subset can be reviewed while others work. Its approval goes back to
the Lead when work is outstanding. The Lead can include or explicitly withdraw
remaining work with `cv_stop` before final review. Reassigning the same Worker
continues from its pending changes. A merge conflict returns to the Lead for
resolution by a Worker. The Lead can supply or update a required plan on
assignment or review. Repeated requests for evidence also go back to the Lead.
There is no fixed turn count. Per-call timeouts and cancellation still apply.

| Caller | Available tools |
| --- | --- |
| Every member | `cv_team` lists teammates, `cv_talk` sends a message by ID and `cv_inbox` reads replies. The Reviewer has ID `review`. |
| Every member when the board is open | `cv_read` searches, `cv_post` publishes a message and optional references. |
| Lead | `cv_assign`, `cv_stop`, `cv_wait`, `cv_integrate`, `cv_review`, `cv_comment`, `cv_needs_input`, `cv_no_changes` |
| Worker | `cv_done` returns results and evidence. The harness collects commits. |
| Reviewer | `cv_approve`, `cv_changes`, `cv_wait` apply to the inspected candidate. |

### Issue comments

The Lead reads Issue comments before each turn. Use `cv_comment` to share progress
or `cv_needs_input` to ask a question and wait. The Team keeps its claim and
workspace, including during a Runner upgrade. While waiting it reads the Issue
every 10 seconds without running a model. Only a new or edited user comment wakes
the Lead. Before publishing a candidate or reporting no changes, the Lead gets
another turn if new human input arrived. A comment alone cannot approve a merge.

The harness binds identity and revision. Reply-only turns allow discussion
without a formal handoff. A role-specific handoff ends the turn and is processed
after the CLI exits successfully. A reviewer approval still goes through Server
checks and any required human approval.

### CLI integration

Use the [Codex](../../examples/runner.json) or [Pi](../../examples/runner-pi.json)
configuration. Each invocation has a temporary local MCP endpoint. ClickVibe
passes it to Codex as an MCP server and loads a temporary extension in Pi.
Codex runs unattended with [per-tool approval](https://developers.openai.com/codex/config-reference/)
limited to the current role's ClickVibe tools for this invocation. The sandbox,
unrelated tools and human project approval rules stay in effect.
For Claude Code use a `claude` command with `-p`, the selected model and
the built-in tools appropriate for this role. The runtime supplies a private
MCP configuration and explicitly allows each of this role's ClickVibe tools.
The temporary file is removed at the end of the invocation.
Other wrappers need to invoke these tools. They receive `CLICKVIBE_MCP` and
the machine-readable definitions in `CLICKVIBE_TOOLS`. The underlying JSON-RPC
envelope belongs to the client library. The tool arguments carry free-form task
descriptions, explanations and messages. Never include endpoint addresses in
the prompt or log.

## Logging

The team logs `start`, per-turn `model_in` (before the call) and `model_out`
(even on error, full contents — oversized payloads are split into
`part i/n` events), `tool_call` and tool results, `message` for every direct delivery, `note`, `check`,
`candidate`, `decision`, `failure` (bounded, redacted, no raw argv) and
`publish` events through the Sink. Log-write failures surface on Run's error
even when a terminal state is returned. Unanswered inbox messages are logged
as `undelivered` when the team finishes.
