# Issue #1023 · init-tools wave · evidence and acceptance

Declared scope of this worker: `bootstrap.ToolHooks()` — Git, CLI runtime (Node.js),
model CLI, and hosting client (gh) checks/preparation in new bootstrap files, plus
narrowly needed supply plumbing. Flow/terminal/main untouched (owned by init-entry,
init-core). Platform/root/space/isolation owned by init-prereqs (reported
`unimplemented` by the flow in tool-only runs — expected, not a tool failure).

## Fixture evidence (hermetic, apps/internal/bootstrap/tools_test.go, all pass)
- git ready requires a real `git version` answer; wrong answer → failed; missing →
  per-OS hint incl. Windows Git-for-Windows installer + admin note (hostGOOS seam).
- cli-runtime: host node actually probed, shared compatibility rule (same major,
  not lower); managed release validated on re-entry; prepare via provision seam
  (failure keeps cause + resume hint); Windows prepare → concrete limitation.
- model-cli: host reuse, managed-prefix re-entry, pinned-package hint, end-to-end
  prepare with fake node+npm, no-runtime failure, install-failure cause kept.
- hosting-tool: host gh operational probe, managed re-entry, official-source hint,
  end-to-end download→SHA-256 verify→extract→publish→launch (local fixture tarball
  via fetch seams); checksum mismatch never publishes; interrupted download cleans
  staging on next run; Windows → concrete limitation; origin and redirect refusal;
  oversized download discarded.
- Whole hook set through Hooks.Run canonical order (join mode: gh n/a; blank PATH:
  missing/failed with recovery hints, nothing ready).

## Real native execution evidence (Linux amd64, Ubuntu-class host; acceptance/tools-live-evidence-linux-amd64.log)
- Real host reuse: git 2.53.0 at /usr/bin/git ready (operational probe); host Node
  26.13.1 reused (compatibility rule); host pi 1.7.0 reused.
- Managed Node prepared for real from nodejs.org (#1019 provision: official source,
  checksum, probe, publish); published binary launched directly: v26.13.0.
- Managed gh prepared for real from github.com/cli/cli (pinned 2.108.0, published
  SHA-256 verified, redirect origin pinned incl. release-assets host); published
  binary launched directly: gh version 2.108.0.
- Managed model CLI prepared for real (npm prefix-global install of pinned
  @earendil-works/pi-coding-agent@1.12.0); launcher launched directly: 1.12.0.
- Re-entry with blank PATH: managed node/gh/pi all recognized ready; git correctly
  missing (nothing to reuse).
- No ambient PATH or environment mutation anywhere (Resolved-only delivery;
  runtime prepended to the probe command's env only).

## Unverified (not executed, no substitute environment)
- Windows: no Windows host available. Git operational check, node/gh/model-CLI
  Windows hints and prepare refusals are covered by unit tests via hostGOOS seam
  only; no native Windows execution.
- macOS: no macOS host available. darwin hints and managed supply logic unit-tested
  via fixture/hostGOOS seams only; provision darwin path not natively exercised.
- codex / claude managed npm installs not downloaded natively (pi was); same code
  path, different pinned package.
- Consumption by services (PATH composition into Server/Runner config) is the
  init-entry wave's integration; Resolved paths are the interface.
