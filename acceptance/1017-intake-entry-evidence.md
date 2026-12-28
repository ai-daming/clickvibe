# Issue #1017 · Wave 3 · Intake Linux model entry under shared fsbox

Worker: intake-entry · Workspace branch: clickvibe/b0ab628c9e14621846c58b4e · Base: ca63832ec3a336d96a1125416e871bb398c57341

## Change

`apps/internal/intake` only. The production model launch path (`modelRunner.invoke`,
the entry that already enforces mandatory call evidence, #641) now wraps the
resolved launch argv in the shared `apps/internal/fsbox.Argv(Spec)` primitive on
Linux (#1017). Grants are exactly the #1015 execution scope:

- Writable: per-call work directory (managed HOME/TMPDIR/XDG), call-spool
  directory of a captured call, durable conversation cwd, private CLI state
  directory.
- Read-only: controlled PATH directories (existing, symlink-free), the selected
  executable, its verified package/release companions (npm package markers,
  codex-package.json, Go VERSION — dedicated install boundaries only), and the
  real targets of the trusted provisioning symlinks in the private CLI state
  directory (never enumerated from arbitrary state).
- `SystemRuntime: true` (closed /usr,/lib*, individual /etc runtime entries +
  /run/systemd/resolve). /tmp stays a read-only synthetic tmpfs.
- Fail-closed: any fsbox error refuses the launch with its actionable
  diagnostic; there is no unprotected fallback. Non-Linux unchanged
  (`model_sandbox_other.go`).

Test fixture support: TestMain pins TMPDIR to a test root and registers the
`modelTempRootFixture` hook (test-only extension point next to the existing
`modelEnvFixture`) so that root is a test-only writable grant; production keeps
the narrow per-call grant.

## Exact execution records (Ubuntu, real host)

- Host: Linux daming-ubuntu-home 7.0.0-48-generic, Ubuntu, uid=1000(daming),
  bwrap 0.11.1. All runs below are actual executions of the production entry
  on this host; cross-compilation was never used as a substitute.

1. Baseline before change: `go test ./internal/intake/ -count=1` → ok (21s).
2. Full suite after change: `go test ./internal/intake/ ./internal/fsbox/
   -count=1` → both ok (66s / 0.3s). `go build ./...`, `go vet ./internal/intake/`
   clean; `GOOS=windows go vet` and `GOOS=darwin go vet` clean (build/compile
   only for non-Linux, no non-Linux test run).
3. Live isolation boundary through the production entry (requireEvidence
   runner + captured call, real bubblewrap):
   `TestModelSandboxProductionEntryBoundaryLive` — PASS. Records from inside
   the sandbox: secret under the ambient home (outside every grant) unreadable
   by direct path (`No such file or directory`), unrelated directory not
   listable, `/tmp/cv-probe` write denied (`Permission denied`, and no file
   appeared on the host /tmp), granted scratch writable, marker lock FD 3
   present (`fd3: present`), and a descendant shell resolving `go version`
   through the trusted PATH alias works (`go version go1.…`).
4. Genuine provider login (not a fixture) through the same sandboxed
   production entry — `TestModelSandboxRealProviderLoginLive`, env-gated by
   CV_INTAKE_REAL_MODEL, all three providers really logged in on this host:
   - `claude -p --model claude-haiku` → PASS (2.8s), reply 正常.
   - `pi -p` → PASS (3.4s), reply 正常 (tool-endpoint extension loaded under
     isolation).
   - `codex exec --json --skip-git-repo-check --sandbox read-only -` → PASS
     (15.3s) through the configured wrapper spelling
     (`~/.local/clickvibe/bin/codex` → `~/.local/bin/codex` → `current` →
     release dir), and PASS (9.8s) at the resolved release path. The wrapper
     spelling works through an fsbox Aliases bind of the verified
     codex-package.json release root at its as-spelled `current` path
     (integrated fsbox alias API, baseline 14097da1/0af5812b).

5. Masked /usr/local alignment (integrated baseline): the spec keeps
   `--tmpfs /usr/local` while narrow child grants re-apply inside the masked
   tree — verified by argv inspection (authorized `/usr/local/bin` bound;
   provenance-verified companion roots under `/usr/local/lib/node_modules`
   bound as exact trees) and live: inside the sandbox `ls /usr/local` shows
   only the granted mountpoints (`bin lib`), `ls /usr/local/etc` fails with
   `No such file or directory`.

6. Suite stability on the integrated baseline: eight consecutive
   `go test ./internal/intake/ -count=1` runs all ok (65–109s each). One
   earlier run failed once without reproducing in the following runs and
   without a captured per-test record; if it reappears it must be
   reproduced before it is attributed. The shared fsbox writable-implicit-
   ancestor defect the Lead reported is upstream of this entry and is being
   fixed in shared fsbox; intake adds no per-entry workaround.

## Gaps / unverified

- All three provider spellings verified (see §4); the codex wrapper-symlink
  spelling works via the fsbox alias API as of the integrated baseline.
- Non-Ubuntu distro layouts, AppArmor/sysctl-restricted hosts: not tested here
  (fsbox Wave 1 noted the same). Not executed, not inferred.
- The interim local composition of tool-dir/exe/install-root grants in
  `model_sandbox_linux.go` follows the agreed marker+provenance semantics but
  is expected to be rewired 1:1 onto the shared procenv `LinuxToolMounts` /
  `LinuxTLSMounts` helper once platform-entry lands it; TLS trust overrides
  are currently covered by procenv's filtered cert env vars plus the closed
  /etc/ssl system grant only.
- macOS/Windows behavior unchanged and only compile-checked.
- One unreproduced suite failure (see §6) — recorded honestly, attribution
  pending reproduction.
