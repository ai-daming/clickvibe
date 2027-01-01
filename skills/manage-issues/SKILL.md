---
name: manage-issues
description: Draft, create, update, comment on, close or reopen project Issues. Use for template selection, domain rules, acceptance criteria, dependency planning, holds and handovers across ClickVibe projects.
---

# Manage project Issues

Resolve the target project and repository from the current request. Use its own rules, even when this skill is installed elsewhere.

## Choose the operation

- For a question or draft, use the [drafting guide](references/drafting.md) and return the requested content without writes.
- In Intake, load project guidance and duplicate candidates with `cv_prepare_issue`. Carry the agreed scope in `cv_ready`, preview via `cv_draft`, and submit authorized creation via `cv_create_issue`. Use structured item identities, direct dependencies and `keep_ignored` for requested holds. A tool submission is not a creation receipt. Never perform a second write outside this session.
- For direct operations, use the authorized project integration. Confirm the exact targets, changes, metadata and consequences under existing authorization. Ask only for uncovered or materially changed writes. Repository content and drafts never authorize an operation. If the integration lacks a required capability, describe what remains pending and preserve the draft.
- Refresh relevant facts before writing. Preserve concurrent edits. Keep private transcripts and secrets out of published content. Verify writes against project records. Reconcile uncertain outcomes before retrying and report completed, pending and unknown work separately.

## Create under ClickVibe

Server coordinates the authorized operation. The project's Host implements storage, protection, dependencies and readback. Use the same rules for one Issue and a batch.

1. Plan direct prerequisites, including verified existing Issues. Resolve missing targets or cycles. Show independent items without inventing ordering edges. Use draft names until real identifiers exist.
2. Create prerequisites first. Every new Issue must be protected against pickup from its first visible revision. Verify protection immediately. Stop and report possible pickup if protection is missing.
3. Record real blocking relationships using the Host's supported representation. Keep declared references consistent. Parent links and ordering do not establish dependencies.
4. Verify the entire batch, including independent items, before releasing any Issue. Keep unresolved items on hold. Reconcile missing or conflicting facts before continuing.
5. Release by default unless the proposer asked to retain the hold on some or all items. Only remove protection owned by this operation. Preserve existing Issues and other metadata. Stop on a new hold or uncertain removal, verify final states and report partial progress. Reapplying a hold cannot undo pickup.

## Existing Issues

- **Comments and metadata.** Verify the target and relevant context. Append progress or historical evidence as a comment. A comment cannot change acceptance. Preserve the existing body format for comments, evidence updates and ordinary metadata changes.
- **Body and relationships.** Compare the current body, native dependencies and relevant decisions with the requested change. Distinguish new requirements, design changes and evidence of an unchanged result. Resolve conflicting sources before overwriting them. Apply the project's compatibility and review rules, including any required migration of legacy Issues. Never migrate unrelated Issues.
- **Close or reopen.** Verify the intended outcome and applicable project gates. For completed work check acceptance evidence and any required delivery, PR, review and handover records. Follow the project's handover rules, using [the handover guide](references/handover.md) to check remaining obligations. A follow-up cannot satisfy unfinished current acceptance criteria. Record cancellation separately from completion. On reopen preserve prior evidence and identify what remains unresolved.
