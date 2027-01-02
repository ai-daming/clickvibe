# #1194 Intake owner-facing archive export / read boundary (intake-selection)

## Confirmed exposure

`apps/internal/connector/intakearchive_http.go` (`archiveRecords`) and the
Feishu private archive export (`intakearchive_feishu.go`,
`processArchiveCommand` → `feishuArchiveExport` → `Engine.archiveRecords`)
both serialize `protocol.IntakeRecord` verbatim to the conversation owner.
`IntakeCall.CredentialSelection` (#1194, admin-only by the protocol
contract in `apps/internal/protocol/credential_selection.go`) was therefore
readable by a non-admin owner. `git grep` confirmed no credential-selection
trimming existed anywhere in `internal/connector`.

## Fix (one external projection at the common presentation boundary)

`apps/internal/connector/intakearchive.go`: `projectOwnerIntakeRecords`
strips `Call.CredentialSelection` inside `Engine.archiveRecords`, the single
connector read boundary used by both owner-facing surfaces (Web HTTP
read-back and Feishu private export). It is non-destructive: it shallow-copies
the `IntakeCall` value, never mutating shared/cached call pointers. Ordinary
call metadata, usage facts and pagination keys are untouched. The Server's
internal archive read for the admin `/api/usage` query (`server.IntakeRecords`,
decodes records fresh from files) is a separate path and unaffected.

## Export routes inspected

- `GET /api/conversations/{id}/archive` (connector/http.go:76) — owner read, covered by fix + test.
- Feishu "导出原始记录" private export (intakearchive_feishu.go) — owner DM, covered by fix (same `Engine.archiveRecords` boundary).
- `GET /api/conversations/{id}/archive/attachments/{ref}` — reads records only for attachment metadata; selection irrelevant, also projected harmlessly.
- `server.IntakeRecords` (internal/server/intakearchive.go:328) — internal/admin path, unchanged, verified still returns the stored selection via the archive reader.

## Targeted test

`apps/internal/connector/intakearchive_selection_1194_test.go`
(`TestIntakeArchiveOwnerProjectionHidesCredentialSelection1194`): real owner
HTTP read with a selection archived — asserts `credential_selection` absent
from the JSON response, ordinary call metadata/usage/pagination intact,
non-owner still 403, and the stored record (via the archive reader, the
Server-side internal access path) still carries the full selection.

## Run results

Commands: `go build ./...`, `go vet ./internal/connector/`,
`go test ./internal/connector/ -run 'IntakeArchive|Archive.*Owner|CredentialSelection' -v`,
full `go test ./internal/connector/` with and without the change
(failure-name diff to prove no regression).

- New test: PASS with fix; FAILS on the unmodified base (leak reproduced) — red/green.
- `go build ./...`, `go vet ./internal/connector/`: PASS.
- Targeted IntakeArchive subset: all PASS except
  `TestIntakeArchiveWebNativeDrainWithSocket`, which fails identically on the
  unmodified base (pre-existing on this workspace base; same error, not
  caused by this change).
- Full connector suite: 109 failures with the change vs 110 on base — the
  sets are identical test names (see `base.txt` / `withchange.txt`; the base
  run also picked up the new untracked test file, hence 110). All 109 are
  pre-existing on base `87a6ca3b` in this workspace; representative error is
  "archive: upstream HTTP 403" during intake call archive plus Feishu
  timeouts — baseline/environment issue, unchanged by this fix.
- `go test ./internal/server/ -run 'IntakeRecords|IntakeArchive|Usage'`: PASS
  (internal admin access intact).
- Not executed: full `go test ./internal/server/` (hit the 10-minute package
  timeout with a goroutine dump in `database/sql`, unchanged area); full
  `go test ./internal/intake/` (pre-existing failure
  `TestDiscussHandlerStreamsNDJSONWhenNegotiated`, reproduced with the change
  stashed).
