# #1015 env-backed CLI logins — entry-wiring and helper fixes (identity-compat round 2)

Candidate base: be84ac3b (merge of a9edf19d) + this round's commits. Platform:
Linux x86_64, real subprocess fixtures and the real platform sandbox
(sandbox-exec/bubblewrap stand-in was available — no skip). All evidence below
is from actual local `go test` runs of this checkout; bounded redacted excerpts
of the original run output are retained here. No CLI state databases, binaries,
helper executables, keys or credential values are archived; every credential in
fixtures is a synthetic value (`*-1015`).

## Changes

1. `apps/internal/procenv/envlogin.go`: `ProvisionEnvLogin(cli, state, argv)` now
   returns a bounded, secret-safe note; Pi maps **only the provider the launch
   argv itself names** (`--provider`, or a `provider/id` `--model`/`--models`
   pattern — per the installed Pi CLI contract, docs/cli.md "Model options"),
   so dormant host provider keys never enter an identity. Claude `apiKeyHelper`
   now uses one authoritative per-OS helper file name (`claudeHelperFile`) and a
   properly quoted shell command (`claudeHelperCommand`) so state paths with
   spaces work; a literal `null` settings.json no longer panics (nil map).
2. `apps/internal/team/clistate.go`: provisioning moved **inside `provisionCLI`**
   — the one authoritative fresh-state boundary shared by ephemeral launches
   (`privateCLI`) and member native-session generations
   (`prepareMemberSession`), covering initial/rebuild/handoff. Unmapped-login
   notes are surfaced by the run path and member notes.
3. `apps/internal/intake/model.go`: Intake passes its own argv, mapping only the
   named provider.
4. Tests: entry wiring proven through real `newSession`+`prepareMemberSession`
   (team) and real `modelRunner.invoke` (Intake); helper executed via `sh -c`
   with a space-bearing state path; capture-plan exclusion of `auth.json`,
   `settings.json`, `api-key` asserted; Windows-only test files updated for the
   signatures (cross-compile vet only).

## Original run records (bounded excerpts)

    $ go test ./internal/procenv -run TestProvisionEnvLogin -count=1 -v
    --- PASS: TestProvisionEnvLoginClaudeHelperProducesTheKey (0.02s)
    --- PASS: TestProvisionEnvLoginClaudeNullSettingsDoesNotPanic (0.00s)
    --- PASS: TestProvisionEnvLoginPiWritesNamedProviderOnly (0.00s)
    --- PASS: TestProvisionEnvLoginPiWithoutNamedProviderNotesAndSkips (0.00s)
    --- PASS: TestProvisionEnvLoginPiUnknownProviderNotesAndSkips (0.00s)
    ok  github.com/ai-daming/clickvibe/apps/internal/procenv 0.041s

    $ go test ./internal/team -run 'TestMemberSessionGeneration|TestMemberModelLaunch' -count=1 -v
    --- PASS: TestMemberSessionGenerationCarriesEnvLogin/pi (0.00s)
    --- PASS: TestMemberSessionGenerationCarriesEnvLogin/claude (0.00s)
    --- PASS: TestMemberSessionGenerationWithoutNamedProviderNotes (0.00s)
    --- PASS: TestMemberModelLaunchCodexEnvKeyLogin (0.05s)
    --- PASS: TestMemberModelLaunchClaudeEnvKeyLogin (0.02s)
    --- PASS: TestMemberModelLaunchPiEnvKeyLogin (0.01s)
    --- PASS: TestMemberModelLaunchCodexFileLogin (0.02s)
    --- PASS: TestMemberModelLaunchClaudeConfigDirLogin (0.01s)
    --- PASS: TestMemberModelLaunchInsideRealSandbox (0.03s)
    --- PASS: TestRealSandboxActuallyContainsWrites (0.02s)

    $ go test ./internal/intake -run TestPIInvokeMapsNamedProviderEnvLogin -count=1 -v
    --- PASS: TestPIInvokeMapsNamedProviderEnvLogin (0.04s)

    $ go test ./internal/team -count=1      → ok 87.681s
    $ go test ./internal/intake -count=1    → ok 19.704s
    $ go test ./internal/procenv -count=1   → ok 0.014s
    $ go build ./... && go vet ./...        → clean
    $ gofmt -l (all changed files)          → clean
    $ GOOS=windows go vet internal/{team,procenv,intake} → clean

## Not executed / evidence not available

- Real Windows platform: backslash/quoting behavior of the `.cmd` helper and
  cmd-style settings value verified only by cross-compiled vet and unit
  composition, not a real Windows CLI run.
- Real `codex`/`claude`/`pi` product runs against live providers (no
  credentials authorized); the subprocess fixtures prove the environment and
  file/helper mechanisms, not the vendor CLIs themselves.
- The connector fixture fix and synthetic verification from a9edf19d are
  preserved unchanged this round; the full intake suite (including connector
  tests) passes on this checkout. Earlier runner-languages harness artifacts
  remain unavailable in this checkout (640-retention only) — not re-archived.

## Bearer/OAuth scope (separated, unchanged)

ANTHROPIC_AUTH_TOKEN / CLAUDE_CODE_OAUTH_TOKEN remain unmapped: per the Claude
Code settings contract these authenticate only as process-environment values
(Authorization header), and every native file/helper equivalent would either
re-enter child environments or replace a different credential mechanism; no
narrow native option exists offline. Left out deliberately; changing this is a
separate scope decision, not part of this bug fix.
