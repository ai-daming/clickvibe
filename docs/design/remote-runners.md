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

1. **One protocol for all Runners (no local/remote dual-track).** Remove `Job.Project.Path`, `Job.ArtifactDir`, and project-side `.git/*.team.lock`. Colocated Ubuntu Runners use the same HTTP path over loopback as remote Mac Runners over SSH port forwarding or VPN.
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

- **Connection direction:** Strictly Runner → Server. For a remote Mac reachable only over SSH, run the [SSH local port forward under launchd](../operations.md#8-run-a-remote-mac-runner-through-an-ssh-tunnel) and point `runner.json` `"server"` to `http://127.0.0.1:18787`.
- **No central push scheduler:** Runners poll `POST /api/v1/exec/claim`, `claim/work`, or `claim/queue` according to available Team and queue-verification slots. Adding a 3rd or Nth Runner requires zero Server reconfiguration.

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

When a sleeping Mac wakes up (minutes or hours later), its frozen Team calls `/api/v1/exec/tick` with its original `claim`. Under the issue lock, the Server checks the following conditions.
1. No other active lease holds the issue;
2. The `claim`'s `lease` still exists (meaning it was never preempted by a newer claim, even if that newer claim later finished or failed);
3. The issue was not paused, cancelled, or closed;
4. The issue and delivery policy remain eligible under the current project rules.

- **All four hold:** Server renews `l.Until = now + ttl` and persists the lease. The Mac Team resumes seamlessly with its existing workspace, commits, and context intact (and naturally picks up any new comments or target-branch movement on its next turn/sync).
- **Any check fails:** The Server returns HTTP 409, which the Runner treats as `ErrRevoked` for a revoked claim. The Mac Team exits immediately without writing comments, commits, or PR updates, and its local claim directory is swept after the grace period.

### Local Team timers

The watchdog and execution budgets use the local monotonic clock, which stops during suspend on macOS and Linux. A Team with its execution state intact can renew on wake. If the host keeps running through an extended network outage, the Team remains subject to its heartbeat and execution deadlines.

---

## 4. Unified Git Transport & Local Runner Bare Cache

`Job.Project.Path` is removed from the execution `Job` contract.

### Runner-side bare mirror cache

- Each Runner maintains an automatic, disposable bare mirror per project under its runtime root: `<runtime>/repos/<sha256>.git`.
- The filename uses the hex SHA-256 digest of the project name. The cache is initialized on the first claim, reused across claims, and rebuilt if removed. Each claim uses its own `<runtime>/<claim>/repo.git`.
- Runner storage reports include the bare cache.
- Team operations (`git clone --shared`, Worker/Reviewer isolated worktrees, Lead `integrate`, `git diff`, and `queueverify` synthesis) use the claim-local repository. A later baseline sync can fetch more objects from the Server.

### Server → Runner: Read-only Git Smart HTTP

- The Server provides read-only Git Smart HTTP through `GET /api/v1/exec/git/info/refs?service=git-upload-pack` and `POST /api/v1/exec/git/git-upload-pack`. It selects the repository from the active claim and runs `git upload-pack --stateless-rpc`.
- On claim start (and during mid-run `sync` when the target branch advances), the Runner performs an incremental `git fetch` of the required `base` and `head` commits into `<runtime>/repos/<sha256>.git`.
- Works identically for GitHub projects and local GitSocial projects; remote Runners need no GitHub credentials or `gh` CLI.

### Runner → Server: Incremental `git bundle` upload

- On candidate submission (normal Team delivery or `queueverify` synthesis), the Runner generates an incremental `git bundle` for the new candidate, excluding the baseline and any previously delivered head and sends it to `POST /api/v1/exec/git/bundle` as multipart `result` metadata and a `bundle` part when new objects are present. Git and artifact transfers use `CV_SERVER_TOKEN` as the Bearer token and `X-ClickVibe-Claim` as the claim header.
- The Server checks the claim and delivery under the issue lock.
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
| **Large-log originals (`originals/<digest>`)** | `PUT /api/v1/exec/artifact?kind=original&digest=…&event=…&path=…`. Download uses `GET` with `kind` and `digest` | Content-addressed and idempotent by `digest`; bounded size; replaces direct writes to `ArtifactDir`. |
| **Review objects (`object`) & shared artifacts** | Same artifact route with `kind=artifact` | Supports upload from Team and download on re-claim/rework/review; Server verifies digests on delivery. |
| **Team fallback & Runner diagnostics (`team.log` / fault summaries)** | `POST /api/v1/exec/diagnostic` with the Team claim or the `X-ClickVibe-Runner-ID` header | Allows troubleshooting remote Mac crashes/errors directly from Server without SSHing into the Runner host. |

The local spool can retry pending events, artifact uploads, and diagnostics. Git bundle delivery is a separate request. If its outcome is unclear, read the Server delivery state before retrying. Console administrators can query events through `GET /api/logs`, download originals and review objects through `GET /api/logs/artifact?project=…&issue=…&digest=…`, and inspect review bindings at `GET /api/logs/review?project=…&issue=…`. Filter by `kind=team_diagnostic` for Team diagnostics. Use `GET /api/diagnostics?runner_id=…` for the most recent 100 Runner diagnostics per ID.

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

## 7. Missing-Platform Supplemental Verification (`cv_platform_verify`)

When an issue explicitly requires acceptance evidence from a platform the current Team cannot test (e.g. #805's macOS run reviewed on Ubuntu), the Lead may invoke `cv_platform_verify` to hand **only that missing part** to another idle, authorized Runner of the same project. Ordinary review, checks, delivery, and issue ownership are untouched; nothing runs by default and there is no all-platform pass.

- **Trigger:** Lead-initiated only (`cv_platform_verify` with target GOOS, optional GOARCH, concrete acceptance commands as argv vectors, declared scope). The request is scoped to the Team's current uploaded candidate; default wait 300 s, hard ceiling 1800 s.
- **Matching & authorization:** an idle Runner polls `POST /api/v1/exec/platform-verify/claim` with its own `runtime.GOOS/GOARCH` whenever a Team slot is free. The Server hands out only a pending request whose target matches, in the same project, under a valid runner identity. The Runner hosting the original Team is excluded from its own request; another independent Runner on the same platform can serve it. No match → 204, and the request stays pending until its bounded deadline.
- **Pinned fetch & isolated execution:** a claim returns a short-lived verification lease (`X-ClickVibe-Verify`, TTL 2 min, capped by the request deadline). The Runner fetches the candidate through the existing read-only Git Smart HTTP channel; the lease-scoped Server channel accepts exactly one upload-pack conversation whose wants must name the binding's exact Head. Commands run in an isolated `<runtime>/platform-verify/<request>-<attempt>` workspace with a credential-scrubbed environment, each under its own bound (per-command cap 10 min).
- **Receipt binding:** the receipt binds request, origin claim session (`RunSession`, never the raw claim key), project, issue, candidate Head, baseline, requirement digest and progress version, the lease attempt, the executing process's real `runtime.GOOS/GOARCH`, and the entry word (`platform-verify`). Every requested command is accounted exactly once as passed, failed, or untested with a bounded, redacted cause.
- **Failure & recovery:** deadline reached without an accepted receipt → explicit `untested`, distinguishing `no-matching-runner` from `no-result` — never a false pass, never an unbounded wait. An offline Runner or interrupted receipt leaves the lease to expire; the request returns to pending until the deadline and the next attempt re-runs in a fresh workspace. Re-sending an identical receipt is idempotent (`duplicate`); late or conflicting receipts are answered `stale`/`conflict` and never overwrite the current conclusion. A changed candidate, baseline, requirement or claim marks the recorded result non-applicable (`stale_reason`) — history, not current evidence. The verification lease is not an issue claim: it renews nothing and writes no results, reviews, approvals or merges.
- **Compatibility:** an older Server answers 404; the Runner disables its poll once and the Team side degrades to an explicit "platform re-verify unavailable" with the missing item staying untested. A single-Runner ordinary task never touches these endpoints.
- **Limits:** the evidence currently returns as the tool result to the Lead; formal integration into the Reviewer handoff and evidence checks is future work. A receipt's actual platform proves only the executing host's own GOOS/GOARCH — cross-compilation and simulated multi-process runs verify the protocol and failure paths, not real heterogeneous-platform behaviour.

## 8. Multi-Runner Observability in Web Console

To make multi-Runner state immediately clear (including before closing a laptop lid):

- **Runner display name:** `runner.json` accepts an optional `"name"` field (e.g., `"ubuntu"`, `"mac"`), defaulting to `os.Hostname()`, sanitized and carried in `RunnerSnapshot` and claim/tick headers.
- **Lease-to-Runner binding:** `lease` records `runner_id` and `runner_name`; `GET /api/status` includes `runner_id` and `runner_name` on each `teamView`.
- **Web Console 「运行态」 (Runtime Status):** Groups active Teams under their host Runner, showing at a glance:
  - Total online/offline Runners and per-Runner status (`name`, `online/offline`, `active/capacity`, `version`, `last_seen`);
  - Exactly which issues/Teams are currently running on each Runner (with TTL, stage, and waiting-for-input state).
- **Notifications:** Start notifications use the Runner display name when available (e.g., `"Issue #541 claimed by Team on mac"`).

---

## 9. Timezone & Clock Skew Invariants

Runners and Server may run in different timezones (e.g., Ubuntu in UTC, Mac in UTC+8) and may experience clock skew (especially right after macOS wakes from sleep before NTP syncs):

1. **Server clock is the sole authority** for lease expiration (`l.Until`), Runner liveness (`lastSeen`), and storage report freshness.
2. **UTC everywhere on the wire and on disk:** All cross-host timestamps serialized in JSON, events, heartbeats, and SQLite indexes are normalized with `.UTC()` (RFC3339 `Z`) so string ordering and calendar-day bucketing never break across timezones.
3. **Durations computed locally with monotonic clocks:** Turn durations, idle times, and remaining budgets are computed on the originating host and reported as durations—never by subtracting timestamps across two hosts.
4. **Skew-tolerant ingestion:** Endpoints such as `/api/v1/exec/storage` judge freshness by Server receipt time rather than rejecting reports due to post-wake client clock drift.

---

## 10. Implementation History

The cutover is tracked by four issues in dependency order.

1. **#754 — Multi-Runner Identity, Lease Ownership, Priority De-escalation, Uncontested Re-acquire & Console Grouping** (`server`, `node`, `console`, UTC/clock hygiene).
2. **#755 — Remove Project `.git` Locks & Centralize Artifacts, Originals, and Diagnostics over HTTP** (removes `Job.ArtifactDir`; `Depends-on: #754`).
3. **#756 — Unified HTTP Git Transport (Smart HTTP Read + Bundle Upload) & Local Runner Bare Cache** (removes `Job.Project.Path`; `Depends-on: #755`).
4. **#757 — Multi-Runner & macOS (`sandbox-exec` / SSH tunnel) E2E Verification & Documentation Cutover** (`Depends-on: #756`).
