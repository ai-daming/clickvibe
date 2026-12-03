package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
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

// seedPromotingWithUploads seeds a promoting intake through the production
// claim path (ClaimPromotion → pre_create journal marker) with two
// attachments registered. The confirmation message row is inserted first so
// the claim's newer-message check passes. Returns the two attachment ids.
func seedPromotingWithUploads(t *testing.T, db *store.Store, id, root string) (unknownID, uploadedID int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.CreateIntake(ctx, store.Intake{
		ID: id, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: root, RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatalf("seed intake: %v", err)
	}
	if _, err := db.AddMessage(ctx, store.Message{
		IntakeID: id, MessageID: root, SenderOpenID: testRequester,
		Role: store.RoleUser, Text: "可以了，开始吧",
	}); err != nil {
		t.Fatalf("seed confirmation message: %v", err)
	}
	// Production claim: stamps the durable pre_create journal marker.
	if err := db.ClaimPromotion(ctx, id, root); err != nil {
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
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.PromotionPhase != store.PromotionPreCreate || in.State != store.IntakePromoting {
		t.Fatalf("seeded intake = %+v, %v; want promoting with the pre_create marker", in, err)
	}
	return rows[0].ID, rows[1].ID
}

// settleAttachments moves the seeded uploads to their final states exactly
// like the runner's settle phase does, selected by file name: a.png uploads
// (committed URL), b.pdf flags manual_required. All attachments are settled
// afterwards.
func settleAttachments(t *testing.T, db *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	rows, err := db.Attachments(ctx, id)
	if err != nil {
		t.Fatalf("attachments: %v", err)
	}
	for _, row := range rows {
		switch row.FileName {
		case "a.png":
			if err := db.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
				t.Fatalf("start settled upload: %v", err)
			}
			if err := db.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentUploading, store.AttachmentUploaded, "https://example.feishu.cn/a.png"); err != nil {
				t.Fatalf("complete settled upload: %v", err)
			}
		case "b.pdf":
			if err := db.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentPending, store.AttachmentManualRequired, ""); err != nil {
				t.Fatalf("settle upload as manual: %v", err)
			}
		}
	}
}

// markIssueCreate stamps the durable issue-create journal marker with the
// given manual snapshot, mirroring the runner's pre-dispatch write.
func markIssueCreate(t *testing.T, db *store.Store, id string, manual []string) {
	t.Helper()
	if err := db.MarkIssueCreateStarted(context.Background(), id, manual); err != nil {
		t.Fatalf("mark issue create started: %v", err)
	}
	in, err := db.IntakeByID(context.Background(), id)
	if err != nil || in.PromotionPhase != store.PromotionIssueCreate {
		t.Fatalf("marked intake = %+v, %v; want the issue_create marker", in, err)
	}
}

// seedLegacyUnknownIntake seeds a promotion_unknown intake whose journal
// phase is empty (a pre-journal attempt), with one uploaded and one
// manual_required attachment. Uses the low-level legacy transition on
// purpose: legacy behavior must not be changed to guess a phase.
func seedLegacyUnknownIntake(t *testing.T, db *store.Store, id, root string) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.CreateIntake(ctx, store.Intake{
		ID: id, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: root, RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatalf("seed intake: %v", err)
	}
	if err := db.TransitionIntake(ctx, id, store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatalf("legacy claim promotion: %v", err)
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
	for _, row := range rows {
		switch row.FileName {
		case "a.png":
			if err := db.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
				t.Fatalf("start upload: %v", err)
			}
			if err := db.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentUploading, store.AttachmentUploaded, "https://example.feishu.cn/legacy.png"); err != nil {
				t.Fatalf("complete upload: %v", err)
			}
		case "b.pdf":
			if err := db.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentPending, store.AttachmentManualRequired, ""); err != nil {
				t.Fatalf("settle upload as manual: %v", err)
			}
		}
	}
	if err := db.TransitionIntake(ctx, id, store.IntakePromoting, store.IntakePromotionUnknown); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
}

// seedUnknownIntakeWithUploads drives the real store transitions until the
// intake is promotion_unknown with one durably upload_unknown attachment
// and one already uploaded (committed URL kept). Production claim path:
// the journal still carries the pre_create marker.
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
// uploaded rows keep their committed URLs, and clears the journal.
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
	if in.PromotionPhase != "" || in.ManualAttachmentNames != nil {
		t.Fatalf("journal = %q/%v, want cleared after reopen", in.PromotionPhase, in.ManualAttachmentNames)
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

// Without uncertain uploads and WITH the durable issue-create marker (the
// known dispatched path), the legacy --issue repair is preserved: binding
// committed, and the receipt lists this attempt's ordered manual snapshot
// with the canonical issue link in the same CompletePromotion transaction.
func TestResolvePromotionIssueBindingPreservedWithoutUncertainUploads(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_legacy_att"

	// A dispatch-journal attempt whose uploads all settled (one uploaded,
	// one manual_required) and whose issue-create marker is persisted:
	// manual reconciliation still applies, with the snapshot receipt.
	seedPromotingWithUploads(t, seedDB, id, "om_root_legacy")
	settleAttachments(t, seedDB, id)
	markIssueCreate(t, seedDB, id, []string{"b.pdf"})
	if err := seedDB.TransitionIntake(ctx, id, store.IntakePromoting, store.IntakePromotionUnknown); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}

	if err := ResolvePromotion(cfg, id, testRepo+"#9", false); err != nil {
		t.Fatalf("marked issue binding rejected: %v", err)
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
	items, err := db.PendingOutbox(ctx, 100)
	if err != nil {
		t.Fatalf("pending outbox: %v", err)
	}
	keys := map[string]bool{}
	for _, it := range items {
		keys[it.Key] = true
	}
	if !keys["receipt:"+id] || !keys["scan:"+id] {
		t.Fatalf("repair outbox keys = %v, want receipt and scan", keys)
	}
	row, err := db.OutboxItem(ctx, "receipt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	// The manual snapshot name and the canonical issue link are rendered.
	if !strings.Contains(payload.Text, "b.pdf") {
		t.Errorf("receipt omitted the snapshot manual name: %s", payload.Text)
	}
	if !strings.Contains(payload.Text, "https://github.com/"+testRepo+"/issues/9") {
		t.Errorf("receipt lacks the canonical issue link: %s", payload.Text)
	}
	if strings.Contains(payload.Text, "a.png") {
		t.Errorf("receipt must not list uploaded attachments: %s", payload.Text)
	}
	// Operator-confirmed wording preserved verbatim at the head.
	if !strings.HasPrefix(payload.Text, "已人工核对：需求已创建为 Issue "+testRepo+"#9（此前发送结果不明，未重复建单）。") {
		t.Errorf("receipt lost the operator-confirmed wording: %s", payload.Text)
	}
}

// A legacy attempt with an empty journal phase keeps the conservative
// --issue repair and lists only the provable manual_required rows of the
// same intake in the receipt: uploaded attachments stay out, and nothing
// remote is read, mutated, or retried.
func TestResolvePromotionLegacyEmptyPhaseReceiptListsProvableManualRows(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_legacy_phase"
	// Low-level legacy seeding on purpose: an empty phase must stay legacy.
	seedLegacyUnknownIntake(t, seedDB, id, "om_root_legacy2")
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
	row, err := db.OutboxItem(ctx, "receipt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Text, "b.pdf") || !strings.Contains(payload.Text, "https://github.com/"+testRepo+"/issues/9") {
		t.Errorf("legacy receipt must list the provable manual row with the issue link: %s", payload.Text)
	}
	if strings.Contains(payload.Text, "a.png") {
		t.Errorf("legacy receipt must not list uploaded attachments: %s", payload.Text)
	}
	if !strings.Contains(payload.Text, "已人工核对：需求已创建为 Issue "+testRepo+"#9（此前发送结果不明，未重复建单）。") {
		t.Errorf("legacy receipt lost the operator-confirmed wording: %s", payload.Text)
	}
}

// An empty manual snapshot in a journal-aware attempt must keep the main
// receipt empty even when another attachment row exists: an uploaded image
// that rendered in the issue body is not a manual listing item.
func TestResolvePromotionEmptySnapshotKeepsReceiptEmpty(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_empty_snapshot"
	seedPromotingWithUploads(t, seedDB, id, "om_root_empty")
	// Both attachments settle as uploaded (they rendered in the issue body);
	// the snapshot recorded at dispatch is genuinely empty.
	rows, err := seedDB.Attachments(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if err := seedDB.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
			t.Fatalf("start upload %d: %v", row.ID, err)
		}
		if err := seedDB.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentUploading, store.AttachmentUploaded, "https://example.feishu.cn/"+row.FileName); err != nil {
			t.Fatalf("complete upload %d: %v", row.ID, err)
		}
	}
	// Empty snapshot: both attachments settled, none manual at dispatch.
	markIssueCreate(t, seedDB, id, nil)
	if err := seedDB.TransitionIntake(ctx, id, store.IntakePromoting, store.IntakePromotionUnknown); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}

	if err := ResolvePromotion(cfg, id, testRepo+"#9", false); err != nil {
		t.Fatalf("empty-snapshot issue binding rejected: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	row, err := db.OutboxItem(ctx, "receipt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload.Text, "b.pdf") || strings.Contains(payload.Text, "a.png") || strings.Contains(payload.Text, "未能自动附到") {
		t.Errorf("empty snapshot must keep the receipt free of any attachment list: %s", payload.Text)
	}
	if !strings.Contains(payload.Text, "https://github.com/"+testRepo+"/issues/9") {
		t.Errorf("receipt lacks the canonical issue link: %s", payload.Text)
	}
	items, err := db.PendingOutbox(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("outbox rows = %d, want exactly receipt and scan", len(items))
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

// ---------------------------------------------------------------------------
// Crash-window regression tests driven through the PRODUCTION claim and
// dispatch journal (ClaimPromotion / MarkIssueCreateStarted), in both
// windows: after the last upload settled but before the issue-create
// marker, and after the marker. The journal decides the restart notice and
// the --issue allow/deny; everything is offline SQLite.
// ---------------------------------------------------------------------------

// seedCrashWindow drives a real store through the production promotion
// attempt up to the requested crash boundary and runs startup recovery,
// leaving the intake promotion_unknown:
//   - marked=false: crash right after the last upload settled, before the
//     issue-create marker (the journal proves pre-create);
//   - marked=true: crash after the marker with a persisted manual snapshot
//     (the journal proves the create may have been dispatched).
func seedCrashWindow(t *testing.T, cfg config.Config, marked bool) string {
	t.Helper()
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_window"
	seedPromotingWithUploads(t, seedDB, id, "om_root_window")
	settleAttachments(t, seedDB, id)
	if marked {
		markIssueCreate(t, seedDB, id, []string{"b.pdf"})
	}
	if _, err := seedDB.RecoverPromotions(ctx); err != nil {
		t.Fatalf("startup recovery: %v", err)
	}
	in, err := seedDB.IntakeByID(ctx, id)
	if err != nil || in.State != store.IntakePromotionUnknown {
		t.Fatalf("recovered intake = %+v, %v; want promotion_unknown", in, err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}
	return id
}

// A crash after the issue-create marker with a display-name manual
// snapshot reconciles through --issue with the same sender-visible names:
// the reconciled receipt lists the preserved Feishu display name in full
// and never leaks the hash-prefixed local FileName.
func TestResolvePromotionReconciledReceiptUsesDisplayName(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_display_reconcile"
	displayName := strings.Repeat("需求", 20) + "-最终签字版.pdf"
	const localName = "cafe1234feed-be demand.pdf"

	// Production journal path: claim (pre_create marker), settle the file
	// manual_required, mark the issue create with the display-name snapshot
	// exactly like the runner's settle phase now produces it.
	seedPromotingWithUploads(t, seedDB, id, "om_root_display")
	if err := seedDB.AddAttachment(ctx, store.Attachment{
		IntakeID: id, MessageID: "om_att3", FileType: "file",
		FileName: localName, DisplayName: displayName,
		LocalPath: "/att/" + localName, SizeBytes: 30,
	}); err != nil {
		t.Fatalf("add display-name attachment: %v", err)
	}
	rows, err := seedDB.Attachments(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var displayID int64
	for _, row := range rows {
		if row.DisplayName == displayName {
			displayID = row.ID
		}
	}
	if displayID == 0 {
		t.Fatalf("display-name row not stored: %+v", rows)
	}
	if err := seedDB.TransitionAttachmentUpload(ctx, id, displayID, store.AttachmentPending, store.AttachmentManualRequired, ""); err != nil {
		t.Fatalf("flag display-name attachment manual: %v", err)
	}
	markIssueCreate(t, seedDB, id, []string{displayName})
	if err := seedDB.TransitionIntake(ctx, id, store.IntakePromoting, store.IntakePromotionUnknown); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}

	if err := ResolvePromotion(cfg, id, testRepo+"#9", false); err != nil {
		t.Fatalf("reconciliation rejected: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	row, err := db.OutboxItem(ctx, "receipt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Text, displayName) || !strings.Contains(payload.Text, "https://github.com/"+testRepo+"/issues/9") {
		t.Errorf("reconciled receipt lost the sender-visible display name or issue link: %s", payload.Text)
	}
	if strings.Contains(payload.Text, localName) {
		t.Errorf("reconciled receipt must not leak the hash-prefixed local name: %s", payload.Text)
	}
}

// A legacy attempt (empty journal phase) keeps the FileName fallback for
// rows without a display name while preferring the preserved Feishu display
// name for rows that carry one: both sender-visible names are listed in
// order and the local names never surface.
func TestResolvePromotionLegacyReceiptPrefersDisplayNameAndFallsBack(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_legacy_display"
	displayName := strings.Repeat("需求", 20) + "-最终签字版.pdf"
	const displayLocal = "cafe1234feed-be demand.pdf"
	const fallbackLocal = "beef567890ab-unnamed.bin"

	// Low-level legacy seeding on purpose: an empty phase must stay legacy.
	if _, err := seedDB.CreateIntake(ctx, store.Intake{
		ID: id, Bot: testBotName, ChatID: testChatID, Repo: testRepo,
		RootMessageID: "om_root_legacy_display", RequesterOpenID: testRequester,
	}); err != nil {
		t.Fatalf("seed intake: %v", err)
	}
	if err := seedDB.TransitionIntake(ctx, id, store.IntakeCollecting, store.IntakePromoting); err != nil {
		t.Fatalf("legacy claim promotion: %v", err)
	}
	for _, att := range []store.Attachment{
		{IntakeID: id, MessageID: "om_att1", FileType: "file", FileName: displayLocal, DisplayName: displayName, LocalPath: "/att/" + displayLocal, SizeBytes: 10},
		{IntakeID: id, MessageID: "om_att2", FileType: "file", FileName: fallbackLocal, LocalPath: "/att/" + fallbackLocal, SizeBytes: 20},
	} {
		if err := seedDB.AddAttachment(ctx, att); err != nil {
			t.Fatalf("add attachment: %v", err)
		}
	}
	rows, err := seedDB.Attachments(ctx, id)
	if err != nil || len(rows) != 2 {
		t.Fatalf("attachments after seed: %v (%d rows)", err, len(rows))
	}
	for _, row := range rows {
		if err := seedDB.TransitionAttachmentUpload(ctx, id, row.ID, store.AttachmentPending, store.AttachmentManualRequired, ""); err != nil {
			t.Fatalf("settle upload as manual: %v", err)
		}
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
	row, err := db.OutboxItem(ctx, "receipt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Text, displayName) {
		t.Errorf("legacy receipt must list the preserved display name: %s", payload.Text)
	}
	if !strings.Contains(payload.Text, fallbackLocal) {
		t.Errorf("legacy receipt must fall back to the stored file name for unnamed rows: %s", payload.Text)
	}
	if strings.Contains(payload.Text, displayLocal) {
		t.Errorf("legacy receipt must not leak the local name of a display-named row: %s", payload.Text)
	}
}

func TestResolvePromotionRestartWindowBeforeMarkerIsPreCreate(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	id := seedCrashWindow(t, cfg, false)
	ctx := context.Background()

	// The restart notice reports the pre-create phase from the durable
	// journal (no uncertain upload left: generic interruption variant).
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.PromotionPhase != store.PromotionPreCreate {
		t.Fatalf("phase = %q, %v; want the surviving pre_create marker", in.PromotionPhase, err)
	}
	route, ok := cfg.Route(testBotName, testChatID)
	if !ok {
		t.Fatal("route must resolve")
	}
	if err := intake.EnqueuePromotionUnknown(ctx, db, route, *in, nil); err != nil {
		t.Fatalf("enqueue restart notice: %v", err)
	}
	items, err := db.PendingOutbox(ctx, 100)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending outbox = %d, %v; want the admin notice", len(items), err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(items[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"提交 Issue 前", "Issue 尚未创建", "--resolve-promotion " + id + " --reopen"} {
		if !strings.Contains(payload.Text, want) {
			t.Errorf("pre-create restart notice lacks %q: %s", want, payload.Text)
		}
	}
	for _, banned := range []string{"可能已创建", "--issue", "人工补传", "上传结果未知"} {
		if strings.Contains(payload.Text, banned) {
			t.Errorf("generic pre-create interruption notice must not carry %q: %s", banned, payload.Text)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// --issue is rejected: no issue could exist for a provable pre-create.
	err = ResolvePromotion(cfg, id, testRepo+"#9", false)
	if err == nil {
		t.Fatal("--issue must be rejected for a pre_create-marked restart")
	}
	if msg := err.Error(); !strings.Contains(msg, "--reopen") || strings.Contains(msg, testRepo+"#9") {
		t.Errorf("rejection must point at --reopen only without echoing the issue: %s", msg)
	}

	// The rejection left every durable row unchanged.
	db, err = store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if in, err := db.IntakeByID(ctx, id); err != nil || in.State != store.IntakePromotionUnknown {
		t.Fatalf("intake = %+v, %v; want unchanged promotion_unknown", in, err)
	}
	if _, err := db.BindingByIssue(ctx, testRepo+"#9"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("binding must not exist after rejection: %v", err)
	}
	if items, err := db.PendingOutbox(ctx, 100); err != nil || len(items) != 1 {
		t.Fatalf("pending outbox = %d, %v; want only the earlier notice", len(items), err)
	}
	// Release the flock before the next repair command runs.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// --reopen is the only valid repair and works, clearing the journal.
	if err := ResolvePromotion(cfg, id, "", true); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	db, err = store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	in, err = db.IntakeByID(ctx, id)
	if err != nil || in.State != store.IntakeCollecting || in.PromotionPhase != "" {
		t.Fatalf("intake = %+v, %v; want collecting with a cleared journal", in, err)
	}
}

func TestResolvePromotionRestartWindowAfterMarkerAllowsIssue(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	id := seedCrashWindow(t, cfg, true)
	ctx := context.Background()

	// The restart notice is the conservative possible-create prompt: the
	// marker proves dispatch may have happened; attachment rows are never
	// consulted for this known dispatched path.
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.PromotionPhase != store.PromotionIssueCreate {
		t.Fatalf("phase = %q, %v; want the issue_create marker", in.PromotionPhase, err)
	}
	route, ok := cfg.Route(testBotName, testChatID)
	if !ok {
		t.Fatal("route must resolve")
	}
	if err := intake.EnqueuePromotionUnknown(ctx, db, route, *in, nil); err != nil {
		t.Fatalf("enqueue restart notice: %v", err)
	}
	items, err := db.PendingOutbox(ctx, 100)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending outbox = %d, %v; want the admin notice", len(items), err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(items[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Text, "可能已创建 Issue") || !strings.Contains(payload.Text, "--resolve-promotion") {
		t.Errorf("marked restart notice must stay conservatively ambiguous: %s", payload.Text)
	}
	if strings.Contains(payload.Text, "附件上传阶段") || strings.Contains(payload.Text, "--reopen") {
		t.Errorf("marked restart notice must not claim pre-create: %s", payload.Text)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// --issue is allowed: explicit reconciliation for a possible create,
	// with the snapshot receipt listing the manual name and issue link.
	if err := ResolvePromotion(cfg, id, testRepo+"#9", false); err != nil {
		t.Fatalf("--issue must be allowed for an issue_create-marked restart: %v", err)
	}
	db, err = store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	if in, err := db.IntakeByID(ctx, id); err != nil || in.State != store.IntakePromoted || in.IssueKey != testRepo+"#9" {
		t.Fatalf("intake = %+v, %v; want promoted on %s", in, err, testRepo+"#9")
	}
	row, err := db.OutboxItem(ctx, "receipt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	var receipt store.OutboundPayload
	if err := json.Unmarshal(row.Payload, &receipt); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(receipt.Text, "b.pdf") || !strings.Contains(receipt.Text, "https://github.com/"+testRepo+"/issues/9") {
		t.Errorf("reconciliation receipt must list the snapshot name and canonical link: %s", receipt.Text)
	}
}

func TestResolvePromotionRestartWindowAfterMarkerReopenAllowed(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	id := seedCrashWindow(t, cfg, true)
	ctx := context.Background()

	// After the operator verified on GitHub that no issue exists, --reopen
	// remains a valid explicit resolution for a possible create too.
	if err := ResolvePromotion(cfg, id, "", true); err != nil {
		t.Fatalf("reopen after mark: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	in, err := db.IntakeByID(ctx, id)
	if err != nil || in.State != store.IntakeCollecting || in.PromotionPhase != "" {
		t.Fatalf("intake = %+v, %v; want collecting with a cleared journal", in, err)
	}
}

// A long manual snapshot is rendered in full through ordered, bounded
// continuation replies under stable keys, every chunk repeating the
// canonical issue link, all committed in the ONE CompletePromotion
// transaction together with the binding and the scan row.
func TestResolvePromotionReceiptContinuationChunksAreBoundedAndAtomic(t *testing.T) {
	cfg := testConfig(t, "http://127.0.0.1:1", "http://127.0.0.1:2")
	seedDB, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	ctx := context.Background()
	const id = "in_continuation"
	seedPromotingWithUploads(t, seedDB, id, "om_root_cont")
	settleAttachments(t, seedDB, id)
	names := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		names = append(names, fmt.Sprintf("续传清单文件%02d-%s.txt", i, strings.Repeat("长", 120)))
	}
	markIssueCreate(t, seedDB, id, names)
	if err := seedDB.TransitionIntake(ctx, id, store.IntakePromoting, store.IntakePromotionUnknown); err != nil {
		t.Fatalf("mark unknown: %v", err)
	}
	if err := seedDB.Close(); err != nil {
		t.Fatalf("close seeding store: %v", err)
	}

	if err := ResolvePromotion(cfg, id, testRepo+"#9", false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	items, err := db.PendingOutbox(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	var receipts []store.Outbox
	for _, it := range items {
		if strings.HasPrefix(it.Key, "receipt:") {
			receipts = append(receipts, it)
		}
	}
	if len(receipts) < 2 {
		t.Fatalf("receipt rows = %d, want the listing split into bounded continuation replies", len(receipts))
	}
	joined := ""
	for i, r := range receipts {
		var p store.OutboundPayload
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if runes := len([]rune(p.Text)); runes > 2500 {
			t.Errorf("receipt %d = %d runes, exceeds the per-message bound", i, runes)
		}
		if !strings.Contains(p.Text, "https://github.com/"+testRepo+"/issues/9") {
			t.Errorf("receipt %d lacks the canonical issue link: %s", i, p.Text)
		}
		if !strings.Contains(p.Text, "已人工核对：需求已创建为 Issue "+testRepo+"#9") {
			t.Errorf("receipt %d lost the operator-confirmed head: %s", i, p.Text)
		}
		joined += p.Text
	}
	for i, name := range names {
		if !strings.Contains(joined, name) {
			t.Errorf("receipt dropped snapshot name %d (%q)", i, name)
		}
	}
	if strings.Contains(joined, "a.png") {
		t.Errorf("receipt must not list uploaded attachments: %s", joined)
	}
	// Stable continuation keys, all part of the one committed transaction
	// (the intake is already promoted here, so these rows ARE the atomic
	// CompletePromotion outcome).
	for _, key := range []string{"receipt:" + id, "receipt:" + id + ":2", "receipt:" + id + ":3", "scan:" + id} {
		found := false
		for _, it := range items {
			if it.Key == key {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("stable outbox key %q missing from %v", key, func() []string {
				var ks []string
				for _, it := range items {
					ks = append(ks, it.Key)
				}
				return ks
			}())
		}
	}
	if b, err := db.BindingByIssue(ctx, testRepo+"#9"); err != nil || b == nil {
		t.Fatalf("binding must be committed in the same transaction: %v", err)
	}
}
