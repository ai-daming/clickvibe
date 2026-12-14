package store

import (
	"context"
	"fmt"
	"strings"
)

// dashboardSchema backs the durable group attention dashboard (issue #243):
// one guarded row per enabled (bot, chat_id) route — lifecycle state, Feishu
// message id, content fingerprints and the one-shot pin marker. It is a
// shared constant so it is created exactly one way in two places: appended
// to baseSchema (fresh databases and ascending migrations) and re-applied
// idempotently by EnsureDashboardSchema for databases already stamped at the
// current schema version by an earlier binary, whose migrate() already ran
// without this table.
const dashboardSchema = `
CREATE TABLE IF NOT EXISTS dashboard_cards (
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'absent',
	generation TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	content_hash TEXT NOT NULL DEFAULT '',
	content TEXT NOT NULL DEFAULT '',
	pending_hash TEXT NOT NULL DEFAULT '',
	pending_content TEXT NOT NULL DEFAULT '',
	pin_state TEXT NOT NULL DEFAULT 'pending',
	cause TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (bot, chat_id)
);
`

// The topic_messages table (issue #417) backs the monotonic topic timeline:
// the local observation order of messages the Bridge delivered or admitted
// for one topic. Rows exist only for actually posted messages — PATCH
// receipts, silent coalesced rows, parked sends and reactions never appear —
// so a card's position never moves after its creation and visible
// non-progress messages can be compared against it by insertion id. Root
// and thread aliases are stored on every row so either locator identifies
// the topic; other topics in the same chat never match.

// baseSchema is created inside a single transaction. Every statement is
// idempotent so reopening an existing database preserves all records. The
// dashboard DDL rides along so brand-new and migrated databases always gain
// it in the same transaction that stamps the version. Every statement is
// idempotent so reopening an existing database preserves all records.
const baseSchema = `
CREATE TABLE IF NOT EXISTS inbound_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	bot TEXT NOT NULL,
	event_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	payload BLOB NOT NULL,
	status TEXT NOT NULL DEFAULT 'pending',
	created_at INTEGER NOT NULL,
	UNIQUE (bot, event_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS inbound_message_dedup
	ON inbound_events (bot, message_id);
CREATE INDEX IF NOT EXISTS inbound_pending ON inbound_events (status, id);

CREATE TABLE IF NOT EXISTS intakes (
	id TEXT PRIMARY KEY,
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	repo TEXT NOT NULL,
	root_message_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	requester_open_id TEXT NOT NULL,
	state TEXT NOT NULL,
	issue_key TEXT NOT NULL DEFAULT '',
	duplicate_issue_key TEXT NOT NULL DEFAULT '',
	promotion_phase TEXT NOT NULL DEFAULT '',
	manual_attachment_names TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS intake_root
	ON intakes (bot, chat_id, root_message_id) WHERE root_message_id != '';
CREATE INDEX IF NOT EXISTS intake_thread_lookup
	ON intakes (bot, chat_id, thread_id) WHERE thread_id != '';
CREATE INDEX IF NOT EXISTS intake_state ON intakes (state, id);

CREATE TABLE IF NOT EXISTS intake_messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	intake_id TEXT NOT NULL REFERENCES intakes(id),
	message_id TEXT NOT NULL DEFAULT '',
	sender_open_id TEXT NOT NULL DEFAULT '',
	role TEXT NOT NULL,
	text TEXT NOT NULL DEFAULT '',
	intent TEXT NOT NULL DEFAULT '',
	handled INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	UNIQUE (intake_id, message_id)
);
CREATE INDEX IF NOT EXISTS intake_messages_pending
	ON intake_messages (intake_id, handled, id);

CREATE TABLE IF NOT EXISTS attachments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	intake_id TEXT NOT NULL REFERENCES intakes(id),
	message_id TEXT NOT NULL,
	file_type TEXT NOT NULL,
	file_name TEXT NOT NULL,
	display_name TEXT NOT NULL DEFAULT '',
	local_path TEXT NOT NULL,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	upload_state TEXT NOT NULL DEFAULT 'pending',
	asset_url TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	UNIQUE (intake_id, message_id, local_path)
);
CREATE INDEX IF NOT EXISTS attachments_for_intake ON attachments (intake_id, id);

CREATE TABLE IF NOT EXISTS thread_bindings (
	issue_key TEXT PRIMARY KEY,
	daemon_node_id TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL DEFAULT '',
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	root_message_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	requester_open_id TEXT NOT NULL DEFAULT '',
	last_notified_state TEXT NOT NULL DEFAULT '',
	last_attention_id INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS binding_root
	ON thread_bindings (bot, chat_id, root_message_id) WHERE root_message_id != '';
CREATE UNIQUE INDEX IF NOT EXISTS binding_thread
	ON thread_bindings (bot, chat_id, thread_id) WHERE thread_id != '';
CREATE INDEX IF NOT EXISTS binding_task ON thread_bindings (daemon_node_id, task_id);

CREATE TABLE IF NOT EXISTS deferred_tasks (
	node_id TEXT NOT NULL,
	task_id TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (node_id, task_id)
);

-- Root-topic reaction state per bound issue, keyed by the reaction target
-- (bot, root_message_id): the desired emoji, the applied emoji with its
-- feishu reaction id, and the claim state idle | sending | uncertain.
-- issue_key is unique: one binding root tracks one issue.
CREATE TABLE IF NOT EXISTS root_reactions (
	bot TEXT NOT NULL,
	root_message_id TEXT NOT NULL,
	issue_key TEXT NOT NULL,
	desired_emoji TEXT NOT NULL DEFAULT '',
	applied_emoji TEXT NOT NULL DEFAULT '',
	reaction_id TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL DEFAULT 'idle',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (bot, root_message_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS root_reaction_issue
	ON root_reactions (issue_key);

-- Desired root reactions staged by issue key while the Daemon-linked
-- binding has no confirmed root_message_id yet; ClaimRootReaction
-- materializes them onto root_reactions through thread_bindings.
CREATE TABLE IF NOT EXISTS root_reaction_staging (
	issue_key TEXT PRIMARY KEY,
	desired_emoji TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS outbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	key TEXT NOT NULL UNIQUE,
	bot TEXT NOT NULL DEFAULT '',
	chat_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	root_message_id TEXT NOT NULL DEFAULT '',
	issue_key TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	payload BLOB NOT NULL,
	root INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'pending',
	first_attempt_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS outbox_pending ON outbox (status, id);

-- Confirmed attention-notice receipt lookup (issue #440): the inbound fence
-- that keeps a superseded notice's reply from answering a newer attention
-- resolves a Feishu parent_id to the durable receipt the Bridge itself
-- completed (status sent with the attention journal payload). The partial
-- index covers exactly that probe — one sent row per delivered bot message
-- id — so fence lookups stay exact index hits on the inbound path.
CREATE INDEX IF NOT EXISTS outbox_notice_receipt
	ON outbox (bot, chat_id, message_id) WHERE status = 'sent' AND message_id != '';

CREATE TABLE IF NOT EXISTS actions (
	key TEXT PRIMARY KEY,
	payload BLOB NOT NULL,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sse_cursors (
	node_id TEXT PRIMARY KEY,
	last_event_id TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);

-- Permanent dispatch claims for the scheduled attention digest (issue
-- #242). One insert-once row per (bot, chat_id, canonical repo, window
-- identity); the window identity is the civil local date + trigger wall
-- clock encoded as a UTC wall-clock time, so it is stable across restarts,
-- timezone database updates and repeated (fall-back) wall-clock windows.
-- Existence alone is the suppression rule: exactly the caller that created
-- a row may attempt that window's single card POST, and every uncertain
-- outcome leaves the row in place — so a crash or unknown result can never
-- be followed by another post for the same window. There are no resume
-- states and no persisted render bodies.
CREATE TABLE IF NOT EXISTS digest_claims (
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	repo TEXT NOT NULL,
	window_start_ms INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (bot, chat_id, repo, window_start_ms)
);
` + dashboardSchema + topicMessagesSchema + waitCauseGroupsSchema

// waitCauseGroupsSchema backs the durable needs-human cause-group state
// (issue #455): the bridge's per-group memory of class, cause, the full
// member list and the creation event whose id derives the stable delivery
// identity. It rides on baseSchema so brand-new and ascending-migrated
// databases gain it with the version stamp; databases already stamped at
// the current version by an earlier binary are upgraded idempotently by
// ensureWaitCauseGroupsSchema on writable Open — the same additive pattern
// as the topic timeline and the notice receipt index.
const waitCauseGroupsSchema = `
CREATE TABLE IF NOT EXISTS wait_cause_groups (
	group_key TEXT PRIMARY KEY,
	class TEXT NOT NULL DEFAULT '',
	cause TEXT NOT NULL DEFAULT '',
	members_json TEXT NOT NULL DEFAULT '[]',
	creation_event TEXT NOT NULL DEFAULT '',
	notice_keys_json TEXT NOT NULL DEFAULT '[]',
	last_event TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS remote_spec_watches (
	session_id TEXT PRIMARY KEY,
	node_id TEXT NOT NULL,
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	root_message_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	repo TEXT NOT NULL DEFAULT '',
	requester TEXT NOT NULL DEFAULT '',
	issue_key TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS remote_spec_watch_topic
	ON remote_spec_watches (bot, chat_id, root_message_id);
`

// ensureWaitCauseGroupsSchema re-applies the wait_cause_groups DDL inside
// an existing writable open and adds the last_event column additively
// (duplicate-column errors are the already-migrated case). last_event is
// the node-local SSE event id of the newest processed group event (issue
// #455 release hardening): a replayed or out-of-order older event must
// never move membership backwards, reissue a notice or cancel a live
// group. Databases created by the unreleased ee0e3f8a candidate carry
// node-unscoped rows without last_event; those rows are orphaned by the
// node-scoped state keys and are never read again.
func ensureWaitCauseGroupsSchema(tx *Tx) error {
	if _, err := tx.Exec(waitCauseGroupsSchema); err != nil {
		return err
	}
	_, err := tx.Exec("ALTER TABLE wait_cause_groups ADD COLUMN last_event TEXT NOT NULL DEFAULT ''")
	if err != nil && strings.Contains(err.Error(), "duplicate column name") {
		err = nil
	}
	return err
}

// topicMessagesSchema backs the monotonic execution-card topic timeline
// (issue #417): one row per delivered (posted, never PATCHed) topic message
// the Bridge itself observed. It rides on baseSchema so brand-new and
// ascending-migrated databases gain it with the version stamp; databases
// already stamped at version 2 by an earlier binary are upgraded
// idempotently by ensureTopicTimelineSchema on writable Open — the same
// additive pattern as dashboard_cards and the Intake outbox indexes.
const topicMessagesSchema = `
CREATE TABLE IF NOT EXISTS topic_messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	bot TEXT NOT NULL,
	chat_id TEXT NOT NULL,
	root_id TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL,
	card INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	remote_created_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS topic_message_id
	ON topic_messages (bot, message_id);
CREATE INDEX IF NOT EXISTS topic_message_root
	ON topic_messages (bot, chat_id, root_id, id);
CREATE INDEX IF NOT EXISTS topic_message_thread
	ON topic_messages (bot, chat_id, thread_id, id);
`

// ensureTopicTimelineSchema re-applies the topic_messages DDL inside an
// existing writable open so pre-#417 databases gain the table without a
// snapshot-bearing version bump, and already-created tables gain the
// remote_created_at column additively (duplicate-column errors are the
// already-migrated case). Every statement is idempotent.
func ensureTopicTimelineSchema(tx *Tx) error {
	if _, err := tx.Exec(topicMessagesSchema); err != nil {
		return err
	}
	_, err := tx.Exec("ALTER TABLE topic_messages ADD COLUMN remote_created_at INTEGER NOT NULL DEFAULT 0")
	if err != nil && strings.Contains(err.Error(), "duplicate column name") {
		err = nil
	}
	return err
}

// TopicMessagesSchemaRecovery re-creates the topic_messages table after a
// dropped table in tests; production opens always run ensure.
func TopicMessagesSchemaRecovery() string { return topicMessagesSchema }

// noticeReceiptIndexSchema is the confirmed attention-notice receipt index
// (issue #440). It rides on baseSchema so brand-new and ascending-migrated
// databases gain it with the version stamp; databases already stamped at the
// current version by an earlier binary gain it idempotently through
// ensureNoticeReceiptIndex on writable Open — the same additive pattern as
// the topic timeline and the Intake outbox indexes, without a
// snapshot-bearing version bump.
const noticeReceiptIndexSchema = `
CREATE INDEX IF NOT EXISTS outbox_notice_receipt
	ON outbox (bot, chat_id, message_id) WHERE status = 'sent' AND message_id != '';
`

// ensureNoticeReceiptIndex re-applies the notice receipt index DDL inside an
// existing writable open. The statement is idempotent.
func ensureNoticeReceiptIndex(tx *Tx) error {
	_, err := tx.Exec(noticeReceiptIndexSchema)
	return err
}

// These indexes are compatible with older v2 binaries. Writable Open installs
// them even when no versioned migration is needed.
const intakeOutboxIndexes = `
CREATE INDEX IF NOT EXISTS outbox_intake_card_anchor
	ON outbox (` + intakeCardAnchorExpr + `, bot, chat_id, ` + intakeReplyToExpr + `)
	WHERE ` + intakeCardAnchorExpr + ` IS NOT NULL;
CREATE INDEX IF NOT EXISTS outbox_intake_final_anchor
	ON outbox (` + intakeFinalAnchorExpr + `, bot, chat_id, ` + intakeReplyToExpr + `)
	WHERE ` + intakeFinalAnchorExpr + ` IS NOT NULL;
`

func installIntakeOutboxIndexes(tx *Tx) error {
	_, err := tx.Exec(intakeOutboxIndexes)
	return err
}

// migrate applies the schema transactionally; existing data is untouched.
// Post-create migrations must each be idempotent: ALTER TABLE ADD COLUMN is
// retried until the duplicate-column error clears, and the duplicated
// outbox (status,id) index is dropped in favor of outbox_pending.
//
// The attachment upload columns back the explicit upload state model: every
// pre-existing attachment row was recorded before any upload attempt, so it
// deterministically lands in upload_state='pending' with an empty asset_url.
// display_name backfills empty: pre-existing rows keep working on their
// stored local file_name alone.
//
// The promotion journal columns (promotion_phase, manual_attachment_names)
// back the pre-create / issue-create dispatch markers. Existing rows migrate
// with an empty phase and empty snapshot: an empty phase means the promotion
// journal is unavailable for that (older) attempt and is never invented.
//
// The root reaction tables (root_reactions, root_reaction_staging) back the
// durable desired/applied emoji state for issue topics. They are created
// idempotently by baseSchema, so pre-#228 databases gain them during this
// transaction without any change to existing rows. Read-only opens skip
// the migration.
//
// The digest_claims table (schema version 2, issue #242) backs the
// scheduled attention digest with a permanent insert-once dispatch claim
// per bot/chat/repo/window. It is created idempotently by baseSchema, so
// version-1 databases gain it during this transaction (after a snapshot)
// without any change to existing rows.
//
// The dashboard_cards table (issue #243) backs the durable group attention
// dashboard with one guarded row per enabled (bot, chat) route: lifecycle
// state, Feishu message id, content fingerprints and the one-shot pin
// marker. It rides on baseSchema (see dashboardSchema): brand-new and
// ascending-migrated databases gain it with the version stamp, while
// databases already stamped at the current version by an earlier binary are
// upgraded idempotently by EnsureDashboardSchema when the enabled dashboard
// worker starts.
//
// The topic_messages table (issue #417) rides on baseSchema and is
// re-applied idempotently by ensureTopicTimelineSchema on writable opens of
// databases already stamped at the current version by an earlier binary
// (see topicMessagesSchema). Its remote_created_at column rides additively
// the same way (issue #417 review): pre-existing rows keep the default 0,
// which marks created_at as a local observation instant, so no evidence is
// backfilled or repainted.
// On success the authoritative schemaVersion is stamped; the surrounding
// transaction rolls both the DDL and the stamp back on any failure, so a
// failed migration never advances the version.
func (s *Store) migrate() error {
	return s.Change(context.Background(), func(tx *Tx) error {
		if _, err := tx.Exec(baseSchema); err != nil {
			return err
		}
		if _, err := tx.Exec(
			"ALTER TABLE intakes ADD COLUMN duplicate_issue_key TEXT NOT NULL DEFAULT ''"); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
		if _, err := tx.Exec(
			"ALTER TABLE attachments ADD COLUMN upload_state TEXT NOT NULL DEFAULT 'pending'"); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
		if _, err := tx.Exec(
			"ALTER TABLE attachments ADD COLUMN asset_url TEXT NOT NULL DEFAULT ''"); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
		if _, err := tx.Exec(
			"ALTER TABLE attachments ADD COLUMN display_name TEXT NOT NULL DEFAULT ''"); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
		if _, err := tx.Exec(
			"ALTER TABLE intakes ADD COLUMN promotion_phase TEXT NOT NULL DEFAULT ''"); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
		if _, err := tx.Exec(
			"ALTER TABLE intakes ADD COLUMN manual_attachment_names TEXT NOT NULL DEFAULT ''"); err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return err
			}
		}
		if _, err := tx.Exec("DROP INDEX IF EXISTS outbox_parked"); err != nil {
			return err
		}
		// The duplicate-issue column is a candidate hint, not an identity:
		// several intake topics in one chat may legitimately reference the
		// same prior issue, so the historical unique partial index is dropped.
		if _, err := tx.Exec("DROP INDEX IF EXISTS intake_dup_issue"); err != nil {
			return err
		}
		if err := installIntakeOutboxIndexes(tx); err != nil {
			return fmt.Errorf("install Intake outbox indexes: %s", RootReactionPersistenceCause(err))
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return err
		}
		return nil
	})
}
