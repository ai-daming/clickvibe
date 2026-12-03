package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Attachment upload lifecycle states. Transitions are explicit and
// restricted; see TransitionAttachmentUpload. upload_unknown is only ever
// produced by crash recovery and resolves only through explicit operator
// handling of the intake (never by rearming the upload).
const (
	AttachmentPending        = "pending"
	AttachmentUploading      = "uploading"
	AttachmentUploaded       = "uploaded"
	AttachmentManualRequired = "manual_required"
	AttachmentUploadUnknown  = "upload_unknown"
)

// Attachment records one downloaded Feishu image or file belonging to an
// intake message. UploadState and AssetURL are store-owned: rows always
// start pending with an empty URL and evolve only through the explicit
// transition API.
type Attachment struct {
	ID        int64  `json:"id"`
	IntakeID  string `json:"intake_id"`
	MessageID string `json:"message_id"`
	FileType  string `json:"file_type"`
	// FileName is the local disk name: hash-prefixed, sanitized and
	// length-bounded by the transport. It is the only name ever used for
	// paths, process arguments or upload API parameters.
	FileName string `json:"file_name"`
	// DisplayName is the sender-visible Feishu resource name, preserved
	// separately from FileName purely for user-facing listings. It is
	// display-only (render-time sanitization applies) and defaults to empty
	// for legacy rows and unnamed resources.
	DisplayName string    `json:"display_name"`
	LocalPath   string    `json:"local_path"`
	SizeBytes   int64     `json:"size_bytes"`
	UploadState string    `json:"upload_state"`
	AssetURL    string    `json:"asset_url"`
	CreatedAt   time.Time `json:"created_at"`
}

const attachmentColumns = "id,intake_id,message_id,file_type,file_name,display_name,local_path,size_bytes,upload_state,asset_url,created_at"

func scanAttachment(row rowScanner) (Attachment, error) {
	var a Attachment
	var id int64
	var created int64
	if err := row.Scan(&id, &a.IntakeID, &a.MessageID, &a.FileType, &a.FileName,
		&a.DisplayName, &a.LocalPath, &a.SizeBytes, &a.UploadState, &a.AssetURL, &created); err != nil {
		return Attachment{}, ifMissing(err)
	}
	a.ID = id
	a.CreatedAt = fromMS(created)
	return a, nil
}

// ManualListName returns the sender-visible name for user-facing manual
// listings (receipts and repair reconciliation): the preserved Feishu
// display name when one was captured, falling back to the stored local
// FileName for legacy rows and unnamed resources. Display-only: the value
// is never used as a path, process argument or upload parameter.
func (a Attachment) ManualListName() string {
	if a.DisplayName != "" {
		return a.DisplayName
	}
	return a.FileName
}

// attachmentUploadTransitions is the explicit upload state model. Only a
// successful upload may carry an asset URL; every other move keeps it empty.
var attachmentUploadTransitions = map[string]map[string]bool{
	AttachmentPending: {
		AttachmentUploading:      true,
		AttachmentManualRequired: true,
	},
	AttachmentUploading: {
		AttachmentUploaded:       true,
		AttachmentManualRequired: true,
		AttachmentUploadUnknown:  true,
	},
}

// AddAttachment records an attachment; re-adding the same intake/message/
// path is silently idempotent. Rows keep insertion order so callers can
// reconstruct chronology. The upload lifecycle defaults are authoritative:
// every new row starts in the pending state with an empty asset URL,
// regardless of what the caller supplies in those fields.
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
			"INSERT INTO attachments (intake_id,message_id,file_type,file_name,display_name,local_path,size_bytes,upload_state,asset_url,created_at)"+
				" VALUES (?,?,?,?,?,?,?,?,?,?)",
			a.IntakeID, a.MessageID, a.FileType, a.FileName, a.DisplayName, a.LocalPath, a.SizeBytes,
			AttachmentPending, "", ms(s.now()))
		return err
	})
}

// TransitionAttachmentUpload performs a scoped compare-and-set on one
// attachment's upload lifecycle: the row must belong to intakeID, still be
// in the from state, and its intake must be promoting. Only the explicit
// transitions are allowed (pending -> uploading/manual_required, uploading
// -> uploaded/manual_required/upload_unknown); uploaded requires a nonempty
// asset URL and every other destination requires an empty one. GitHub URL
// trust is the caller's (adapter) responsibility. A missing attachment or
// intake is ErrNotFound; any other mismatch is ErrConflict.
func (s *Store) TransitionAttachmentUpload(ctx context.Context, intakeID string, attachmentID int64, from, to, assetURL string) error {
	if intakeID == "" || attachmentID <= 0 || from == "" || to == "" {
		return errors.New("attachment upload transition requires intake, attachment id, from and to states")
	}
	if !attachmentUploadTransitions[from][to] {
		return fmt.Errorf("%w: attachment upload transition %s -> %s is not allowed", ErrConflict, from, to)
	}
	if to == AttachmentUploaded && assetURL == "" {
		return fmt.Errorf("%w: completing attachment %d upload requires a nonempty asset URL", ErrConflict, attachmentID)
	}
	if to != AttachmentUploaded && assetURL != "" {
		return fmt.Errorf("%w: attachment %d move to %s must not carry an asset URL", ErrConflict, attachmentID, to)
	}
	return s.Change(ctx, func(tx *Tx) error {
		intake, err := readIntakeTx(tx, intakeID)
		if err != nil {
			return err
		}
		// The scoped read doubles as the existence check: an attachment id
		// belonging to another intake is simply not found here.
		var current string
		err = tx.QueryRow(
			"SELECT upload_state FROM attachments WHERE intake_id=? AND id=?",
			intakeID, attachmentID).Scan(&current)
		if err != nil {
			return ifMissing(err)
		}
		if intake.State != IntakePromoting {
			return fmt.Errorf("%w: intake %s is %s; attachment uploads move only while promoting", ErrConflict, intakeID, intake.State)
		}
		result, err := tx.Exec(
			"UPDATE attachments SET upload_state=?, asset_url=?"+
				" WHERE intake_id=? AND id=? AND upload_state=?",
			to, assetURL, intakeID, attachmentID, from)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return fmt.Errorf("%w: attachment %d is %s, want %s", ErrConflict, attachmentID, current, from)
		}
		return nil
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
