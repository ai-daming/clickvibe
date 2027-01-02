# Issue #1194 — Round-2 authorization fixes (usage-server) — acceptance

Worker: usage-server. Base: 87a6ca3b62bb3e24e103ff11cc5f39c955c67970. Scope: fix
selection-download authorization and per-request attribution hazards found in code
review, without an expensive history scan on ordinary downloads and without running
full suites.

## 1. Download gate: content backstop (`apps/internal/server/credential_selection_gate.go`, wired in `http.go`)

- `selectionOriginalDigest` (summary citation scan) remains the fast path, unchanged
  in cost: a bounded scan of this issue's journal summaries only.
- New authoritative backstop `protectedSelectionContent`: for a non-admin caller whose
  digest the summary scan does not classify, the **requested artifact's own bytes** are
  probed through the same storage precedence the download serves — online file
  (`openRegularNoFollow`), streamed original (`OpenLogOriginal`), compressed copy
  (gzip head read). A body that parses and validates as a `CredentialSelection` record
  is denied (same 404 as a missing artifact). Every byte representation of the same
  original is covered, and no crash/retry/GC/read gap between the summary and the
  original store can convert a protected selection into an ordinary download:
  orphan/in-flight originals (no citing summary yet), aged-out citations, entries
  beyond the 4096 scan bound and unparseable summaries all fall through to the content
  probe instead of being served.
- Fail-closed: an unreadable state answers protected (the download could not serve
  those bytes reliably anyway); missing/expired answer false — the download then
  answers 404/410 and exposes no bytes.
- Cost bound: the probe reads at most 1 MiB (`selectionProbeLimit`) of the requested
  artifact's head. A producer-written selection record is a small bounded JSON
  document; oversized ordinary artifacts keep their cheap path. No full history scan
  is added anywhere on ordinary downloads.

## 2. Attribution scoping and replay (`credential_usage.go`, `usagequery.go`)

- Claims are now keyed by **record namespace** (selection record's
  `RecordChannel/RecordConversation/RecordKey`) plus `usage.Fact.Key()`, instead of the
  bare key. Verified by test: different sources/scopes sharing a request key do not
  contaminate each other — a team entry whose own selection does not cite the key stays
  `unlinked`, never a borrowed `session-rotated` from an Intake claim in another
  namespace; rotation within one namespace (same native session, two selections) is
  still detected.
- Same-credential replay: when more than one record in the same namespace claims the
  key but every claiming record proves the same credential as the request's own
  record, the verdict stays `known` — a retransmission/re-record of one credential is
  not a false rotation. A differing credential still yields `session-rotated`.
- Dedupe replay (`dedupeUsage`) is now strictly same-scope: the winner's record
  namespace (its own selection's, or its archived record fields when it predates any
  selection) must equal the proven member's namespace, and a proven
  `session-rotated` verdict is never overwritten by a borrowed `known`. Verified by
  test: an old proven same-scope attribution survives a later higher-ranked unclaimed
  duplicate (winner keeps native origin, attribution stays known with the old record's
  citation), while a cross-source proven member is never lent across the shared key.
- Existing usage dedupe semantics (usage.Merge winner context) preserved.

## 3. Real HTTP verification (no exploit)

`credential_selection_gate_1194_test.go` drives the real route
`GET /api/logs/artifact?...` over `httptest` with an ordinary and an admin caller:

- Orphan selection original (staged streamed original, no citing summary): ordinary
  caller 404 with no record bytes; admin 200 with the exact original.
- Selection original surviving only in compressed form, no citing summary: ordinary
  404; admin 200 exact bytes; an ordinary compressed artifact in the same archive
  stays readable (200, exact bytes).
- Ordinary online artifact with no summary citation: still readable by an ordinary
  caller.
- Same-credential replay across two same-session attempts: known, not rotated.
- Rotation across two same-session attempts with different credentials: unknown /
  `session-rotated`, and dedupe replay does not overwrite it.
- Cross-source namespace isolation and dedupe same-scope replay: unit checks on
  `attributeUsage` / `dedupeUsage` (end-to-end these requests collapse into one dedupe
  row, so the per-entry verdicts are asserted directly).

## Verification

- `go build ./...`, `go vet ./internal/server/` clean.
- Targeted runs (no full suite): `go test ./internal/server/ -run 'Test1194'`,
  `-run 'Test832|Test646|TestUsage|Test1194'` — all pass, including the pre-existing
  #1194 gate/attribution tests.

Unverified: full CI suite (out of scope this round per assignment).
