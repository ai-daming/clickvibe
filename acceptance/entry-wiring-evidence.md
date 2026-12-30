# entry-wiring — default init entry evidence (#1028)

Candidate: working tree on integrated baseline `b1b7b34b` (entry commits `9e03d1d8`,
`3e1e6404` plus this evidence), Linux/amd64 production host. No product runtime switch was
added; the default `clickvibe-init` entry wires `EntryAuthorization` and `EntryPostReady`.

## Wired behavior

1. `postready.go` replaces the unused generic stage skeleton with `EntryPostReady()`
   returning `importEntry` and `launchEntry`; `PostReadyEntries{ImportEntry, LaunchEntry}`
   keeps component/auth-only fixtures decoupled by passing the zero value.
2. `authorization.go` runs the post-ready phase only after every component and the
   authorization phase are verified ready, only for a new installation with a local Server.
   It passes the `#1026`-verified repository directly (no second selection prompt; an empty
   unverified repository imports nothing), gates launch on `StatusReady` with a non-empty
   `Project`, maps context/closed-console cancellation to `ErrCancelled` (exit 3), and stops
   printing manual startup commands once a post-ready result exists (no second-writer cue).
3. Recovery: when an existing choice record is reused and `server.json` carries a project
   matching the repository whose access the authorization step verifies live, the paid role
   probe is not re-run and the authorization report states "role tool readiness was not
   re-probed"; configuration and access are still verified. A fresh first import (no re-used
   choice record or no matching project) keeps full role verification.
4. `terminal.go` tracks run-scoped prompt cancellation so an entry returning a failed
   `StepResult` after EOF still maps to interrupted exit 3; `cmd/clickvibe-init` help and
   `docs/install.md` / `install.zh-CN.md` describe the confirmed import/launch, recovery,
   join-mode no-service scope, and login-session/reboot limits.

## Commands actually run (real entries unless marked stand-in)

| Command (cwd `apps/`) | Exit | Result |
|---|---|---|
| `go test ./internal/bootstrap ./cmd/clickvibe-init -count=1 -timeout=120s` | 0 | ok: bootstrap 15.000s, clickvibe-init 0.536s |
| `go test ./internal/bootstrap -run 'TestPostReady|TestEntryPostReady|TestDefaultEntryImportsLaunchesAndRecovers' -count=1 -v` | 0 | 16 pass/subtests, incl. `TestDefaultEntryImportsLaunchesAndRecovers` (1.01s) |
| `go test ./cmd/clickvibe-init -count=1 -v` | 0 | 15 pass, incl. `TestPostReadyOutcomeMapsToExitCodes` |
| `go test ./cmd/clickvibe-server ./internal/servercfg ./internal/checkenv -count=1` | 0 | ok |
| `go vet ./internal/bootstrap ./cmd/clickvibe-init` | 0 | clean |
| `go build -o "$TMPDIR/clickvibe-init" ./cmd/clickvibe-init` and `-h` | 0 | binary built; help text matches observed support/limits |
| `git diff --check HEAD^ HEAD` | 0 | clean |

Platforms: only Linux/amd64 was executed. macOS/Windows were not run; Windows logoff
wording is covered by unit text assertions only.

## `TestDefaultEntryImportsLaunchesAndRecovers`: real vs replaced

Real: `Flow.Run`, shipped `EntryAuthorization` (config scaffold + real Git fetch access
proof), shipped `EntryPostReady` -> real `importEntry` (preview, explicit confirmation,
atomic `server.json` registration) and real `launchEntry` (identity probe, handoff,
detached start/restart); a real local Git repository with a seed commit; real read/write
of `server.json` and helper count/stop files.

Replaced/stand-in: the prebuilt `clickvibe-server` process is the package test binary
re-executed as `CV_LAUNCH_HELPER=server-ok`, serving `/healthz`, authenticated
`/api/v1/exec/verify` and `/api/status` with one project and zero available issues. It is
not the real Server binary: no real database/enrollment marker, no historical issue rows,
no real web console/UI, no real Runner/Intake/model role probe. Machine restart is a clean
stop of the stand-in via its done file, not a real reboot; unclean/unknown startup outcomes
and real Server repository-lock behavior live in service-launch tests (`launch_test.go`,
`repo_lock_test.go`).

Scenarios asserted with that stand-in: fresh first import preview (target branch, history
scope, approval rules) and one registered project; running re-entry recognizes the existing
project with no preview/confirmation, leaves `server.json` byte-identical, prints no manual
startup command, and starts no second process; clean stop then re-entry reuses the same
`server.json` and starts the service again. Historical-issue and real-eligible-issue
outcomes were not executed in this entry's tests; the launch handoff creation-entrance note
is checked with zero eligible issues in service-launch tests.

## Remaining gaps

- No real `clickvibe-server` binary + database/console end-to-end run was executed here;
  the integrated default-entry test uses the stand-in service above.
- Real paid model role probes were not run (requires account/quota); recovery skipping
  them and fresh authorization keeping them are verified with injected hooks, and the
  resume behavior after a declined/EOF confirmation is verified via terminal/context tests.
- macOS/Windows entry runs and a real machine reboot were not executed.
