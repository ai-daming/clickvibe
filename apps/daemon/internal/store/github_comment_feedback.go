package store

import "context"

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

// GitHubTaskCommentReceipts returns every comment id already consumed as
// feedback for one task: the historical per-attention receipts joined
// through attentions.task_id, combined with the task-scoped receipts, as a
// set for dedupe checks. A task without any receipts returns an empty map,
// not an error.
func (s *Store) GitHubTaskCommentReceipts(ctx context.Context, taskID string) (map[int64]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT comment_id FROM attention_comment_receipts
		WHERE attention_id IN (SELECT id FROM attentions WHERE task_id=?)
		UNION
		SELECT comment_id FROM github_task_comment_receipts WHERE task_id=?`, taskID, taskID)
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
