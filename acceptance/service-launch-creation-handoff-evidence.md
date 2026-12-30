# Service launch · no-eligible-work creation handoff evidence (current round)

## Facts the handoff is derived from

- Web direct issue creation is retired (docs/design/standalone.md "Intake 不可用" row):
  creation happens through a confirmed requirements discussion (需求会话) with the
  Intake, or natively at the project's host.
- Supported customer entries without a ready Intake, by verified project record in
  server.json:
  - `kind: github` — canonical host link `https://github.com/<repo>/issues/new`,
    plus the project's `required_label` instruction; `gh` (the verified hosting
    tool for GitHub hosting) works with the same label.
  - `kind: local` — GitSocial's documented native entry in the project repository:
    `gitsocial pm issue create "<title>"` (GitSocial documentation `PM.md`),
    plus `-l <required_label>`; external issues are admitted by the same project
    rules (docs/design/standalone.md "已有 Issue 直接开工" row).
  - Unknown host: the handoff states no supported entry is known — a disabled or
    unknown entry is never reported as usable.
- With a ready Intake the handoff names the console's 需求会话 for the project.

## Changes

- `apps/internal/bootstrap/launch_http.go`: `creationHandoff` derives the note from
  the server.json project record (kind, repo, required label) and the Intake
  selection; the retired "console's issue-creation entrance" claim is gone.
- `apps/internal/bootstrap/launch_http.go`: `projectAvailableCount` now takes the
  verified console-login credential; previously it always passed an empty
  credential, so with console login enabled the status read answered 401 and the
  eligible count degraded to "unknown".
- `apps/internal/bootstrap/launch.go`: the handoff passes `serverCfg` and the
  shared `statusAdmin` credential (same pair the Runner step uses).

## Tests (real runs)

| Command | Exit | Result |
|---|---|---|
| `go test -count=1 -run 'TestCreationHandoffPerHost\|TestProjectAvailableCountAuthenticates' ./internal/bootstrap` | 0 | new: per-host handoff wording (GitHub link + label, GitSocial command + label, Intake 需求会话 precedence, unknown host states the gap, retired entrance never claimed); count probe performs the 401 → Basic retry and returns the summary count |
| `go test -count=1 ./internal/bootstrap` | 0 | whole package, all existing launch entry tests |

Unverified here, to be re-checked on a real machine run: browser open, real GitHub
link rendering in a terminal, and actual GitSocial issue admission by the Server.
