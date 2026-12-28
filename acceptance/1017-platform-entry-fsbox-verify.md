# platform-entry — Issue #1017 Linux platform-verify entry + narrowed user-owned PATH grants

Candidate: single append-only commit on integrated base `14097da1`
(ca63832e → bba4998c → ad83a7dd → 63020501 → 14097da1 ancestry preserved; all three prior worker
commits verified ancestors of the handback HEAD before sealing).
`git diff --check HEAD^ HEAD`: exit 0, clean.

## OS

Linux/amd64, real production-style Ubuntu host, uid 1000, bubblewrap 0.11.1 at /usr/bin/bwrap
(verified `bwrap --version`). Real default Ubuntu entry.

## What changed

1. **Narrowed shared resolver (`apps/internal/procenv/linux_tools.go`).** A trusted PATH directory is
   never granted wholesale anymore. Ordinary directories (e.g. `~/.local/bin`) are authorized for
   executable discovery and launch only: each executable found at one level receives an exact
   read-only entry at its trusted PATH spelling (so shell descendants keep resolving the same name),
   plus its verified companion root when marker+layout checks establish one (Go/Node/npm, JS release
   and package trees, Codex, JDK). Sibling files, subdirectories and unverified trees never enter any
   grant and are never read. Broken/unrecognized entries are skipped independently. The selected
   standalone executable keeps the alias spelling as sandbox path (`mb.add(selReal, selClean)`).
   Simplification: the symlinked/ordinary PATH-loop branch split collapsed into one scan path.
2. **Linux platform verify switched to fsbox (`apps/internal/node/platform_verify_exec_sandbox_linux.go`).**
   The acceptance command now runs under the shared `fsbox.Argv` synthetic runtime root instead of the
   earlier whole-host `--ro-bind / /`: worktree writable, attempt scratch writable, discovered system
   runtime read-only, tool grants from `procenv.LinuxToolMounts` as ReadOnly/Alias entries,
   `SystemRuntime: true` (so `/usr/local` and `/etc/ssl/private` stay masked; an authorized
   `/usr/local` tool gets its exact narrow grant which fsbox re-applies after the mask — the
   integrated narrow-alias alignment). Non-Linux unchanged
   (`platform_verify_exec_sandbox_other.go` wraps `team.SandboxArgv`; `toolPath` unused there).

## Live entry evidence (all executed on this host, real bwrap, nested-capable)

| Aspect | Evidence |
|---|---|
| Provided command + path | `TestFsboxVerifyLiveEntryGrantedAndDenied`: `sh -c` script via controlled PATH, `git --version` executed inside the boundary; bwrap argv confirmed as launcher (`platform_verify_exec_sandbox_live_test.go`) |
| Successful I/O | `WORK-READ` (candidate file in worktree) and `TMP-WRITE` (attempt TMPDIR) observed in live output |
| Denied I/O | same run: sibling workspace, scratch escape, `/etc/shadow`, `/root` all denied — `SIBLING-READ`/`SCRATCH-ESCAPE`/`SHADOW-READ`/`ROOT-LISTED` absent from live output |
| Narrow PATH grant | `TestFsboxVerifyLivePathEntryExactGrantOnly`: user-owned `~/.local/bin`-style dir — authorized tool runs, sibling secret file unreadable inside the sandbox |
| Unauthorized absolute executable | `TestFsboxVerifyLiveUnauthorizedAbsoluteExecutableRejected`: refused before start, explicit failed result naming the trust boundary, no exit code, process never ran |
| Launcher failure + same-entry recovery | `TestPlatformVerifyIsolationFailureRefusesCommand` (extended): first command refused with `filesystem isolation unavailable`, plain launcher never invoked for it, second command of the same attempt recovers through the real bwrap boundary and its receipt result is passed |
| Actual command receipt | the fixture posts the receipt and asserts outcome/cause/window ordering (`postAttempts`) |
| Go/npm/JDK in authorized scope | `TestLinuxToolMountsGoAliasAndDescendantDiscovery`, `TestLinuxToolMountsNodeNpmAliasedPath`, `TestLinuxToolMountsJDKRequiresTrustedSelectionOrRoot` + live JVM probe `TestVerifyCommandRealJavaConsumesManagedHome` (real host JDK `/home/daming/jdk/jdk-21`, granted through its bin dir as trusted PATH entry, user.home pin consumed under fsbox with a space-bearing scratch path) |
| Rejected amended work preserved | procenv content identical to the previously rejected candidate where applicable; only append-only commits used |

## Commands and exits

| Command | Exit | Result |
|---|---|---|
| `go build ./...` (apps) | 0 | clean |
| `go vet ./...` (apps) | 0 | clean |
| `go test -count=1 ./internal/procenv` | 0 | ok (incl. new `TestLinuxToolMountsOrdinaryPathEntryExactOnly`, twice-run ToolMounts set) |
| `go test -count=1 ./internal/fsbox` | 0 | ok |
| `go test -count=1 ./internal/node` | 0 | ok (incl. 3 new live fsbox entry tests, executed live) |
| `go test -count=1 ./internal/team` | 0 | ok (reran full suite twice after one timing flake; both clean) |
| `go test -count=1 ./internal/intake` | 0 | ok |
| `GOOS=windows go build ./internal/node` / `GOOS=darwin` | 0 | cross-build clean; no non-Linux behavior change |
| `gofmt -l` on touched files | 0 | clean |
| `git diff --check HEAD^ HEAD` | 0 | clean |

## Not executed (honest gaps)

- Live transport and runner end-to-end: no configured Server identity/endpoint is available in this
  environment, so real claim → fetch → receipt POST over HTTP with the normal configured identity was
  not executed. Receipt and launcher semantics are proven at the client boundary by the fixtures above.
- A real `/usr/local`-installed tool was not exercised live (tree is root-owned on this host); the
  `/usr/local` mask-then-regrant path is covered by fsbox's live fixtures and procenv's
  `linuxSystemRuntime` exclusion of `/usr/local`.
- AppArmor/userns-restricted host diagnostics (covered in fsbox's own injected-failure tests, not
  re-run at the node layer).
