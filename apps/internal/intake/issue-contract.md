# ClickVibe Issue Contract

This document is the product-level Issue data contract for ClickVibe, used by the Lead, Worker, and independent Reviewer. Developers may optionally use the bundled `$manage-issues` helper to maintain Issues.

The Server admits Issues according to the project rules in Section 3; ordinary, hand-written Issues can be queued as usual. This contract applies when an Issue is created through the product entry point or when a `contractAffecting` update is executed.

### From discussion to implementation

- Feishu and the Web Console access requirement discussion before filing through the same conversation service; the standalone edition relies on the optional `clickvibe-intake` (see `docs/design/standalone.md` for the design). Filing, reusing, merging, or closing an Issue does not end the conversation: ordinary messages in the original private discussion keep going to Intake for understanding and replies, a conversation can hold several associated Issues, and each explicit start authorization is scoped to its own round only. Work-item discussion lives outside the requirement conversation: the working chat of an existing Issue is its own per-(project, issue) channel — the independent Web issue work page, or on Feishu the Issue's dedicated `ensureAutoRoot` auto topic — and user messages there go straight to the Server desk as Issue comments for the active Lead, fully isolated from Intake. The requirement conversation itself never writes work-item comments and never receives execution-period notices or approval cards; it keeps only the read-only weak record of the Issues it produced for evidence, debugging, jumps and read-only evidence queries. Ordinary messages never clear pending questions or options. Unfinished legacy pending writes reconcile with their original identifiers. Legacy `web_discussion` / `feishu_discussion` configuration fields are tolerated and ignored at startup with a deprecation warning; persistent requirement conversation is the only normal route for ordinary messages on both Web and Feishu outside an issue's working chat, with no per-channel opt-in and no post-filing Team takeover. When the discussion service is unavailable, typed input is preserved, records and explicit operations stay usable, and ordinary text never degrades into a public comment. Plain questions and answers use natural language directly. Once the original proposer confirms filing, the Issue is handled automatically according to the project rules by default.
- Intake follows the target project’s applicable templates and domain rules, using the compact drafting fallback when no project format applies. For ClickVibe it provides the minimal business draft described in Section 1 based on the confirmed scope, attachments, and verifiable facts, queries candidates as needed, and asks the user to choose when a possibly duplicate Issue exists. When the user's confirmed scope covers multiple independently deliverable results, Intake forms one complete Section 1 contract per result instead of squeezing them into one Issue; discussing or splitting a scope is only drafting, and filing happens only under the proposer's explicit authorization of that scope (single-item authorization stays valid without forcing a combined filing). Intake submits the filing request; the Server verifies the sender and authorization before executing the write, and when the write result is unknown, reads back to verify first.
- For the ClickVibe repository, a new Issue and the filing preview follow the Section 6 template, including the Architecture & Technical Constraints block. Include the domain section only where applicable. Describe architecture impact and technical risk based on known facts: write `Architecture impact: none` when it is known that there is no impact, write `unknown` when the basis for judgment is missing, and `unknown` does not mean omitting known constraints. Confirmed technical, verification, and project constraints are preserved in full according to their scope of application; the remaining choices are left to the member taking the task. In Verification, state what objective evidence determines each result; do not prescribe operations or simulation methods on the proposer's behalf.
- The project being filed for is subject only to its own existing engineering constraints, conditions confirmed by the proposer, and objective technical conditions indispensable to reaching the goal. ClickVibe's own delivery governance (external operation reconciliation, retry policies, approval and review gates, recovery instructions, etc.) is a platform responsibility governed by ClickVibe's own design documents; it is not written into the constraint block of the project being filed for, and no additional rules are required for situations unrelated to the requirement.
- Business acceptance follows the wording already confirmed by the proposer; completing the necessary scenarios and observable evidence suffices, without supplementing the results themselves. Assert only the results the original intent clearly requires; implementation choices the user did not specify remain open, and a solution faithful to the original intent is not rejected because other optional behaviors differ. Non-goals list only explicitly excluded matters; anything not mentioned is treated as `unknown`.
- In projects with `require_spec` enabled, the Lead records the design and evidence before implementation begins. For hand-written Issues, implementation starts from the current Issue. Already-started tasks continue to use their original task.
- Lead and Reviewer use the same version of the spec. The body is the acceptance basis; when the user changes acceptance, first present the concrete difference, and hand off under the new criteria only after the original proposer authorizes it and the write result is verified. Comments, presentations, or item-by-item approvals do not automatically change the body. When the baseline or the contract changes, re-verify the affected facts, implementations, and reviews; do not copy the original private conversation or original audio to all Workers.

---

## 1. Minimal Required Contract (all Issues)

When filing, splitting, or updating an Issue, any new business concept, state, operation flow, permission, default behavior, or acceptance criterion must be traceable to a need explicitly expressed by the user, a confirmed business rule, or an objective condition indispensable to reaching the current goal. An Agent's speculation, design drafts, Issues it wrote itself, and existing implementations cannot on their own establish that a business requirement holds.

Feature switches and default-off configuration follow the same traceability rule: the Issue body or a split transition must not introduce feature flags, gradual-release toggles, environment variables, CLI flags, or default-off configuration the user did not explicitly request. When a split keeps old behavior available for a while, prefer Expand-Contract — add the new capability, switch the callers, remove the old path — without exposing a runtime switch; when a preceding item genuinely needs temporary transition protection and the user approves introducing it, each downstream Issue in the same batch must state explicitly that it removes that protection, and its acceptance covers the default-on behavior it switches to. Refactoring or fixing defects replaces the old path directly; "verify locally first" and rollout pacing are handled by release and deployment processes, never by a default-off product configuration. New features not requested to be default-off must take effect under the default configuration, and their acceptance evidence must cover that default-configuration behavior rather than fixtures that manually enable a switch. This rule never weakens permission checks, identity verification, security gates, or product switches the user explicitly requested (such as a default-off admin login).

Technical details are decided autonomously by Agents within the agreed scope, preferring reuse or simplification of existing mechanisms. Unconfirmed extensions are not written into Goals or acceptance criteria. During review, check against the original requirement for omissions, then check in reverse whether the acceptance criteria and actual behavior exceed the scope. If an Issue itself expands the scope, flag the discrepancy first and re-verify the basis.

When creating an Issue or on the first `contractAffecting` escalation, the body must contain the following four minimal semantics:

1. **Background and problem evidence (Problem & Evidence)**
   - Explain why this work is needed and provide verifiable factual anchors (relevant code/documentation paths, error logs, existing PR/Issue numbers, or observed behavior).
   - Strictly distinguish **confirmed facts** from **unverified speculation**; mark missing facts as `unknown` and do not fabricate.
2. **Goals and non-goals (Goal & Non-goals)**
   - State the result to be delivered in clear, actionable sentences.
   - Explicitly list **Non-goals** (what this work explicitly does not do) to avoid scope expansion.
3. **Verifiable acceptance criteria (Acceptance Criteria)**
   - Write each scenario as one GitHub Markdown checkbox (`- [ ]`) using Given (relevant context), When (action or event), Then (observable outcome). Use the same domain terms throughout the Issue. A short scenario fits on one line. No specific test framework is required.
   - Every AC must be **objectively verifiable** (checkable via tests, command output, state machine behavior, or explicit artifacts); avoid unverifiable descriptions such as "code is more elegant" or "performance is better".
   - **Failure paths**: whenever external calls (GitHub/CLI/HTTP/notification channels) or paused-state/manual-intervention flows are involved, at least one **Failure Path** AC is required, making explicit the diagnosability of errors and the user-visible message on failure; other failure cases follow the requirement's applicability.
4. **Direct dependencies (Dependencies)**
   - When there are no blocking prerequisites, write `None` explicitly.
   - When prerequisites exist, use a standalone `Depends-on: #N` line the Server can parse (cross-repo: `Depends-on: owner/repo#N`) and/or the platform's native blocking relations; the Server checks dependency gating at claim and delivery time (see Section 3).
   - Dependencies record real prerequisites only (the item cannot be delivered or accepted without them); independent items are not chained for sequencing's sake, and issue numbers are not guessed. While a prerequisite exists only as an unfiled draft in the same proposal, refer to it by its draft scope instead of a fabricated `#N`, and write the real `Depends-on: #N` once that issue exists.

### Domain Model & Business Rules (lightweight DDD)

Use the project's existing business vocabulary. Where a rule or boundary matters, describe who owns the decision, which business objects are involved and what must hold or change after an event. Include only relevant, confirmed details. Express the observable consequences in the acceptance scenarios. Leave implementation choices to the team. Omit this section when it adds nothing, for example for a typo fix.

### Split granularity

- Any requirement whose first half can be merged without breaking compilation, existing behavior, or system invariants should preferably be split into multiple minimal, independently mergeable Issues, chained with `Depends-on: #N` only when each later Issue depends on an earlier one as a real prerequisite; avoid bundling cross-module foundations together with platform-specific independent adaptations into one giant Issue.
- Each split item carries a complete Section 1 contract with its own result and necessary prerequisite relations, so it can be independently accepted; a shared prerequisite is expressed as a real dependency, while items that stand alone are not artificially sequenced.
- Only when an intermediate state would break the system or an external contract should a single atomic Issue be used; strongly coupled changes that cannot be merged independently are not required to be split mechanically.

---

## 2. Technical and Architecture Constraints (tiered requirements)

To prevent the Lead Agent and Workers from breaking system invariants, reinventing wheels, or damaging external contracts during autonomous execution, while also avoiding needless burden on small changes, the technical and architecture part is **tiered**:

- **When it may be omitted**: for pure copy/documentation fixes or single-file local small bug fixes that involve no cross-module, Schema, protocol, or state machine changes, explicitly declaring `Architecture impact: none` suffices.
  - **Note**: omitting this declaration means `unknown`, which is **not equivalent to `none`**.
- **When it is required**: whenever any of the following applies, the **Architecture & Technical Constraints** block must be filled in the body:
  - Cross-module/cross-package changes;
  - Database Schema / migration logic changes;
  - External interface changes (HTTP API, CLI arguments, configuration file contract);
  - Changes to key state transitions, concurrency control, or recovery paths;
  - External calls (Git hosting platform/CLI/HTTP/notification channels) and necessary changes to retry/timeout or error-handling contracts.

### Block content requirements (write constraints and anchors only, do not hard-code micro implementations)

| Should include (high-leverage constraints) | Should not include (leave to the Lead to decide from the latest code) |
| :--- | :--- |
| **Design / Module Anchors**: the decided design documents and sections involved (e.g., component responsibilities in `docs/design/standalone.md`), and existing modules, tables, or fields that must be reused | Specific local variable names, how functions are split internally, line-by-line code modification steps |
| **Architecture Invariants**: engineering constraints and state machine invariants already established in the project itself whose violation means rework, based on project code, documentation, or rules confirmed by the proposer | Lengthy restatements of the current state findable via `rg` / reading code, or platform governance rules unrelated to the project |
| **External I/O & Failure Contract**: the stage boundaries of the project's own external calls, retry/timeout constraints confirmed by the user or the project, and observability and user-visible messaging on failure (failure root cause diagnosable, messages clear); write `None` if no external calls are involved | Concrete retry loop implementations or verbatim log templates, or platform governance rules unrelated to the requirement |
| **Contract & Compatibility Impact**: Schema migration compatibility strategy, API/CLI/configuration field additions/removals, and backward compatibility requirements | Field layout of internal helper structs |
| **Verification**: acceptance scenarios to cover, expected results, and the basis for judgment (including failure paths); when the user specified verification methods or commands, preserve their constraints and scope of application in full; when not specified, do not prescribe on the user's behalf | Lengthy manual operation logs, or languages, tools, test frameworks, and fixed operation sequences prescribed on the user's behalf |

---

### Acceptance evidence

Plain free text in `## Verification` is guidance written for the independent Reviewer: acceptance scenarios to cover, expected results, and the basis for judgment; when the user specified verification methods or commands, preserve their constraints and scope of application faithfully. Free text produces no machine evidence gate.

What machines check are project configuration and delivery records, not body declarations:

- **Project checks**. The check commands configured in project settings run on each candidate's isolated checkout; tasks delivered with configured checks must carry actual check evidence, and its absence is rejected by the Server.
- **Optional project test evidence**. A project can attach a before-run test plan, actual test results, or both to any configured command. The Runner binds them to the actual baseline, isolated candidate and current check, and reports the verified scope and named gaps alongside the observed command exit. See the [project check evidence guide](project-check-evidence.md).
- **Hosted checks**. For every GitHub project, before requesting approval and before merging, check all reported jobs and commit statuses on the current candidate. Each status check required by the target branch rules must report success for that candidate from a source GitHub accepts. Wait for pending or missing required reports and return explicit failures for repair. Optional checks may report skipped or neutral. An empty first snapshot requires a short wait and another read. GitHub branch protection still applies.
- **Implementation spec**. In projects with `require_spec` enabled, delivery must carry the Lead's implementation spec, and its absence is rejected.

Both check results and independent review conclusions are bound to the exact candidate: the candidate commit, the branch base at the time, and the requirement summary are frozen with the delivery; once the baseline or requirements change, the prior checks and reviews are invalidated and must be re-run. Delivery records state the actual check results, the candidate commit, and the changed files, for the independent Reviewer and humans to verify.

**Default acceptance environment and post-deployment verification.** ClickVibe has no physical acceptance environment by default; PR delivery gates only require objective evidence that the current Runner, an authorized environment, or CI can establish by itself (e.g., unit tests, sample parsing, failure paths, and local test-double verification). Verification that depends on production permissions, physical devices, unconfigured or unauthorized external credentials, or that can only be observed after deployment belongs to **post-deployment verification** and is not a prerequisite blocking PR submission and merge. Review conclusions and delivery notes must honestly list untested items, the post-deployment verification checklist, and residual risks, and must not write unexecuted items as passed. Unless the user explicitly requires on-device testing before merge and has provided a usable environment, delivery must not be blocked on the grounds of missing devices or external test endpoints. Verification gaps that this environment can close (missing unit tests, untested failure paths, project checks not run, etc.) remain acceptance evidence that must be completed and are not exempted by this clause.

The `- CI:` / `- Manual:` explicit lists from the legacy contract are no longer parsed by the standalone edition as machine gates. Declarations already present in historical bodies are treated as existing obligations and verified as usual by the independent Reviewer and humans; new Issues do not need them to declare evidence.

## 3. Standalone admission

The Server decides whether an Issue can be claimed based on project configuration, issue state, explicit labels, and dependencies. The issue title does not control execution. The `draft`, `question`, `wontfix`, `clickvibe:ignore`, or `clickvibe:ignored` labels exclude an Issue. When a project sets `required_label`, the corresponding label is also required. Explicit dependencies may be written as a standalone `Depends-on: #123` line or expressed via the platform's native blocking relations.

The intent to start work or file an Issue is explicitly expressed by the original proposer in the pre-filing Web requirement session or the original Feishu topic, verified independently by Intake for the current round before submission; the Server verifies the sender's identity and permissions before executing the write, with no password, draft version, or commit number required. Delivery approvals and partial delivery records cannot be completed through ordinary conversation; they must go through the corresponding approval or Web Console operation entry points.

## 4. Change impact classification and compatibility rules

| Impact class | Typical triggers in ClickVibe | Downstream impact |
| :--- | :--- | :--- |
| `framingAffecting` | Changes the problem motivation, overturns the original problem evidence or business goal | Requires re-confirming the requirement's validity; existing designs/implementations/reviews are all invalidated |
| `contractAffecting` | Modifies the Goal, Non-goals, business rules, AC semantics, direct dependencies (`Depends-on` or platform-native blocking relations), exclusion/admission labels, or adds/removes/modifies a `Base Branch` declaration (declarations in historical bodies; the project's target branch is determined by project configuration) | Existing unmerged implementations and independent reviews must be re-verified or reworked |
| `designAffecting` | Modifies the architecture impact level, Design Doc anchors, engineering invariants, or Schema/API/CLI contracts | Existing architecture confirmations and unmerged implementations/reviews must be re-aligned |
| `acceptanceEvidence` | Checks an AC checkbox and adds the corresponding PR/test/log evidence (without changing AC semantics), including checking off delivered acceptance items after a partial delivery | Does not invalidate existing reviews |
| `historyOnly` | Only appends investigation records, progress, risks, or decision-context comments | Does not change the body contract, does not force upgrading old Issue formats |
| `metadataOnly` | Modifies ordinary labels or Assignees that do not affect admission/dependencies/contracts | No downstream invalidation |

### Historical Issue compatibility (`legacy-compatible`)
- Existing Issues containing only the legacy minimal semantics (Goal, verifiable ACs, direct dependencies) are considered `legacy-compatible`:
  - `COMMENT`, checking off acceptance items, and `metadataOnly` operations do not force format migration;
  - Missing `Non-goals` or `Architecture impact` remains `unknown` (not defaulted to `none`);
  - The first `contractAffecting` change to such an Issue upgrades it to this contract's structure in the same preview.

---

## 5. Close (CLOSE) preconditions

Before executing `CLOSE`, verify:
1. **Close on completed delivery (completed)**: the corresponding PR has been merged into the project-configured target branch, and the candidate commit, the branch base at the time, and the independent review conclusion were all verified before the merge. All current ACs have objective evidence, and outstanding obligations have been handed over.
2. **Close as cancelled/not planned (not planned)**: the cancellation reason must be explicitly recorded and must not be falsely reported as a completed delivery.

### Partial delivery (one round delivers a part; the issue stays open)

An issue's work may be delivered across several rounds. When one round cannot complete all acceptance work, delivering only the completed part and keeping the issue open is allowed, under these conditions:

- **Decided by humans.** Whether to partially deliver is decided and recorded by a human through an explicit operation entry in the Web Console, and the record must state the remaining items; the Lead may explain in communication what this round delivered, what remains, and how it suggests tracking, but is not bound to a particular question form, and the Lead's paraphrase does not replace the record. Without a human record, a claimed partial delivery does not keep the issue open—once the candidate is approved and merged, the issue closes as usual. The other legitimate tracking method is unchanged: a human files a follow-up issue.
- **This round's obligations are unchanged.** The declared delivered part goes through project checks, independent review, necessary human approval, and hosted checks as usual; the Server re-verifies the requirements, target branch, and candidate before publishing and merging. The PR description mentions the issue only as an ordinary reference (`Refs #<issue>`), without close keywords, so the round's merge does not close the issue.
- **Result.** A recorded partial delivery takes effect after the merge: the issue stays open, the task pauses showing the remaining items, and the round ends there—no todo is generated and the next round does not start automatically. Delivered acceptance items are checked off per `acceptanceEvidence` with evidence added (body updates still require the original proposer's authorization); undelivered items remain unchecked, and the remaining items continue to be tracked by this issue until all remaining acceptance is completed and it is closed under item 1 of Section 5 (close on completed delivery), or closed by a human.
- **Starting the next round.** The next round is resumed explicitly by a human (a Feishu card or the Web Console's resume operation). The Server creates a task branch for the new round different from the previous round's; the new Lead continues based on the issue, comments, human decisions, and existing PR and review records. The new round is still an ordinary delivery round of the same issue: checks, independent review, approval, and merge proceed as usual, and if no one records a partial delivery again at merge time, the issue closes under item 1 of Section 5 (close on completed delivery). If this round can still deliver only a part, a human decision must be re-obtained and recorded.
- **Pause and cancellation.** Pausing or cancelling revokes the current claim; the original Team no longer has the right to hand back results. Partial deliveries already merged do not disappear on restart, and cancelled tasks cannot be revived by a restart.

---

## 6. Standard Issue template

```markdown
## Problem & Evidence
- <Background and the problem to be solved; attach verifiable factual anchors (code paths, logs, design documents, or related issues)>
<!-- Distinguish confirmed facts from unverified speculation; mark missing facts as unknown -->

## Goal
- <Who benefits and what outcome they need>

## Non-goals
- <Matters explicitly excluded; mark as unknown anything not confirmed as excluded>

## Domain Model & Business Rules
<!-- Omit this section if no domain clarification is needed. Use existing terms and only confirmed rules. -->
- <Relevant business objects, their responsibilities and boundaries>
- <Business rules, invariants or state transitions that govern the scenarios>

## Architecture & Technical Constraints
<!-- If no cross-module/Schema/protocol/state machine/external call/core invariant is involved, write directly: Architecture impact: none -->
- **Architecture impact**: <impact and its constraint anchors | none | unknown>
- **Design / Module Anchors**: <related design document sections, package paths involved, existing fields/components that must be reused>
- **Invariants**: <engineering constraints and state machine invariants the project itself must not violate; write None if none>
- **External I/O & Failure Contract**: <boundaries and necessary constraints of the project's own external calls, diagnosability and messaging requirements on failure; write None if no external calls are involved>
- **Contract & Compatibility**: <Schema / API / CLI / configuration changes and migration compatibility requirements; write None if none>

## Acceptance Criteria
- [ ] Given <business context>, When <action or event>, Then <observable outcome confirmed by the proposer>.
<!-- One checkbox per scenario. Use the same form for applicable failure paths. -->
<!-- Results follow the proposer's confirmed wording; completing the necessary scenarios and observable evidence suffices, without supplementing the results themselves; a solution faithful to the original intent is not rejected because other optional behaviors differ. When external calls or manual-intervention flows are involved, include at least one Failure Path: errors diagnosable and messages clear on failure -->

## Verification
- <For each scenario, identify the evidence an independent Reviewer can use to verify its Then outcome (including failure paths); preserve user-specified verification methods or commands faithfully, and do not prescribe on the user's behalf when none were specified>

## Dependencies
None
<!-- When prerequisites exist, remove None and write `Depends-on: #123` on a standalone line; cross-repo: `owner/repo#123`; platform-native blocking relations may also be used -->
```
