# ClickVibe v1.22+ Breaking Migration Guide (Unified Remote Runners)

[中文版](migration-remote-runners.zh-CN.md) · [Remote Runner Design](design/remote-runners.md) · [Standalone Setup](../apps/README.md) · [Operations Guide](operations.md)

## Overview

Starting from **v1.22**, ClickVibe replaces the colocated local-filesystem Runner protocol (v1.21 and earlier) with a **single unified HTTP execution protocol** for all Runners (both colocated Ubuntu Runners and remote Mac Runners).

**This is an intentional breaking upgrade.** v1.21 `clickvibe-runner` binaries cannot talk to a v1.22+ `clickvibe-server`, and v1.22+ `clickvibe-runner` binaries cannot talk to a v1.21 `clickvibe-server`. Upgrade `clickvibe-server` and all `clickvibe-runner` instances together in one clean cutover.

### What Changes in v1.22+

| Area | v1.21 (Old) | v1.22+ (New) |
|---|---|---|
| **Git access** | Runner reads/writes Server's `Job.Project.Path` directly | `Job.Project.Path` removed; Runner maintains `<runtime>/repos/<project>.git` and syncs via Server HTTP Smart HTTP + `git bundle` |
| **Artifacts & originals** | Team writes directly to `Job.ArtifactDir` | `Job.ArtifactDir` removed; all originals, review objects, shared artifacts, and diagnostics upload/download via Server HTTP |
| **Project `.git` locks** | Runner creates `<project>/.git/*.team.lock` | Removed; Runner only locks inside its own `runtime` directory |
| **Runner identity** | 16-hex hash ID only | Optional `"name"` in `runner.json` (defaults to hostname), grouped in Web Console「运行态」 |
| **Expired leases** | Deleted immediately on expiry / restart | Kept until preempted, revoked, completed, or closed; deprioritized on claim and re-acquirable on wake if uncontested |

> **What does NOT change:** Your project Git repositories, GitHub/GitSocial issues, `refs/clickvibe/decisions/*`, `data_dir` archived events/SQLite log index, Feishu/Web bindings, `clickvibe-intake`, and `CV_SERVER_TOKEN` / `CV_INTAKE_TOKEN` / `CV_ADMIN_PASSWORD` remain valid and untouched.

---

## Step 1: Drain & Stop v1.21 on Ubuntu

1. **Stop the v1.21 Runner from claiming new work** (keeping Server online so in-flight Teams can finish and deliver):
   ```bash
   systemctl --user stop clickvibe-standalone-runner.service
   ```
2. **Wait for active Teams to finish** (or pause/cancel them in Web Console):
   - Check Web Console「运行态」or `GET /api/status` until `teams` is empty.
   - Verify no `clickvibe-runner` Team subprocesses remain:
     ```bash
     pgrep -af clickvibe-runner
     ```
3. **Stop the v1.21 Server**:
   ```bash
   systemctl --user stop clickvibe-standalone-server.service
   ```
   (`clickvibe-intake` does not need to be migrated unless its binary is also updated.)

---

## Step 2: Clean Up Legacy v1.21 Runner Residue (Optional but Recommended)

Because v1.22+ no longer uses project-side `.git/*.team.lock` files or legacy v1.21 lease files:

1. **Remove stale expired lease files** from `data_dir/leases/` (safe only after confirming zero active Teams in Step 1):
   ```bash
   rm -f ~/.local/clickvibe/data/leases/*.json
   ```
2. **Remove legacy project-side `.team.lock` files** (v1.22+ never reads or creates them):
   ```bash
   # Repeat for each configured project repository
   rm -f /path/to/project/.git/*.team.lock
   ```
3. **Runner `runtime` directory:** You may keep your existing `runtime` directory (v1.22+ will automatically create `<runtime>/repos/` and sweep old claim directories after `sweep_after_seconds`), or start with a fresh `runtime` directory once all v1.21 Teams have exited.

---

## Step 3: Update Configs & Install v1.22+ Binaries on Ubuntu

1. **Install v1.22+ binaries** (`clickvibe-server`, `clickvibe-runner`, and optional `clickvibe-intake`) into `~/.local/clickvibe/bin/` (or your release directory).
2. **`server.json`:** No breaking config changes required. Keep `listen`, `data_dir`, `projects[].path`, `intake`, and `feishu` as-is.
3. **`runner.json` (Ubuntu):** Add an optional human-readable `"name"` so Web Console and notifications identify this host clearly:
   ```json
   {
     "name": "ubuntu",
     "server": "http://127.0.0.1:8787",
     "runtime": "/home/<user>/.local/clickvibe/runtime",
     "capacity": 2,
     "poll_seconds": 5,
     "models": {
       "...": "unchanged"
     }
   }
   ```
4. **Start Server first, verify health, then start Ubuntu Runner:**
   ```bash
   systemctl --user start clickvibe-standalone-server.service
   curl -fsS http://127.0.0.1:8787/healthz
   systemctl --user start clickvibe-standalone-runner.service
   ```
5. **Verify in Web Console「运行态」:**
   - Confirm `ubuntu` appears online with its configured `capacity`.
   - Run one test issue end-to-end on Ubuntu first (this verifies the unified HTTP Git, artifact, and log aggregation path over loopback before adding remote hosts).

---

## Step 4: Add a Remote Mac Runner (Optional, Over SSH Tunnel)

Once Ubuntu is running cleanly on v1.22+:

1. **Install `clickvibe-runner` (darwin/arm64 or amd64)** on your Mac and ensure `/usr/bin/sandbox-exec`, `git`, and your model CLI (`codex` / `claude` / `pi`) are installed and authenticated.
2. **Create an SSH local port forward to Ubuntu** (no public port or reverse tunnel needed):
   ```bash
   autossh -M 0 -N \
     -o ServerAliveInterval=15 \
     -o ServerAliveCountMax=3 \
     -o ExitOnForwardFailure=yes \
     -L 127.0.0.1:18787:127.0.0.1:8787 \
     <ubuntu-ssh-host>
   ```
   For automatic startup and wake-from-sleep recovery, manage both `autossh` and `clickvibe-runner` with macOS `launchd` user agents (`~/Library/LaunchAgents/`).
3. **Create Mac `runner.json`** (note: **no** project paths or GitHub credentials are needed on Mac):
   ```json
   {
     "name": "mac",
     "server": "http://127.0.0.1:18787",
     "runtime": "/Users/<user>/.local/clickvibe/runtime",
     "capacity": 2,
     "poll_seconds": 5,
     "models": {
       "lead": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
       "worker": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
       "reviewer": ["codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"],
       "max_workers": 2,
       "timeout_seconds": 1800
     }
   }
   ```
4. **Start Mac Runner with the same `CV_SERVER_TOKEN` as Ubuntu:**
   ```bash
   CV_SERVER_TOKEN="$CV_SERVER_TOKEN" clickvibe-runner -config ~/clickvibe/runner.json
   ```
5. **Verify in Web Console「运行态」:**
   - Both `ubuntu` and `mac` appear online with separate capacity counters and grouped active Teams.
   - Closing the Mac lid marks `mac` offline after 35s; after 90s its lease becomes Tier-2 preemptible (untouched while Ubuntu has Tier-1 work, preempted if Ubuntu runs out of Tier-1 work or is blocked by `Depends-on`). Opening the lid resumes seamlessly if uncontested, or exits cleanly if preempted.

---

## Rollback Note

If you need to revert to v1.21 during cutover:
1. Stop all v1.22+ Runners (Mac and Ubuntu) and wait for active Teams to exit.
2. Stop the v1.22+ Server.
3. Clear `data_dir/leases/*.json` (v1.22+ lease files may contain fields not expected by v1.21).
4. Start the v1.21 Server and v1.21 Ubuntu Runner. Project Git repos, issues, decisions, and archived logs remain intact.
