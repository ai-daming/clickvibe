package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/sqlitebackup"
)

// schemaVersion is the schema version this binary migrates to. It is the
// single authority for the migration boundary: prepareMigration uses it to
// reject databases from a newer binary and to skip the pre-migration
// snapshot for databases already at the current version. On the merged
// line v39 is the published #515 hosted-CI wait column and v40 appends
// the #517 CI rerun recovery journal. V42 retires local intake opt-outs.
const schemaVersion = 42

// prepareMigration snapshots the database before an ascending migration
// (hot-upgrade.md §3.7, §9.1). Called from Open with the instance flock held
// and no write transaction begun. Fresh and current databases skip the
// snapshot, and unsupported versions are rejected before migration.
func prepareMigration(ctx context.Context, db *sql.DB, path string) error {
	version, err := sqlitebackup.UserVersion(ctx, db)
	if err != nil {
		return err
	}
	if version < 0 {
		return fmt.Errorf("invalid database schema version %d", version)
	}
	if version > schemaVersion {
		return fmt.Errorf("database schema version %d is newer than this daemon supports (%d); run a newer daemon before opening it", version, schemaVersion)
	}
	if version == schemaVersion {
		return nil
	}
	if version == 0 {
		empty, err := sqlitebackup.IsEmpty(ctx, db)
		if err != nil {
			return err
		}
		if empty {
			return nil // brand-new database: nothing to migrate or back up
		}
		return fmt.Errorf("database contains another application's schema; configure a separate Go daemon state file")
	}
	if _, err := sqlitebackup.Backup(ctx, db, path); err != nil {
		return fmt.Errorf("pre-migration snapshot: %w", err)
	}
	return nil
}

// baseSchema is the immutable version-1 schema. Fresh databases create it
// verbatim and then run migrations; v1 databases run migrations directly.
const baseSchema = `
CREATE TABLE IF NOT EXISTS discovery_cursors (
	repo TEXT PRIMARY KEY COLLATE NOCASE,
	started_at INTEGER NOT NULL,
	cursor INTEGER NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	last_dispatched_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS deferred_issues (
	repo TEXT NOT NULL COLLATE NOCASE REFERENCES discovery_cursors(repo),
	issue_key TEXT NOT NULL COLLATE NOCASE,
	PRIMARY KEY (repo, issue_key)
);
CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	issue_key TEXT NOT NULL UNIQUE COLLATE NOCASE,
	repo TEXT NOT NULL COLLATE NOCASE,
	issue_number INTEGER NOT NULL,
	title TEXT NOT NULL,
	state TEXT NOT NULL,
	depends_on_json TEXT NOT NULL DEFAULT '[]',
	branch TEXT NOT NULL DEFAULT '',
	pr_number INTEGER NOT NULL DEFAULT 0,
	pr_url TEXT NOT NULL DEFAULT '',
	reviewed_sha TEXT NOT NULL DEFAULT '',
	review_rounds INTEGER NOT NULL DEFAULT 0,
	steering_json TEXT NOT NULL DEFAULT '[]',
	reconcile_reason TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	revision INTEGER NOT NULL DEFAULT 1,
	resume_state TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	pending_effect TEXT NOT NULL DEFAULT '',
	reviewed_base_sha TEXT NOT NULL DEFAULT '',
	plan_json TEXT NOT NULL DEFAULT '',
	reply_text TEXT NOT NULL DEFAULT '',
	review_report TEXT NOT NULL DEFAULT '',
	approved_sha TEXT NOT NULL DEFAULT '',
	reconcile_action TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS task_candidates ON tasks (repo, state, created_at, issue_number);
CREATE TABLE IF NOT EXISTS task_runs (
	id INTEGER PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	stage TEXT NOT NULL,
	wave_index INTEGER NOT NULL DEFAULT 0,
	subtask_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	backend TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	pid INTEGER NOT NULL DEFAULT 0,
	process_start_time TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	tokens_in INTEGER NOT NULL DEFAULT 0,
	tokens_out INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL DEFAULT '',
	started_at INTEGER NOT NULL,
	finished_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS runs_for_task ON task_runs (task_id, id);
CREATE TABLE IF NOT EXISTS attentions (
	id INTEGER PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	kind TEXT NOT NULL,
	revision INTEGER NOT NULL,
	prompt_text TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'open',
	resolved_by_channel TEXT NOT NULL DEFAULT '',
	response_text TEXT NOT NULL DEFAULT '',
	external_refs_json TEXT NOT NULL DEFAULT '{}',
	created_at INTEGER NOT NULL,
	resolved_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS one_open_attention ON attentions (task_id) WHERE status = 'open';
CREATE TABLE IF NOT EXISTS repo_overrides (
	repo TEXT PRIMARY KEY COLLATE NOCASE,
	config_json TEXT NOT NULL,
	etag TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS api_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	type TEXT NOT NULL,
	task_id TEXT,
	payload_json TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS idempotency_keys (
	key TEXT PRIMARY KEY,
	method TEXT NOT NULL,
	route TEXT NOT NULL,
	payload_hash TEXT NOT NULL,
	status TEXT NOT NULL,
	response_code INTEGER NOT NULL,
	response_body BLOB NOT NULL,
	created_at INTEGER NOT NULL
);
`

// migrationV2 is additive only: new columns, normalization updates, and the
// version bump. Nothing is dropped, legacy data is preserved.
const migrationV2 = `
ALTER TABLE tasks ADD COLUMN lead_session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN setup_complete INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN worktree_cleaned INTEGER NOT NULL DEFAULT 0;
ALTER TABLE task_runs ADD COLUMN role TEXT NOT NULL DEFAULT '';
ALTER TABLE task_runs ADD COLUMN parent_run_id INTEGER;
ALTER TABLE task_runs ADD COLUMN label TEXT NOT NULL DEFAULT '';
ALTER TABLE task_runs ADD COLUMN prompt_path TEXT NOT NULL DEFAULT '';
ALTER TABLE task_runs ADD COLUMN target_files_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE task_runs ADD COLUMN changed_files_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE task_runs ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0;
ALTER TABLE task_runs ADD COLUMN log_path TEXT NOT NULL DEFAULT '';
ALTER TABLE task_runs ADD COLUMN resumed_from INTEGER;
ALTER TABLE task_runs ADD COLUMN result_summary TEXT NOT NULL DEFAULT '';
ALTER TABLE task_runs ADD COLUMN workspace_id TEXT NOT NULL DEFAULT '';
ALTER TABLE task_runs ADD COLUMN workspace_base_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE task_runs ADD COLUMN last_action TEXT NOT NULL DEFAULT '';
ALTER TABLE api_events ADD COLUMN run_id INTEGER;
UPDATE task_runs SET result_summary = summary WHERE summary <> '' AND result_summary = '';
UPDATE tasks SET state = 'running' WHERE state IN ('evaluating', 'executing');
UPDATE tasks SET resume_state = 'running' WHERE resume_state IN ('evaluating', 'executing');
UPDATE task_runs SET role = CASE stage
	WHEN 'evaluate' THEN 'lead'
	WHEN 'lead' THEN 'lead'
	WHEN 'wave' THEN 'worker'
	WHEN 'review' THEN 'reviewer'
	WHEN 'merge' THEN 'merge'
	ELSE ''
END;
PRAGMA user_version = 2;
`

const migrationV3 = `
CREATE TABLE task_actors (
	id TEXT PRIMARY KEY NOT NULL,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	role TEXT NOT NULL CHECK(role IN ('lead','worker','reviewer')),
	label TEXT NOT NULL DEFAULT '',
	backend TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	session_dir TEXT NOT NULL DEFAULT '',
	worktree_path TEXT NOT NULL DEFAULT '',
	base_sha TEXT NOT NULL DEFAULT '',
	target_files_json TEXT NOT NULL DEFAULT '[]',
	state TEXT NOT NULL CHECK(state IN ('running','idle','failed','closed')),
	pid INTEGER NOT NULL DEFAULT 0,
	process_start_time TEXT NOT NULL DEFAULT '',
	last_action TEXT NOT NULL DEFAULT '',
	last_summary TEXT NOT NULL DEFAULT '',
	changed_files_json TEXT NOT NULL DEFAULT '[]',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	closed_at INTEGER NOT NULL DEFAULT 0,
	UNIQUE (task_id, id)
);
CREATE UNIQUE INDEX one_task_lead ON task_actors(task_id) WHERE role='lead';
CREATE INDEX idx_task_actors_task_state ON task_actors(task_id,role,state);
CREATE TABLE actor_turns (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	actor_id TEXT NOT NULL,
	turn_index INTEGER NOT NULL,
	trigger_kind TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('running','done','aborted','failed')),
	tokens_in INTEGER NOT NULL DEFAULT 0,
	tokens_out INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL DEFAULT '',
	log_path TEXT NOT NULL DEFAULT '',
	prompt_path TEXT NOT NULL DEFAULT '',
	parent_run_id INTEGER,
	resumed_from INTEGER,
	session_id TEXT NOT NULL DEFAULT '',
	pid INTEGER NOT NULL DEFAULT 0,
	process_start_time TEXT NOT NULL DEFAULT '',
	last_action TEXT NOT NULL DEFAULT '',
	changed_files_json TEXT NOT NULL DEFAULT '[]',
	started_at INTEGER NOT NULL,
	finished_at INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY(task_id,actor_id) REFERENCES task_actors(task_id,id),
	UNIQUE(actor_id,turn_index)
);
CREATE INDEX idx_actor_turns_task ON actor_turns(task_id,id);
CREATE UNIQUE INDEX one_running_actor_turn ON actor_turns(actor_id) WHERE status='running';
CREATE TABLE actor_mailbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	to_actor_id TEXT NOT NULL,
	from_actor_id TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	interrupt INTEGER NOT NULL DEFAULT 0,
	payload_json TEXT NOT NULL CHECK(json_valid(payload_json)),
	status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','delivered','dropped')),
	created_at INTEGER NOT NULL,
	delivered_at INTEGER NOT NULL DEFAULT 0,
	FOREIGN KEY(task_id,to_actor_id) REFERENCES task_actors(task_id,id)
);
CREATE INDEX idx_mailbox_pending ON actor_mailbox(to_actor_id,status,id);
CREATE VIEW run_history AS
SELECT id,task_id,stage,role,parent_run_id,label,prompt_path,target_files_json,
	changed_files_json,attempt,log_path,resumed_from,wave_index,subtask_id,session_id,backend,model,pid,
	process_start_time,status,tokens_in,tokens_out,duration_ms,result_summary,started_at,finished_at,
	workspace_id,workspace_base_sha,last_action,'' AS actor_id,'' AS trigger_kind
FROM task_runs
UNION ALL
SELECT r.id,r.task_id,CASE WHEN a.role='reviewer' THEN 'review' ELSE a.role END,a.role,r.parent_run_id,a.label,r.prompt_path,a.target_files_json,
	r.changed_files_json,r.turn_index,r.log_path,r.resumed_from,0,'',r.session_id,a.backend,a.model,r.pid,
	r.process_start_time,CASE WHEN r.status<>'aborted' THEN r.status WHEN a.role='worker' THEN 'stopped' ELSE 'interrupted' END,
	r.tokens_in,r.tokens_out,r.duration_ms,r.summary,r.started_at,r.finished_at,a.id,a.base_sha,r.last_action,a.id,r.trigger_kind
FROM actor_turns r JOIN task_actors a ON r.actor_id=a.id;
PRAGMA user_version = 3;
`

const migrationV4 = `
ALTER TABLE tasks ADD COLUMN pr_body TEXT NOT NULL DEFAULT '';
PRAGMA user_version = 4;
`

// migrationV5 adds the strict baseline-drift anti-livelock counter
// (daemon.md §6.3). It is additive: legacy tasks start with a zero streak.
const migrationV5 = `
ALTER TABLE tasks ADD COLUMN base_drift_rounds INTEGER NOT NULL DEFAULT 0;
PRAGMA user_version = 5;
`

// migrationV6 adds the consecutive design-trip counter behind the
// max_consecutive_design_trips early-escalation budget. It is additive:
// legacy tasks start with a zero streak.
const migrationV6 = `
ALTER TABLE tasks ADD COLUMN consecutive_design_trips INTEGER NOT NULL DEFAULT 0;
PRAGMA user_version = 6;
`

// migrationV7 adds the node-level hot configuration table (hot-upgrade.md §8):
// persisted max_concurrent_tasks override and drain mode. It is additive and
// isomorphic to repo_overrides; a single row keyed by 'local' holds the node
// settings document.
const migrationV7 = `
CREATE TABLE IF NOT EXISTS node_overrides (
	node TEXT PRIMARY KEY,
	config_json TEXT NOT NULL,
	etag TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
PRAGMA user_version = 7;
`

const migrationV8 = `
CREATE TABLE IF NOT EXISTS shim_progress (
	run_id INTEGER PRIMARY KEY,
	seq INTEGER NOT NULL,
	frame_index INTEGER NOT NULL
);
PRAGMA user_version = 8;
`

// migrationV9 is the upstream v9 step: the consecutive CI-repair counter
// behind the reviewer recovery budget. migrateV9 runs it only for databases
// whose tasks table lacks the column; it always ends with the version stamp.
const migrationV9 = `
ALTER TABLE tasks ADD COLUMN ci_repair_rounds INTEGER NOT NULL DEFAULT 0;
PRAGMA user_version = 9;
`

// taskColumnMissing lets migrations add missing columns while preserving
// values already present in mixed-shape databases.
func taskColumnMissing(tx *Tx, name string) (bool, error) {
	var columns int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('tasks')
		WHERE name=?`, name).Scan(&columns); err != nil {
		return false, err
	}
	return columns == 0, nil
}

// migrateV9 stamps version 9, running the upstream ci_repair_rounds step
// only when the probe finds the column missing (mixed-shape databases can
// already carry it at earlier versions).
func migrateV9(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "ci_repair_rounds")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec(migrationV9); err != nil {
			return err
		}
		return nil
	}
	_, err = tx.Exec("PRAGMA user_version = 9")
	return err
}

// migrationV10 converges every pre-10 lineage onto the durable audit
// enforcement boundary (issue #224 design reset). Every statement is
// additive: the ensures create what a lineage lacks and are no-ops where the
// boundary already exists, and the streak-counter probes in migrateV10 add
// missing columns without resetting stored values. audit_comments keeps the
// legacy journal shape (task_id, marker_key, claimed_at) so attempts
// journaled by earlier binaries still gate delivery, with identities
// review/run=N, merge/pr=N:head=SHA, reconcile/rev=N. audit_events is the
// metadata-only outbox: milestone identity plus an optional versioned,
// already-sanitized evidence document — never rendered Markdown or raw
// verdict text, and legacy bodies never transfer into it
// (migrateLegacyAuditPending below).
const migrationV10 = `
CREATE TABLE IF NOT EXISTS node_overrides (
	node TEXT PRIMARY KEY,
	config_json TEXT NOT NULL,
	etag TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS shim_progress (
	run_id INTEGER PRIMARY KEY,
	seq INTEGER NOT NULL,
	frame_index INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS audit_comments (
	task_id TEXT NOT NULL REFERENCES tasks(id),
	marker_key TEXT NOT NULL,
	claimed_at INTEGER NOT NULL,
	PRIMARY KEY (task_id, marker_key)
);
CREATE TABLE IF NOT EXISTS audit_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	marker_key TEXT NOT NULL,
	kind TEXT NOT NULL,
	pr_number INTEGER NOT NULL DEFAULT 0,
	head_sha TEXT NOT NULL DEFAULT '',
	round INTEGER NOT NULL DEFAULT 0,
	decision TEXT NOT NULL DEFAULT '',
	evidence_json TEXT NOT NULL DEFAULT '',
	version INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	UNIQUE (task_id, marker_key)
);
`

// migrateV10 converges the pre-10 lineages inside the caller's transaction.
// The audit_events probe runs before the ensures: its presence marks a
// completed audit migration, and stale reconcile identities can be retired
// with no journal claim (ClaimReconcileAuditMarker), so the legacy archive
// import must never run again over such a database — the claim/event dedupe
// below would reimport those validly retired rows. Otherwise it ensures the
// audit boundary, adds missing streak counters without resetting stored
// values, imports legacy pending rows, and advances the version to at least 10.
func migrateV10(tx *Tx) error {
	var auditMigrated bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master
		WHERE type='table' AND name='audit_events')`).Scan(&auditMigrated); err != nil {
		return err
	}
	if _, err := tx.Exec(migrationV10); err != nil {
		return err
	}
	for _, counter := range []struct{ name, ddl string }{
		{"consecutive_design_trips", `ALTER TABLE tasks ADD COLUMN
			consecutive_design_trips INTEGER NOT NULL DEFAULT 0`},
		{"ci_repair_rounds", `ALTER TABLE tasks ADD COLUMN
			ci_repair_rounds INTEGER NOT NULL DEFAULT 0`},
	} {
		missing, err := taskColumnMissing(tx, counter.name)
		if err != nil {
			return err
		}
		if missing {
			if _, err := tx.Exec(counter.ddl); err != nil {
				return err
			}
		}
	}
	if !auditMigrated {
		if err := migrateLegacyAuditPending(tx); err != nil {
			return err
		}
	}
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version >= 10 {
		return err
	}
	_, err := tx.Exec("PRAGMA user_version = 10")
	return err
}

// migrationV11 adds web identities and sessions. The username check mirrors
// webauth.NormalizeUsername, and the session key holds the SHA-256 digest.
const migrationV11 = `
CREATE TABLE IF NOT EXISTS web_users (
	id INTEGER PRIMARY KEY,
	username TEXT NOT NULL UNIQUE COLLATE NOCASE
		CHECK(length(username) BETWEEN 1 AND 64
			AND username NOT GLOB '*[^a-z0-9._-]*'
			AND username GLOB '[a-z0-9]*'
			AND instr(username,char(0))=0),
	password_hash TEXT NOT NULL,
	role TEXT NOT NULL DEFAULT 'admin',
	disabled INTEGER NOT NULL DEFAULT 0 CHECK(disabled IN (0,1)),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS web_sessions (
	token_hash BLOB NOT NULL PRIMARY KEY CHECK(length(token_hash)=32),
	user_id INTEGER NOT NULL REFERENCES web_users(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL,
	last_seen_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS web_sessions_expiry ON web_sessions (expires_at);
PRAGMA user_version = 11;
`

// migrationV12 adds the durable Git merge queue. The storage key is
// (lane, task_id): one live entry per task slot per lane, FIFO order by seq.
// task_id is the submitter's own identifier — the queue also serves
// standalone Git entries — so there is deliberately no foreign key into
// tasks.
const migrationV12 = `
CREATE TABLE IF NOT EXISTS merge_queue (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	lane TEXT NOT NULL,
	task_id TEXT NOT NULL,
	ref TEXT NOT NULL,
	head TEXT NOT NULL,
	base TEXT NOT NULL DEFAULT '',
	candidate TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	managed INTEGER NOT NULL DEFAULT 0 CHECK (managed IN (0,1)),
	UNIQUE (lane, task_id)
);
CREATE INDEX IF NOT EXISTS merge_queue_lane_state ON merge_queue (lane, state, seq);
CREATE INDEX IF NOT EXISTS merge_queue_managed_task_head ON merge_queue (task_id, head) WHERE managed=1;
PRAGMA user_version = 12;
`

// migrateV13 adds the discovery and binding fields. Legacy rows start with
// empty metadata and use the repository default when first bound.
func migrateV13(tx *Tx) error {
	for _, name := range []string{"base_branch", "base_branch_error", "effective_base_branch"} {
		missing, err := taskColumnMissing(tx, name)
		if err != nil {
			return err
		}
		if missing {
			if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN " + name + " TEXT NOT NULL DEFAULT ''"); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec("PRAGMA user_version = 13")
	return err
}

// migrateV14 adds the task-durable Lead GitHub metadata edit journal: one
// row per (task, field) carrying the private expected/desired content, the
// authorizing attention, the exact candidate and remote identity binding,
// and the field completion state. It also records the Issue digest bound
// to approved reviews. Existing tasks start without a bound Issue digest.
func migrateV14(tx *Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS lead_github_edits (
	id INTEGER PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	attention_id INTEGER NOT NULL,
	field TEXT NOT NULL CHECK (field IN ('issue_body','pr_title')),
	expected TEXT NOT NULL,
	desired TEXT NOT NULL,
	candidate TEXT NOT NULL DEFAULT '',
	pr_number INTEGER NOT NULL DEFAULT 0,
	issue_number INTEGER NOT NULL DEFAULT 0,
	state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','done','superseded')),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	UNIQUE (task_id, field)
)`)
	if err != nil {
		return err
	}
	missing, err := taskColumnMissing(tx, "reviewed_issue_digest")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN reviewed_issue_digest TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 14")
	return err
}

// legacyAuditKinds maps the removed #224 dispatcher's milestone kinds onto
// the current vocabulary. "merged" was the pre-reset name of the merge
// milestone; anything else has no trusted identity and is never migrated.
var legacyAuditKinds = map[string]string{
	"review":    AuditReview,
	"merged":    AuditMerge,
	"reconcile": AuditReconcile,
}

// migrateLegacyAuditPending retires the legacy pending outbox into
// metadata-only refs, probing for the archive table so lineages without one
// pay nothing. Frozen invariant: a legacy body was rendered by an untrusted
// path and carries no provenance, so it never transfers — not into the
// outbox, not into evidence. A surviving row contributes only its bounded
// identity (task, marker key, mapped kind, safe numeric fields derived from
// the marker) at version 0, which renderers treat as static-only; the
// archive itself stays untouched and nothing reads it for delivery.
// Identities already attempted in the shared journal are skipped entirely:
// migration must never enqueue a stale attempted key.
func migrateLegacyAuditPending(tx *Tx) error {
	var present bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master
		WHERE type='table' AND name='audit_pending')`).Scan(&present); err != nil {
		return err
	}
	if !present {
		return nil
	}
	rows, err := tx.Query(`SELECT task_id, marker_key, kind, created_at FROM audit_pending`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type legacyRow struct {
		taskID, markerKey, kind string
		createdAt               int64
	}
	var legacy []legacyRow
	for rows.Next() {
		var row legacyRow
		if err := rows.Scan(&row.taskID, &row.markerKey, &row.kind, &row.createdAt); err != nil {
			return err
		}
		legacy = append(legacy, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, row := range legacy {
		kind, ok := legacyAuditKinds[row.kind]
		if !ok {
			continue
		}
		markerKind, round, pr, head, ok := parseAuditMarker(row.markerKey)
		if !ok || markerKind != kind {
			continue
		}
		attempted, err := tx.AuditAttempted(row.taskID, row.markerKey)
		if err != nil {
			return err
		}
		if attempted {
			continue
		}
		var tasks int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id=?`, row.taskID).Scan(&tasks); err != nil {
			return err
		}
		if tasks == 0 {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO audit_events
			(task_id,marker_key,kind,pr_number,head_sha,round,decision,evidence_json,version,created_at)
			VALUES (?,?,?,?,?,?,'','',0,?)`,
			row.taskID, row.markerKey, kind, pr, head, round, row.createdAt); err != nil {
			return err
		}
	}
	return nil
}

const migrationV15 = `
CREATE TABLE IF NOT EXISTS attention_comment_receipts (
	attention_id INTEGER NOT NULL REFERENCES attentions(id),
	comment_id INTEGER NOT NULL,
	PRIMARY KEY (attention_id,comment_id)
);
CREATE TABLE IF NOT EXISTS lead_turn_inputs (
	turn_id INTEGER NOT NULL REFERENCES actor_turns(id),
	message_id INTEGER NOT NULL REFERENCES actor_mailbox(id),
	PRIMARY KEY (turn_id,message_id)
);
CREATE TABLE IF NOT EXISTS lead_decisions (
	turn_id INTEGER PRIMARY KEY REFERENCES actor_turns(id),
	task_id TEXT NOT NULL REFERENCES tasks(id),
	action TEXT NOT NULL CHECK (action IN ('answer','needs_input','done','review','no_changes')),
	decision_json TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('pending','started','completed','superseded','uncertain')),
	outcome TEXT NOT NULL DEFAULT '',
	effect TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS lead_unsettled_decision ON lead_decisions(task_id)
	WHERE status IN ('pending','started','uncertain');
PRAGMA user_version = 15;
`

func migrateV16(tx *Tx) error {
	for _, column := range []struct{ name, definition string }{
		{"authorization_turn_id", "INTEGER NOT NULL DEFAULT 0"},
		{"repo", "TEXT NOT NULL DEFAULT ''"},
	} {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM pragma_table_info('lead_github_edits') WHERE name=?
		)`, column.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec("ALTER TABLE lead_github_edits ADD COLUMN " + column.name + " " + column.definition); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(`
CREATE TABLE IF NOT EXISTS github_task_comment_receipts (
	task_id TEXT NOT NULL REFERENCES tasks(id),
	comment_id INTEGER NOT NULL,
	PRIMARY KEY (task_id, comment_id)
);
PRAGMA user_version = 16;
`)
	return err
}

// Recover only the verbatim public projection still in the SSE window.
const migrationV17 = `
CREATE TABLE lead_public_replies (
 turn_id INTEGER PRIMARY KEY REFERENCES lead_decisions(turn_id),
 task_id TEXT NOT NULL REFERENCES tasks(id),
 status TEXT NOT NULL,
 text TEXT NOT NULL,
 accepted_at INTEGER NOT NULL
);
WITH events AS (
 SELECT id, task_id, run_id, created_at,
        CASE WHEN json_valid(payload_json) THEN payload_json ELSE '{}' END AS payload
 FROM api_events WHERE type='task.lead_reply'
)
INSERT INTO lead_public_replies(turn_id,task_id,status,text,accepted_at)
SELECT d.turn_id,d.task_id,d.action,json_extract(e.payload,'$.text'),e.created_at
FROM events e JOIN lead_decisions d ON d.task_id=e.task_id AND d.turn_id=e.run_id
WHERE json_extract(e.payload,'$.task_id')=d.task_id
 AND json_type(e.payload,'$.turn_id')='integer'
 AND json_extract(e.payload,'$.turn_id')=d.turn_id
 AND json_type(e.payload,'$.decision_id')='integer'
 AND json_extract(e.payload,'$.decision_id')=d.turn_id
 AND json_extract(e.payload,'$.status')=d.action
 AND json_type(e.payload,'$.text')='text'
 AND e.created_at>0
ORDER BY e.id
ON CONFLICT(turn_id) DO NOTHING;
CREATE INDEX lead_public_replies_by_task ON lead_public_replies(task_id,accepted_at,turn_id);
PRAGMA user_version = 17;
`

// verification_records stores append-only evidence by task, source and
// daemon-supplied request ID.
const migrationV20 = `
CREATE TABLE IF NOT EXISTS verification_records (
	id INTEGER PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	source TEXT NOT NULL CHECK (source IN ('ci','worker','reviewer','human')),
	request_id TEXT NOT NULL,
	evidence_json TEXT NOT NULL,
	UNIQUE (task_id, source, request_id)
);
CREATE INDEX IF NOT EXISTS verification_records_by_task ON verification_records (task_id, id);
PRAGMA user_version = 20;
`

// Worker actors retain the Issue snapshot they started with across adoption.
// Older mixed-shape databases may already contain the column.
func migrateV21(tx *Tx) error {
	var present bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('task_actors')
		WHERE name='verification_issue_digest')`).Scan(&present); err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec(`ALTER TABLE task_actors ADD COLUMN verification_issue_digest TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err := tx.Exec("PRAGMA user_version = 21")
	return err
}

func (s *Store) migrate() error {
	return s.Change(context.Background(), func(tx *Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		switch version {
		case 0:
			var existing bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master
				WHERE name NOT LIKE 'sqlite_%' AND type IN ('table','view'))`).Scan(&existing); err != nil {
				return err
			}
			if existing {
				return fmt.Errorf("database contains another application's schema; configure a separate Go daemon state file")
			}
			if _, err := tx.Exec(baseSchema); err != nil {
				return err
			}
			if _, err := tx.Exec("PRAGMA user_version = 1"); err != nil {
				return err
			}
			fallthrough
		case 1:
			if _, err := tx.Exec(migrationV2); err != nil {
				return err
			}
			fallthrough
		case 2:
			if err := migrateV3(tx); err != nil {
				return err
			}
			fallthrough
		case 3:
			if _, err := tx.Exec(migrationV4); err != nil {
				return err
			}
			fallthrough
		case 4:
			if _, err := tx.Exec(migrationV5); err != nil {
				return err
			}
			fallthrough
		case 5:
			if _, err := tx.Exec(migrationV6); err != nil {
				return err
			}
			fallthrough
		case 6:
			if _, err := tx.Exec(migrationV7); err != nil {
				return err
			}
			fallthrough
		case 7:
			if _, err := tx.Exec(migrationV8); err != nil {
				return err
			}
			fallthrough
		case 8:
			if err := migrateV9(tx); err != nil {
				return err
			}
			fallthrough
		case 9:
			if err := migrateV10(tx); err != nil {
				return err
			}
			fallthrough
		case 10:
			if _, err := tx.Exec(migrationV11); err != nil {
				return err
			}
			fallthrough
		case 11:
			if _, err := tx.Exec(migrationV12); err != nil {
				return err
			}
			fallthrough
		case 12:
			if err := migrateV13(tx); err != nil {
				return err
			}
			fallthrough
		case 13:
			if err := migrateV14(tx); err != nil {
				return err
			}
			fallthrough
		case 14:
			if _, err := tx.Exec(migrationV15); err != nil {
				return err
			}
			fallthrough
		case 15:
			if err := migrateV16(tx); err != nil {
				return err
			}
			fallthrough
		case 16:
			if _, err := tx.Exec(migrationV17); err != nil {
				return err
			}
			fallthrough
		case 17:
			if err := migrateV18(tx); err != nil {
				return err
			}
			fallthrough
		case 18:
			if err := migrateV19(tx); err != nil {
				return err
			}
			fallthrough
		case 19:
			if _, err := tx.Exec(migrationV20); err != nil {
				return err
			}
			fallthrough
		case 20:
			if err := migrateV21(tx); err != nil {
				return err
			}
			fallthrough
		case 21:
			if err := migrateV22(tx); err != nil {
				return err
			}
			fallthrough
		case 22:
			if err := migrateV23(tx); err != nil {
				return err
			}
			fallthrough
		case 23:
			if err := migrateV24(tx); err != nil {
				return err
			}
			fallthrough
		case 24:
			if err := migrateV25(tx); err != nil {
				return err
			}
			fallthrough
		case 25:
			if err := migrateV26(tx); err != nil {
				return err
			}
			fallthrough
		case 26:
			if err := migrateV27(tx); err != nil {
				return err
			}
			fallthrough
		case 27:
			if err := migrateV28(tx); err != nil {
				return err
			}
			fallthrough
		case 28:
			if err := migrateV29(tx); err != nil {
				return err
			}
			fallthrough
		case 29:
			if err := migrateV30(tx); err != nil {
				return err
			}
			fallthrough
		case 30:
			if err := migrateV31(tx); err != nil {
				return err
			}
			fallthrough
		case 31:
			if err := migrateV32(tx); err != nil {
				return err
			}
			fallthrough
		case 32:
			if err := migrateV33(tx); err != nil {
				return err
			}
			fallthrough
		case 33:
			if err := migrateV34(tx); err != nil {
				return err
			}
			fallthrough
		case 34:
			if err := migrateV35(tx); err != nil {
				return err
			}
			fallthrough
		case 35:
			if err := migrateV36(tx); err != nil {
				return err
			}
			fallthrough
		case 36:
			if err := migrateV37(tx); err != nil {
				return err
			}
			fallthrough
		case 37:
			// Two chains reach v37: this binary's own v36 fallthrough, which
			// has just created the intake tables, and a database left by the
			// pre-merge hosted-CI wait candidate, whose v37 never had the
			// intake pipeline and lacks the tables. Recreate them only when
			// absent, so the v36 fallthrough does not run the step twice.
			var intakeMaterials int
			if err := tx.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='intake_materials'").Scan(&intakeMaterials); err != nil {
				return err
			}
			if intakeMaterials == 0 {
				if err := migrateV37(tx); err != nil {
					return err
				}
			}
			if err := migrateSpecs(tx); err != nil {
				return err
			}
			fallthrough
		case 38:
			if err := migrateV39(tx); err != nil {
				return err
			}
			fallthrough
		case 39:
			if err := migrateV40(tx); err != nil {
				return err
			}
			fallthrough
		case 40:
			if err := migrateV41(tx); err != nil {
				return err
			}
			fallthrough
		case 41:
			if err := migrateV42(tx); err != nil {
				return err
			}
			fallthrough
		case schemaVersion:
			return nil
		default:
			return fmt.Errorf("unsupported database schema version %d", version)
		}
	})
}

// migrateV18 appends the task-durable external merge state on top of the
// incoming v17 boundary. An empty column preserves the absence of state on
// legacy rows.
func migrateV18(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "external_merge_json")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN external_merge_json TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 18")
	return err
}

// migrateV19 appends the Reviewer verification snapshot. An empty column
// preserves the absence of a snapshot on legacy rows.
func migrateV19(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "reviewer_verification_json")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN reviewer_verification_json TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 19")
	return err
}

// migrateV22 appends the execution generation counter behind the SaveTask
// CAS guard. Legacy rows start with a zero generation; databases that
// already carry the column (rewound mixed-shape lineages) skip the add and
// keep their counters.
func migrateV22(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "execution_generation")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN execution_generation INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 22")
	return err
}

// migrateV23 creates the intake_sessions table backing the Feishu intake
// scheduler. Sessions are keyed by connector and conversation so a given
// chat can only carry one active intake session.
func migrateV23(tx *Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS intake_sessions (
		id TEXT PRIMARY KEY,
		owner TEXT NOT NULL,
		connector TEXT NOT NULL,
		conversation TEXT NOT NULL,
		repo TEXT NOT NULL,
		status TEXT NOT NULL,
		next_at INTEGER NOT NULL,
		data BLOB NOT NULL,
		UNIQUE(connector, conversation)
	)`); err != nil {
		return err
	}
	if _, err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_intake_sessions_due ON intake_sessions(next_at) WHERE next_at > 0"); err != nil {
		return err
	}
	if _, err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_intake_sessions_repo ON intake_sessions(repo COLLATE NOCASE)"); err != nil {
		return err
	}
	_, err := tx.Exec("PRAGMA user_version = 23")
	return err
}

// migrateV24 preserves diagnostic IDs on databases that already carry the column.
func migrateV24(tx *Tx) error {
	var hasDiagnosticID bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('merge_queue')
		WHERE name='diagnostic_id')`).Scan(&hasDiagnosticID); err != nil {
		return err
	}
	if !hasDiagnosticID {
		if _, err := tx.Exec(`ALTER TABLE merge_queue ADD COLUMN diagnostic_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`PRAGMA user_version = 24`)
	return err
}

// migrateV25 appends the queue and execution clocks on actor turns. Zero

// preserves the absence of the event on legacy rows, and databases that
// already carry the columns (rewound mixed-shape lineages) keep their stamps.
func migrateV25(tx *Tx) error {
	columns := []string{"queue_started_at", "execution_started_at", "execution_deadline"}
	for _, column := range columns {
		var missing bool
		if err := tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM pragma_table_info('actor_turns')
			WHERE name=?)`, column).Scan(&missing); err != nil {
			return err
		}
		if missing {
			if _, err := tx.Exec(`ALTER TABLE actor_turns ADD COLUMN ` + column + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(`PRAGMA user_version = 25`)
	return err
}

// migrateV26 adds the coordination board posts. The table is additive and
// carries no events; existing data is untouched.
func migrateV26(tx *Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS board_posts (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	body TEXT NOT NULL,
	repo TEXT NOT NULL COLLATE NOCASE,
	issue INTEGER NOT NULL,
	task_id TEXT NOT NULL,
	author_role TEXT NOT NULL,
	author_id TEXT NOT NULL,
	published_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS board_posts_repo_idx ON board_posts(repo,published_at,id);`)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`PRAGMA user_version = 26`)
	return err
}

// migrateV27 adds the author label snapshot and preserves labels in databases
// that already have the column at an earlier schema version. Databases from
// the previously published issue-420 v26 candidate lineage carry the journal
// proof/digest columns but no board table at version 26; rerunning the
// idempotent migrateV26 board step first converges them onto the upstream
// shape before the label is added.
func migrateV27(tx *Tx) error {
	if err := migrateV26(tx); err != nil {
		return err
	}
	var hasLabel bool
	if err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM pragma_table_info('board_posts') WHERE name='author_label'
	)`).Scan(&hasLabel); err != nil {
		return err
	}
	if !hasLabel {
		if _, err := tx.Exec(`ALTER TABLE board_posts ADD COLUMN author_label TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`PRAGMA user_version = 27`)
	return err
}

// migrateV28 appends two additive columns to the Lead GitHub metadata edit
// journal (issue #420). baseline_proof carries the opaque exact baseline
// proof (a salted SHA-256 over the delivery-normalized authoritative text
// and its source identity) captured from the same identity-checked snapshot
// the Lead context delivered; rows journaled before the column existed keep
// the empty default and stay on the exact-match delivery contract.
// resolved_target_digest durably records the digest of the exact
// reconstructed write payload at bind time, so the read-back proves the
// landed write and an uncertain-write recovery compares digests before
// writing — no cleartext copy of restored credential-like spans is
// persisted. Both defaults are backward compatible: legacy rows keep their
// exact legacy delivery behavior. The step was previously published at
// version 26 and moves to 28 here because upstream v26/v27 now own the
// board-posts migrations; the pragma guards keep databases from the earlier
// v26 candidate lineage on the same terminal schema without re-adding
// columns they already carry.
func migrateV28(tx *Tx) error {
	for _, column := range []struct{ name, definition string }{
		{"baseline_proof", "TEXT NOT NULL DEFAULT ''"},
		{"resolved_target_digest", "TEXT NOT NULL DEFAULT ''"},
	} {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM pragma_table_info('lead_github_edits') WHERE name=?
		)`, column.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec("ALTER TABLE lead_github_edits ADD COLUMN " + column.name + " " + column.definition); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec("PRAGMA user_version = 28")
	return err
}

func migrateV29(tx *Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS board_reads (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	read_at INTEGER NOT NULL,
	reader_role TEXT NOT NULL,
	reader_id TEXT NOT NULL,
	reader_label TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL,
	repo TEXT NOT NULL COLLATE NOCASE,
	issue INTEGER NOT NULL,
	target_repo TEXT NOT NULL COLLATE NOCASE,
	target_issue INTEGER NOT NULL,
	query TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS board_reads_reader_idx ON board_reads(reader_role,reader_id,read_at,id);
CREATE TABLE IF NOT EXISTS board_read_posts (
	read_id INTEGER NOT NULL REFERENCES board_reads(id),
	position INTEGER NOT NULL,
	post_id INTEGER NOT NULL,
	PRIMARY KEY (read_id, position)
);
CREATE INDEX IF NOT EXISTS board_read_posts_post_idx ON board_read_posts(post_id,read_id);`)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`PRAGMA user_version = 29`)
	return err
}

func migrateV30(tx *Tx) error {
	var present bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('task_actors') WHERE name='worker_identity')`).Scan(&present); err != nil {
		return err
	}
	if !present {
		if _, err := tx.Exec(`ALTER TABLE task_actors ADD COLUMN worker_identity TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS worker_history ON task_actors(worker_identity,created_at DESC);
		CREATE UNIQUE INDEX IF NOT EXISTS one_open_worker_assignment ON task_actors(worker_identity)
		WHERE worker_identity<>'' AND state<>'closed';
		CREATE TABLE IF NOT EXISTS worker_profiles (
			identity TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '' COLLATE NOCASE, intro TEXT NOT NULL DEFAULT ''
		);
		CREATE UNIQUE INDEX IF NOT EXISTS worker_names ON worker_profiles(name) WHERE name<>'';
		CREATE TABLE IF NOT EXISTS worker_recommendations (
			id INTEGER PRIMARY KEY, identity TEXT NOT NULL, task_id TEXT NOT NULL REFERENCES tasks(id),
			reason TEXT NOT NULL, created_at INTEGER NOT NULL, decided_at INTEGER,
			status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','declined'))
		);
		CREATE UNIQUE INDEX IF NOT EXISTS worker_pending ON worker_recommendations(identity,task_id) WHERE status='pending';
		CREATE INDEX IF NOT EXISTS worker_decisions ON worker_recommendations(status,id DESC);
		PRAGMA user_version = 30;`)
	return err
}

// migrateV31 adds the durable external-wait substrate (issue #454), all
// additive. external_wait_json holds the client-facing overlay of a parked
// task ({phase,class,reason,attempts,first_failed_at,next_attempt_at}) while
// the task stays in the legacy `queued` state; an empty column preserves the
// absence of a wait on legacy rows. wait_episode_json is the internal
// episode {class,cause,attempts,first_failed_at,notice_at} that survives
// admission — a claim is an attempt, not recovery — so consecutive failures
// escalate the schedule and the once-per-episode notice clock keeps
// running; wait_next_attempt_at (nanoseconds, 0 when not waiting) is the
// claim-path due gate column. wait_cause_groups persists the needs-human
// notification group identity (the normalized actionable cause) and
// membership across restarts. The step was previously published at version
// 29 in the issue-454 candidate lineage and moves to 31 because dev v29/v30
// now own the board read history (#464) and Worker identity/history (#466)
// migrations; the guarded column/table steps keep databases from the earlier
// candidate lineage from re-adding wait substrate they already carry. A
// database stamped by a pre-merge candidate build at or above the
// candidate's own v30 ascends without dev's Worker identity/history
// substrate — those builds were never published, production dev migration
// boundaries are authoritative, and every genuine dev v29/v30 database
// converges to the full terminal schema.
func migrateV31(tx *Tx) error {
	for _, column := range []struct{ name, definition string }{
		{"external_wait_json", "TEXT NOT NULL DEFAULT ''"},
		{"wait_episode_json", "TEXT NOT NULL DEFAULT ''"},
		{"wait_next_attempt_at", "INTEGER NOT NULL DEFAULT 0"},
	} {
		missing, err := taskColumnMissing(tx, column.name)
		if err != nil {
			return err
		}
		if missing {
			if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN " + column.name + " " + column.definition); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS wait_cause_groups (
		group_key TEXT PRIMARY KEY,
		class TEXT NOT NULL,
		cause TEXT NOT NULL,
		members_json TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	_, err := tx.Exec("PRAGMA user_version = 31")
	return err
}

// migrateV32 adds the durable audit redelivery substrate (issue #454), all
// additive: one new table, no changes to audit_events, audit_comments or any
// stored row. audit_attempts retains one row per claimed milestone write
// stage (the native PR review and its companion issue comment stay
// independently durable), opened in the same transaction that claims the
// milestone, holding the already-sanitized evidence, routing metadata and
// the progress state {state,attempts,first_failed_at,next_attempt_at,cause,
// phase}. Claims journaled by pre-32 binaries carry no payload anywhere;
// the migration deliberately fabricates no attempt rows for them, so an old
// missing payload is never re-attempted and those identities stay terminal
// tombstones through the journal gate alone. The step was previously
// published at version 30 in the issue-454 candidate lineage and moves to
// 32 behind the dev v29/v30 board read history (#464) and Worker
// identity/history (#466) migrations.
func migrateV32(tx *Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS audit_attempts (
		task_id TEXT NOT NULL REFERENCES tasks(id),
		marker_key TEXT NOT NULL,
		stage TEXT NOT NULL,
		kind TEXT NOT NULL,
		pr_number INTEGER NOT NULL DEFAULT 0,
		head_sha TEXT NOT NULL DEFAULT '',
		round INTEGER NOT NULL DEFAULT 0,
		decision TEXT NOT NULL DEFAULT '',
		evidence_json TEXT NOT NULL DEFAULT '',
		version INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL DEFAULT '',
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at INTEGER NOT NULL DEFAULT 0,
		first_failed_at INTEGER NOT NULL DEFAULT 0,
		cause TEXT NOT NULL DEFAULT '',
		phase TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (task_id, marker_key, stage)
	)`); err != nil {
		return err
	}
	_, err := tx.Exec("PRAGMA user_version = 32")
	return err
}

// migrateV33 closes the attentions that merged and cancelled tasks had kept
// open: before saveTask closed them with the state, such rows outlived their
// task and were still polled for an answer. The row comes out as the one
// saveTask writes: no channel and no reply, so nothing reads it as a person's
// answer. A row a legacy repair reopened still carries the channel and the
// reply of its earlier closure, and they leave with it. A task that is still
// waiting keeps its attention.
func migrateV33(tx *Tx) error {
	if _, err := tx.Exec(`UPDATE attentions SET status='resolved',resolved_by_channel='',response_text='',resolved_at=?
		WHERE status='open' AND task_id IN (SELECT id FROM tasks WHERE state IN (?,?))`,
		ns(time.Now().UTC()), Merged, Cancelled); err != nil {
		return err
	}
	_, err := tx.Exec("PRAGMA user_version = 33")
	return err
}

func migrateV34(tx *Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS board_quotes (
	post_id INTEGER NOT NULL REFERENCES board_posts(id),
	position INTEGER NOT NULL,
	quoted_post_id INTEGER NOT NULL REFERENCES board_posts(id) CHECK(quoted_post_id < post_id),
	PRIMARY KEY (post_id, position)
);
CREATE INDEX IF NOT EXISTS board_quotes_source_idx ON board_quotes(quoted_post_id, post_id);
PRAGMA user_version = 34;`)
	return err
}

// migrateV35 adds the partial-delivery record of a task. An empty value is an
// ordinary delivery; the column is added in place so every existing row keeps
// its meaning.
func migrateV35(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "partial_delivery_json")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN partial_delivery_json TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 35")
	return err
}

// migrateV36 adds the delivery history of a task's finished partial-delivery
// rounds. An empty value is a task without earlier rounds; the column is
// added in place so every existing row keeps its meaning.
func migrateV36(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "delivery_history_json")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN delivery_history_json TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 36")
	return err
}

// migrateV39 adds the durable hosted-CI wait record of a task (issue #515),
// all additive. ci_wait_json is empty on rows never parked for hosted CI.
// The record is the internal wait bookkeeping distinct from the #454
// external-wait overlay: a hosted-CI wait is healthy progress, not an
// outage, so it never produces task.wait_notice events, needs-human cause
// groups or a retry-now change. Admission still consumes the parked wait
// through the existing wait_next_attempt_at due gate.
func migrateV39(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "ci_wait_json")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN ci_wait_json TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 39")
	return err
}

// migrateV37 creates the intake materials table of the intake pipeline
// (dev, issue #515 scope: intake material). Kept at v37 as published on
// dev; the hosted-CI wait column lands at v39 on top of it.
func migrateV37(tx *Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS intake_materials (
		id TEXT PRIMARY KEY,
		intake_id TEXT REFERENCES intake_sessions(id) ON DELETE CASCADE,
		parent_id TEXT REFERENCES intake_materials(id) ON DELETE CASCADE,
		role TEXT NOT NULL DEFAULT 'original',
		name TEXT NOT NULL,
		content_type TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		sha256 TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'received',
		locator TEXT NOT NULL DEFAULT '',
		owner TEXT NOT NULL DEFAULT '',
		repo TEXT NOT NULL DEFAULT '',
		create_key TEXT NOT NULL DEFAULT '',
		connector TEXT NOT NULL DEFAULT '',
		conversation TEXT NOT NULL DEFAULT '',
		requester TEXT NOT NULL DEFAULT '',
		upload_key TEXT NOT NULL DEFAULT '',
		version INTEGER NOT NULL DEFAULT 1,
		author TEXT NOT NULL DEFAULT '',
		data BLOB NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_intake_materials_intake ON intake_materials(intake_id, created_at);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_intake_materials_intake_op ON intake_materials(intake_id, upload_key) WHERE intake_id IS NOT NULL;
	CREATE UNIQUE INDEX IF NOT EXISTS idx_intake_materials_web_op ON intake_materials(owner, create_key, repo COLLATE NOCASE, upload_key) WHERE create_key <> '';
	CREATE UNIQUE INDEX IF NOT EXISTS idx_intake_materials_channel_op ON intake_materials(connector, conversation, requester, repo COLLATE NOCASE, upload_key) WHERE create_key = '' AND repo <> '';
	PRAGMA user_version = 37;`)
	return err
}

// migrateV40 adds the durable CI rerun recovery journal slot of a task
// (issue #517). The column is an opaque JSON record owned by the runner
// stage; the store reads and writes it verbatim. An empty value is a task
// without a journal, matching the migration default, so every legacy row
// keeps its meaning and reads as empty. It appends the ordinary
// older-version path on top of the published #515 hosted-CI wait v39, so
// a v39 database from either published side gains the journal column
// without touching existing rows.
func migrateV40(tx *Tx) error {
	missing, err := taskColumnMissing(tx, "ci_rerun_json")
	if err != nil {
		return err
	}
	if missing {
		if _, err := tx.Exec("ALTER TABLE tasks ADD COLUMN ci_rerun_json TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	_, err = tx.Exec("PRAGMA user_version = 40")
	return err
}

func migrateV3(tx *Tx) error {
	if _, err := tx.Exec(migrationV3); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT repo,json_remove(config_json,'$.max_worker_calls_per_task','$.max_lead_resumes'),etag
		FROM repo_overrides WHERE CASE WHEN json_valid(config_json) THEN
			json_type(config_json,'$.max_worker_calls_per_task') IS NOT NULL OR json_type(config_json,'$.max_lead_resumes') IS NOT NULL
			ELSE 0 END`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type override struct{ repo, payload, etag string }
	var updates []override
	for rows.Next() {
		var row override
		if err := rows.Scan(&row.repo, &row.payload, &row.etag); err != nil {
			return err
		}
		updates = append(updates, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, row := range updates {
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(row.payload)))
		if err := tx.PutOverride(row.repo, row.etag, Override{Payload: []byte(row.payload), ETag: etag}); err != nil {
			return err
		}
	}
	return nil
}

// migrateV42 defers unstarted legacy tasks for the scanner to re-read before
// any claim. A subsequent scan uses the current GitHub labels, never a past
// conversation. No remote writes take place during a schema upgrade.
func migrateV42(tx *Tx) error {
	const recheck = `INSERT OR IGNORE INTO deferred_issues(repo,issue_key)
		SELECT tasks.repo,tasks.issue_key FROM tasks
		JOIN discovery_cursors c ON c.repo=tasks.repo
		WHERE ` + unadmittedTask + ` AND tasks.issue_key IN `
	for _, table := range []string{"issue_bindings", "task_specs"} {
		var legacy bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name='create_only')`, table).Scan(&legacy); err != nil {
			return err
		}
		if !legacy {
			continue
		}
		if _, err := tx.Exec(recheck + `(SELECT issue_key FROM ` + table + ` WHERE create_only!=0)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`ALTER TABLE ` + table + ` DROP COLUMN create_only`); err != nil {
			return err
		}
	}
	// Older installations may only have the original conversation. Preserve
	// an unposted draft's requested label as part of that one write.
	if _, err := tx.Exec(recheck + `(SELECT json_extract(CAST(data AS TEXT),'$.issue_key') FROM intake_sessions
		WHERE json_valid(CAST(data AS TEXT)) AND json_extract(CAST(data AS TEXT),'$.create_only')=1)`); err != nil {
		return err
	}
	// Before the draft existed the Web button stored its choice separately
	// from the confirmation text. Keep both on the original approving turn.
	_, err := tx.Exec(`
		UPDATE intake_sessions
		SET data=CAST(json_remove(
			CASE
				WHEN json_extract(CAST(data AS TEXT),'$.create_only') IS NOT 1
					OR COALESCE(json_extract(CAST(data AS TEXT),'$.issue_key'),'')!=''
				THEN CAST(data AS TEXT)
				WHEN json_type(CAST(data AS TEXT),'$.lead_draft')='object'
				THEN json_set(CAST(data AS TEXT),'$.lead_draft.labels',json_array('clickvibe:ignore'))
				WHEN json_extract(CAST(data AS TEXT),'$.pending')='summary'
				THEN COALESCE((
					SELECT json_set(CAST(data AS TEXT),m.fullkey||'.text',
						COALESCE(json_extract(m.value,'$.text'),'')||char(10)||'只建单，暂缓执行')
					FROM json_each(CAST(data AS TEXT),'$.messages') AS m
					WHERE json_extract(m.value,'$.role')='user'
					  AND json_extract(m.value,'$.id')=NULLIF(json_extract(CAST(data AS TEXT),'$.approved_id'),'')
				), CAST(data AS TEXT))
				ELSE CAST(data AS TEXT)
			END, '$.create_only') AS BLOB)
		WHERE json_valid(CAST(data AS TEXT)) AND json_type(CAST(data AS TEXT),'$.create_only') IS NOT NULL;
		PRAGMA user_version=42;`)
	return err
}
