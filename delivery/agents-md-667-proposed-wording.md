# Proposed AGENTS.md wording for Issue #667 (review artifact — AGENTS.md is a protected path this run)

Status: NOT applied to `AGENTS.md`. AGENTS.md is configured as a protected path in this run; per instructions I prepared the proposed wording here and did not bypass protection. Committed docs change lives in `docs/design/standalone.md` (commit a8a5edd5 on branch clickvibe/8b5551ea922dd24625c45051), whose wording this artifact mirrors.

## Where it goes

In AGENTS.md, "Responsibilities and Engineering Invariants", directly after the existing bullet:

> - **Approval is bound to a candidate.** An approval applies only to the exact candidate it was given for; a changed candidate requires fresh approval.

## Proposed addition

```
- **Conditional approval inheritance on conflict-free queue re-verification.**
  When a candidate that already received a human approval enters the merge
  queue solely because the target branch advanced, and the queue completes a
  pure conflict-free machine synthesis (no conflict-return to Lead for code
  rework), the original approval is inherited and the merge proceeds without a
  second human approval only if all of the following hold: (1) the original
  approval is recorded with its exact head, baseline and audit credentials;
  (2) the requirement body, project delivery policy and human-feedback digest
  are unchanged; (3) the protected-path diff of the synthesized head against
  the new baseline is item-for-item identical to the approved candidate's diff
  against its original baseline (for globally manual projects, no business
  change beyond the pure baseline merge); (4) local checks and hosted CI are
  green on the new baseline. Any unmet condition, a failed or unverifiable
  protected-path diff comparison, or a legacy queue record lacking the
  original approval evidence fails closed to fresh human approval. The audit
  trail preserves the full derivation: the original approval (Origin head and
  approval credentials) and the queue synthesis (Synth head) with the
  protected-path no-difference verdict.
```

## Notes for reviewers

- Wording is aligned with docs/design/standalone.md (committed a8a5edd5) and the Issue #667 body's five eligibility conditions and fail-closed contract.
- The existing "Approval is bound to a candidate" bullet stays intact and authoritative; the new bullet states the single machine-synthesis exception and its fail-closed fallbacks, and does not relax the conflict-rework re-approval rule.
- Authorization for inclusion: team tools available to this worker (cv_talk / cv_board_post / cv_done) carry messages and handoffs but carry no authority to write protected paths. The authorized inclusion path is Lead review of this artifact and the run's own protected-path authorization at publish time.
