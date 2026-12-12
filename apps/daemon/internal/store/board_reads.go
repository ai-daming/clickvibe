package store

import (
	"context"
	"time"
)

type BoardRead struct {
	ReadAt      time.Time
	ReaderRole  string
	ReaderID    string
	ReaderLabel string
	TaskID      string
	Repo        string
	Issue       int
	TargetRepo  string
	TargetIssue int
	Query       string
	PostIDs     []int64
}

func (s *Store) InsertBoardRead(ctx context.Context, read BoardRead) error {
	return s.Change(ctx, func(tx *Tx) error {
		result, err := tx.Exec(`INSERT INTO board_reads(read_at,reader_role,reader_id,reader_label,task_id,repo,issue,target_repo,target_issue,query)
			VALUES(?,?,?,?,?,?,?,?,?,?)`,
			ns(read.ReadAt), read.ReaderRole, read.ReaderID, read.ReaderLabel, read.TaskID, read.Repo, read.Issue, read.TargetRepo, read.TargetIssue, read.Query)
		if err != nil {
			return err
		}
		readID, err := result.LastInsertId()
		if err != nil {
			return err
		}
		for position, postID := range read.PostIDs {
			if _, err := tx.Exec(`INSERT INTO board_read_posts(read_id,position,post_id) VALUES(?,?,?)`, readID, position, postID); err != nil {
				return err
			}
		}
		return nil
	})
}
