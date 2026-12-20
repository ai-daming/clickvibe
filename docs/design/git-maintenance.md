# Weekly Git Maintenance (#597)

The Server is the single writer of every project repository it hosts, so it is
the only component allowed to tidy Git state. One maintenance goroutine runs on
the Server process context (`go s.MaintainGit(ctx)` in
`apps/cmd/clickvibe-server/main.go`) and never blocks claims, deliveries or the
console: a failing round is counted and reported, never fatal.

## Schedule and report

- Cadence: one round per managed project set every 7 days.
- The only schedule state is the last report itself,
  `data_dir/storage/git.json`, written atomically by the single writer as one
  top-level JSON object keyed by project name. A restarted Server reads it and
  waits out the remainder of the week: a restart never re-runs a recent round
  and never double-frees. Both the scheduler and the round read that state
  through one shared mechanism only: a bounded (1 MiB), non-blocking,
  no-follow read (the same `O_NOFOLLOW|O_NONBLOCK` single-descriptor reader
  as registration metadata). The `storage` directory itself is checked with
  `Lstat` before any read or write; a symlinked storage directory — or a
  symlinked, special (FIFO), oversized or corrupted report file — is no
  trusted state: the round runs and the single writer replaces the file,
  never reading or writing through the link to anywhere else. The normal
  atomic write is unchanged. The reason is also scrubbed of any embedded
  CR as well as LF: it is always a single line.
- Per project value: `{at: RFC3339, freed_bytes: number|null,
  reclaimable_bytes: number|null, consecutive_failures: non-negative integer,
  reason: redacted reason categories}`.
- `freed_bytes` is a real before/after measurement (on-disk size of a removed
  worktree admin entry) or `null` when nothing measurable was freed. Reference
  removals free nothing measurable because the commits stay reachable from the
  baseline; the report never invents a zero or an estimate.
- `consecutive_failures` is carried by the report file, so the count survives
  restarts and resets only on a healthy round.
- Reasons are category strings only. They never contain a private branch name,
  a claim, an issue id, a git error text or a filesystem path; only derived
  names of the shape `clickvibe/<24 hex>` and Git's own random worktree admin
  ids are echoed. The reason is bounded to at most 400 bytes on a single
  line: after deduplication, operation failures and critical protection
  reasons are kept first, so a flood of ordinary keep notes from many
  branches never swamps the diagnostics that matter.

## Per-project safety envelope

- Every Git operation runs under the project's own serialization lock
  (`pl/projectLock`), acquired with `TryLock`: a busy project is a reported
  skip, never a wait that blocks business.
- All work for one project runs inside a fixed budget
  (`gitProjectBudget`, 10 seconds); each external `git` call is bounded by the
  existing 20-second wrapper, and every mutation re-checks the budget. An
  exhausted budget defers the remaining work and reports it.
- Only non-destructive object work happens: `git -c gc.auto=0 maintenance run
  --task=commit-graph`. There is no `prune`, no `gc`, no reflog or unreachable
  object expiry, no remote write, and no force delete, so unreferenced objects
  and `clone --shared` dependencies stay usable and approval/queue restart
  recovery keeps working.
- Before the commit-graph write — and therefore before every later change —
  the object store layout is verified with `Lstat`: `objects` itself must be
  a real directory, and `objects/pack`, `objects/info`,
  `objects/info/commit-graphs` and the target file `objects/info/commit-graph`
  must never be a symlink (a dangling one included) or the wrong file type.
  A normally missing optional subdirectory is fine — Git recreates it — but a
  symlinked, mistyped, unreadable (non-ENOENT) or missing `objects` entry is
  untrusted: the round refuses the write and all subsequent changes, keeps
  every branch, ref and decision record intact, and reports the redacted
  "repository layout untrusted" category with a failure count.

## Delivered branch removal

A local task branch is removed only when every one of these holds:

1. A closed decision record proves a fully delivered round: `hold=closed`, the
   delivery is merged, no pending stage, no partial marker, no merge-lane slot,
   no backoff wait. Any other live record that references the branch — a spec
   branch binding, a partial marker, a lane slot, a backoff wait, a pending
   stage, or a record awaiting approval or merge (`hold=approval` on an
   unmerged PR, as the real approval flow writes it) that carries only
   `Delivery.PR.Branch` — holds the branch; a record releases its branch only
   when it fully proves a delivered round. Even a delivered record releases
   only the delivery PR's own branch: an independent `branch` field naming a
   different branch stays live.
2. The record lives under its own issue's decision ref
   (`decisionRef(x.Issue)`), and the recorded branch is exactly
   `branch(x.Issue)` — a record stored elsewhere or naming a different issue is
   forged evidence and proves nothing.
3. The record's verified base is a real commit inside the current baseline's
   history, and the branch tip is an ancestor of the current baseline tip.
4. The branch tip still equals the recorded delivered head.
5. The branch is not the baseline, not in the project's protected branches, and
   not checked out in any worktree.
6. No active lease exists for the project (with a live lease, all mutations
   defer and the round reports instead).

The removal itself is a compare-and-swap:
`git update-ref --no-deref -d <ref> <expected-tip>`. A branch that moved in
between survives; a refused update is reported as a category. Protected and
user branches are never touched, and their private names never reach the
report.

## Stale Team worktree registrations

Real Teams integrate in scratch worktrees of the shape
`<runtime>/<48-hex claim>/integrate-<6 hex>` (detached HEAD). A registration is
removed only when:

1. The registration's gitdir names exactly that layout, absolute, clean, no
   traversal segments; any other path shape (user worktrees, anything outside
   the layout) is unrecognized and kept.
2. The working directory is already gone (`ENOENT`); a live working directory
   is never removed.
3. The recorded HEAD is a detached 40-hex commit already merged into the
   current baseline tip.
4. The registration is unlocked: the `locked` marker is checked with
   `Lstat`, so any state that is not provably absent — a real marker, a
   symlinked marker, an unreadable path — counts as a live lock. The same
   rule covers a pending Git operation inside the registration: an
   `index.lock` or `HEAD.lock` — a real file or a symlink — keeps the
   registration and is reported by name.
5. A trusted origin record (`data_dir/origins/hash(claim)`) binds the claim to
   this project, and the origin issue's decision record proves a fully
   delivered round — the two-sided ownership check.
6. No active lease exists.

Removal goes through `git worktree remove -- <abs>` for that one path: Git
re-validates and refuses anything uncertain. There is no blanket
`git worktree prune` and no direct deletion of `.git/worktrees/*`.

A per-worktree reflog is undelivered unless every line carries two valid
40-hex SHAs (old, new): only a truly empty line carries nothing — a
whitespace-only line is a damaged line, not an empty one — so a line with
insufficient fields, a truncated SHA or a malformed SHA is a damaged reflog
and keeps the registration. The all-zero initial placeholder is allowed; any
non-zero SHA must sit inside the protected baseline's history.

Every registration metadata file (`gitdir`, `HEAD`, `commondir`, origin
record, reflog) is read through `readRegFile`, which opens with
`O_NOFOLLOW|O_NONBLOCK` via a single `os.OpenFile` descriptor owned by one
`*os.File` (one Close — never a raw `syscall` fd re-wrapped by `os.NewFile`,
which double-closes reused descriptors and corrupts concurrent Git
subprocess pipes), rejects non-regular files, and caps the read at 4 KiB.
An unreadable, symlinked, special (e.g. FIFO) or oversized metadata file is
never treated as empty or absent: the registration is kept and reported.

## Failure contract

Lock contention, unreadable records, a moved tip, a merged-less HEAD, a
missing or foreign origin, an unknown claim, a locked registration, a Git
refusal or an exhausted budget all keep the state untouched and surface as a
reason category with `consecutive_failures` incremented. The report is still
written; Git metadata failures cannot block the main loop or deliveries.

## Scope

No UI, Runner, storage API or statistics changes belong to this component:
views only read `git.json` and filter to projects they may show. This file
and `apps/internal/server/git_maintenance*.go` plus the one-line lifecycle
entry in `apps/cmd/clickvibe-server/main.go` are the complete footprint.
