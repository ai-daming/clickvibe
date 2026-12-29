# Issue #1023 build, artifact and install-docs acceptance

Candidate source commit: `20e8c47b4529a3655fde4353ae3a960d454a6998`
Tree: `b6e4477c5a39646b4226d8dda7d77638f16cfd62`
Base: `e642e1d7db3bb809f561943a41d901a2a1c86118` (includes prior build change `5ebca589` adding `clickvibe-init` to `apps/build.sh`).
`git diff --check HEAD^ HEAD` (docs commit): exit 0, clean.

Original raw execution records are stored separately in
[`acceptance/init-artifacts-1023/`](init-artifacts-1023/). This file is the
summary; the numbered files preserve the commands and captured output. Trailing
spaces at line ends of terminal prompt lines were stripped from the preserved
copies to satisfy the repository's `git diff --check` gate; the original
capture in `$TMPDIR/evidence-20e8c47b` was otherwise unchanged.

## Scope delivered in this additive commit

- `docs/install.md`, `docs/install.zh-CN.md`: Windows launch instructions for
  `clickvibe-init.exe` from an already open desktop terminal (PowerShell
  `.\clickvibe-init.exe`, cmd `clickvibe-init.exe` from the program directory,
  prompts/results remain visible, no double-click); optional prepare prompt
  documented as skip by default unless explicitly answered `y`/`yes`; manual
  release packaging instructions (include the initializer in all five
  per-platform binaries and checksum manifests) and customer acquisition and
  verification without building (Linux `sha256sum -c`, macOS
  `shasum -a 256 -c`, Windows PowerShell `Get-FileHash` check); refreshed
  stale v1.33.0 release references to v1.37.0 and program counts to five where
  the source build now emits five.
- `docs/install-agent.md`, `docs/install-agent.zh-CN.md`: point agents at the
  finished-package verification and the Windows desktop-terminal launch.
- No bootstrap/cmd main changes in this commit; no release publication.

## Repo-owned release assembly check

Searched `.github/`, `scripts/`, `package.json`, `apps/` and `docs/`.

- `apps/build.sh` only compiles one target into a local `dist/` directory
  (`clickvibe-runner`, `clickvibe-server`, `clickvibe-intake`,
  `clickvibe-backup`, `clickvibe-init`; `.exe` on Windows).
- `.github/workflows/ci.yml` only runs web tests/build, vet/build and Go test
  shards; it has no asset-staging, checksum-manifest or upload/publish step.
- No other current script or workflow packages or exports release assets. The
  historical `clickvibe-release` skill mentioned in `docs/archive/deploy.md`
  is not present in this repository.

Therefore release packaging is manual. The install guides now document how a
publisher includes `clickvibe-init` in each platform's binary set and
checksum manifest, and how a customer downloads, verifies and runs the
finished package without building. No publishing was performed.

## Candidate and input distinction

- **Official released binaries tested:** v1.37.0 Linux x86_64 release assets
  downloaded from GitHub into `$TMPDIR/v137-download`, tag revision
  `b5ef6e785e8648dea313e97fff14a838e9cfc3ec`. `sha256sum -c SHA256SUMS`
  passed for all assets; all four binaries report `-version` `v1.37.0`. The
  published release contains only server/runner/intake/backup and no
  `clickvibe-init`. See
  [`00-inputs.txt`](init-artifacts-1023/00-inputs.txt),
  [`06-release-inputs.txt`](init-artifacts-1023/06-release-inputs.txt), and the
  downloadable asset list from the GitHub API in that log.
- **Locally built initializer tested:** `clickvibe-init` built by `./build.sh`
  from candidate `20e8c47b` (not published), SHA-256
  `5df2da2f489a918f81a6ae2ac0fdee730bda50d8b8271e45120f0181f3961f77`,
  `-version` `20e8c47b-dirty` (the frontend build rewrites the tracked embed
  page, as documented; restored after the build). It was copied beside the
  official release binaries in fresh temporary directories; the downloaded
  release set was not overwritten.
- **Synthetic staged-package fixture:** `05-staged-package.txt` renames the
  locally built initializer to `clickvibe-init-v1.37.0-linux-amd64`, keeps the
  official four binaries plus `CONSOLE`/`REVISION`, generates a manifest
  covering all five binaries and both shared files, and runs
  `sha256sum -c SHA256SUMS` (all OK). This checks the documented publisher
  recipe only; it is not a published artifact.

## Commands and results

| Check | Command | Result |
| --- | --- | --- |
| Native full build | `cd apps && ./build.sh` | exit 0; `dist/` has all five programs; each `-version` printed `20e8c47b-dirty` (see [`08-native-build.txt`](init-artifacts-1023/08-native-build.txt) and [`00-inputs.txt`](init-artifacts-1023/00-inputs.txt)) |
| Cross builds | `GOOS/GOARCH` linux/amd64, darwin/arm64, windows/amd64 with `CGO_ENABLED=0 CV_SKIP_WEB_BUILD=1 ./build.sh ./dist/<target>` | exit 0 each; each directory has five programs including `clickvibe-init`/`clickvibe-init.exe`; `file` confirms ELF x86-64, Mach-O arm64 and PE32+ x86-64; cross linux init `-version` `20e8c47b` (see [`07-cross-build.txt`](init-artifacts-1023/07-cross-build.txt)) |
| Focused Go tests | `cd apps && go test -count=1 ./cmd/clickvibe-init/... ./internal/bootstrap/...` | exit 0; ok both packages (see [`09-bootstrap-tests.txt`](init-artifacts-1023/09-bootstrap-tests.txt)) |
| Focused vet | `cd apps && go vet ./cmd/clickvibe-init/... ./internal/bootstrap/...` | exit 0, no output |
| Release checksum verification | `cd $TMPDIR/v137-download && sha256sum -c SHA256SUMS` | exit 0; all six entries OK (see [`06-release-inputs.txt`](init-artifacts-1023/06-release-inputs.txt)) |
| Official release binaries `-version` | each `clickvibe-*-v1.37.0-linux-amd64 -version` | `v1.37.0` for server, runner, intake, backup |
| Interruption | `printf "" \| ./clickvibe-init` in fresh dir | exit 3 with resume note (see [`01-interrupt.txt`](init-artifacts-1023/01-interrupt.txt)) |
| First interactive run | accept defaults in fresh dir with release binaries + local init | exit 5; `bootstrap-state.json` recorded `new`, server+runner, `local`, `codex`; checks reported unimplemented (see [`02-first-run.txt`](init-artifacts-1023/02-first-run.txt)) |
| Re-entry | run again in same dir | recognizes `bootstrap-state.json`, offers re-check, exit 5 (see [`03-reentry.txt`](init-artifacts-1023/03-reentry.txt)) |
| Join existing Server | choose mode 2 | exit 5; state recorded `join`, runner only, no hosting field; see [`04-join.txt`](init-artifacts-1023/04-join.txt) |
| Staged publisher recipe | generate manifest with all five binaries + `CONSOLE`/`REVISION`, `sha256sum -c SHA256SUMS` | exit 0, all OK (see [`05-staged-package.txt`](init-artifacts-1023/05-staged-package.txt)) |

## Not executed / limitations

- **Native macOS and Windows machines were not available.** The darwin-arm64
  and windows-amd64 binaries are cross-build/compile and `file`-inspection
  evidence only; they were never executed on those OSes. In particular the
  Windows PowerShell `Get-FileHash` verification snippet and Windows desktop
  terminal launch instructions are documented but not executed natively here
  (`pwsh` is not installed on this Linux host).
- **Component capability probes were not exercised.** This workspace baseline
  still has unimplemented bootstrap probes, so checks end with exit 5
  (readiness unknown) and no prepare step runs. The documented optional
  prepare default ("skip unless explicitly answered yes") corresponds to the
  init-entry change stated by the Lead; the `terminal.go` in this checkout
  still shows the earlier `true` default and the prompt was never reached in
  these runs. That behavior remains for the entry worker/integration to verify.
- **No release publication and no published package with `clickvibe-init`.**
  Current v1.37.0 assets remain the four-program set; fetching a finished
  package containing the initializer from GitHub is not yet possible until a
  publisher assembles/uploads such a release. Only the manual staging recipe
  was exercised locally.
- `git diff --check` for this additive commit is clean; docs were not run
  through a markdown link checker or rendered on macOS/Windows.
