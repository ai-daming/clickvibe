package store

import (
	"context"
	"database/sql"
)

// GitHubActiveFeedbackTasks lists the tasks eligible to consume GitHub
// comment feedback: an active lifecycle state (running or reviewing), a
// bound source issue, and no open attention — an open attention owns
// routing until it is resolved, so such a task is not offered here. The
// sweep order is by task id for deterministic processing.
func (s *Store) GitHubActiveFeedbackTasks(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+taskFields+` FROM tasks
		WHERE state IN ('`+Running+`','`+Reviewing+`') AND issue_number>0 AND
		NOT EXISTS (SELECT 1 FROM attentions WHERE attentions.task_id=tasks.id AND status='open')
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return collectTasks(rows)
}

// githubTaskCommentReceiptsQuery unions the historical per-attention
// receipts joined through attentions.task_id with the task-scoped receipts.
const githubTaskCommentReceiptsQuery = `SELECT comment_id FROM attention_comment_receipts
	WHERE attention_id IN (SELECT id FROM attentions WHERE task_id=?)
	UNION
	SELECT comment_id FROM github_task_comment_receipts WHERE task_id=?`

// scanCommentReceipts drains the union rows into a set for dedupe checks.
// A task without any receipts returns an empty map, not an error.
func scanCommentReceipts(rows *sql.Rows, err error) (map[int64]struct{}, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	receipts := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		receipts[id] = struct{}{}
	}
	return receipts, rows.Err()
}

// GitHubTaskCommentReceipts returns every comment id already consumed as
// feedback for one task, as a set for dedupe checks.
func (s *Store) GitHubTaskCommentReceipts(ctx context.Context, taskID string) (map[int64]struct{}, error) {
	return scanCommentReceipts(s.db.QueryContext(ctx, githubTaskCommentReceiptsQuery, taskID, taskID))
}

// GitHubTaskCommentReceipts is the transaction-scoped read backing the
// legacy v14 backfill: the same union as the Store variant, taken inside a
// Store.Change so the listing and the receipts it settles are bound in one
// atomic commit.
func (tx *Tx) GitHubTaskCommentReceipts(taskID string) (map[int64]struct{}, error) {
	return scanCommentReceipts(tx.Query(githubTaskCommentReceiptsQuery, taskID, taskID))
}

// LegacyGitHubCommentAttentions lists stored GitHub resolutions that have
// no comment receipt, including blockers reopened for Lead dialogue. The
// caller can reconstruct receipt IDs in the same transaction.
func (tx *Tx) LegacyGitHubCommentAttentions(taskID, channel string) ([]Attention, error) {
	rows, err := tx.Query("SELECT "+attentionFields+` FROM attentions
		WHERE task_id=? AND resolved_by_channel=? AND status IN ('resolved','open') AND
		response_text<>'' AND resolved_at>0 AND
		NOT EXISTS (SELECT 1 FROM attention_comment_receipts WHERE attention_id=attentions.id)
		ORDER BY resolved_at,id`, taskID, channel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Attention
	for rows.Next() {
		attention, err := readAttention(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, attention)
	}
	return result, rows.Err()
}

// RecordGitHubTaskComment deduplicates a GitHub comment across the whole
// task, including comments previously settled through an Attention.
func (tx *Tx) RecordGitHubTaskComment(taskID string, commentID int64) (bool, error) {
	result, err := tx.Exec(`INSERT INTO github_task_comment_receipts(task_id,comment_id)
		SELECT ?,? WHERE NOT EXISTS (
			SELECT 1 FROM attention_comment_receipts r JOIN attentions a ON a.id=r.attention_id
			WHERE a.task_id=? AND r.comment_id=?
		) ON CONFLICT(task_id,comment_id) DO NOTHING`, taskID, commentID, taskID, commentID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}
