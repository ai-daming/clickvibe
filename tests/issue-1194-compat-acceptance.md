# Issue #1194 bounded compatibility follow-up — mixed-version selection transport (wave 2)

Base: abd2cf66. Scope: the private credential-selection original must never
block ordinary archive work on a mixed-version Server, and its bytes must
never reach an old peer through the ordinary ingress. No flags, env vars or
product switches; negotiation rides the established credential bootstrap.

## Lead-verified facts this change answers

- `node/client.go sendLogs`: a private upload's 400 on an old Server is not a
  `permanentRefusal`; the loop returned before all later pending events and
  `tryLogs` suppressed the non-revocation failure — ordinary usage/artifacts
  stayed blocked behind one private entry indefinitely on an old Server.
- Old Intake Server strict-decodes the intake archive POST: the additive
  `IntakeCall.CredentialSelection` field makes the WHOLE call record fail
  with 400 before it is stored — the same incompatibility affects the normal
  call archive.

## Change set (transport/bootstrap/producer isolated from log read & usage projection)

1. `protocol/credential_report.go`: new `CredentialSelectionArchiveVersion = 1`
   and `CredentialBootstrap.SelectionArchiveVersion` (`selection_archive_version`,
   omitempty). Same negotiation pattern as #1195's `quota_report_version`.
   `server/credential_ops.go` advertises it on both Runner and Intake bootstrap.
2. `node` transport (`selection_transport.go`, `client.go`, `artifact_transfer.go`,
   `credential_report.go`, `node.go`):
   - Fresh client defaults to capable — an up-to-date peer receives the private
     selection by default.
   - The bootstrap answer (claim-start fetch and the 5-minute report loop) sets
     the capability; a failed bootstrap never downgrades (fail-safe on transient).
   - Not-capable peer: the private pending entry is skipped without blocking —
     it stays durably pending (never retired, never downgraded to the ordinary
     kind), absence logged once per not-capable state, later ordinary entries
     publish in the same pass.
   - Definite old-peer rejection: the private ingress kind answered 400 before
     any byte is staged is typed (`errPrivateUnsupported`) and downgrades the
     capability, keeps the entry pending and continues the pass — covers a
     Server rollback and any missed negotiation.
   - Peer upgrade: the next bootstrap advertising the version re-enables the
     private ingress; the minute retry pass delivers the retained evidence.
3. `intake` (`credential_selection.go`, `credential_report.go`,
   `native_archive.go`): same negotiation cache; `applyCallCredentialSelection`
   omits the selection toward a not-capable peer (explicit absence, never
   guessed); on a definite pre-write 400 while the wire record carries the
   selection, `archiveSpoolEntry` strips it on the wire copy, marks the absence
   in the archived record (`Missing`), downgrades the capability and retries
   once. Any other failure keeps its original error and the spool.
4. Log reads, usage projection and the producer's private marking (team
   `journal_recover.go`) are untouched.

## Verification (original execution records, macOS worker, sandboxed)

Real HTTP, real entry points; the old-peer handler is a **fixture substitute**
marked as such:

- `apps/internal/node/selection_compat_1194_test.go`: the fixture reproduces
  the pre-#1194 artifact PUT validation **verbatim** from fa193342
  `apps/internal/server/exec_artifact.go` (strict kind/digest/rel checks,
  400 before staging any byte), so every scenario runs real local HTTP with
  the real node.Client and pre-change rejection behavior.
  - Old peer, preexisting queue: private entry attempted on the private kind,
    400 → downgrade, ordinary event behind it published in the same pass,
    private bytes never on the ordinary channel, entry retained with its
    durable marker; upgrade pass delivers the retained entry under the private
    kind. (Test1194OldPeerNeverBlocksOrdinaryWork)
  - Negotiated old peer: no artifact PUT at all for the private entry; ordinary
    event publishes; entry retained. (Test1194NegotiatedOldPeerSkipsPrivateIngress)
  - Transient 503: flush keeps failing, capability unchanged, both entries
    durably kept. (Test1194TransientFailureNeverDowngradesThePeer)
  - New peer under defaults: private selection rides `original-admin` and
    drains with its event, no configuration. (Test1194NewPeerPrivateSelectionUnderDefaults)
  - Rollback (capable → 400): same-pass continue, ordinary event published,
    entry retained. (Test1194AdaptiveDowngradeContinuesTheSamePass)
  - All pass (`go test ./internal/node/ -run 'Test1194' -count=1` ok).
- `apps/internal/intakeapi/archive_compat_1194_test.go`: real HTTP POST
  through the real `intakeapi` client against the pre-#1194 decode shape
  (fa193342 `IntakeRecord`/`IntakeCall` fields, unchanged `decodeStrict`):
  ordinary call archive publishes unchanged; the same record carrying
  `credential_selection` is rejected as a whole with 400.
- `apps/internal/intake/credential_selection_compat_1194_test.go`: the strip-
  and-retry path over the real spool/occupancy/refresh machinery — record
  archived without the selection, explicit `Missing` marker present, spool
  consumed; 503 keeps its original error and never downgrades; a 400 that
  survives the strip keeps its error; the negotiated gate omits the selection
  at source and the upgrade re-enables it. All pass.
- `apps/internal/protocol/credential_report_test.go`
  (TestCredentialBootstrapSelectionArchiveVersion) and
  `apps/internal/server/credential_selection_version_1194_test.go`: bootstrap
  old payload decodes, wire carries `selection_archive_version`, both Runner
  and Intake bootstrap advertise it. Pass.
- Cross-platform: `GOOS=linux|darwin|windows go build ./...` and `go vet` on
  the five touched packages clean. `gofmt` clean on changed files.
- `go vet`/build local (no -race run: no new goroutines or async settling were
  added; the skipped-entry path runs inside the existing locked drain).

## Pre-existing baseline failures (environment, verified identical on abd2cf66)

- `internal/node`: TestGitCacheConcurrentFetch, TestRemoteOnlyCLIUpdatesCapabilityBlock,
  six TestSweep* — fork/exec `/bin/ps`, CLI-probe sandbox and git cache temp
  denials of this sandboxed worker; the full node failure set is byte-identical
  to the baseline run (diff: timing only).
- `internal/intake`: 207 failures, set identical to baseline (CLI spawn/sandbox
  denials); my three compat tests pass inside the same environment.

## Not verified / remaining

- No live old-Server binary run (the fa193342 Server needs a full standalone
  deployment with claim lifecycle); the old-peer behavior is covered by the
  verbatim-validation fixture, marked as a fixture substitute above.
- Linux runtime execution and the Server-side admin read-back of a missing
  selection original remain for the integration wave's scoped real-entry checks.
