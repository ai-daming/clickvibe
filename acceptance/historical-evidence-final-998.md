# historical-evidence-final — Issue #998 final checkpoint acceptance

Candidate: `fe1091f2` ("fix(intake,#998): archived evidence gaps never gate the write; parse cv_read start once from full Input")
Base: `9b04424f` (prior checkpoint) on `81f95a0b` (integration base).
`git diff --check HEAD^ HEAD`: exit 0, clean.

## OS

Linux/amd64 (production host wording), Go toolchain from repo modules; no external CLI binaries executed.

## What changed (both defects fixed)

1. **Archived barrier removed entirely.** Both former `operationRound && len(it.Ops) > 0` branches in
   `recoverRepositoryEvidence` (apps/internal/intake/recovered_evidence.go) are gone, together with the
   `Ops` field, the `operations` parsing of archived Input, and the `blocking` return. Archived scan/paging
   failures and per-item snapshot verification failures — including a previously declared but now irrelevant
   archived read — stay honest bounded "未核实" notes and never gate the write. `recoveredContext.Blocking`
   and the roundGuard `required` seed were removed (`round_guard.go` now carries only the current round's own
   declared gaps); current-round guards and message-archive integrity (`Complete` gate, catch-up) unchanged.
2. **Start parsed once from full Input.** `evidenceFromTool` parses path/query/filter/start from the full
   archived tool Input before the display copy is clipped (`Input` field remains a bounded display copy).
   Verification (`src.Read(ctx, path, it.Start)`), the dedupe identity (`normalizedReadStart(it.Start)`, same
   rule as roundGuard readTarget) and the evidence label ("…（自第 N 行起）") all use the stored `Start`;
   the `readStart` helper that re-parsed the clipped Input was deleted.

## Commands and exits

| Command | Exit | Result |
|---|---|---|
| `go test -count=1 ./internal/intake` | 0 | ok 15.2s (original implementation, real run) |
| `go test -count=1 ./internal/dialog` | 0 | ok 0.003s |
| `go test -count=1 ./internal/modeltools` | 0 | ok 0.113s |
| `go test -count=1 ./internal/connector` | 0 | ok 52.3s |
| `go vet ./...` (apps) | 0 | clean |
| `gofmt -l apps/internal/intake` | 0 | clean |
| `git diff --check HEAD^ HEAD` | 0 | clean |
| Focused `-run` over the 11 evidence/guard Start & guard tests, verbose | 0 | all subtests PASS (incl. new tests below) |

## Fixture proofs (new/updated, scripted CLI + archive/source fixtures, real handler runs)

- `TestStartDefaultNoAuthKeepsVerifiedAuthEvidence` (new, production Start handler): #995 replay —
  round 1 "保留认证弹窗", round 2 correction "默认免认证", archived real `cv_read` of
  `apps/internal/server/http.go` at `start:276` verified against the current snapshot with provenance in the
  Start prompt; an unrelated historical `docs/legacy.md` read fails snapshot verification and stays a visible
  "未核实" note; exactly one `cv_create_issue` write; prompt carries no "认证入口尚未核实" / "实际认证入口尚未核实"
  claim and no write barrier wording.
- `TestStartArchivedEvidenceRetainedWithUnrelatedGap` (updated): the unrelated docs read now declares
  `operations:["create"]` — a previously declared but irrelevant archived gap does not gate the write.
- `TestRecoverRepositoryEvidenceVerifiesCurrentSnapshot` subtests (new/updated): "previously declared but
  irrelevant archived gap never gates the write"; "undeclared archival verification failure never blocks";
  "start parsed once from full Input before clipping" (path >300 runes so `start:276` sits beyond the display
  clip — identity, verification and label still use it); ranged-read identity retains line-scoped provenance.
- `TestShareRequestVersionAndGapCases` subtest renamed: previously declared archived verification failure
  now writes exactly once with visible 未核实 provenance (old expectation encoded the defective barrier).
- `TestRoundGuardSideFailureStaysNonBlocking` (rewritten) and guard tests updated to the
  `newRoundGuard()` signature; `TestNativePromptSendsCurrentEventOnlyWithRecoveryNotes` asserts archived
  gaps render as notes and never as a write barrier.

## Substitutions (declared, separate from the acceptance scope)

- Real CLIs (Codex/Claude Code/Pi) were **not** executed; the model leg is the repo's scripted CLI
  (`issueTestPromptDumpScript` / recorded tool script), and the archive/repository source are in-test fakes
  (`issueTestBackend`, `fakeArchiveReader`, `fakeEvidenceSource`) instead of the production intake API and
  source service. The "one write" and "no unverified-entry claim" assertions observe the real Start handler
  and its prompt/HTTP path with those substitutions.
- #995 real-conversation replay on real CLIs, >60-message mid-correction, endpoint retirement, native
  session recovery/rebuild and history bounds remain with other workers per the shared context; this
  checkpoint covers archive-write only and was never run against real CLI processes.
