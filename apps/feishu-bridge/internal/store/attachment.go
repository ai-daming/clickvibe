package store

import (
	"context"
	"errors"
	"time"
)

// Attachment records one downloaded Feishu image or file belonging to an
// intake message.
type Attachment struct {
	IntakeID  string    `json:"intake_id"`
	MessageID string    `json:"message_id"`
	FileType  string    `json:"file_type"`
	FileName  string    `json:"file_name"`
	LocalPath string    `json:"local_path"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
}

const attachmentColumns = "id,intake_id,message_id,file_type,file_name,local_path,size_bytes,created_at"

func scanAttachment(row rowScanner) (Attachment, error) {
	var a Attachment
	var id int
	var created int64
	if err := row.Scan(&id, &a.IntakeID, &a.MessageID, &a.FileType, &a.FileName,
		&a.LocalPath, &a.SizeBytes, &created); err != nil {
		return Attachment{}, ifMissing(err)
	}
	a.CreatedAt = fromMS(created)
	return a, nil
}

// AddAttachment records an attachment; re-adding the same intake/message/
// path is silently idempotent. Rows keep insertion order so callers can
// reconstruct chronology.
func (s *Store) AddAttachment(ctx context.Context, a Attachment) error {
	switch {
	case a.IntakeID == "", a.MessageID == "", a.FileType == "", a.LocalPath == "":
		return errors.New("add attachment requires intake, message, file type and local path")
	}
	return s.Change(ctx, func(tx *Tx) error {
		if _, err := readIntakeTx(tx, a.IntakeID); err != nil {
			return err
		}
		var seen int
		if err := tx.QueryRow(
			"SELECT COUNT(*) FROM attachments WHERE intake_id=? AND message_id=? AND local_path=?",
			a.IntakeID, a.MessageID, a.LocalPath).Scan(&seen); err != nil {
			return err
		}
		if seen > 0 {
			return nil
		}
		_, err := tx.Exec(
			"INSERT INTO attachments (intake_id,message_id,file_type,file_name,local_path,size_bytes,created_at)"+
				" VALUES (?,?,?,?,?,?,?)",
			a.IntakeID, a.MessageID, a.FileType, a.FileName, a.LocalPath, a.SizeBytes, ms(s.now()))
		return err
	})
}

// Attachments lists an intake's attachments in insertion order.
func (s *Store) Attachments(ctx context.Context, intakeID string) ([]Attachment, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+attachmentColumns+" FROM attachments WHERE intake_id=? ORDER BY id", intakeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
