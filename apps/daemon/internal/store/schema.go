package store

import (
	"context"
	"fmt"
)

const schema = `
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
PRAGMA user_version = 1;
`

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
			_, err := tx.Exec(schema)
			return err
		case 1:
			return nil
		default:
			return fmt.Errorf("unsupported database schema version %d", version)
		}
	})
}
