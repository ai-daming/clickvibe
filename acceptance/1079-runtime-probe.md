# runtime — Issue #1079 acceptance record (selector wiring pending)

Commits on `36c07ed8` (current base):
- `57eaa10c` — review fixes: race-free probe pass, sandbox-only verdict, unified Linux boundary, Windows `SandboxArgvRead`, docs, tests
- `33f30134` — custom path defects: concrete executables, per-declaration versions, toolchain argv/stderr/timeout

Not included in these commits (assigned follow-up on the next baseline): wiring
`probeCLIModelMetadataWithSelector(ctx, cli, exe, provider, model)` with a selector
derived from `cfg.Models` role/fallback argvs (metadata worker's sibling `a839ed8b`,
not in this checkout).

## Host / environment

- macOS arm64, Go `1.27.4` toolchain at the module cache path (`$GOMODCACHE/golang.org/toolchain@v0.0.1-go1.27.4.darwin-arm64/bin/go`), invoked from `apps/`.
- Contained host: `/usr/bin/sandbox-exec` fails `sandbox_apply: Operation not permitted` (exit 71). The real macOS sandbox can therefore NOT be exercised here — the native run of the isolation boundary is the fail-closed path.
- No installed `claude` / `codex` / `pi` binaries: all CLI/path tests use `#!/bin/sh` script fixtures (substitution, no model invocation). Linux bwrap and Windows paths: build + vet only.

## Commands executed and results

| Command | Exit | Result |
|---|---|---|
| `go test ./internal/node -run '<subset below>' -count=1 -race -v` | 0 | ok 36.954s (native darwin, real Go toolchain, script fixtures) |
| `go test ./internal/protocol -count=1` | 0 | ok 0.422s |
| `go vet ./internal/node ./internal/team ./internal/protocol` | 0 | clean |
| `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./internal/team ./internal/node ./internal/protocol` | 0 | ok (no bwrap runtime test) |
| `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./internal/team ./internal/node ./internal/protocol` | 0 | ok (no runtime test) |
| `GOOS=linux/windows GOARCH=amd64 go vet ./internal/team ./internal/node` | 0 | clean |
| `gofmt -l` on changed files | 0 | clean |
| `git diff --check HEAD^ HEAD` (per commit) | 0 | clean |

### `-race` subset actually executed (23 tests listed by `=== RUN`, `-v`)

PASS: `TestProbeCLIMetadataRefusesUnknownCLI`, `TestProbeCLIMetadataBoundedByContext`,
`TestProbeCLIMissing`, `TestProbeCLISandboxBoundaryUnusable`, `TestProbeCLITimeout`,
`TestProbeCLITotalBoundStopsHungHook`, `TestProbeCLIMixedFoundAndMissing`,
`TestProbeCustomPathsBothKinds`, `TestProbeCLIPathUnknownNameGrantsNoIdentity`,
`TestPlanCLIPathsResolvesExecutables`, `TestCLIPathObservationsOwnVersions`,
`TestToolchainPathsConcreteToolsAndVersions`, `TestToolchainPathToolEdgeCases`,
`TestToolchainPathTimeout`, `TestProbeCLIPathDirectoryResolvesToExecutable`,
`TestVersionSanitization`, `TestHeartbeatMergesLatestCompletedCLIProbe`,
`TestCLIProbeLoopPublishesAndStops`, `TestServeHeartbeatCarriesCLIProbeBlocks`,
`TestServeProbeDoesNotDelayHeartbeatOrClaim`, `TestInvalidDeclaredPathsObserveNotAbort`,
`TestConfigProbePathFieldsDecode`, `TestConfigProbePathsOrderIsCorrelationKey`.

SKIP (recorded gap, host denies nested `sandbox_apply`): `TestProbeCLIAvailableWithRealSandbox`,
`TestProbeCLISandboxRefused` (the working-boundary success and codex-refusal paths).
On this host the real `sandbox-exec` cannot apply the boundary, so the sandbox
SUCCESS path has never been observed here; the fail-closed path is what ran
natively (`TestProbeCLISandboxBoundaryUnusable`). Earlier runs in this session
(commit `3fd7f3cc`) reported `TestProbeCLIAvailableWithRealSandbox` as PASS, but
that revision's test passed through its fail-closed branch when the boundary was
unusable, so it is not evidence of a real sandbox success.

Earlier revision evidence (same session, before the final path changes):
`go test ./internal/node -run 'TestProbeCLI|...' -race` → ok 33.4s; the final 36.954s run above replaces it.

## What is proved by which test (final commit 33f30134)

| Requirement | Evidence (native run) |
|---|---|
| Missing CLI → `unavailable/not-found`, no version | `TestProbeCLIMissing`, `TestProbeCLIMixedFoundAndMissing` |
| Logged-in fixture reflected in auth (no model call) | `TestProbeCustomPathsBothKinds` (codex `login status` fixture) |
| Sandbox boundary unusable (host denies `sandbox_apply` or tool missing) → `unavailable/sandbox-refused` in both blocks, no version, binary never executed unconfined | `TestProbeCLISandboxBoundaryUnusable` (marker fixture asserts no host-side run) |
| Hung CLI bounded, `unavailable/timeout`, pass stays bounded | `TestProbeCLITimeout`, `TestProbeCLITotalBoundStopsHungHook` |
| cli_paths directory resolves to `<dir>/<name>` executable, symlink followed, non-executable entry skipped, unknown basename = available with no identity | `TestPlanCLIPathsResolvesExecutables`, `TestProbeCLIPathUnknownNameGrantsNoIdentity`, `TestProbeCLIPathDirectoryResolvesToExecutable` |
| Per-declaration `PathTool.Version` from that declaration's own executable; timeout → path `unavailable/timeout` | `TestCLIPathObservationsOwnVersions` (fake probe map), `TestProbeCustomPathsBothKinds` (real fixture, when boundary usable) |
| Toolchain: concrete `<dir>/<name>` paths, symlinked java/javac, per-tool argv (`go version`, `java -version` stderr, `javac -version`), non-tools excluded | `TestToolchainPathsConcreteToolsAndVersions` (real fixture invocation) |
| Toolchain: path-shaped version dropped, refusing tool reports name only, hung tool → `unavailable/timeout` | `TestToolchainPathToolEdgeCases`, `TestToolchainPathTimeout` |
| Invalid/relative/empty/unresolvable declarations → `unavailable/path-invalid` at their index, duplicate indices distinct, Serve not aborted | `TestInvalidDeclaredPathsObserveNotAbort`, `TestServeHeartbeatCarriesCLIProbeBlocks` |
| Heartbeat merges latest completed pass atomically; no pass → blocks omitted | `TestHeartbeatMergesLatestCompletedCLIProbe` |
| Real Serve startup + periodic heartbeat on the #1064 capabilities route with default config; legacy #1064 blocks unchanged; invalid declarations don't block | `TestServeHeartbeatCarriesCLIProbeBlocks` |
| Hung probe pass never delays first capability beat or the claim loop | `TestServeProbeDoesNotDelayHeartbeatOrClaim` |
| Output sanitization (control chars, path-shaped, size) | `TestVersionSanitization` |

## Toolchain probe confinement (lead question)

Toolchain tool version runs are unconfined: direct `exec` in minimal probe env
(`HOME`/`TMPDIR` = probe scratch, `PATH` = tool dir + `/usr/bin:/bin`), documented in
`probeToolchainPaths`. AI CLI `--version` runs always go through
`team.SandboxArgvRead` (real `sandbox-exec` / `bwrap`).

## Known gaps

- Real macOS sandbox success/refusal path: not exercised on this host (skip), evidence from earlier revision only.
- Linux bwrap / Windows: build + vet only; no runtime.
- Real installed AI CLIs: none on this host; fixtures only, no model invocation.
- Selector wiring (`probeCLIModelMetadataWithSelector`): follow-up commit pending metadata's `a839ed8b` integration.
