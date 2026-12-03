package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// addTestAttachment inserts one attachment with the given local path and
// returns the stored row.
func addTestAttachment(t *testing.T, db *Store, intakeID, messageID, path string) Attachment {
	t.Helper()
	if err := db.AddAttachment(context.Background(), Attachment{
		IntakeID: intakeID, MessageID: messageID, FileType: "image",
		FileName: path, LocalPath: path, SizeBytes: 10,
	}); err != nil {
		t.Fatal(err)
	}
	list, err := db.Attachments(context.Background(), intakeID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.LocalPath == path {
			return a
		}
	}
	t.Fatalf("attachment %s not stored for %s", path, intakeID)
	return Attachment{}
}

// promoteIntake claims promotion for an intake seeded with one user message.
func promoteIntake(t *testing.T, db *Store, id string) {
	t.Helper()
	if _, err := db.AddMessage(context.Background(), Message{
		IntakeID: id, MessageID: id + "-msg", Role: RoleUser, Text: id,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.ClaimPromotion(context.Background(), id, id+"-msg"); err != nil {
		t.Fatal(err)
	}
}

func TestAttachmentFreshSchemaDefaultsAreAuthoritative(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")

	// Caller-supplied upload fields are ignored: the store always starts a
	// row pending with an empty URL.
	if err := db.AddAttachment(ctx, Attachment{
		IntakeID: "intake-1", MessageID: "om_1", FileType: "image",
		FileName: "a.png", LocalPath: "/tmp/a.png", SizeBytes: 7,
		UploadState: AttachmentUploaded, AssetURL: "https://evil.example/a.png",
	}); err != nil {
		t.Fatal(err)
	}
	list, err := db.Attachments(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("attachment count: %d", len(list))
	}
	a := list[0]
	if a.ID <= 0 {
		t.Fatalf("attachment id must be assigned: %+v", a)
	}
	if a.UploadState != AttachmentPending || a.AssetURL != "" {
		t.Fatalf("defaults are authoritative, got state=%s url=%s", a.UploadState, a.AssetURL)
	}
	if a.SizeBytes != 7 || a.LocalPath != "/tmp/a.png" {
		t.Fatalf("legacy fields must survive: %+v", a)
	}
}

// TestAttachmentMigrationFromOldSchema builds the actual previous schema by
// hand (no duplicate_issue_key, no upload columns), seeds legacy rows and
// verifies Open migrates them idempotently across repeated opens.
func TestAttachmentMigrationFromOldSchema(t *testing.T) {
	path := t.TempDir() + "/legacy.sqlite"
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
	created_at INTEGER NOT NULL,
	UNIQUE (intake_id, message_id, local_path)
);`
	if _, err := legacy.Exec(oldSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(
		"INSERT INTO intakes (id,bot,chat_id,repo,root_message_id,thread_id,requester_open_id,state,created_at,updated_at)" +
			" VALUES ('intake-old','main-bot','oc_group','1B-Coach/MR-1b','om_root','t1','ou_r','collecting',1,1)",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(
		"INSERT INTO attachments (intake_id,message_id,file_type,file_name,local_path,size_bytes,created_at)" +
			" VALUES ('intake-old','om_1','image','legacy.png','/tmp/legacy.png',42,1234)",
	); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	verify := func(db *Store, round int) {
		t.Helper()
		list, err := db.Attachments(ctx, "intake-old")
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if len(list) != 1 {
			t.Fatalf("round %d: attachment count %d", round, len(list))
		}
		a := list[0]
		if a.ID != 1 || a.FileName != "legacy.png" || a.SizeBytes != 42 {
			t.Fatalf("round %d: legacy row altered: %+v", round, a)
		}
		if a.UploadState != AttachmentPending || a.AssetURL != "" {
			t.Fatalf("round %d: migrated defaults wrong: state=%s url=%s", round, a.UploadState, a.AssetURL)
		}
		// The backfilled display name is empty and the manual-list accessor
		// falls back to the stored local file name.
		if a.DisplayName != "" || a.ManualListName() != "legacy.png" {
			t.Fatalf("round %d: display name migration wrong: %q %q", round, a.DisplayName, a.ManualListName())
		}
		intake, err := db.IntakeByID(ctx, "intake-old")
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if intake.DuplicateIssueKey != "" || intake.State != IntakeCollecting {
			t.Fatalf("round %d: intake migration wrong: %+v", round, intake)
		}
	}

	// Repeated opens: each must succeed without disturbing the migrated rows.
	for round := 1; round <= 3; round++ {
		db, err := Open(path)
		if err != nil {
			t.Fatalf("open round %d: %v", round, err)
		}
		verify(db, round)
		// Re-adding the migrated row is still deduplicated by its unique key.
		if err := db.AddAttachment(ctx, Attachment{
			IntakeID: "intake-old", MessageID: "om_1", FileType: "image",
			FileName: "legacy.png", LocalPath: "/tmp/legacy.png", SizeBytes: 42,
		}); err != nil {
			t.Fatalf("round %d: re-add: %v", round, err)
		}
		list, err := db.Attachments(ctx, "intake-old")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 {
			t.Fatalf("round %d: migration must not break dedup: %d rows", round, len(list))
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAttachmentDisplayNameRoundTripAndFallback(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")

	display := strings.Repeat("需求", 20) + "-最终签字版.pdf"
	if err := db.AddAttachment(ctx, Attachment{
		IntakeID: "intake-1", MessageID: "om_1", FileType: "file",
		FileName: "cafe1234-需求-最终签字版.pdf", DisplayName: display,
		LocalPath: "/tmp/named.pdf", SizeBytes: 5,
	}); err != nil {
		t.Fatal(err)
	}
	// A blank resource name stores as empty: listings fall back.
	if err := db.AddAttachment(ctx, Attachment{
		IntakeID: "intake-1", MessageID: "om_1", FileType: "file",
		FileName: "beef5678-unnamed.bin", LocalPath: "/tmp/unnamed.bin", SizeBytes: 6,
	}); err != nil {
		t.Fatal(err)
	}
	list, err := db.Attachments(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("attachment count: %d", len(list))
	}
	byPath := map[string]Attachment{}
	for _, a := range list {
		byPath[a.LocalPath] = a
	}
	named := byPath["/tmp/named.pdf"]
	if named.DisplayName != display || named.FileName != "cafe1234-需求-最终签字版.pdf" {
		t.Fatalf("display name not preserved separately: %+v", named)
	}
	if named.ManualListName() != display {
		t.Fatalf("manual listing must prefer the display name: %q", named.ManualListName())
	}
	unnamed := byPath["/tmp/unnamed.bin"]
	if unnamed.DisplayName != "" {
		t.Fatalf("unnamed row must default to an empty display name: %+v", unnamed)
	}
	if unnamed.ManualListName() != unnamed.FileName {
		t.Fatalf("unnamed row must fall back to the stored file name: %q", unnamed.ManualListName())
	}
}

func TestAttachmentUploadTransitionsHappyPath(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	promoteIntake(t, db, "intake-1")

	a := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/a.png")
	b := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/b.png")

	// pending -> uploading -> uploaded carries the URL.
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", a.ID, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	url := "https://github.com/1B-Coach/MR-1b/assets/1/a.png"
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", a.ID, AttachmentUploading, AttachmentUploaded, url); err != nil {
		t.Fatal(err)
	}
	// pending -> manual_required skips the upload entirely.
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", b.ID, AttachmentPending, AttachmentManualRequired, ""); err != nil {
		t.Fatal(err)
	}
	// uploading -> manual_required abandons an in-flight upload.
	c := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/c.png")
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", c.ID, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", c.ID, AttachmentUploading, AttachmentManualRequired, ""); err != nil {
		t.Fatal(err)
	}

	list, err := db.Attachments(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]Attachment{}
	for _, row := range list {
		states[row.LocalPath] = row
	}
	if got := states["/tmp/a.png"]; got.UploadState != AttachmentUploaded || got.AssetURL != url {
		t.Fatalf("uploaded row: %+v", got)
	}
	for _, path := range []string{"/tmp/b.png", "/tmp/c.png"} {
		if got := states[path]; got.UploadState != AttachmentManualRequired || got.AssetURL != "" {
			t.Fatalf("%s must be manual_required without URL: %+v", path, got)
		}
	}
}

func TestAttachmentUploadTransitionGuards(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root-1")
	seedIntake(t, db, "intake-2", "om_root-2")
	promoteIntake(t, db, "intake-1")
	promoteIntake(t, db, "intake-2")

	a1 := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/one.png")
	a2 := addTestAttachment(t, db, "intake-2", "intake-2-msg", "/tmp/two.png")

	if err := db.TransitionIntake(ctx, "intake-1", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	expect := func(err error, want error, what string) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("%s: got %v, want %v", what, err, want)
		}
	}

	// Intake no longer promoting: uploads are frozen.
	expect(db.TransitionAttachmentUpload(ctx, "intake-1", a1.ID, AttachmentPending, AttachmentUploading, ""),
		ErrConflict, "upload while intake not promoting")
	// Scope: the attachment id belongs to intake-2, not intake-1.
	expect(db.TransitionAttachmentUpload(ctx, "intake-1", a2.ID, AttachmentPending, AttachmentUploading, ""),
		ErrNotFound, "cross-intake scope")
	expect(db.TransitionAttachmentUpload(ctx, "intake-missing", a1.ID, AttachmentPending, AttachmentUploading, ""),
		ErrNotFound, "missing intake")
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", 99999, AttachmentPending, AttachmentUploading, ""),
		ErrNotFound, "missing attachment")

	// Disallowed moves are rejected before any write.
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentPending, AttachmentUploaded, "https://x"),
		ErrConflict, "pending to uploaded")
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentUploading, AttachmentUploading, ""),
		ErrConflict, "self transition")
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, "nonsense", AttachmentUploading, ""),
		ErrConflict, "unknown from")
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentPending, "nonsense", ""),
		ErrConflict, "unknown to")

	// URL rules.
	if err := db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentUploading, AttachmentUploaded, ""),
		ErrConflict, "uploaded without URL")
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentUploading, AttachmentManualRequired, "https://x"),
		ErrConflict, "non-uploaded move with URL")
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentUploading, AttachmentUploadUnknown, "https://x"),
		ErrConflict, "upload_unknown with URL")

	// Wrong from state: compare-and-set rejects and preserves the row.
	expect(db.TransitionAttachmentUpload(ctx, "intake-2", a2.ID, AttachmentUploaded, AttachmentManualRequired, ""),
		ErrConflict, "CAS mismatch")

	// intake-1 is promotion_unknown, intake-2 untouched throughout.
	list1, err := db.Attachments(ctx, "intake-1")
	if err != nil || len(list1) != 1 || list1[0].UploadState != AttachmentPending {
		t.Fatalf("intake-1 attachment must stay pending: %+v err=%v", list1, err)
	}
	list2, err := db.Attachments(ctx, "intake-2")
	if err != nil || len(list2) != 1 || list2[0].UploadState != AttachmentUploading {
		t.Fatalf("intake-2 attachment must stay uploading: %+v err=%v", list2, err)
	}
	intake1, err := db.IntakeByID(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if intake1.State != IntakePromotionUnknown {
		t.Fatalf("intake-1 state after transition: %s", intake1.State)
	}
}

// TestAttachmentUploadRecoveryAcrossIntakes pins restart/reopen behavior
// with attachments spread over several intakes: recovery only touches
// promoting intakes, reopening resolves uncertain uploads to
// manual_required, uploaded URLs survive, and uncertain uploads are never
// rearmed.
func TestAttachmentUploadRecoveryAcrossIntakes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	ctx := context.Background()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedIntake(t, db, "intake-1", "om_root-1")
	seedIntake(t, db, "intake-2", "om_root-2")
	seedIntake(t, db, "intake-3", "om_root-3")
	promoteIntake(t, db, "intake-1")
	promoteIntake(t, db, "intake-3")

	aUpload := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/flight.png")
	aDone := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/done.png")
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", aUpload.ID, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	url := "https://github.com/1B-Coach/MR-1b/assets/1/done.png"
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", aDone.ID, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", aDone.ID, AttachmentUploading, AttachmentUploaded, url); err != nil {
		t.Fatal(err)
	}
	aOther := addTestAttachment(t, db, "intake-2", "om_1", "/tmp/idle.png")
	aThird := addTestAttachment(t, db, "intake-3", "intake-3-msg", "/tmp/third.png")
	if err := db.TransitionAttachmentUpload(ctx, "intake-3", aThird.ID, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}

	// Restart: both promoting intakes land in promotion_unknown and their
	// uploading rows become upload_unknown; collected and uploaded rows are
	// untouched.
	changed, err := db.RecoverPromotions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 2 {
		t.Fatalf("recovery must change both promoting intakes, got %d", changed)
	}
	assertState := func(what, intakeID, path, wantState, wantURL string) {
		t.Helper()
		list, err := db.Attachments(ctx, intakeID)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range list {
			if row.LocalPath != path {
				continue
			}
			if row.UploadState != wantState || row.AssetURL != wantURL {
				t.Fatalf("%s: got state=%s url=%q, want %s url=%q", what, row.UploadState, row.AssetURL, wantState, wantURL)
			}
			return
		}
		t.Fatalf("%s: attachment %s/%s missing", what, intakeID, path)
	}
	assertState("recovery in-flight", "intake-1", aUpload.LocalPath, AttachmentUploadUnknown, "")
	assertState("recovery uploaded", "intake-1", aDone.LocalPath, AttachmentUploaded, url)
	assertState("recovery untouched", "intake-2", aOther.LocalPath, AttachmentPending, "")
	assertState("recovery in-flight-3", "intake-3", aThird.LocalPath, AttachmentUploadUnknown, "")

	// Uncertain uploads are never rearmed.
	if err := db.TransitionAttachmentUpload(ctx, "intake-3", aThird.ID, AttachmentUploadUnknown, AttachmentUploading, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("rearm upload_unknown: %v", err)
	}
	if _, err := db.RecoverPromotions(ctx); err != nil {
		t.Fatal(err)
	}

	// Direct TransitionIntake to promotion_unknown also reclassifies
	// in-flight rows atomically (intake-2 path via manual transition).
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromotionUnknown, IntakeCollecting); err != nil {
		t.Fatal(err)
	}
	assertState("reopen collecting", "intake-1", "/tmp/flight.png", AttachmentManualRequired, "")
	assertState("reopen keeps uploaded", "intake-1", "/tmp/done.png", AttachmentUploaded, url)

	// Cancelling an unresolved intake is also explicit operator resolution.
	if err := db.TransitionIntake(ctx, "intake-3", IntakePromotionUnknown, IntakeCancelled); err != nil {
		t.Fatal(err)
	}
	assertState("cancel resolves", "intake-3", "/tmp/third.png", AttachmentManualRequired, "")

	// A fresh restart must not resurrect anything: recovery is now a no-op.
	changed, err = db.RecoverPromotions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if changed != 0 {
		t.Fatalf("second recovery must be a no-op, got %d", changed)
	}
	assertState("after reopen+cancel", "intake-2", aOther.LocalPath, AttachmentPending, "")

	// Reopening never rearmed anything and the uploaded URL survived a full
	// close/reopen cycle against the same file.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	assertState2 := func(intakeID, path, wantState, wantURL string) {
		t.Helper()
		list, err := db2.Attachments(ctx, intakeID)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range list {
			if row.LocalPath == path {
				if row.UploadState != wantState || row.AssetURL != wantURL {
					t.Fatalf("after reopen: state=%s url=%q, want %s %q", row.UploadState, row.AssetURL, wantState, wantURL)
				}
				return
			}
		}
		t.Fatalf("after reopen: %s/%s missing", intakeID, path)
	}
	assertState2("intake-1", "/tmp/flight.png", AttachmentManualRequired, "")
	assertState2("intake-1", "/tmp/done.png", AttachmentUploaded, url)
}

// TestTransitionIntakePromotionUnknownMovesUploading pins the atomic pairing
// between the intake transition and the attachment reclassification.
func TestTransitionIntakePromotionUnknownMovesUploading(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	promoteIntake(t, db, "intake-1")

	aIn := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/in.png")
	aPending := addTestAttachment(t, db, "intake-1", "intake-1-msg", "/tmp/pending.png")
	if err := db.TransitionAttachmentUpload(ctx, "intake-1", aIn.ID, AttachmentPending, AttachmentUploading, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	list, err := db.Attachments(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range list {
		want := AttachmentUploadUnknown
		if row.ID == aPending.ID {
			want = AttachmentPending
		}
		if row.UploadState != want {
			t.Fatalf("%s: state=%s, want %s", row.LocalPath, row.UploadState, want)
		}
	}
	// manual_required attachments are also carried into the resolved state
	// by reopening; unknown strings in transition targets stay rejected.
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromotionUnknown, IntakeCollecting); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, "bogus"); !errors.Is(err, ErrConflict) {
		t.Fatalf("bogus intake transition: %v", err)
	}
}
