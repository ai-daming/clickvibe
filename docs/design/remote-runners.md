# ClickVibe Unified Remote Runner Architecture

[中文版](remote-runners.zh-CN.md) · [Standalone Architecture](standalone.md) · [Breaking Migration Guide (v1.22+)](../migration-remote-runners.md) · [Operations Guide](../operations.md)

## 1. Background & Goals

In ClickVibe Standalone v1.21 and earlier, `clickvibe-server` and `clickvibe-runner` were coupled to the same host filesystem:

- `Job.Project.Path` exposed the Server's local Git checkout directly to the Runner and Team (`git clone --shared`, direct `update-ref`, and `.git/*.team.lock`).
- `Job.ArtifactDir` exposed the Server's local artifact/original store directly to Team processes.
- Lease expiration deleted `leases/<claim>.json` unconditionally, discarding in-progress work even when no other Runner preempted the issue.
- The Web Console displayed aggregate Runners and aggregate Teams separately without attributing each Team to its host Runner or showing human-readable Runner names.

Starting from **v1.22+**, ClickVibe adopts a **single unified HTTP execution protocol** for all Runners—whether colocated on the Server host (e.g., Ubuntu over `127.0.0.1`) or intermittent remote hosts behind NAT/SSH tunnels (e.g., a Mac laptop that sleeps when the lid closes and resumes on wake).

### Goals

1. **One protocol for all Runners (no local/remote dual-track).** Remove `Job.Project.Path`, `Job.ArtifactDir`, and project-side `.git/*.team.lock`. Colocated Ubuntu Runners dogfood the exact same HTTP path over loopback as remote Mac Runners over SSH port forwarding or VPN.
2. **Pull-only connectivity.** Runners always initiate outbound HTTP connections to the Server. Remote Runners behind NAT or reachable only via SSH require no inbound access from the Server.
3. **Graceful handling of intermittent Runners (sleep/wake, multi-runner).** Support 2, 3, or N Runners sharing the same issue pool without blocking each other, while avoiding wasted work when an offline Runner's issue is not needed by others.
4. **Centralized observability and logs.** Aggregate structured execution events, large-log originals, review objects, shared artifacts, and Team/Runner failure diagnostics onto the Server, and display per-Runner capacity and per-Runner Teams clearly in Web Console.
5. **Single-writer and clock safety.** Preserve the Server as the sole writer to every project repository and sole clock authority across hosts in different timezones.

### Non-goals (Explicitly Deferred)

- **Per-Runner project whitelists / separate Runner ACLs.** All Runners continue to share `CV_SERVER_TOKEN` and the full configured project pool. Project scoping per Runner is deferred until platform-exclusive projects require it.
- **Cross-platform `checks` compatibility.** Project `checks` commands remain as configured in `server.json`; handling Linux-only vs. macOS-only check environments is recorded as future work.
- **Backward compatibility with v1.21 Runner/Server protocols.** v1.22+ is an intentional breaking cutover; old and new Runner binaries are not mixed against the same Server.

---

## 2. Topology & Network Model

```text
                       clickvibe-server (Ubuntu, 127.0.0.1:8787)
                    Single writer to project Git repos & data_dir
                         ▲                        ▲                     ▲
                         │ loopback HTTP          │ SSH local forward   │ HTTPS / VPN
                         │ (CV_SERVER_TOKEN)      │ (-L 18787:...:8787) │ (CV_SERVER_TOKEN)
                         │                        │                     │
              clickvibe-runner #1        clickvibe-runner #2    clickvibe-runner #N
               (Ubuntu, always-on)        (Mac, intermittent)     (any additional host)
              local bare git cache       local bare git cache    local bare git cache
              + runtime/<claim>          + runtime/<claim>       + runtime/<claim>
```

- **Connection direction:** Strictly Runner → Server. For a remote Mac reachable only over SSH, run a persistent SSH local port forward (e.g., `autossh -N -L 18787:127.0.0.1:8787 <ubuntu-host>` under `launchd` with `ServerAliveInterval=15`) and point `runner.json` `"server"` to `http://127.0.0.1:18787`.
- **No central push scheduler:** Runners poll `/api/v1/exec/claim` whenever they have free `capacity`. Adding a 3rd or Nth Runner requires zero Server reconfiguration.

---

## 3. Lease Lifecycle, Scheduling Priority & Uncontested Re-acquire

Rather than introducing a new "expired claim" state machine, ClickVibe reuses the existing `lease` (`leases/<claim>.json`) with one semantic refinement:

> **Lease expiration releases exclusive ownership (making the issue eligible for preemption), rather than permanently destroying the claim.**

### When a `lease` is deleted

A `lease` record is removed **only** on terminal transitions:
1. Normal delivery/completion of the round;
2. Explicit human pause, cancel, or revocation;
3. **Preemption by a new claim** (another Runner claims the issue → old `lease` is deleted and replaced by the new `lease`);
4. The issue is closed or no longer eligible under project admission rules (cleaned up during claim scans so stale leases never accumulate unboundedly).

Expired leases (`now >= l.Until`) are **not** deleted on expiry or on Server restart.

### Claim scheduling priority (two tiers)

When a Runner requests `/api/v1/exec/claim`, the Server ranks eligible issues in two tiers:
1. **Tier 1 (Primary):** Claimable issues with **no** existing expired lease (new issues or cleanly handed-back issues), ordered by creation time ascending.
2. **Tier 2 (Fallback):** Claimable issues carrying an **expired lease** (e.g., from a sleeping Mac).

Resulting multi-runner behavior:
- While the Mac is awake, its active lease prevents any other Runner from taking the issue.
- If the Mac sleeps and its 90s lease expires while Ubuntu (or a 3rd Runner) has Tier 1 work available, other Runners keep claiming Tier 1 work and leave the Mac's issue untouched.
- If Tier 1 is exhausted—including when remaining issues are blocked via `Depends-on` on the Mac's issue—the Mac's issue is the only eligible work left, so Ubuntu (or a 3rd Runner) immediately preempts it and unblocks the pipeline.

### Uncontested re-acquire on `tick`

When a sleeping Mac wakes up (minutes or hours later), its frozen Team calls `/api/v1/exec/tick` with its original `claim`. Under the project lock, the Server atomically checks four conditions:
1. No other active lease holds the issue;
2. The `claim`'s `lease` still exists (meaning it was never preempted by a newer claim, even if that newer claim later finished or failed);
3. The issue was not paused, cancelled, or closed;
4. The issue still satisfies project admission rules.

- **All four hold:** Server renews `l.Until = now + ttl` and persists the lease. The Mac Team resumes seamlessly with its existing workspace, commits, and context intact (and naturally picks up any new comments or target-branch movement on its next turn/sync).
- **Any check fails:** Server returns `ErrStale` (`409 Conflict`). The Mac Team exits immediately without writing comments, commits, or PR updates, and its local claim directory is swept after the grace period.

### Sleep-safe Team watchdogs

Team-side watchdogs (`no_progress_seconds`) and execution budgets (`max_run_seconds`) must not count host-sleep wall-clock gaps as stuck execution or budget exhaustion upon wake; interrupted in-flight model HTTP calls are handled as ordinary transient turn errors.

---

## 4. Unified Git Transport & Local Runner Bare Cache

`Job.Project.Path` is removed from the execution `Job` contract.

### Runner-side bare mirror cache

- Each Runner maintains an automatic, disposable bare mirror per project under its runtime root: `<runtime>/repos/<project>.git`.
- Initialized on first claim for a project and reused across claims; deleting it is always safe (it holds no authoritative state).
- Included in Runner storage reporting and periodic maintenance (`git gc` / cleanup).
- Team operations (`git clone --shared`, Worker/Reviewer isolated worktrees, Lead `integrate`, `git diff`, and `queueverify` synthesis) run locally against `<runtime>/repos/<project>.git` with zero network I/O during development.

### Server → Runner: Read-only Git Smart HTTP

- Server exposes a claim-authenticated read-only Git Smart HTTP endpoint (backed by `git upload-pack --stateless-rpc`) scoped strictly to the claimed project repository.
- On claim start (and during mid-run `sync` when the target branch advances), the Runner performs an incremental `git fetch` of the required `base` and `head` commits into `<runtime>/repos/<project>.git`.
- Works identically for GitHub projects and local GitSocial projects; remote Runners need no GitHub credentials or `gh` CLI.

### Runner → Server: Incremental `git bundle` upload

- On candidate submission (normal Team delivery or `queueverify` synthesized commit), the Runner generates an incremental `git bundle` covering `base..cand` (or `head..cand`) and uploads it over HTTP authenticated with `CV_SERVER_TOKEN` and `X-ClickVibe-Claim`.
- Server verifies under the project lock:
  1. The `claim` lease is currently valid;
  2. The bundle unpacks cleanly into an isolated staging/object import without touching any project ref directly;
  3. Parent commits, baseline, and tree-diff invariants hold (including the raw-tree equivalence proof for `queueverify`);
  4. Only after verification passes does the **Server** (single writer) execute `update-ref` on the project branch and proceed with PR publication, review checks, approval, and merge.

---

## 5. Centralized Artifacts, Originals & Diagnostics

`Job.ArtifactDir` and project-side `<project>/.git/*.team.lock` are removed.

### Locking

- Runner process locks (`runner.lock`, `<hash>.team` slot locks, `spool.lock`) live strictly inside the Runner's own `runtime` directory.
- Cross-Runner mutual exclusion for an issue is enforced solely by the Server's lease.

### Artifact & Log Aggregation over HTTP

All Runner/Team data required for Web Console observation, review verification, audit export, and troubleshooting is centralized on the Server:

| Category | Transport | Notes |
|---|---|---|
| **Team structured events** (model I/O, messages, assignments, reviews) | Existing `POST /api/v1/exec/event` | Already HTTP-based, deduplicated, archived, and indexed in SQLite on Server. |
| **Large-log originals (`originals/<digest>`)** | New claim-authenticated HTTP upload/download | Content-addressed and idempotent by `digest`; bounded size; replaces direct writes to `ArtifactDir`. |
| **Review objects (`object`) & shared artifacts** | Same claim-authenticated HTTP artifact store | Supports upload from Team and download on re-claim/rework/review; Server verifies digests on delivery. |
| **Team fallback & Runner diagnostics (`team.log` / fault summaries)** | New HTTP diagnostic upload on Team exit/failure and Runner fault episodes | Allows troubleshooting remote Mac crashes/errors directly from Server without SSHing into the Runner host. |

Pending uploads survive transient disconnects (such as Mac sleep/wake) via the existing claim-local spool and are drained once connectivity returns.

---

## 6. Merge Queue Mechanical Re-verification (`queueverify`)

Merge queue ordering, policy verification, and ref/PR updates remain **strictly centralized on the Server**.

- When the queue head merges and advances the target branch, Server emits a model-free `QueueVerify` job into `/api/v1/exec/claim`.
- **Any idle Runner** (Ubuntu, Mac, or a 3rd Runner) may claim it:
  1. Incrementally fetches the new `base` and reviewed `candidate` from Server Smart HTTP into its local bare cache;
  2. Synthesizes the merge commit locally and runs project `checks`;
  3. Uploads the incremental `git bundle` and check evidence back to Server;
  4. Server verifies the raw-tree proof and advances the branch / completes the merge.

---

## 7. Multi-Runner Observability in Web Console

To make multi-Runner state immediately clear (including before closing a laptop lid):

- **Runner display name:** `runner.json` accepts an optional `"name"` field (e.g., `"ubuntu"`, `"mac"`), defaulting to `os.Hostname()`, sanitized and carried in `RunnerSnapshot` and claim/tick headers.
- **Lease-to-Runner binding:** `lease` records `runner_id` and `runner_name`; `GET /api/status` includes `runner_id` and `runner_name` on each `teamView`.
- **Web Console 「运行态」 (Runtime Status):** Groups active Teams under their host Runner, showing at a glance:
  - Total online/offline Runners and per-Runner status (`name`, `online/offline`, `active/capacity`, `version`, `last_seen`);
  - Exactly which issues/Teams are currently running on each Runner (with TTL, stage, and waiting-for-input state).
- **Notifications:** Start notifications use the Runner display name when available (e.g., `"Issue #541 claimed by Team on mac"`).

---

## 8. Timezone & Clock Skew Invariants

Runners and Server may run in different timezones (e.g., Ubuntu in UTC, Mac in UTC+8) and may experience clock skew (especially right after macOS wakes from sleep before NTP syncs):

1. **Server clock is the sole authority** for lease expiration (`l.Until`), Runner liveness (`lastSeen`), and storage report freshness.
2. **UTC everywhere on the wire and on disk:** All cross-host timestamps serialized in JSON, events, heartbeats, and SQLite indexes are normalized with `.UTC()` (RFC3339 `Z`) so string ordering and calendar-day bucketing never break across timezones.
3. **Durations computed locally with monotonic clocks:** Turn durations, idle times, and remaining budgets are computed on the originating host and reported as durations—never by subtracting timestamps across two hosts.
4. **Skew-tolerant ingestion:** Endpoints such as `/api/v1/exec/storage` judge freshness by Server receipt time rather than rejecting reports due to post-wake client clock drift.

---

## 9. Planned Delivery Breakdown

Implementation is split into four sequential, independently mergeable Issues (chained with `Depends-on: #N`):

1. **#754 — Multi-Runner Identity, Lease Ownership, Priority De-escalation, Uncontested Re-acquire & Console Grouping** (`server`, `node`, `console`, UTC/clock hygiene).
2. **#755 — Remove Project `.git` Locks & Centralize Artifacts, Originals, and Diagnostics over HTTP** (removes `Job.ArtifactDir`; `Depends-on: #754`).
3. **#756 — Unified HTTP Git Transport (Smart HTTP Read + Bundle Upload) & Local Runner Bare Cache** (removes `Job.Project.Path`; `Depends-on: #755`).
4. **#757 — Multi-Runner & macOS (`sandbox-exec` / SSH tunnel) E2E Verification & Documentation Cutover** (`Depends-on: #756`).
