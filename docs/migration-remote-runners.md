# ClickVibe v1.22+ Migration Guide for Unified Remote Runners

[中文版](migration-remote-runners.zh-CN.md) · [Remote Runner Design](design/remote-runners.md) · [Standalone Setup](../apps/README.md) · [Operations Guide](operations.md)

v1.22 changes the execution protocol. Upgrade Server and **all** Runners together after draining the old Teams. Colocated and remote Runners use the same HTTP protocol. The Server retains its project checkouts, Git credentials, `data_dir`, issue and review history, and conversation bindings. Keep the existing Server, Runner, and Intake credentials with their respective services.

## 1. Drain v1.21 and back up the installation

For the standard Ubuntu user service, confirm `KillMode=process` on the Runner unit, then stop the polling process while keeping Server online:

```sh
systemctl --user show -p KillMode clickvibe-standalone-runner.service
systemctl --user stop clickvibe-standalone-runner.service
```

Let active Teams deliver, or pause or cancel their work through the Console. Check the authenticated `GET /api/status` for an empty `teams` list and inspect `pgrep -af clickvibe-runner` on each old Runner host to confirm the Team processes have exited. An empty list alone can also mean a lease expired.

```sh
systemctl --user stop clickvibe-standalone-server.service
```

Back up the old binaries and configuration, the Server's configured `data_dir`, and its project repositories, including `refs/clickvibe/decisions/*`. If replacing Intake's binary, stop its unit after outstanding discussion requests finish.

## 2. Clear legacy execution state if needed

After confirming all old Teams have exited and while Server is stopped, inspect `leases/` under the **configured `data_dir`**. Move any remaining v1.21 lease JSON files into the backup outside `leases/` so an old execution claim cannot be used on restart. Old project-side `.git/*.team.lock` files may be removed once the old processes have exited.

Keep the existing Runner `runtime` or use a fresh absolute path. The first v1.22 claim creates a bare cache at `<runtime>/repos/<sha256>.git`, keyed by the SHA-256 of the project name. The Runner can rebuild the cache. It reclaims abandoned claim directories after the configured `sweep_after_seconds` grace period once any pending archive work is handled.

## 3. Start v1.22+ on Ubuntu

1. Install the new Server and Runner binaries at the paths used by their service units. Keep Server's `listen`, `data_dir`, and `projects[].path` pointing to the existing installation, along with any configured `intake` and `feishu` settings.
2. In Ubuntu's existing `runner.json`, retain the `models` configuration and absolute local `runtime`. Set `server` to `http://127.0.0.1:8787` if that is the Server's loopback listener. Add an optional `"name": "ubuntu"` for the Console. The examples use the standard service names. Adapt the ports and paths to the actual installation.
3. If Intake was stopped, start it before Server. Start Server, wait for its health probe to return `ok`, then start the Runner.

```sh
systemctl --user start clickvibe-standalone-server.service
curl -fsS http://127.0.0.1:8787/healthz
systemctl --user start clickvibe-standalone-runner.service
```

In the Console, check the Ubuntu Runner's name, online status and capacity. Deliver a test issue over loopback. Confirm the candidate and issue reach the configured delivery state and its logs and artifacts are readable from the Console.

## 4. Add a remote Mac over SSH

Install the matching macOS architecture of `clickvibe-runner`. Verify Git, `/usr/bin/sandbox-exec`, and the configured model CLIs on the Mac. Project checks must run on whichever host claims the work. GitHub delivery credentials stay on the Server.

Run the [SSH tunnel through autossh and launchd](operations.md#8-run-a-remote-mac-runner-through-an-ssh-tunnel). From the Mac, verify `curl -fsS http://127.0.0.1:18787/healthz` before starting the Runner. The following example configures Codex for all three roles. Replace the runtime path and use the commands installed on the Mac.

```json
{
  "name": "mac",
  "server": "http://127.0.0.1:18787",
  "runtime": "/Users/your-account/.local/clickvibe/runtime",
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

With the shared execution token loaded into `CV_SERVER_TOKEN`, start the Runner:

```sh
CV_SERVER_TOKEN="$CV_SERVER_TOKEN" clickvibe-runner -config "$HOME/.local/clickvibe/etc/runner.json"
```

Verify the cutover with the two running nodes:

- In the Console or authenticated `GET /api/status`, confirm both Runner IDs, distinct names and capacity. Check that each active Team is attributed to the Runner executing it.
- Deliver one test issue from the Mac. Confirm the Server records its final delivery and that the Console can read its logs, review history and any archived artifacts. Use `GET /api/diagnostics?runner_id=<id>` for recent Runner faults and filter issue logs by `kind=team_diagnostic` for Team exit diagnostics.
- With a Mac Team active, suspend the Mac. The Runner is shown offline 35 seconds after its last heartbeat. The claim is eligible for takeover 90 seconds after the last successful renewal. If no other Runner has claimed the issue and it remains eligible, wake the Mac and confirm the original Team renews and delivers. For a takeover test, leave another Runner idle after the deadline. It should claim fresh eligible work first, then the expired issue when no eligible fresh work remains, including when the rest depends on that issue. On wake, verify the revoked Team cannot change the replacement delivery.

## Rollback

Stop all v1.22+ Runner polling processes and let their Teams exit while the v1.22+ Server is still running. Stop Server and back up current data. Move any remaining v1.22+ lease JSON files out of `data_dir/leases/`. Restore the v1.21 binaries and service configuration, then start the v1.21 Server and its colocated Runner. Keep the current project repositories and archive data so completed work from the cutover is retained.
