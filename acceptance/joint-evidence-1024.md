# joint-evidence-1024 — node.Execute ↔ real Server.Handler coupled acceptance

Candidate under acceptance (integrated baseline, synced): Server waves up to
41ebc23b (#1024 wave 5, unconfirmed handoff settles paused), Runner producer
ed623de4 (#1024 wave 2 revision). Acceptance delivery HEAD: f84b8eed.
Base before this round's first delivery: 74dc1c25 (previous Server-side HTTP
e2e, explicitly annotated as hand-constructed Runner reports).

Platform: Linux/amd64 production host (Ubuntu), Go toolchain from repo
modules, all external Git/CAS/HTTP through the real implementations on a
live httptest listener. Every run below was executed personally; each
`go test` invocation ran under an explicit `timeout` bound (300–1500 s).

## Deliveries

1. `303f2077` — joint facility on the pre-wave-5 base: production
   node.Execute loops coupled to the real Server behind `s.Handler`, with a
   recording transport (request ordering + external write counts), the
   receipt-loss Runner drop transport, the real receipt-loss facts-first
   contract, and the controlled assertion failure path. Updated the three
   74dc1c25 e2e tests that wave 4 had made stale (candidate-echo confirmed
   handoff; typed env wait semantics).
2. `dc943172` — wave-4/runner-wave2 alignment: the coupled test reworked to
   the real producer's honest shape (an interrupted unfinished snapshot has
   no confirmed candidate ⇒ typed unconfirmed handoff), restart persistence
   of the scene pin, the fully real pre-start producer scenario, plus
   wave-4 e2e contract updates.
3. `f84b8eed` — wave 5 (41ebc23b): unconfirmed handoff asserts Hold=paused,
   no auto re-claim after any backoff window, on another machine, or across
   a Server restart; only the human resume entry (`s.Act` action `resume`)
   hands the issue back out, and the resumed dispatch carries the exact
   saved progress on a fresh lease.

## Real runs (candidate, platform, entry, implementation, result)

| Test | Entry | Producer implementation | Result |
|---|---|---|---|
| TestJointTaskEnvGap1024NodeExecuteUnconfirmedHandoff | `go test ./internal/server -run TestJointTaskEnvGap1024NodeExecute -count=1 -v` | real node.Execute progress chain + controlled typed report in the real echo shape (declared) | PASS 0.80 s (pre-wave-5 base), PASS 3.52 s / 0.80 s after wave 5 |
| TestJointTaskEnvGap1024RealPreStartProducer | same file, `-run TestJointTaskEnvGap1024RealPreStartProducer` | fully real producer (no controlled report anywhere): unwritable runtime root ⇒ real tmpdir EnvMissing posted by the Runner; repair ⇒ real progress chain | PASS 0.99 s / 1.48 s |
| TestJointTaskEnvGap1024ReceiptLossFactsFirst | same file | real transport receipt drop; server-side settle-once, facts-first ordering | PASS 0.03–0.07 s |
| TestJointTaskEnvGap1024ControlledAssertionFailure | same file | real node.Execute with controlled worker exit-42 model (declared model substitution) | PASS ~31 s (member round timeout is the real team budget) |
| TestE2ETaskEnvGap{PreStart,ConfirmedHandoff,UnconfirmedTypedEnvWait,LateRunner,OrdinaryFailure,RestartKeepsGate}HTTP | `-run TestE2ETaskEnvGap -count=1 -v` | hand-constructed reports on the exact real endpoints (declared) | all PASS, 0.1–0.6 s each |
| `go test ./... -count=1` (whole apps tree) | timeout 1500 | all packages | EXIT 0, green (twice: after wave-4 alignment and after wave 5) |
| `-race` over joint + e2e tests | timeout 600 | same | ok 34.1 s |

## What the joint run proves (production chain, nothing simulated)

- Real Runner loop (node.Execute, team.Dispatch with controlled shell
  models — declared substitution) claims over HTTP, executes real `git`
  commits in its worker checkout, and the real Server accepts the
  unfinished snapshot through the real Git/progress/artifact store; the
  committed file content is re-read from the Server repository.
- The typed unconfirmed handoff settles paused (Hold=paused, env wait with
  the typed reason): no machine — named, other, after backoff, after
  restart — receives the issue automatically; `s.Act` resume is the only
  way back, and the resumed dispatch carries the same saved progress
  (same issue/ref, fresh lease).
- The fully real pre-start producer path: a proved tmpdir gap is produced
  by node.Execute itself (probe → typed wait → authenticated result),
  settles with a machine gate, another machine takes the work, and after
  the repair the same machine re-judges and saves real development
  progress — the recovery the gap path exists to protect.
- Receipt loss: the Server settles exactly once; the retry order is
  facts-first (issue read answered definitively: revoked claim), the
  identical retry changes nothing (no extra events, backoff count stays 1),
  recorded request ordering = claim, result, issue, result.

## Declared substitutions (kept out of the production chain)

- External model ⇒ controlled shell scripts through team.Dispatch.
- The typed check-stage report emission in the coupled test ⇒ posting the
  exact wire result in the real producer's echo shape (empty head) over
  the ordinary authenticated finish; the real producer covers the
  pre-start stage end-to-end (TestJointTaskEnvGap1024RealPreStartProducer).
- The receipt-loss retry order is driven explicitly; the asserted ordering
  is the contract the runner wave's retry policy must satisfy.

## Known boundaries / pending

- The check-stage confirmed-handoff (Candidate echo from a CAS-confirmed
  submitted snapshot) is verified on the Server side
  (TestE2ETaskEnvGapConfirmedHandoffHTTP, in-process wave-4 tests); a fully
  real check-stage producer run needs the team checks phase to reach a
  missing managed-family tool deterministically — not yet driven
  end-to-end here.
- Four files arrive unformatted from the integrated baseline (not this
  delivery's edits): apps/internal/server/{server.go,
  collaboration_teamchat_948_test.go, status_projecttasks_test.go,
  temporary_ignore_gh_test.go}. Flagged for a separate behavior-preserving
  fix.

---

# Round 3 — final producer integration (3b6de23a) re-verification

Candidate: integration baseline 3b6de23a (870cef26 evidence-safety
three-state ref verdict + 95b470b4 fail-closed scene capture), merged into
this checkout; acceptance delivery HEAD 49989d89.
Platform: Linux/amd64 production host, real Git/CAS/HTTP; every `go test`
run under an explicit `timeout` (120–1500 s).

## New real runs (command → result)

| Command | Covers | Result |
|---|---|---|
| `timeout 300 go test ./internal/server -run TestJointTaskEnvGap1024RealCheckGapConfirmedHandoff -count=1 -v` | (a)+(b) real check-stage producer end-to-end: formal project check `gofmt -l .` resolved through the shared typed entry against a staged host `go` with no gofmt sibling ⇒ real host-entry MissingError during review of real committed work; the Runner reports the typed gap itself; settled proved (digest-bound, not paused); next machine resumes the same issue carrying the saved progress ref | PASS 1.19 s |
| `timeout 400 go test ./internal/server -run TestJointTaskEnvGap1024RealCheckAssertionFailure -count=1 -v` | real project assertion failure via the formal check entry (`sh -c "exit 8"`, real exit, evidence-checked): ordinary failed round, no machine gate, environment channel untouched | PASS 1.19 s |
| `timeout 600 go test ./internal/server -run 'TestJointTaskEnvGap1024\|TestE2ETaskEnvGap' -count=1 -race` | all joint + e2e under race detector | ok 38.0 s |
| `timeout 1500 go test ./... -count=1` (apps tree) | whole suite on 3b6de23a base | green, EXIT 0 |

## Semantics split per lead instruction

- Controlled exit-42 model test renamed
  `TestJointTaskEnvGap1024ControlledModelBudgetTimeout`: it exercises the
  TEAM BUDGET timeout only. A real project assertion failure through the
  formal check entry is a separate test
  (`TestJointTaskEnvGap1024RealCheckAssertionFailure`).
- The receipt-loss read-then-retry order is test-driven; the production
  Runner's own retry policy is NOT verified here (stated in the test doc
  and here).

## Coverage vs gaps after 3b6de23a

Closed by real runs this round: (a) real check missing-tool gap,
(b-confirmed) confirmed handoff with progress carried to the next machine.

Still open, jointly unverified:
- (b-unconfirmed + c) the real producer's unconfirmed path with scene
  preservation (`preserveUnconfirmedScene` → Node drain/reclaim → artifact
  store): needs a forced progress-save receipt loss inside the real loop —
  not drivable in-process without runner-side hooks; 870cef26/95b470b4's
  capture-completeness gates have no joint-path exercise yet.
- (d) claim-receipt loss on the clientless pre-start path (`clientlessEnvWait`
  result lost): independent, listed separately.
- Production Runner retry policy after a lost result receipt (test-driven
  only, see above).
