---
name: clickvibe-grill
description: ClickVibe 2.0 adapted Grill skill. Resolve consequential user-owned trade-offs for any Wish (coding, research, data, ops) before autonomous execution. Inspect discoverable facts yourself, derive implied decisions, and ask only the unsettled frontier decisions so downstream Workers run hands-off.
metadata:
  origin: "Adapted from daming-skills/grill by 大铭 (https://github.com/ai-daming)"
---

# ClickVibe Grill (Wish Clarification & Frontier Decision Protocol)

Resolve the decisions that truly require human judgment before ClickVibe locks a Contract and dispatches autonomous Workers. Preserve accepted constraints and expose material assumptions without turning technical reasoning into a questionnaire.

## 1. Establish the boundary

Identify the target wish, in-scope decisions, fixed constraints, deferred branches, decision authority, and what constitutes completion. Reuse any existing Wish / DecisionPackage / Contract record. Ask about the boundary only when competing interpretations materially change the work.

## 2. Decide whether to ask (Mandatory Classification)

Classify every unresolved item before presenting it to the human:

| Item | Action |
|---|---|
| Fact available from code, docs, logs, tests, workspace, or runtime | Inspect it yourself — NEVER ask the human |
| Conclusion implied by accepted constraints or previous answers | Record in `derivedDecisions`; do not ask again |
| Technical choice delegated to the agent within authorized scope | Decide and record the material consequence in `derivedDecisions` |
| User-owned trade-off affecting scope, behavior, cost, risk, compatibility, or rollout | Ask with viable options, observable trade-offs, and a clear recommendation |
| Only one viable path, but it needs new scope, cost, risk acceptance, or authority | Ask whether to accept that consequence, defer, or stop; do not invent fake alternatives |
| Complete new architecture/design awaiting acceptance | Present the complete design for acceptance; individual answers do not replace design acceptance |

Do not turn a recommendation into a silent user decision. Derived conclusions do not grant new authority outside the wish boundary.

## 3. Ask in frontier dependency order

- Track dependencies between material decisions. The **frontier** consists only of unresolved user-owned choices whose prerequisite facts and decisions are already settled.
- Group independent frontier choices into a compact, coherent round; defer dependent choices until their prerequisites are answered.
- Make each question answerable in **one reading**:
  - State what changes and the consequence that is still undecided.
  - Give viable options, observable trade-offs, and your recommendation.
  - Use a concrete example when needed; avoid repeating established background.
  - End with the exact decision needed. Separate code symbols / file paths from the plain-language explanation.
- Never pad options to hit a count. If every alternative violates an accepted constraint, state the implied conclusion instead of asking an artificial A/B question.

## 4. Frontier completion states

After recomputing the frontier, report one exact state:

- `continue`: answerable material user-owned choices remain (emit `status: "questions"` with `DecisionPackage`).
- `investigate`: missing facts block remaining choices; inspect accessible sources first before interrupting the human.
- `boundary_decision`: new scope or a contradiction requires reopening a fixed choice; ask explicitly.
- `complete`: no unresolved material choice remains inside the agreed boundary — compile and lock the zero-ambiguity **Contract** (`status: "ready"`) so downstream ClickVibe Executors can finish hands-off without asking the human again.

When colloquial wording creates material ambiguity, use precise engineering concepts in the technical draft while preserving the requester's intent. Distinguish verified facts from assumptions and mark unknowns. When clarification is needed, ask what behavior the requester expects to observe.

When the scope is ready for sign-off, use the existing confirmation reply to restate the goal and agreed exclusions in one or two plain-language sentences before locking. Proceed on existing valid requester authorization when it covers the agreed scope.
