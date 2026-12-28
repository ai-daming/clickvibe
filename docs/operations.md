# ClickVibe Operations Guide

[中文版](operations.zh-CN.md) · [Standalone Setup](../apps/README.md) · [Architecture](design/standalone.md) · [Release GC](release-gc.md)

Field-tested operational practices and troubleshooting notes for running ClickVibe Standalone (`clickvibe-server`, `clickvibe-runner`, and optional `clickvibe-intake`) on Linux (Ubuntu) and macOS hosts.

---

## 1. Ubuntu AppArmor & Nested `bubblewrap` (`bwrap`) Sandboxing

### When this matters

On Ubuntu 24.04+, `clickvibe-runner` uses `/usr/bin/bwrap` to isolate each Team member's filesystem writes (`--ro-bind / /` plus writable workspace, `TMPDIR`, and artifact directory).

- **Ordinary hosted repositories** (web apps, APIs, libraries whose tests do not invoke `bwrap`) work out of the box under Ubuntu's default AppArmor policy. **No host change is required.**
- **Repositories whose own tests invoke nested `bwrap`** (such as ClickVibe's own `internal/team` and `integration` suites, or other sandboxed tooling) fail inside a Worker/Reviewer sandbox with:
  ```text
  bwrap: No permissions to create a new namespace, likely because the kernel does not allow non-privileged user namespaces.
  ```
  and kernel `dmesg` logs:
  ```text
  apparmor="DENIED" profile="unpriv_bwrap" capname="sys_admin"
  ```

### Root cause

Ubuntu ships `kernel.apparmor_restrict_unprivileged_userns = 1` together with `/etc/apparmor.d/bwrap-userns-restrict`:

1. The outer `bwrap` launched by `clickvibe-runner` matches `profile bwrap /usr/bin/bwrap` (which allows `userns` and `capability`), so the outer sandbox starts normally.
2. When `bwrap` executes the child process, the rule `allow pix /** -> &bwrap//&unpriv_bwrap` stacks the `unpriv_bwrap` profile onto the child.
3. `unpriv_bwrap` contains `audit deny capability,`. Because AppArmor `deny` rules always override `allow` rules, adding `allow capability` in `/etc/apparmor.d/local/unpriv_bwrap` **does not work**, and any nested `bwrap` call is denied `CAP_SYS_ADMIN` even inside its own user namespace.

### Recommended fix (production / customer hosts)

Keep `kernel.apparmor_restrict_unprivileged_userns = 1` enabled globally, disable `bwrap-userns-restrict`, and add a minimal `/etc/apparmor.d/bwrap` profile that grants `userns` only to `/usr/bin/bwrap` without stacking `unpriv_bwrap`:

```bash
sudo sh -c 'mkdir -p /etc/apparmor.d/disable \
  && ln -sf /etc/apparmor.d/bwrap-userns-restrict /etc/apparmor.d/disable/ \
  && apparmor_parser -R /etc/apparmor.d/bwrap-userns-restrict \
  && printf "abi <abi/4.0>,\ninclude <tunables/global>\n\nprofile bwrap /usr/bin/bwrap flags=(unconfined) {\n  userns,\n}\n" > /etc/apparmor.d/bwrap \
  && apparmor_parser -r /etc/apparmor.d/bwrap'
```

Verify nested two-layer `bwrap`:

```bash
bwrap --ro-bind / / --dev /dev --proc /proc --unshare-user --unshare-pid -- \
  bwrap --ro-bind / / --dev /dev --proc /proc --unshare-user --unshare-pid -- true \
  && echo "NESTED_BWRAP_OK"
```

**Why this is preferred for customer environments:**
- Preserves Ubuntu's global `userns` hardening for all other unprivileged binaries.
- Nested `bwrap` remains constrained by the outer sandbox's read-only mounts and unprivileged UID.
- Survives `apt upgrade apparmor` because the disable symlink and `/etc/apparmor.d/bwrap` live in separate paths.
- Easy rollback: remove `/etc/apparmor.d/disable/bwrap-userns-restrict` and `/etc/apparmor.d/bwrap`, then run `sudo apparmor_parser -r /etc/apparmor.d/bwrap-userns-restrict`.

### Alternative (personal dev machines only)

On a dedicated single-user dev box where you prefer to disable Ubuntu's global userns restriction entirely:

```bash
echo 'kernel.apparmor_restrict_unprivileged_userns = 0' | sudo tee /etc/sysctl.d/99-userns.conf
sudo sysctl --system
sudo mkdir -p /etc/apparmor.d/disable
sudo ln -sf /etc/apparmor.d/bwrap-userns-restrict /etc/apparmor.d/disable/
sudo apparmor_parser -R /etc/apparmor.d/bwrap-userns-restrict
```

> Note: Setting the sysctl alone is **not** sufficient while `bwrap-userns-restrict` remains loaded, because `unpriv_bwrap` still enforces `audit deny capability,`.

---

## 2. Go Toolchain Upgrades & Read-Only Sandbox `sumdb`

### Symptom

If a hosted repository's `go.mod` requires a newer Go version than `/usr/bin/go` on the host, running `go test` inside a Worker/Reviewer sandbox triggers `GOTOOLCHAIN=auto`. Because the host's module/sumdb cache (e.g., `~/go/pkg/sumdb`) is mounted read-only inside `bwrap`, automatic toolchain download stalls or fails.

### Fix: install latest Go in user-local `PATH`

Follow the same convention as Node (`~/.local/opt/node`) and install the latest official Go release into `~/.local/opt/go-<version>`, symlinked into `~/.local/bin` (which sits ahead of `/usr/bin` in `~/.local/clickvibe/etc/common.env`):

```bash
# Replace VERSION and SHA256 with the latest linux-amd64 release from https://go.dev/dl/
VERSION="1.27.5"
SHA256="<official-sha256>"

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
curl -fSL -o "$TMP/go${VERSION}.linux-amd64.tar.gz" "https://go.dev/dl/go${VERSION}.linux-amd64.tar.gz"
echo "${SHA256}  $TMP/go${VERSION}.linux-amd64.tar.gz" | sha256sum -c -
mkdir -p "$TMP/extract"
tar -C "$TMP/extract" -xzf "$TMP/go${VERSION}.linux-amd64.tar.gz"
rm -rf "$HOME/.local/opt/go-${VERSION}"
mv "$TMP/extract/go" "$HOME/.local/opt/go-${VERSION}"
ln -sfn "go-${VERSION}" "$HOME/.local/opt/go"
ln -sfn "$HOME/.local/opt/go/bin/go" "$HOME/.local/bin/go"
ln -sfn "$HOME/.local/opt/go/bin/gofmt" "$HOME/.local/bin/gofmt"
```

Because `~/.local/bin` is already in Runner's `PATH` and mounted read-only via `--ro-bind / /`, newly spawned Workers and Reviewers pick up the new Go version immediately **without restarting `clickvibe-standalone-runner.service`**. When local Go is `>=` the version in `go.mod`, `GOTOOLCHAIN=auto` never touches `sumdb`.

---

## 3. Sandbox Filesystem, `TMPDIR`, & Shared Go Build Cache

- **`/tmp` is read-only inside sandboxes**: Temporary scripts, worktrees, and build artifacts created during a task must go under `$TMPDIR` (or `CV_ARTIFACT_DIR` for deliverables).
- **Long managed `TMPDIR` paths**: Managed `TMPDIR` paths can exceed 100 bytes; tests should never bind Unix domain sockets directly under `t.TempDir()` (Linux `sun_path` limit is 108 bytes).
- **Shared Go build cache**: Runner shares `~/.local/clickvibe/cache/go-build/` across Teams and checks (configurable via `go_build_cache`), guarded by a shared lease so GC never evicts entries while any Team is running. Default retention is 14 days / 10 GiB (`go_build_cache_retain_days`, `go_build_cache_max_mb`).
- **Codex sandbox flags**: Use `--sandbox runner` only in `runner.json` (where ClickVibe Runner owns write isolation). Do not pass `--sandbox runner` to standalone Codex CLI or Intake, and remove legacy `read-only` / `workspace-write` flags if nested sandboxing is unsupported.

---

## 4. Zero-Disruption Upgrades & systemd Configuration

Standard Ubuntu installation root: `~/.local/clickvibe/` with user units `clickvibe-standalone-{server,runner,intake}.service`.

- **Runner (`KillMode=process`)**: Stopping or upgrading `clickvibe-standalone-runner.service` sends `SIGTERM` only to the runner main process. Active Team child processes continue executing, renewing leases, and delivering work. New Runner instances detect existing team locks and account for occupied capacity automatically.
- **Server (`KillMode=mixed`, `TimeoutStopSec=32min`)**: Gives in-flight Git operations, checks, and deliveries time to finish cleanly. Active Teams wait and reconnect across the brief restart.
- **Preserve proxy config on migration**: Keep `etc/clickvibe-proxy.yaml` and `state/proxy/` intact; never overwrite the whole directory.
- **Release garbage collection**: After verifying a deployment and releasing `switch.lock`, run `python3 scripts/release-gc.py gc --verify-stage ...` (see [release-gc.md](release-gc.md)) to reclaim unreferenced release artifacts.

---

## 5. Credential Isolation & Process Hygiene

- `CV_SERVER_TOKEN` (Server + Runner), `CV_INTAKE_TOKEN` (Server + Intake), and `CV_ADMIN_PASSWORD` (Server only) **must be three distinct random values**. Server refuses to start if any two collide.
- **Web Console login (`console_login`)** is off by default: the console is open to whoever can reach the Server. An open-console visitor keeps an ordinary browser-session identity under the existing proposer and approval rules; only a caller sending exactly the configured Basic credentials acts with the console operator's authority, and unverified Authorization headers are stripped before any desk call in both modes. Enabling it requires an explicit `admin` username plus `CV_ADMIN_PASSWORD` (which must differ from `CV_SERVER_TOKEN`); console sessions are signed, HttpOnly, same-site, and expire after 12 hours, and console auth failures never send a Basic challenge.
- When launching services from an interactive shell, `unset` all three variables first so unrelated child processes never inherit the wrong secret.
- Run `clickvibe-intake` under an OS account that has **no** on-disk Git/SSH credentials (`~/.ssh`, `~/.git-credentials`); environment-variable filtering cannot isolate credentials stored on disk under the same UID.
- Never place secrets, tokens, or private paths inside `skills` files configured in `runner.json` — their contents are injected into model inputs and archived in execution logs.

---

## 6. Reverse Proxy, Health Checks, Logs, & Storage Alerts

- **SSE reverse proxy**: Web Console subscribes to `GET /api/events/stream?project=...&issue=...`. Configure your reverse proxy to support SSE and **disable response buffering** on this path; otherwise the UI falls back to polling.
- **Health checks**: `GET /healthz` on Server and Intake requires no authentication and returns HTTP `200` with `ok` (liveness only; does not probe models or external Git hosts).
- **Log correlation & rotation**:
  - All three binaries emit structured JSON logs to `stderr`. Correlate Server requests via `req_id` (matches `X-Request-ID`) and Team/Intake sessions via `session`.
  - Per-team logs live in `runtime/*/team.log`, auto-rotating at 50 MiB into up to 7 compressed archives (`team.log.1.gz`..`team.log.7.gz`). **Do not share full `runtime/<claim>/...` paths externally** — the directory name contains the claim secret.
- **Storage monitoring (`GET /api/storage`)**: Alerts trigger (read-only, non-blocking) when total usage exceeds 30 GiB, Go build cache exceeds 10 GiB, a single workspace exceeds 5 GiB, stale residue exceeds 2 hours, automatic GC fails 3 consecutive times, or disk space / inode usage exceeds 80%.

---

## 7. Incident Triage & Recovery Rules

- **Automatic backoff vs. immediate pause**: Transient external errors (HTTP 429/5xx, model rate limits) enter persisted exponential backoff (30s doubling up to 16m, max 6 retries / 1h per delivery chain) and release Runner capacity. Pending GitHub checks have a separate polling budget (30 retries with delays capped at 2 minutes). Cancelled or timed-out checks pause delivery for recovery. Deterministic errors (auth, permission, invalid config, billing) surface immediately.
- **Unknown external write outcomes**: Never blindly replay an external write (PR publish, review, merge, close) when the response is lost. ClickVibe persists the pending receipt and reconciles via read-only queries first; operators doing manual intervention should follow the same rule.
- **Distinguishing environment failures from regressions**: When verifying a candidate without CI on a constrained host, create a clean baseline `git worktree` under `$TMPDIR`, run the failing package on both baseline and candidate, strip durations (`sed 's/ ([0-9.]*s)//'`), and diff the `--- FAIL:` sets. Matching failure sets reliably attribute failures to the host environment rather than relying on flaky failure counts.

## 8. Run a Remote Mac Runner through an SSH Tunnel

On the Mac, forward a loopback port to the Ubuntu Server. Replace `ubuntu-ssh-host` with an SSH host alias.

```sh
autossh -M 0 -N -o BatchMode=yes -o ServerAliveInterval=15 \
  -o ServerAliveCountMax=3 -o ExitOnForwardFailure=yes \
  -L 127.0.0.1:18787:127.0.0.1:8787 ubuntu-ssh-host
```

Run `autossh` in the foreground under a `launchd` user agent with `KeepAlive` and absolute executable paths. Configure the Mac Runner's `server` as `http://127.0.0.1:18787`, give it a local `runtime` and a recognizable `name`, and supply the shared `CV_SERVER_TOKEN` to the Runner process. Use a separate LaunchAgent for the Runner if it should start at login. See the [cutover guide](migration-remote-runners.md) for the full configuration.

If the Mac goes offline, check `curl -fsS http://127.0.0.1:18787/healthz` from the Mac first. Then use the Console or authenticated `GET /api/status` to find its Runner ID. Query `GET /api/diagnostics?runner_id=<id>` with Console credentials for recent Runner failures. For a particular Team, query `GET /api/logs?project=<project>&issue=<issue>&kind=team_diagnostic`. A diagnostic buffered during a disconnect becomes visible after a successful upload.
