# service-launch — repository ownership in real Server startup (round evidence)

Candidate: working tree on `191d0884` ("bootstrap: launch entry starts or recognizes the
selected services and hands off the project console, #1028"). Blocking rework item:
OS-backed repository ownership taken in actual Server startup before `host.Open`/enroll,
held for the process lifetime, so two roots / data dirs / listeners pointing at the same
project repository cannot both write.

## What was implemented

1. **`apps/cmd/clickvibe-server/repo_lock.go` (new).** Canonical repository identity via
   `git rev-parse --path-format=absolute --git-common-dir` (relative-answer fallback for
   older Git), then `filepath.EvalSymlinks`. Linked worktrees share the common dir and
   symlink aliases resolve, so checkout / worktree / alias collapse to one identity.
   `lockProjectRepositories` takes one `node.Lock` per distinct identity at
   `<commondir>/clickvibe-server.lock`, held for the process lifetime; releases earlier
   locks on any failure; refuses a config whose two projects collapse to the same
   canonical repository before any lock is held.
2. **`apps/cmd/clickvibe-server/main.go`.** Minimal disjoint hunk only:
   `releaseRepos, e := lockProjectRepositories(...)` + defer, immediately before the
   `hosts := ...` loop — before `host.Open`, and before `s.Enroll` further down.
3. **launch.go split by responsibility** (was 569 lines): `launch_server.go` (Server
   start/recognize/verify), `launch_runner.go` (Runner), `launch_intake.go` (Intake);
   `launch.go` keeps composition, program lookup, handoff and session notes.
4. **Unknown-before-start scoping.** `probeHealthz` now distinguishes: HTTP answer =
   occupied; connection refused = free (nil error); any other transport failure =
   unknown error. `ensureServer` refuses to start anything on an unknown answer
   ("the Server address state is unknown before any start").
5. **Intake occupancy vs identity.** Recognition now requires the occupant to answer
   the Intake health shape (`GET /healthz` → `ok`); the handoff states the limit
   explicitly ("offers no authenticated identity probe, so the occupant's identity is
   unverified"). Occupied without the health shape is an actionable-unknown failure.
   A second Intake is never started on an occupied address.
6. Eligible-issue facts unchanged: the console's own per-project task summary remains
   the single source; the handoff still points at the console's issue-creation entrance
   (works for GitHub hosting without Intake — no new UI).

## Unit tests (real runs)

| Command | Exit | Result |
|---|---|---|
| `go test -count=1 ./cmd/clickvibe-server` | 0 | ok, includes new `repo_lock_test.go` (6 tests: worktree/symlink identity collapse, second holder refused, aliased duplicate config refused, sweep on failure, cause wording) |
| `go test -count=1 ./internal/bootstrap` | 0 | ok, all existing launch tests plus 3 new ones (unknown address state starts nothing; occupied-by-non-Intake actionable unknown; health-shape recognition with stated limit) |
| `go build ./...` / `go vet ./internal/bootstrap ./cmd/clickvibe-server` | 0 | clean |

## Two real executables, distinct data roots, same repo (release/restart)

`go build -o clickvibe-server ./cmd/clickvibe-server`; one real Git repo
`demo-repo` (git init + user.email/name + empty initial commit); two configs
`root1/server.json` (listen 127.0.0.1:18787, data_dir root1/data) and
`root2/server.json` (18788, root2/data), both projects pointing at `demo-repo`.

| Step | Observed |
|---|---|
| Instance 1 start (`-config root1/server.json`) | `/healthz` → `ok` |
| Instance 2 start on 18788, same repo | exit 1; log: `project demo: the repository is owned by another running clickvibe-server: it holds …/demo-repo/.git/clickvibe-server.lock` (path redacted by the product's obs pipeline); instance 1 kept serving |
| Instance 1 SIGTERM; instance 2 restart on 18788 | `/healthz` → `ok`; lock released at exit is reusable |

Environment: Linux/amd64 production host; CV_SERVER_TOKEN / CV_ADMIN_PASSWORD set and
distinct; startup args confirmed as `-config <server.json>` against the real executable.
