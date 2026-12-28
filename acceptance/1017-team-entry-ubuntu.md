# Issue #1017 — team-entry Linux fsbox switch acceptance (Ubuntu)

Candidate code commit: `59a767d0b4180d939f0a8696458456e3a7973e0d` (based on integrated baseline
`f19ed0c845883d6092751fdeae8351be56fd5876`; earlier team work commit `e3ad84ed` / `29d136f9`).
Scope owned: `apps/internal/team` only; no edits to `apps/internal/fsbox`, `node`, `intake`,
`procenv` or `modeltools`.

## Platform

Ubuntu 26.04 LTS, Linux 7.0.0-48-generic x86_64, ordinary user uid=1000(daming) gid=1000,
bubblewrap 0.11.1. Raw environment/UID/commit and execution logs:
`/home/daming/.local/clickvibe/runtime/e7fff85041371b4a90ca1418e766072a8c07def4d606e48f/artifacts/team-entry/1017-team-entry/`.
All focused entry tests ran with the real default `/usr/bin/bwrap` fsbox path (no stand-in).

## What changed

- `apps/internal/team/fsbox_linux.go` now composes `fsbox.Spec` for every Team Linux launch
  (`sandboxCommand`, `runModelIsolatedMode`, checks, `cv_exec`, private Git, queue verification):
  synthetic root + `SystemRuntime`, work copy (writable or read-only role), existing member
  writable dirs (HOME/TMPDIR/artifact/GOCACHE/tool caches/private CLI state), trusted #1015
  `procenv.LinuxToolMounts` selected executable/verified install roots/PATH aliases, exact
  `procenv.LinuxTLSMounts`, exact recorded CLI profile-link sources, trusted private-clone
  object dirs, and `fsbox.Symlinks`/`Aliases` preserving trusted PATH/launcher/Node realpath
  spelling. No broad host home, `.local`, PATH directory or repository-controlled grant.
- `sandbox_provenance.go` records clone provenance only at trusted `git clone --shared`
  preparation and records only installed CLI state sources from #1015 provisioning; mutable
  state links and `.git/objects/info/alternates` are never enumerated as grants. Endpoint
  config/extension files are granted only when created by modeltools as `clickvibe-*` files
  under the team directory. Preserved earlier Lead workspaces stay read-only.
- `fsbox_linux.go` preflight uses `fsbox.Available` (success cached; failures never cached) and
  `sandboxCommand`/`sandboxArgv` fail closed with component/permission/re-check diagnostics;
  `check_evidence` grants the planner's plan directory read-only to the main check; `syncLead`
  records preserved previous worktrees read-only; `Run`/`QueueVerify` preflight Linux isolation.
- Tests updated/added: `sandbox_linux_1017_test.go`, `fsbox_linux_test.go`, `fsbox_test.go`,
  plus fixture updates for real sandbox (profile/endpoint file grants, clone provenance,
  timeline signal, watchdog startup margin).

## Original exact-candidate executions

| Entry | Command | Result |
|---|---|---|
| Full team suite | `timeout 340s go test ./internal/team -count=1 -timeout 320s` (from `apps`) | exit 0, `ok ... 201.302s` (log `team-suite-final-59a767d0.log`) |
| Focused team entries | `go test ./internal/team -run '^(TestTeamLinuxShellEntryGoNpmAndPrivateDenial\|TestTeamLinuxGitSharedCloneAndAlternatesNeverGrant\|TestTeamLinuxProjectCheckEntryAndPrivateDenial\|TestTeamLinuxQueueVerifyRealSandboxDeniesPrivateSample\|TestTeamLinuxReadOnlyRoleAndIsolationRecovery)$' -count=1 -v` | exit 0, all 5 PASS (`team-entry-evidence-59a767d0.log`) |
| Node platform-verify regression | `go test ./internal/node -run 'PlatformVerify\|Verify' -count=1` | exit 0, `ok ... 14.733s` (`node-verify-final-59a767d0.log`) |
| Actual configured model logins | temporary team test (not committed) driving production `toolSession.run` with installed runner commands / actual host auth for Pi (`zai-coding-cn/glm-5.3-flash`), Claude (`glm-5.3`), Codex (`gpt-6.2-sol`), benign prompt "Reply with exactly OK and nothing else." | exit 0, all 3 login replies `"OK"`; no env/credentials printed (`live-model-login-59a767d0.log`) |
| Environment | `uname`, `/etc/os-release`, `id`, `bwrap --version`, `git rev-parse HEAD` | captured (`env-59a767d0.log`) |

Focused test evidence details:

- **Shell entry** (`TestTeamLinuxShellEntryGoNpmAndPrivateDenial`): real `cv_exec` invocation
  (`newSession.invoke("cv_exec")`) runs `/bin/sh` in fsbox; writes TMPDIR; executes host `go
  version` and `npm --version` through trusted PATH install roots; direct path, worktree
  symlink and child shell all fail to read an unrelated sample secret; private sibling write
  fails and sample stays byte-identical.
- **Git entry** (`TestTeamLinuxGitSharedCloneAndAlternatesNeverGrant`): trusted `git clone
  --shared` clone resolves history/log inside fsbox, commits and imports a worker commit into
  the trusted repo; a `.git/objects/info/alternates` rewrite to another repository's objects
  does not expose its secret commit/blob.
- **Project checks** (`TestTeamLinuxProjectCheckEntryAndPrivateDenial`): real `tm.checks`
  runs the configured `git diff --check HEAD^ HEAD` plus a shell check in a private clone;
  writes check artifacts, reads worktree/HEAD, denies unrelated sample direct/child reads and
  writes.
- **Queue re-verification** (`TestTeamLinuxQueueVerifyRealSandboxDeniesPrivateSample`): real
  `QueueVerify` synthesizes and re-verifies a candidate on the baseline with shell/Git checks
  and denies an unrelated private sample through direct and child-process reads.
- **Read-only role + failure/recovery** (`TestTeamLinuxReadOnlyRoleAndIsolationRecovery`):
  read-only launch cannot mutate worktree while TMPDIR stays writable; with the isolation
  executable unavailable, checks fail before starting with `sandbox unavailable` naming
  bubblewrap and re-run, marker absent; restoring the tool makes the same normal checks entry
  succeed.
- **Trusted profile links** (`TestTeamLinuxTrustedProfileLinksOnly`): provisioned CLI auth
  source is readable read-only while an adjacent private file, an arbitrary symlink later
  added in mutable CLI state, and writes to the host state directory are denied.
- **Implicit write closure**: `TestRoleFilesystemIsolation`, `TestRunnerManagedCLI`,
  `TestProjectChecksStayInTheirCopy`, `TestTeamLinuxTrustedProfileLinksOnly` all pass after
  shared fsbox write finalization: root and auto-created mountpoint ancestor dirs reject
  implicit writes; worktree/cache/lock/TMPDIR/artifact paths remain writable.
- **fsbox replacement**: `TestFSBoxLinuxBwrapContract` verifies the synthetic root (no host
  `/` bind), read-only 0555 `/tmp`, `/dev/shm` device writes, and unrelated direct/symlink/
  child reads denied; actual `/usr/bin/bwrap` used. The old whole-root wrapper was not
  re-used; note the old wrapper command succeeded on this specific host, so the lead-host
  `/dev/shm` failure remains a lead-environment observation, not reproduced here.

## Gaps / not executed by this worker

- Intake independent read-only entry belongs to `intake-entry` and was not modified or
  verified here.
- macOS Seatbelt and Windows MXC behavior were preserved by code paths and not re-run on this
  Ubuntu host; no Linux change affects their sandboxArgv/profile construction.
- Non-Ubuntu distro layouts and AppArmor/sysctl-restricted failure text were not reproduced on
  this host; failure/recovery was exercised by injecting the missing isolation executable
  through the Team wrapper path, and real `fsbox.Available` preflight is cached only on success.
- Model-login evidence used actual installed host credentials via the normal managed launch
  path with a temporary uncommitted test harness; no secret values were printed or archived.
- Full team suite includes scripted CLI fixtures (as before); real provider login, real Git/
  shell/check/queue entries are separately listed above.
