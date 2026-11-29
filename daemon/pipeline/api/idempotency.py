"""Durable optional Idempotency-Key handling.

Keys are scoped to (method, canonical route). Claim-or-lookup happens in a
single SQLite immediate transaction (BEGIN IMMEDIATE serialises concurrent
writers), so two duplicate concurrent requests can never both execute the
effect: one claims, the other replays or conflicts.

- same key + same payload + completed result → replay stored result with
  ``Idempotent-Replay: true`` (202 reconcile results keep their uncertainty);
- same key + different payload → 409 conflict;
- same key still pending (in-flight or interrupted by a crash) → 409
  "outcome unknown", never a blind repeat;
- known domain failures release the claim safely (no effect happened).
Keys and payload contents are never echoed back beyond the conflict message's
key fragment required by the contract example.
"""
import hashlib
import json


class IdempotencyConflict(Exception):
    pass


class IdempotencyPending(Exception):
    """Key is in-flight or its outcome is unknown (interrupted request)."""


class IdempotencyStore:
    def __init__(self, store):
        self.store = store
        with store.connection() as db:
            db.execute('''CREATE TABLE IF NOT EXISTS api_idempotency (
                key TEXT NOT NULL, method TEXT NOT NULL, route TEXT NOT NULL,
                payload_hash TEXT NOT NULL, state TEXT NOT NULL,
                status INTEGER, body TEXT, created_at TEXT NOT NULL,
                PRIMARY KEY(key, method, route))''')

    @staticmethod
    def payload_hash(payload):
        return hashlib.sha256(json.dumps(payload, sort_keys=True,
                                         ensure_ascii=False).encode()).hexdigest()

    def claim_or_lookup(self, key, method, route, payload):
        """Return ('claimed', None) or ('replay', (status, body)).

        Raises IdempotencyConflict / IdempotencyPending.
        """
        digest = self.payload_hash(payload)
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                row = db.execute('SELECT * FROM api_idempotency WHERE key=? AND method=? AND route=?',
                                 (key, method, route)).fetchone()
                if row is None:
                    db.execute('''INSERT INTO api_idempotency
                        (key,method,route,payload_hash,state,created_at) VALUES(?,?,?,?, 'pending', datetime('now'))''',
                               (key, method, route, digest))
                    db.execute('COMMIT')
                    return 'claimed', None
                if row['payload_hash'] != digest:
                    db.execute('COMMIT')
                    raise IdempotencyConflict(key)
                if row['state'] != 'done' or row['status'] is None:
                    db.execute('COMMIT')
                    raise IdempotencyPending(key)
                result = (row['status'], json.loads(row['body']))
                db.execute('COMMIT')
                return 'replay', result
            except Exception:
                try:
                    db.execute('ROLLBACK')
                except Exception:
                    pass
                raise

    def complete(self, key, method, route, payload, status, body):
        digest = self.payload_hash(payload)
        with self.store.connection() as db:
            db.execute('''UPDATE api_idempotency SET state='done',status=?,body=?
                WHERE key=? AND method=? AND route=? AND payload_hash=?''',
                       (status, json.dumps(body, ensure_ascii=False), key, method, route, digest))

    def release(self, key, method, route):
        """Known domain failure: no effect happened, free the key for retry."""
        with self.store.connection() as db:
            db.execute('''DELETE FROM api_idempotency WHERE key=? AND method=? AND route=?
                AND state='pending' ''', (key, method, route))
