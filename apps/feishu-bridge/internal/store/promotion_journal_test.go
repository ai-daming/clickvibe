package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

// openJournalStore opens (or reopens) a real SQLite database at path so
// journal persistence can be verified across close/reopen cycles. Tests
// close handles explicitly; the temp directory outlives any leak.
func openJournalStore(t *testing.T, path string) *Store {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func mustClose(t *testing.T, db *Store) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// journalIntake seeds a collecting intake with one confirmed user message
// so ClaimPromotion passes its watermark check.
func journalIntake(t *testing.T, db *Store, id, root string) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.CreateIntake(ctx, Intake{
		ID: id, Bot: "main-bot", ChatID: "oc_group", Repo: "1B-Coach/MR-1b",
		RootMessageID: root, RequesterOpenID: "ou_requester",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddMessage(ctx, Message{IntakeID: id, MessageID: "om_confirm_" + id, Role: RoleUser, Text: "ship it"}); err != nil {
		t.Fatal(err)
	}
}

func journalPhase(t *testing.T, db *Store, id string) (string, []string) {
	t.Helper()
	in, err := db.IntakeByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return in.PromotionPhase, in.ManualAttachmentNames
}

// TestPromotionJournalPreVsPostPhase verifies the phase lifecycle on a real
// SQLite file: empty before claim, pre-create at claim, issue-create after
// the mark with the exact ordered manual list, and no duplicate writes.
func TestPromotionJournalPreVsPostPhase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	ctx := context.Background()
	db := openJournalStore(t, path)
	journalIntake(t, db, "intake-phase", "om_root_phase")

	// Fresh intakes carry no phase and no snapshot.
	if phase, names := journalPhase(t, db, "intake-phase"); phase != "" || names != nil {
		t.Fatalf("fresh intake: phase %q names %v, want empty", phase, names)
	}

	if err := db.ClaimPromotion(ctx, "intake-phase", "om_confirm_intake-phase"); err != nil {
		t.Fatal(err)
	}
	if phase, names := journalPhase(t, db, "intake-phase"); phase != PromotionPreCreate || names != nil {
		t.Fatalf("after claim: phase %q names %v, want %q with no snapshot", phase, names, PromotionPreCreate)
	}

	// The marker persists across a real close/reopen before the dispatch.
	mustClose(t, db)
	db = openJournalStore(t, path)
	if phase, _ := journalPhase(t, db, "intake-phase"); phase != PromotionPreCreate {
		t.Fatalf("after reopen: phase %q, want %q", phase, PromotionPreCreate)
	}

	want := []string{"z-fixtures.txt", "a-late-drop.png"}
	if err := db.MarkIssueCreateStarted(ctx, "intake-phase", want); err != nil {
		t.Fatal(err)
	}
	if phase, names := journalPhase(t, db, "intake-phase"); phase != PromotionIssueCreate || len(names) != 2 ||
		names[0] != want[0] || names[1] != want[1] {
		t.Fatalf("after mark: phase %q names %v, want %q %v", phase, names, PromotionIssueCreate, want)
	}

	// Duplicate marks are rejected and never rewrite the snapshot.
	if err := db.MarkIssueCreateStarted(ctx, "intake-phase", []string{"second-attempt.txt"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate mark: got %v, want ErrConflict", err)
	}
	if phase, names := journalPhase(t, db, "intake-phase"); phase != PromotionIssueCreate || len(names) != 2 || names[1] != want[1] {
		t.Fatalf("snapshot altered by duplicate mark: phase %q names %v", phase, names)
	}
	mustClose(t, db)
}

// TestPromotionJournalSnapshotSurvivesRecovery verifies that the issue-create
// marker and manual snapshot survive a restart recovery and a live
// promoting -> promotion_unknown transition, on a reopened SQLite file.
func TestPromotionJournalSnapshotSurvivesRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal-recovery.sqlite")
	ctx := context.Background()
	db := openJournalStore(t, path)
	journalIntake(t, db, "intake-recover", "om_root_recover")

	if err := db.ClaimPromotion(ctx, "intake-recover", "om_confirm_intake-recover"); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkIssueCreateStarted(ctx, "intake-recover", []string{"keep-me.txt"}); err != nil {
		t.Fatal(err)
	}

	// Restart recovery: promoting -> promotion_unknown keeps the journal.
	changed, err := db.RecoverPromotions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Fatalf("recovery changed %d intakes, want 1", changed)
	}
	mustClose(t, db)
	db = openJournalStore(t, path)
	if phase, names := journalPhase(t, db, "intake-recover"); phase != PromotionIssueCreate || len(names) != 1 || names[0] != "keep-me.txt" {
		t.Fatalf("journal lost across recovery: phase %q names %v", phase, names)
	}

	// A live transition to unknown (local store error path) also preserves
	// the journal for a second intake, without a restart.
	journalIntake(t, db, "intake-live", "om_root_live")
	if err := db.ClaimPromotion(ctx, "intake-live", "om_confirm_intake-live"); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkIssueCreateStarted(ctx, "intake-live", nil); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-live", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	// An explicit empty list is a recorded snapshot, distinct from none.
	if phase, names := journalPhase(t, db, "intake-live"); phase != PromotionIssueCreate || names == nil || len(names) != 0 {
		t.Fatalf("empty snapshot not preserved: phase %q names %#v, want %q with empty non-nil list", phase, names, PromotionIssueCreate)
	}
	mustClose(t, db)
}

// TestPromotionJournalClearedByReopenAndClaim verifies that an explicit
// reopen clears both journal fields (and converts uncertain files to
// manual_required as before) and that the next claim starts from a clean
// pre-create journal.
func TestPromotionJournalClearedByReopenAndClaim(t *testing.T) {
	ctx := context.Background()
	db := openJournalStore(t, filepath.Join(t.TempDir(), "journal-reopen.sqlite"))
	journalIntake(t, db, "intake-reopen", "om_root_reopen")

	if err := db.AddAttachment(ctx, Attachment{IntakeID: "intake-reopen", MessageID: "om_confirm_intake-reopen", FileType: "image", FileName: "settled.png", LocalPath: "/tmp/settled.png"}); err != nil {
		t.Fatal(err)
	}
	if err := db.ClaimPromotion(ctx, "intake-reopen", "om_confirm_intake-reopen"); err != nil {
		t.Fatal(err)
	}
	// Settle the first file so the mark is allowed, then record a snapshot.
	if err := db.TransitionAttachmentUpload(ctx, "intake-reopen", 1, AttachmentPending, AttachmentManualRequired, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkIssueCreateStarted(ctx, "intake-reopen", []string{"first.txt"}); err != nil {
		t.Fatal(err)
	}
	// A second file is still in flight when the promotion outcome turns
	// uncertain; the snapshot survives alongside it.
	if err := db.AddAttachment(ctx, Attachment{IntakeID: "intake-reopen", MessageID: "om_confirm_intake-reopen", FileType: "image", FileName: "busy.png", LocalPath: "/tmp/busy.png"}); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionAttachmentUpload(ctx, "intake-reopen", 2, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-reopen", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	if phase, names := journalPhase(t, db, "intake-reopen"); phase != PromotionIssueCreate || len(names) != 1 || names[0] != "first.txt" {
		t.Fatalf("unknown transition lost journal: phase %q names %v", phase, names)
	}

	if err := db.TransitionIntake(ctx, "intake-reopen", IntakePromotionUnknown, IntakeCollecting); err != nil {
		t.Fatal(err)
	}
	if phase, names := journalPhase(t, db, "intake-reopen"); phase != "" || names != nil {
		t.Fatalf("reopen kept journal: phase %q names %v, want both cleared", phase, names)
	}
	rows, err := db.Attachments(ctx, "intake-reopen")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.UploadState != AttachmentManualRequired {
			t.Fatalf("file %s after reopen: %q, want %q", row.FileName, row.UploadState, AttachmentManualRequired)
		}
	}

	// Re-claim starts a clean attempt: pre-create with the prior snapshot gone.
	if err := db.ClaimPromotion(ctx, "intake-reopen", "om_confirm_intake-reopen"); err != nil {
		t.Fatal(err)
	}
	if phase, names := journalPhase(t, db, "intake-reopen"); phase != PromotionPreCreate || names != nil {
		t.Fatalf("re-claim: phase %q names %v, want clean %q", phase, names, PromotionPreCreate)
	}
	mustClose(t, db)
}

// TestMarkIssueCreateStartedGuards verifies the mark's CAS boundaries:
// unknown intake, unsettled uploads, and a legacy low-level claim (empty
// phase) are rejected, while settled attachment evidence permits dispatch.
func TestMarkIssueCreateStartedGuards(t *testing.T) {
	ctx := context.Background()
	db := openJournalStore(t, filepath.Join(t.TempDir(), "journal-guards.sqlite"))

	if err := db.MarkIssueCreateStarted(ctx, "missing", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown intake: got %v, want ErrNotFound", err)
	}

	// An upload left in uploading proves no dispatch may be marked.
	journalIntake(t, db, "intake-guard", "om_root_guard")
	if err := db.AddAttachment(ctx, Attachment{IntakeID: "intake-guard", MessageID: "om_confirm_intake-guard", FileType: "image", FileName: "busy.png", LocalPath: "/tmp/busy.png"}); err != nil {
		t.Fatal(err)
	}
	if err := db.ClaimPromotion(ctx, "intake-guard", "om_confirm_intake-guard"); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionAttachmentUpload(ctx, "intake-guard", 1, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkIssueCreateStarted(ctx, "intake-guard", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("uploading attachment: got %v, want ErrConflict", err)
	}
	// Settled evidence (manual_required) permits dispatch with the exact
	// manual list derived from persisted attachment states.
	if err := db.TransitionAttachmentUpload(ctx, "intake-guard", 1, AttachmentUploading, AttachmentManualRequired, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkIssueCreateStarted(ctx, "intake-guard", []string{"busy.png"}); err != nil {
		t.Fatal(err)
	}

	// The legacy low-level collecting -> promoting transition keeps the
	// journal untouched: phase stays empty, so the mark must refuse.
	journalIntake(t, db, "intake-legacy", "om_root_legacy")
	if err := db.TransitionIntake(ctx, "intake-legacy", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if phase, names := journalPhase(t, db, "intake-legacy"); phase != "" || names != nil {
		t.Fatalf("legacy claim invented a journal: phase %q names %v", phase, names)
	}
	if err := db.MarkIssueCreateStarted(ctx, "intake-legacy", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy promoting intake: got %v, want ErrConflict", err)
	}
	mustClose(t, db)
}

// TestCompletePromotionGuardsPreCreate verifies that a surviving pre-create
// marker on promotion_unknown cannot be bound to an issue even by direct
// link repair, while issue-create evidence and legacy empty-phase evidence
// still complete.
func TestCompletePromotionGuardsPreCreate(t *testing.T) {
	ctx := context.Background()
	binding := func(root string) Binding {
		return Binding{IssueKey: "1B-Coach/MR-1b#9", Bot: "main-bot", ChatID: "oc_group",
			RootMessageID: root, ThreadID: "t", RequesterOpenID: "ou_requester"}
	}

	// Pre-create evidence: reopen is the only valid resolution.
	db := openJournalStore(t, filepath.Join(t.TempDir(), "journal-pre.sqlite"))
	journalIntake(t, db, "intake-pre", "om_root_pre")
	if err := db.ClaimPromotion(ctx, "intake-pre", "om_confirm_intake-pre"); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-pre", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-pre", binding("om_root_pre")); !errors.Is(err, ErrConflict) {
		t.Fatalf("pre-create bind: got %v, want ErrConflict", err)
	}
	mustClose(t, db)

	// Issue-create evidence (post phase) still completes: the dispatch
	// may have happened, so binding the real issue is valid.
	db2 := openJournalStore(t, filepath.Join(t.TempDir(), "journal-post.sqlite"))
	journalIntake(t, db2, "intake-post", "om_root_post")
	if err := db2.ClaimPromotion(ctx, "intake-post", "om_confirm_intake-post"); err != nil {
		t.Fatal(err)
	}
	if err := db2.MarkIssueCreateStarted(ctx, "intake-post", []string{"manual.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := db2.TransitionIntake(ctx, "intake-post", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	if err := db2.CompletePromotion(ctx, "intake-post", binding("om_root_post")); err != nil {
		t.Fatal(err)
	}
	mustClose(t, db2)

	// Legacy empty-phase evidence (migrated older attempts) keeps
	// completing exactly as before.
	db3 := openJournalStore(t, filepath.Join(t.TempDir(), "journal-legacy-complete.sqlite"))
	journalIntake(t, db3, "intake-legacy", "om_root_legacy")
	if err := db3.TransitionIntake(ctx, "intake-legacy", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db3.TransitionIntake(ctx, "intake-legacy", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	if err := db3.CompletePromotion(ctx, "intake-legacy", binding("om_root_legacy")); err != nil {
		t.Fatal(err)
	}
	mustClose(t, db3)
}

// TestPromotionJournalLegacySchemaMigration builds the pre-journal schema by
// hand (with the upload columns but without the promotion journal columns),
// seeds legacy rows and verifies Open migrates compatibly across repeated
// reopens: no phase is invented, existing fields survive, and the legacy
// direct link repair still completes.
func TestPromotionJournalLegacySchemaMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-journal.sqlite")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	oldSchema := `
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
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS intake_root
	ON intakes (bot, chat_id, root_message_id) WHERE root_message_id != '';
CREATE TABLE IF NOT EXISTS attachments (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	intake_id TEXT NOT NULL REFERENCES intakes(id),
	message_id TEXT NOT NULL,
	file_type TEXT NOT NULL,
	file_name TEXT NOT NULL,
	local_path TEXT NOT NULL,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	upload_state TEXT NOT NULL DEFAULT 'pending',
	asset_url TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	UNIQUE (intake_id, message_id, local_path)
);`
	if _, err := legacy.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	// Repos are stored canonically lower-case, matching CreateIntake.
	if _, err := legacy.Exec(
		"INSERT INTO intakes (id,bot,chat_id,repo,root_message_id,thread_id,requester_open_id,state,created_at,updated_at)" +
			" VALUES ('intake-old','main-bot','oc_group','1b-coach/mr-1b','om_root_old','t1','ou_r','promotion_unknown',1,1)",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(
		"INSERT INTO attachments (intake_id,message_id,file_type,file_name,local_path,size_bytes,upload_state,created_at)" +
			" VALUES ('intake-old','om_1','image','legacy.png','/tmp/legacy.png',42,'upload_unknown',1234)",
	); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// Verify migration idempotency across repeated real reopens.
	for round := 1; round <= 2; round++ {
		db := openJournalStore(t, path)
		in, err := db.IntakeByID(ctx, "intake-old")
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		// No phase is invented for migrated rows; the legacy empty phase
		// means the journal is unavailable for this attempt.
		if in.PromotionPhase != "" || in.ManualAttachmentNames != nil {
			t.Fatalf("round %d: migrated row invented journal: phase %q names %v", round, in.PromotionPhase, in.ManualAttachmentNames)
		}
		if in.State != IntakePromotionUnknown || in.IssueKey != "" || in.DuplicateIssueKey != "" {
			t.Fatalf("round %d: legacy row altered: %+v", round, in)
		}
		rows, err := db.Attachments(ctx, "intake-old")
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if len(rows) != 1 || rows[0].UploadState != AttachmentUploadUnknown || rows[0].FileName != "legacy.png" {
			t.Fatalf("round %d: legacy attachments altered: %+v", round, rows)
		}
		mustClose(t, db)
	}

	// Legacy empty-phase evidence still completes (direct link repair),
	// while the pre-create guard has nothing to reject here.
	db := openJournalStore(t, path)
	if err := db.CompletePromotion(ctx, "intake-old", Binding{IssueKey: "1B-Coach/MR-1b#3", Bot: "main-bot",
		ChatID: "oc_group", RootMessageID: "om_root_old", ThreadID: "t1", RequesterOpenID: "ou_r"}); err != nil {
		t.Fatalf("legacy completion: %v", err)
	}
	in, err := db.IntakeByID(ctx, "intake-old")
	if err != nil {
		t.Fatal(err)
	}
	if in.State != IntakePromoted || in.IssueKey != "1b-coach/mr-1b#3" {
		t.Fatalf("legacy completion result: %+v", in)
	}
	mustClose(t, db)
}
