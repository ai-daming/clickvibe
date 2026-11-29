#!/usr/bin/env python3
"""Offline migration verification sample for daemon takeover (Issue #186).

Runs entirely against copied temporary state (no production writes) and
exercises the real pipeline primitives with no Node.js / DSH / network
dependency (status runs with a scrubbed PATH):

  Phase A (old source):   seed a temp SQLite state with two bound tasks and a
                          Spec claim held by `old-worker`; both task tables and
                          the outbox/event schema needed by `--status` exist.
  Phase B (parent):       produce a consistent snapshot of the quiesced
                          database via sqlite3 `.backup()` (no live WAL copying).
  Phase C (new source):   on the snapshot: the held claim occupies its worker
                          slot and is not re-claimed (no duplicate claim); the
                          next queued task is claimed in durable order; the
                          real `recover_spec` primitive moves the stale claim
                          to the reconcile state and the operator `release_spec`
                          path restores it; the service lock admits exactly one
                          owner per database path (and does NOT exclude another
                          database path); `python -m pipeline --status` reads
                          the snapshot via the real CLI.
  Phase D (old source):   rollback readback — the old source reopens the state
                          written by the new source and sees a consistent state.

Usage:
    python3 scripts/migration-smoke.py [--old-source /path/to/issue-pipeline]

`--old-source` points at a legacy issue-pipeline checkout (baseline
c656f0d7e8d920c182d8d600695a8465cf700552); without it, this daemon/ tree is
used for both phases, which still proves snapshot takeover. Exit code 0 means
every check passed. Real Linux/systemd start-stop validation is external
acceptance and is not claimed here.
"""
import argparse
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]

# Seed with both stores so the shared database carries the full schema that
# `pipeline.status.snapshot` reads (tasks/spec_claims/jobs/messages plus
# events/outbox/reactions), mirroring real single-database operation.
SEED = r'''
import json, sys
sys.path.insert(0, sys.argv[1])
from pipeline.core import Store as TaskStore
from pipeline.store import Store as OutboxStore
db = sys.argv[2]
tasks = TaskStore(db)
outbox = OutboxStore(db)
ids = []
for n in range(2):
    request = {"channel": "feishu", "bot": "b", "tenant": "t", "chat": "g",
               "message": f"m{n}", "sender": "u", "project": "p",
               "text": "需求", "issue": f"a/r#{n+1}"}
    task, _ = tasks.begin(request)
    tasks.bind(task["id"], f"root{n}", f"thread{n}")
    ids.append(task["id"])
claim = tasks.claim_spec("old-worker", 2)
assert claim["id"] == ids[0], claim
print(json.dumps({"claimed": claim["id"], "queued": ids[1]}))
'''

TAKEOVER = r'''
import json, subprocess, sys
sys.path.insert(0, sys.argv[1])
from pipeline.core import Store as TaskStore, Pipeline
from pipeline.spec_recovery import recover_spec
from pipeline.service_lock import service_lock

db, held, queued = sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
tasks = TaskStore(db)
assert tasks.task(held) and tasks.task(queued), "snapshot tasks not visible"

# The old-worker claim (state=running, holds_slot=1) occupies one worker slot:
# with cap=1 nothing else may claim, and the held task is never re-claimed.
assert tasks.claim_spec("new-worker", 1) is None, "held slot was stolen"
claim = tasks.claim_spec("new-worker", 2)
assert claim["id"] == queued, f"durable queue order broken: {claim['id']} != {queued}"

# Stale/resume semantics via the real recovery primitive: a dead process and
# no usable event file put the old claim into reconcile (operator decision),
# and the explicit operator release path restores the task to the queue pool.
old = tasks.task(held)
with tasks.connection() as conn:
    spec = dict(conn.execute("SELECT * FROM spec_claims WHERE task_id=?", (held,)).fetchone())
dead = subprocess.Popen(["true"]); dead.wait()
tasks.register_spec_process(held, spec["worker"], spec["revision"], dead.pid,
                            f"marker-{dead.pid}", str(db) + ".missing-events", str(db) + ".missing-log")

class Channel:
    def __init__(self): self.messages = []
    def reply(self, task, text, key): self.messages.append(text)

channel = Channel()
results = recover_spec(tasks, Pipeline(tasks, None, channel), lambda pid, marker: False,
                       task_ids={held})
assert results == [(held, "reconcile")], results
assert tasks.task(held)["state"] == "unknown", tasks.task(held)["state"]
with tasks.connection() as conn:
    state = dict(conn.execute("SELECT state FROM spec_claims WHERE task_id=?", (held,)).fetchone())["state"]
assert state == "reconcile", state
tasks.release_spec(held, lambda pid, marker: False)
assert tasks.task(held)["state"] == "spec", tasks.task(held)["state"]
assert channel.messages, "reconcile notice was not recorded"

# Lock ownership: exactly one owner per database path, and a different
# database path (side-by-side copy) is a separate lock scope.
lock = str(db) + ".lock"
other = str(db) + ".other.lock"
with service_lock(lock):
    try:
        with service_lock(lock):
            raise AssertionError("second owner acquired the same database lock")
    except RuntimeError as exc:
        assert "already running" in str(exc), exc
    with service_lock(other):
        pass  # sibling path locks independently: copies do not exclude each other
print(json.dumps({"duplicate_claim": None, "queued_by_new": queued,
                  "stale_resume": "reconcile->released", "single_owner_lock": True}))
'''

READBACK = r'''
import json, sys
sys.path.insert(0, sys.argv[1])
from pipeline.core import Store as TaskStore
from pipeline.store import Store as OutboxStore
db, held, queued = sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
tasks = TaskStore(db)
OutboxStore(db)
assert tasks.task(held)["state"] == "spec", tasks.task(held)["state"]
with tasks.connection() as conn:
    rows = {r["task_id"]: r["worker"] for r in conn.execute("SELECT task_id,worker FROM spec_claims")}
assert rows.get(queued) == "new-worker", rows
assert held not in rows, "released claim is still held after rollback readback"
print(json.dumps({"rolled_back_state": "spec", "claims": rows}))
'''


def run_phase(code, source, args, scrub_path=False):
    """Run one phase with cwd pinned to the selected source tree so imports
    can never accidentally resolve against the wrong checkout."""
    env = {**os.environ, "PYTHONDONTWRITEBYTECODE": "1"}
    if scrub_path:
        env["PATH"] = "/usr/bin:/bin"  # real CLI status: no Node.js / DSH needed
    env["PYTHONPATH"] = str(source)
    result = subprocess.run([sys.executable, "-c", code, str(source), *args],
                            capture_output=True, text=True, env=env,
                            cwd=str(source), timeout=120)
    if result.returncode != 0:
        raise AssertionError(f"phase failed ({result.returncode}):\n{result.stderr}")
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--old-source", default=str(ROOT),
                        help="legacy issue-pipeline checkout used to seed state "
                             "(default: this daemon/ tree)")
    options = parser.parse_args()
    old_source = Path(options.old_source).resolve()
    if not (old_source / "pipeline" / "core.py").is_file():
        sys.exit(f"no pipeline/ package under {old_source}")

    with tempfile.TemporaryDirectory(prefix="daemon-migration-") as tmp:
        state = Path(tmp)
        (state / "old").mkdir(parents=True)

        seeded = json.loads(run_phase(SEED, old_source,
                                      [str(state / "old" / "db")]).stdout)
        held, queued = str(seeded["claimed"]), str(seeded["queued"])
        print(f"PASS seed (old source {old_source}): claimed={held} queued={queued}")

        # Consistent snapshot of the quiesced database (old service stopped,
        # connections closed) instead of copying a live DB/WAL set.
        (state / "new").mkdir()
        with sqlite3.connect(state / "old" / "db") as src:
            src.backup(sqlite3.connect(state / "new" / "db"))
        print("PASS consistent sqlite3 backup taken")

        takeover = json.loads(run_phase(TAKEOVER, ROOT,
                                        [str(state / "new" / "db"),
                                         held, queued]).stdout)
        print(f"PASS takeover (new source): duplicate_claim={takeover['duplicate_claim']} "
              f"queued_by_new={takeover['queued_by_new']} "
              f"stale_resume={takeover['stale_resume']} "
              f"single_owner_lock={takeover['single_owner_lock']}")

        config = state / "config.json"
        config.write_text(json.dumps({"database": str(state / "new" / "db"),
                                      "workers": 2, "bots": {}, "projects": {}}))
        status = subprocess.run(
            [sys.executable, "-m", "pipeline", "--config", str(config), "--status"],
            capture_output=True, text=True, cwd=str(ROOT), timeout=60,
            env={**os.environ, "PATH": "/usr/bin:/bin", "PYTHONPATH": str(ROOT),
                 "PYTHONDONTWRITEBYTECODE": "1"})
        assert status.returncode == 0, status.stderr
        snapshot = json.loads(status.stdout)
        ids = sorted(task["id"] for task in snapshot["tasks"])
        assert ids == sorted([int(held), int(queued)]), ids
        claims = {row["task_id"]: row["worker"] for row in snapshot["spec_claims"]}
        assert claims == {int(queued): "new-worker"}, claims
        print(f"PASS --status via real CLI on snapshot: tasks={ids} spec_claims={claims}")

        readback = json.loads(run_phase(READBACK, old_source,
                                        [str(state / "new" / "db"),
                                         held, queued]).stdout)
        print(f"PASS rollback readback (old source): state={readback['rolled_back_state']} "
              f"claims={readback['claims']}")

    print("RESULT: migration smoke passed")


if __name__ == "__main__":
    main()
