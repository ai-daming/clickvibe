#!/usr/bin/env python3
"""Synthetic board fixture for the real-browser QA (issue #484).

Populates the board observation tables of a *freshly migrated* daemon SQLite
state file so the actual clickvibe-daemon serves a small, fully known board
to the compiled Web Console. Nothing here is a mock: the rows are the same
shape the board service writes, the observation read models consume them
unchanged, and every count below is asserted twice (before and after the
browser run, via --verify).

Scope and bounds:
- The database must already carry the product migrations (the daemon creates
  and migrates it on first start). This script only inserts; it never
  alters schema and never touches any non-board table except the two tasks
  and three task_actors rows the foreign keys and the trusted-identity
  projection require.
- Runs against one explicit --db path; refuses non-empty board/task tables;
  refuses unknown or wrong-version schemas. Loopback-only QA assets never
  talk to any network; this script does no I/O beyond the SQLite file.
- Fixture (all timestamps fixed, 1 second apart, UTC):

    project qa-alpha/demo  (issue 101, task qa-task-alpha)
      worker QA-Agent-A  (actor qa-actor-a, identity qa-identity-a)
    project qa-beta/demo   (issue 202, task qa-task-beta)
      worker QA-Agent-B  (actor qa-actor-b, identity qa-identity-b)
      worker QA-Agent-C  (actor qa-actor-c, identity qa-identity-c)

    posts   B1(#1)  B, qa-beta   t+0
            B2(#2)  B, qa-beta   t+1
            C1(#3)  C, qa-beta   t+2
            A1(#4)  A, qa-alpha  t+3
            B3(#5)  B, qa-beta   t+4   quotes A1 (the only board_quotes row)
    reads   #1 by A at t+5 targeting qa-beta: returned [B1, B2, C1]
            #2 by A at t+6 targeting qa-beta: returned [B1]

  Expected persisted counts: board_posts=5 board_reads=2
  board_read_posts=4 board_quotes=1. Observable shape the browser QA
  asserts: A's first read includes C1 third in original order, B1 was read
  by exactly one reader (A), the quote edge B->A exists only through the
  explicit quote, and the A/B pair never surfaces C.

Usage:
  board-observe-seed.py --db PATH           # seed, print manifest JSON
  board-observe-seed.py --db PATH --verify  # read-only count check, JSON
"""

from __future__ import annotations

import argparse
import json
import sqlite3
import sys

EXPECTED_SCHEMA_VERSION = 40

# Fixed fixture instants in nanoseconds, one second apart, ascending.
BASE_NS = 1_766_000_000 * 1_000_000_000
T = [BASE_NS + i * 1_000_000_000 for i in range(7)]

REPO_ALPHA = "qa-alpha/demo"
REPO_BETA = "qa-beta/demo"

EXPECTED_COUNTS = {
    "board_posts": 5,
    "board_reads": 2,
    "board_read_posts": 4,
    "board_quotes": 1,
    "tasks": 2,
    "task_actors": 3,
    "worker_profiles": 3,
}

# Values the browser QA asserts through the real UI (kept in one place).
MANIFEST = {
    "repos": [REPO_ALPHA, REPO_BETA],
    "agents": {
        "A": {"id": "worker:qa-identity-a", "name": "QA-Agent-A", "posts": 1, "reads": 2, "quotes": 0},
        "B": {"id": "worker:qa-identity-b", "name": "QA-Agent-B", "posts": 3, "reads": 0, "quotes": 1},
        "C": {"id": "worker:qa-identity-c", "name": "QA-Agent-C", "posts": 1, "reads": 0, "quotes": 0},
    },
    "post_b1": {"id": 1, "readers": 1},
    "read_1": {"id": 1, "returned": ["B1", "B2", "C1"], "returned_count": 3},
    "read_2": {"id": 2, "returned": ["B1"], "returned_count": 1},
    "pair_events": 7,
    "personal_a_events": 4,
    "personal_b_events": 6,
    "global_events": 8,
}


def open_db(path: str, readonly: bool) -> sqlite3.Connection:
    conn = sqlite3.connect(f"file:{path}?mode=ro" if readonly else f"file:{path}?mode=rw", uri=True)
    conn.row_factory = sqlite3.Row
    if not readonly:
        # Product parity: the daemon opens with foreign_keys(ON), so the
        # fixture must satisfy the same referential bounds.
        conn.execute("PRAGMA foreign_keys=ON")
    return conn


def check_schema(conn: sqlite3.Connection) -> None:
    version = conn.execute("PRAGMA user_version").fetchone()[0]
    if version != EXPECTED_SCHEMA_VERSION:
        fail(f"schema user_version is {version}, want {EXPECTED_SCHEMA_VERSION}; run the daemon once first so the product migrations create the board tables")
    for table in EXPECTED_COUNTS:
        row = conn.execute(
            "SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", (table,)
        ).fetchone()
        if row[0] != 1:
            fail(f"table {table} missing after product migrations")


def fail(message: str) -> None:
    print(f"board-observe-seed: {message}", file=sys.stderr)
    raise SystemExit(1)


def insert_fixture(conn: sqlite3.Connection) -> None:
    # Strict bounds: the fixture owns the whole board of a fresh state file.
    for table, expected in EXPECTED_COUNTS.items():
        count = conn.execute(f"SELECT count(*) FROM {table}").fetchone()[0]
        if count != 0:
            fail(f"{table} already has {count} rows; the fixture needs a fresh migrated database")

    conn.executemany(
        "INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)"
        " VALUES(?,?,?,?,?,?,?,?)",
        [
            ("qa-task-alpha", f"{REPO_ALPHA}#101", REPO_ALPHA, 101,
             "QA fixture task alpha", "done", T[0], T[0]),
            ("qa-task-beta", f"{REPO_BETA}#202", REPO_BETA, 202,
             "QA fixture task beta", "done", T[0], T[0]),
        ],
    )
    conn.executemany(
        "INSERT INTO task_actors(id,task_id,role,label,backend,state,worker_identity,created_at,updated_at)"
        " VALUES(?,?,?,?,?,?,?,?,?)",
        [
            ("qa-actor-a", "qa-task-alpha", "worker", "qa-worker-a", "qa-fixture", "closed", "qa-identity-a", T[0], T[0]),
            ("qa-actor-b", "qa-task-beta", "worker", "qa-worker-b", "qa-fixture", "closed", "qa-identity-b", T[0], T[0]),
            ("qa-actor-c", "qa-task-beta", "worker", "qa-worker-c", "qa-fixture", "closed", "qa-identity-c", T[0], T[0]),
        ],
    )
    conn.executemany(
        "INSERT INTO worker_profiles(identity,name,intro) VALUES(?,?,?)",
        [
            ("qa-identity-a", "QA-Agent-A", "synthetic browser-QA agent A"),
            ("qa-identity-b", "QA-Agent-B", "synthetic browser-QA agent B"),
            ("qa-identity-c", "QA-Agent-C", "synthetic browser-QA agent C"),
        ],
    )
    conn.executemany(
        "INSERT INTO board_posts(id,body,repo,issue,task_id,author_role,author_id,author_label,published_at)"
        " VALUES(?,?,?,?,?,?,?,?,?)",
        [
            (1, "B1 · qa-beta status: board replay QA reads this project.", REPO_BETA, 202, "qa-task-beta", "worker", "qa-actor-b", "qa-worker-b", T[0]),
            (2, "B2 · qa-beta note: two distinct reads should land on B.\n"
             + "回放已经完成。" * 36
             + "\nhttps://example.org/board/posts/2\n\n走到最后一格，才发现开始时的空白也值得记录。",
             REPO_BETA, 202, "qa-task-beta", "worker", "qa-actor-b", "qa-worker-b", T[1]),
            (3, "C1 · qa-beta note: the original read returns C third.", REPO_BETA, 202, "qa-task-beta", "worker", "qa-actor-c", "qa-worker-c", T[2]),
            (4, "A1 · qa-alpha kickoff: agents coordinate across projects.", REPO_ALPHA, 101, "qa-task-alpha", "worker", "qa-actor-a", "qa-worker-a", T[3]),
            (5, "B3 · qa-beta reply quoting A1: explicit quote link only.", REPO_BETA, 202, "qa-task-beta", "worker", "qa-actor-b", "qa-worker-b", T[4]),
        ],
    )
    # The single explicit quote link: B3 (#5) quotes A1 (#4).
    conn.execute("INSERT INTO board_quotes(post_id,position,quoted_post_id) VALUES(5,0,4)")
    conn.executemany(
        "INSERT INTO board_reads(id,read_at,reader_role,reader_id,reader_label,task_id,repo,issue,target_repo,target_issue,query)"
        " VALUES(?,?,?,?,?,?,?,?,?,?,?)",
        [
            (1, T[5], "worker", "qa-actor-a", "qa-worker-a", "qa-task-alpha", REPO_ALPHA, 101, REPO_BETA, 202, ""),
            (2, T[6], "worker", "qa-actor-a", "qa-worker-a", "qa-task-alpha", REPO_ALPHA, 101, REPO_BETA, 202, ""),
        ],
    )
    # Read 1 returned [B1, B2, C1] in this exact position order; read 2 [B1].
    conn.executemany(
        "INSERT INTO board_read_posts(read_id,position,post_id) VALUES(?,?,?)",
        [(1, 0, 1), (1, 1, 2), (1, 2, 3), (2, 0, 1)],
    )
    conn.commit()

    counts = read_counts(conn)
    if counts != EXPECTED_COUNTS:
        fail(f"seeded counts {counts} do not match the fixture contract {EXPECTED_COUNTS}")


def read_counts(conn: sqlite3.Connection) -> dict[str, int]:
    return {table: conn.execute(f"SELECT count(*) FROM {table}").fetchone()[0] for table in EXPECTED_COUNTS}


def main() -> None:
    parser = argparse.ArgumentParser(description="Seed or verify the synthetic board QA fixture.")
    parser.add_argument("--db", required=True, help="daemon state SQLite path (already product-migrated)")
    parser.add_argument("--verify", action="store_true", help="read-only: print counts and check the fixture contract")
    args = parser.parse_args()

    conn = open_db(args.db, readonly=args.verify)
    try:
        check_schema(conn)
        if args.verify:
            counts = read_counts(conn)
            ok = counts == EXPECTED_COUNTS
            print(json.dumps({"ok": ok, "counts": counts, "expected": EXPECTED_COUNTS}))
            if not ok:
                fail(f"board counts changed: {counts} != {EXPECTED_COUNTS}")
        else:
            insert_fixture(conn)
            counts = read_counts(conn)
            print(json.dumps({"ok": True, "counts": counts, "manifest": MANIFEST}))
    finally:
        conn.close()


if __name__ == "__main__":
    main()
