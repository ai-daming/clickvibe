# #1015 connector fixture evidence (identity-compat round 2, retained by Worker)

Bounded, redacted original `go test` run logs from this checkout's archive
runs (no CLI state, binaries or keys; session IDs and req IDs are fixture
values):

- `1015-connector-target-280bee41.log` — exact target baseline
  280bee41d5bcecacd3f816c7b08eeea1e285c301, fresh `git archive`, both #999
  shared-disclosure connector tests **pass** (matches the Lead's independent
  run).
- `1015-connector-5ead6ea.log` — candidate base 5ead6ea018 (before the #1015
  fixture fix), fresh `git archive`: both tests **fail** with
  `status=502 err="empty result"` and a blank fixture log — the fake CLI
  channels lived in the parent environment the managed model environment no
  longer inherits.
- `1015-connector-candidate-ed9d980b-then-5a82d162.log` — this candidate
  (fixture fix from a9edf19d preserved, env-login entry wiring added,
  cache integration 5a3300c0 synced): both tests **pass**.

Conclusion: the a9edf19d connector fixture change (channels baked into the
generated script) is required with #1015 and is preserved unchanged in this
candidate; the reproduction matches the Lead's independent evidence.
