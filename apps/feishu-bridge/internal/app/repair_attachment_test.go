package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// ---------------------------------------------------------------------------
// Offline attachment-aware repair tests: a durable uncertain attachment
// upload (upload_unknown, or uploading left in flight by a local store
// error) proves gh issue create was never dispatched, so the only valid
// repair is --reopen. Everything here is SQLite-only; no network.
// ---------------------------------------------------------------------------

const unknownUploadIntakeID = "in_unknown_att"

// seedPromotingWithUploads seeds a collecting intake in the promoting state
// with two attachments registered.
func seedPromotingWithUploads(t *testing.T, db *store.Store, id, root string) (unknownID, uploadedID int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.CreateIntake(ctx, store.Intake{
		ID: id, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: root, RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatalf("seed intake: %v", err)
	}
	if err := db.TransitionIntake(ctx, id, store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatalf("claim promotion: %v", err)
	}
	for _, att := range []store.Attachment{
		{IntakeID: id, MessageID: "om_att1", FileType: "image", FileName: "a.png", LocalPath: "/att/a.png", SizeBytes: 10},
		{IntakeID: id, MessageID: "om_att2", FileType: "file", FileName: "b.pdf", LocalPath: "/att/b.pdf", SizeBytes: 20},
	} {
		if err := db.AddAttachment(ctx, att); err != nil {
			t.Fatalf("add attachment: %v", err)
		}
	}
	rows, err := db.Attachments(ctx, id)
	if err != nil || len(rows) != 2 {
		t.Fatalf("attachments after seed: %v (%d rows)", err, len(rows))
	}
	return rows[0].ID, rows[1].ID
}

// seedUnknownIntakeWithUploads drives the real store transitions until the
// intake is promotion_unknown with one durably upload_unknown attachment
// and one already uploaded (committed URL kept).
func seedUnknownIntakeWithUploads(t *testing.T, db *store.Store) (id string, unknownID, uploadedID int64) {
	t.Helper()
	unknownID, uploadedID = seedPromotingWithUploads(t, db, unknownUploadIntakeID, "om_root_unknown")
	ctx := context.Background()
	if err := db.TransitionAttachmentUpload(ctx, unknownUploadIntakeID, unknownID, store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
		t.Fatalf("start uncertain upload: %v", err)
	}
	if err := db.TransitionAttachmentUpload(ctx, unknownUploadIntakeID, unknownID, store.AttachmentUploading, store.AttachmentUploadUnknown, ""); err != nil {
		t.Fatalf("reclassify upload as unknown: %v", err)
	}
	if err := db.TransitionAttachmentUpload(ctx, unknownUploadIntakeID, uploadedID, store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
		t.Fatalf("start settled upload: %v", err)
	}
	if err := db.TransitionAttachmentUpload(ctx, unknownUploadIntakeID, uploadedID, store.AttachmentUploading, store.AttachmentUploaded, "https://example.feishu.cn/b.png"); err != nil {
		t.Fatalf("complete settled upload: %v", err)
	}
	if err := db.TransitionIntake(ctx, unknownUploadIntakeID, store.IntakePromoting, store.IntakePromotionUnknown); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
	return unknownUploadIntakeID, unknownID, uploadedID
}

// A durable uncertain upload proves the issue was never dispatched:
// --issue must be rejected with the only valid action (--reopen), and the
// rejected action must leave every durable row unchanged.
func TestResolvePromotionRejectsIssueWhenUploadUnknown(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	// The repair opens its own store under the single-instance flock: the
	// seeding handle must be closed first.
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	id, unknownID, uploadedID := seedUnknownIntakeWithUploads(t, seedDB)
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}

	err = ResolvePromotion(cfg, id, testRepo+"#9", false)
	if err == nil {
		t.Fatal("--issue binding must be rejected while an upload is unknown")
	}
	msg := err.Error()
	if !strings.Contains(msg, "--reopen") || !strings.Contains(msg, "manual re-attach") {
		t.Errorf("rejection must point to the only valid repair, got: %s", msg)
	}
	if strings.Contains(msg, testRepo+"#9") {
		t.Errorf("rejection should not echo the proposed issue, got: %s", msg)
	}

	// State unchanged: intake still promotion_unknown, no binding, no
	// outbox rows, attachment rows untouched.
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()

	// State unchanged: intake still promotion_unknown, no binding, no
	// outbox rows, attachment rows untouched.
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.State != store.IntakePromotionUnknown {
		t.Fatalf("intake state = %s, %v; want promotion_unknown", in.State, err)
	}
	if _, err := db.BindingByIssue(ctx, testRepo+"#9"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("binding must not exist after rejection: %v", err)
	}
	items, err := db.PendingOutbox(ctx, 100)
	if err != nil || len(items) != 0 {
		t.Fatalf("pending outbox after rejection = %d, %v; want empty", len(items), err)
	}
	rows, err := db.Attachments(ctx, id)
	if err != nil {
		t.Fatalf("attachments: %v", err)
	}
	for _, row := range rows {
		switch row.ID {
		case unknownID:
			if row.UploadState != store.AttachmentUploadUnknown {
				t.Errorf("unknown upload row = %s, want upload_unknown", row.UploadState)
			}
		case uploadedID:
			if row.UploadState != store.AttachmentUploaded || row.AssetURL == "" {
				t.Errorf("uploaded row = %s url=%q, want uploaded with committed URL", row.UploadState, row.AssetURL)
			}
		}
	}
}

// The verified --reopen repair goes through the existing store transition,
// which durably marks uncertain files manual_required while already
// uploaded rows keep their committed URLs.
func TestResolvePromotionReopenMarksUnknownUploadsManualRequired(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	id, unknownID, uploadedID := seedUnknownIntakeWithUploads(t, seedDB)
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}

	if err := ResolvePromotion(cfg, id, "", true); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.State != store.IntakeCollecting {
		t.Fatalf("intake state = %s, %v; want collecting", in.State, err)
	}
	rows, err := db.Attachments(ctx, id)
	if err != nil {
		t.Fatalf("attachments: %v", err)
	}
	for _, row := range rows {
		switch row.ID {
		case unknownID:
			if row.UploadState != store.AttachmentManualRequired {
				t.Errorf("uncertain upload row = %s, want manual_required", row.UploadState)
			}
		case uploadedID:
			if row.UploadState != store.AttachmentUploaded ||
				row.AssetURL != "https://example.feishu.cn/b.png" {
				t.Errorf("uploaded row = %s url=%q; committed upload must survive reopen", row.UploadState, row.AssetURL)
			}
		}
	}
}

// Without uncertain uploads the legacy --issue repair is preserved
// exactly: binding committed, receipt and scan queued.
func TestResolvePromotionIssueBindingPreservedWithoutUncertainUploads(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_legacy_att"

	// An intake whose uploads all settled (one uploaded, one manual_required)
	// and whose create outcome is unknown: legacy repair still applies.
	settledID, manualID := seedPromotingWithUploads(t, seedDB, id, "om_root_legacy")
	if err := seedDB.TransitionAttachmentUpload(ctx, id, settledID, store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
		t.Fatalf("start upload: %v", err)
	}
	if err := seedDB.TransitionAttachmentUpload(ctx, id, settledID, store.AttachmentUploading, store.AttachmentUploaded, "https://example.feishu.cn/legacy.png"); err != nil {
		t.Fatalf("complete upload: %v", err)
	}
	if err := seedDB.TransitionAttachmentUpload(ctx, id, manualID, store.AttachmentPending, store.AttachmentManualRequired, ""); err != nil {
		t.Fatalf("settle upload as manual: %v", err)
	}
	if err := seedDB.TransitionIntake(ctx, id, store.IntakePromoting, store.IntakePromotionUnknown); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}

	if err := ResolvePromotion(cfg, id, testRepo+"#9", false); err != nil {
		t.Fatalf("legacy issue binding rejected: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.State != store.IntakePromoted || in.IssueKey != testRepo+"#9" {
		t.Fatalf("intake = %s issue=%q, %v; want promoted on %s", in.State, in.IssueKey, err, testRepo+"#9")
	}
	if b, err := db.BindingByIssue(ctx, testRepo+"#9"); err != nil || b == nil || b.RootMessageID != "om_root_legacy" {
		t.Fatalf("binding = %+v, %v; want root om_root_legacy", b, err)
	}
	keys := map[string]bool{}
	items, err := db.PendingOutbox(ctx, 100)
	if err != nil {
		t.Fatalf("pending outbox: %v", err)
	}
	for _, it := range items {
		keys[it.Key] = true
	}
	if !keys["receipt:"+id] || !keys["scan:"+id] {
		t.Fatalf("repair outbox keys = %v, want receipt and scan", keys)
	}
}

// Restart-facing: after startup recovery reclassifies the in-flight upload
// durably, the shared no-cause notice reports the attachment upload phase
// with the explanatory fallback, the only-valid --reopen repair, and no
// implication that an issue exists — enqueued exactly once per transition.
func TestStartupRecoveryNoticeReportsAttachmentPhase(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	const id = "in_restart_att"

	// Live promoting intake with an upload still in flight when the
	// process died.
	seedPromotingWithUploads(t, db, id, "om_root_restart")
	if err := db.TransitionAttachmentUpload(ctx, id, 1, store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
		t.Fatalf("start upload: %v", err)
	}

	// Startup recovery: durably authoritative reclassification.
	recovered, err := db.RecoverPromotions(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("recovered = %d, %v; want 1", recovered, err)
	}
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.State != store.IntakePromotionUnknown {
		t.Fatalf("intake = %s, %v; want promotion_unknown", in.State, err)
	}
	rows, err := db.Attachments(ctx, id)
	if err != nil || rows[0].UploadState != store.AttachmentUploadUnknown {
		t.Fatalf("reclassified upload = %+v, %v; want upload_unknown", rows, err)
	}

	route, ok := cfg.Route(testBotName, testChatID)
	if !ok {
		t.Fatal("route must resolve for the original bot/chat pair")
	}
	if err := intake.EnqueuePromotionUnknown(ctx, db, route, *in, nil); err != nil {
		t.Fatalf("enqueue startup notice: %v", err)
	}

	items, err := db.PendingOutbox(ctx, 100)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending outbox = %d, %v; want exactly the admin notice", len(items), err)
	}
	item := items[0]
	if !strings.HasPrefix(item.Key, "intake:promotion-unknown:"+id+":") {
		t.Errorf("notice key = %q, want the stable once-per-transition prefix", item.Key)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatalf("decode notice: %v", err)
	}
	text := payload.Text
	for _, want := range []string{
		"附件上传阶段",
		"Issue 尚未创建",
		"--resolve-promotion " + id + " --reopen",
		"人工补传",
		"重新明确确认",
		"服务在附件上传完成前重启",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("startup notice lacks %q: %s", want, text)
		}
	}
	for _, banned := range []string{"可能已创建", "--issue", "原因：gh"} {
		if strings.Contains(text, banned) {
			t.Errorf("startup notice must stay no-cause and issue-free (%q): %s", banned, text)
		}
	}
	mentions := map[string]bool{}
	for _, m := range payload.MentionOpenIDs {
		mentions[m] = true
	}
	if !mentions[testApprover] {
		t.Errorf("notice mentions = %v, want the route approver %s", payload.MentionOpenIDs, testApprover)
	}

	// Once per transition: replaying the same UpdatedAt must not add a row.
	if err := intake.EnqueuePromotionUnknown(ctx, db, route, *in, nil); err != nil {
		t.Fatalf("replay enqueue: %v", err)
	}
	items, err = db.PendingOutbox(ctx, 100)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending outbox after replay = %d, %v; want 1", len(items), err)
	}
}
