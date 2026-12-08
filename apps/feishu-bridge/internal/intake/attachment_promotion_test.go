package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// ---------------------------------------------------------------------------
// Offline new-issue attachment-promotion tests: real SQLite plus the fake
// GitHub adapter, driven through the real new-promotion entry point
// (processIntake / Submit). No network, no daemon changes.
// ---------------------------------------------------------------------------

// attSeedURL is a canonical trusted asset URL used to seed recovered rows.
const attSeedURL = "https://github.com/user-attachments/assets/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

const attRequester = "ou_requester"

// promotionEnv is the shared fixture: one collecting intake in a real
// SQLite store with a fake GH adapter and the intake's attachment dir.
type promotionEnv struct {
	t      *testing.T
	db     *store.Store
	svc    *Service
	gh     *fakeGH
	ag     *fakeAgent
	attDir string
	intake store.Intake
	// through is the newest admitted user message id.
	through string
}

func newPromotionEnv(t *testing.T) *promotionEnv {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	gh := &fakeGH{}
	ag := &fakeAgent{}
	attDir := t.TempDir()
	svc := New(Options{
		Routes:             []config.Route{testRoute},
		AttachmentDir:      attDir,
		MaxAttachmentBytes: 1 << 20,
		Debounce:           time.Millisecond,
		Agent:              ag,
		GitHub:             gh,
		DefaultBranch:      fixtureDefaultBranch,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, nil
		},
		Store:        db,
		pollInterval: time.Millisecond,
	})
	in, err := db.CreateIntake(context.Background(), store.Intake{
		ID: "in_promo", Bot: testRoute.Bot, ChatID: testRoute.ChatID,
		Repo: testRoute.Repo, RootMessageID: "om_root_promo",
		RequesterOpenID: attRequester, State: StateCollecting,
	})
	if err != nil {
		t.Fatalf("create intake: %v", err)
	}
	return &promotionEnv{t: t, db: db, svc: svc, gh: gh, ag: ag, attDir: attDir, intake: *in}
}

func completeResult(decisionID string) Result {
	return Result{
		Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: decisionID, DecisionSenderOpenID: attRequester,
		Draft: &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify the result"},
	}
}

func (e *promotionEnv) addUserMessage(id, text string) {
	e.t.Helper()
	if e.through == "" && (text == "可以了" || text == "可以了，开始吧") {
		text = "请新建 Issue：修复截图中的显示问题"
	}
	if _, err := e.db.AddMessage(context.Background(), store.Message{
		IntakeID: e.intake.ID, MessageID: id, SenderOpenID: attRequester,
		Role: RoleUser, Text: text, CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		e.t.Fatalf("add message %s: %v", id, err)
	}
	e.through = id
}

// addAttachment writes the local file inside the intake's per-message
// directory, registers the row and returns the stored row (with its id).
func (e *promotionEnv) addAttachment(messageID, kind, name string, content []byte) store.Attachment {
	e.t.Helper()
	dir := filepath.Join(e.attDir, e.intake.ID, messageID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	path := filepath.Join(dir, safeAttachmentName(name, kind))
	if err := os.WriteFile(path, content, 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := e.db.AddAttachment(context.Background(), store.Attachment{
		IntakeID: e.intake.ID, MessageID: messageID, FileType: kind,
		FileName: name, LocalPath: path, SizeBytes: int64(len(content)),
	}); err != nil {
		e.t.Fatalf("add attachment %s: %v", name, err)
	}
	return e.attachmentByPath(path)
}

// seedSettled moves a pending attachment row through the given explicit
// transition path (from pending) while the intake is temporarily promoting,
// mirroring prior bookkeeping, then restores the intake to collecting. The
// last step carries the asset URL.
func (e *promotionEnv) seedSettled(a store.Attachment, path []string, url string) store.Attachment {
	e.t.Helper()
	ctx := context.Background()
	if err := e.db.ClaimPromotion(ctx, e.intake.ID, e.through); err != nil {
		e.t.Fatalf("seed claim: %v", err)
	}
	from := store.AttachmentPending
	for i, to := range path {
		u := ""
		if i == len(path)-1 {
			u = url
		}
		if err := e.db.TransitionAttachmentUpload(ctx, e.intake.ID, a.ID, from, to, u); err != nil {
			e.t.Fatalf("seed %s: %v", to, err)
		}
		from = to
	}
	if err := e.db.TransitionIntake(ctx, e.intake.ID, StatePromoting, StateCollecting); err != nil {
		e.t.Fatalf("seed restore: %v", err)
	}
	return e.attachmentByID(a.ID)
}

func (e *promotionEnv) process() {
	e.t.Helper()
	e.reloadIntake()
	ctx := e.t.Context()
	rows, err := e.db.Messages(ctx, e.intake.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(rows) > 1 && rows[len(rows)-1].Role == RoleUser &&
		(rows[len(rows)-1].Text == "可以了" || rows[len(rows)-1].Text == "可以了，开始吧") {
		// The legacy fixture's terminal turn may also carry files. Establish
		// a delivered scope that includes all material before a fresh decision.
		old := e.through
		seedSQLiteScope(e.t, e.svc, e.db, e.intake, old)
		e.through = "confirm-" + old
		pfSubmitSQLiteTurn(e.t, e.svc, e.intake, e.through, confirmIssueText, time.Now())
		for i := range e.ag.results {
			if e.ag.results[i].DecisionMessageID == old {
				e.ag.results[i].DecisionMessageID = e.through
			}
		}
	}
	// Drive the real entry point the way Run polls: the store stamps
	// CreatedAt at insert time, so retry until the debounce window has
	// passed or the batch is fully consumed.
	deadline := time.Now().Add(3 * time.Second)
	for e.intake.State == StateCollecting && !e.batchSettled() {
		if time.Now().After(deadline) {
			e.t.Fatal("intake batch never settled")
		}
		e.svc.processIntake(context.Background(), e.intake)
		e.reloadIntake()
		time.Sleep(2 * time.Millisecond)
	}
}

func (e *promotionEnv) batchSettled() bool {
	e.t.Helper()
	rows, err := e.db.Messages(context.Background(), e.intake.ID)
	if err != nil {
		e.t.Fatalf("messages: %v", err)
	}
	for _, m := range rows {
		if !m.Handled && m.Role == RoleUser {
			return false
		}
	}
	return true
}

func (e *promotionEnv) reloadIntake() {
	e.t.Helper()
	fresh, err := e.db.IntakeByID(context.Background(), e.intake.ID)
	if err != nil {
		e.t.Fatalf("reload intake: %v", err)
	}
	e.intake = *fresh
}

func (e *promotionEnv) attachmentRows() []store.Attachment {
	e.t.Helper()
	rows, err := e.db.Attachments(context.Background(), e.intake.ID)
	if err != nil {
		e.t.Fatalf("attachments: %v", err)
	}
	return rows
}

func (e *promotionEnv) attachmentByID(id int64) store.Attachment {
	e.t.Helper()
	for _, a := range e.attachmentRows() {
		if a.ID == id {
			return a
		}
	}
	e.t.Fatalf("attachment %d not found", id)
	return store.Attachment{}
}

func (e *promotionEnv) attachmentByPath(path string) store.Attachment {
	e.t.Helper()
	for _, a := range e.attachmentRows() {
		if a.LocalPath == path {
			return a
		}
	}
	e.t.Fatalf("attachment %s not found", path)
	return store.Attachment{}
}

func (e *promotionEnv) outboxTexts(prefix string) []string {
	e.t.Helper()
	items, err := e.db.PendingOutbox(context.Background(), 200)
	if err != nil {
		e.t.Fatalf("pending outbox: %v", err)
	}
	var out []string
	for _, it := range items {
		if !strings.HasPrefix(it.Key, prefix) {
			continue
		}
		var p store.OutboundPayload
		if err := json.Unmarshal(it.Payload, &p); err != nil {
			e.t.Fatalf("outbox payload %s: %v", it.Key, err)
		}
		out = append(out, p.Text)
	}
	return out
}

func (e *promotionEnv) receiptText() string {
	e.t.Helper()
	texts := e.outboxTexts("notify:")
	if len(texts) == 0 {
		e.t.Fatal("no receipt outbox row")
	}
	return texts[0]
}

func (e *promotionEnv) adminNotice() string {
	e.t.Helper()
	texts := e.outboxTexts("intake:promotion-unknown:")
	if len(texts) == 0 {
		e.t.Fatal("no promotion-unknown admin notice")
	}
	return texts[0]
}

func (e *promotionEnv) createdBody() string {
	e.t.Helper()
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	if len(e.gh.created) == 0 {
		e.t.Fatal("no issue was created")
	}
	return e.gh.created[0].Body
}

func (e *promotionEnv) outboxKeys() []string {
	e.t.Helper()
	items, err := e.db.PendingOutbox(context.Background(), 200)
	if err != nil {
		e.t.Fatalf("pending outbox: %v", err)
	}
	var keys []string
	for _, it := range items {
		keys = append(keys, it.Key)
	}
	return keys
}

func (e *promotionEnv) canonicalDiskPath(a store.Attachment) string {
	e.t.Helper()
	resolved, err := filepath.EvalSymlinks(a.LocalPath)
	if err != nil {
		e.t.Fatalf("resolve %s: %v", a.LocalPath, err)
	}
	return resolved
}

// 1. Success: multiple images upload exactly once each with the explicit
// MIME mapping and route identity, an unsupported file is flagged manual
// without uploading, the body carries complete Markdown images, and the
// receipt lists the manual file name plus the actual Issue URL.
func TestPromotionUploadsImagesAndFlagsUnsupportedManual(t *testing.T) {
	e := newPromotionEnv(t)
	a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.PNG", []byte("png-bytes"))
	notes := e.addAttachment("om_p1", AttachmentKindFile, "notes.txt", []byte("text"))
	b := e.addAttachment("om_p2", AttachmentKindImage, "shot-b.webp", []byte("webp-bytes"))
	e.addUserMessage("om_p1", "看截图")
	e.addUserMessage("om_p2", "可以了，开始吧")
	e.ag.results = []Result{completeResult("om_p2")}
	e.process()

	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	gh := e.gh
	if got := gh.repoIDCalls; got != 1 {
		t.Fatalf("repository id lookups = %d, want exactly one lazy GET", got)
	}
	if got := gh.uploadCount(); got != 2 {
		t.Fatalf("uploads = %d, want 2", got)
	}
	if got := gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	gh.mu.Lock()
	uploads := append([]uploadCall(nil), gh.uploads...)
	cfgDirs := append([]string(nil), gh.cfgDirs...)
	gh.mu.Unlock()
	for _, cfg := range cfgDirs {
		if cfg != testRoute.GHConfigDir {
			t.Fatalf("gh call used cfgDir %q, want route %q", cfg, testRoute.GHConfigDir)
		}
	}
	if uploads[0].Name != "shot-a.PNG" || uploads[0].ContentType != "image/png" {
		t.Errorf("upload0 = %+v, want shot-a.PNG with image/png (case-insensitive classification)", uploads[0])
	}
	if uploads[1].Name != "shot-b.webp" || uploads[1].ContentType != "image/webp" {
		t.Errorf("upload1 = %+v, want shot-b.webp with image/webp", uploads[1])
	}
	if uploads[0].LocalPath != e.canonicalDiskPath(a) {
		t.Errorf("upload0 path = %q, want the safe canonical path %q", uploads[0].LocalPath, e.canonicalDiskPath(a))
	}
	if uploads[0].RepositoryID <= 0 {
		t.Errorf("upload0 repository id = %d, want the resolved positive id", uploads[0].RepositoryID)
	}

	url1, url2 := canonicalUploadURL(1), canonicalUploadURL(2)
	body := e.createdBody()
	if !strings.Contains(body, "## Attachments") {
		t.Errorf("body lacks the Attachments section:\n%s", body)
	}
	if !strings.Contains(body, "![shot-a.PNG]("+url1+")") || !strings.Contains(body, "![shot-b.webp]("+url2+")") {
		t.Errorf("body lacks the complete Markdown images:\n%s", body)
	}
	if len(body) > maxIssueBodyBytes {
		t.Errorf("body length = %d exceeds the limit", len(body))
	}

	row := e.attachmentByID(a.ID)
	if row.UploadState != store.AttachmentUploaded || row.AssetURL != url1 {
		t.Errorf("row a = %s/%s, want uploaded/%s", row.UploadState, row.AssetURL, url1)
	}
	row = e.attachmentByID(b.ID)
	if row.UploadState != store.AttachmentUploaded || row.AssetURL != url2 {
		t.Errorf("row b = %s/%s, want uploaded/%s", row.UploadState, row.AssetURL, url2)
	}
	row = e.attachmentByID(notes.ID)
	if row.UploadState != store.AttachmentManualRequired || row.AssetURL != "" {
		t.Errorf("unsupported row = %s/%s, want manual_required with no URL", row.UploadState, row.AssetURL)
	}

	receipt := e.receiptText()
	if !strings.Contains(receipt, "https://github.com/1b-coach/mr-1b/issues/101") {
		t.Errorf("receipt lacks the actual issue url: %s", receipt)
	}
	if !strings.Contains(receipt, "notes.txt") {
		t.Errorf("receipt does not list the manual file: %s", receipt)
	}
	if strings.Contains(receipt, "shot-a.PNG") || strings.Contains(receipt, "shot-b.webp") {
		t.Errorf("receipt must not list uploaded files: %s", receipt)
	}
	// The whole batch was consumed with the promotion.
	for _, m := range func() []store.Message {
		rows, err := e.db.Messages(context.Background(), e.intake.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}() {
		if !m.Handled {
			t.Errorf("message %s left unhandled", m.MessageID)
		}
	}
}

// 2. A definitive refusal settles the row manual_required and continues to
// create exactly once — the refused upload is never retried.
func TestPromotionUploadRefusalMarksManualAndContinues(t *testing.T) {
	e := newPromotionEnv(t)
	a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{completeResult("om_p1")}
	e.gh.uploadErr = fmt.Errorf("gh attachment upload failed (HTTP 413): too large: %w", ErrAttachmentRejected)
	e.process()

	if got := e.gh.uploadCount(); got != 1 {
		t.Fatalf("uploads = %d, want exactly one refused POST", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1 (refusal continues)", got)
	}
	if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentManualRequired || row.AssetURL != "" {
		t.Fatalf("row = %s/%s, want manual_required without URL", row.UploadState, row.AssetURL)
	}
	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	if body := e.createdBody(); strings.Contains(body, "## Attachments") {
		t.Errorf("refused image must not render:\n%s", body)
	}
	if receipt := e.receiptText(); !strings.Contains(receipt, "shot-a.png") {
		t.Errorf("receipt must list the refused file: %s", receipt)
	}
}

// 3. Ambiguous upload outcomes (timeout, 5xx-ish transport failure,
// untrusted returned URL) stop the create, transition the intake to
// promotion_unknown (uploading -> upload_unknown in the same transaction),
// enqueue the redacted attachment-phase notice, and never replay the POST.
func TestPromotionUploadUnknownNoReplayNoCreate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		uploadErr error
		uploadURL string
		causeWant string
	}{
		{
			name:      "timeout",
			uploadErr: fmt.Errorf("gh attachment upload: timeout after 1m0s: no diagnostic on stderr: %w", context.DeadlineExceeded),
			causeWant: "timeout after 1m0s",
		},
		{
			name:      "server 5xx",
			uploadErr: errors.New("gh attachment upload: command failed (exit 1): HTTP 503 backend unavailable token=ghp_secret_token_value"),
			causeWant: "503",
		},
		{
			name:      "untrusted returned url",
			uploadURL: "https://evil.example/att",
			causeWant: "untrusted url",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
			b := e.addAttachment("om_p2", AttachmentKindImage, "shot-b.png", []byte("png"))
			e.addUserMessage("om_p1", "图一")
			e.addUserMessage("om_p2", "可以了")
			e.ag.results = []Result{completeResult("om_p2")}
			e.gh.uploadErr = tc.uploadErr
			e.gh.uploadURL = tc.uploadURL
			e.process()

			if got := e.gh.uploadCount(); got != 1 {
				t.Fatalf("uploads = %d, want exactly one POST with no replay", got)
			}
			if got := e.gh.createCount(); got != 0 {
				t.Fatalf("creates = %d, want 0 (create must not run after an ambiguous upload)", got)
			}
			if e.intake.State != StatePromotionUnknwn {
				t.Fatalf("intake state = %s, want promotion_unknown", e.intake.State)
			}
			row := e.attachmentByID(a.ID)
			if row.UploadState != store.AttachmentUploadUnknown || row.AssetURL != "" {
				t.Errorf("failed row = %s/%s, want upload_unknown without URL", row.UploadState, row.AssetURL)
			}
			// The second image was never attempted: it stays pending.
			if row := e.attachmentByID(b.ID); row.UploadState != store.AttachmentPending {
				t.Errorf("untouched row = %s, want still pending", row.UploadState)
			}
			notice := e.adminNotice()
			for _, want := range []string{"附件上传阶段", "Issue 尚未创建", "--resolve-promotion in_promo --reopen", "原因：", tc.causeWant} {
				if !strings.Contains(notice, want) {
					t.Errorf("admin notice lacks %q: %s", want, notice)
				}
			}
			if strings.Contains(notice, "ghp_secret_token_value") || strings.Contains(notice, "https://") {
				t.Errorf("admin notice leaks secrets or urls: %s", notice)
			}
			for _, key := range e.outboxKeys() {
				if strings.HasSuffix(key, "issue-unknown") {
					t.Errorf("generic create-unknown card present although create never ran: %s", key)
				}
			}
		})
	}
}

// 4. A repository-id lookup failure keeps the intake collecting with a
// bounded redacted notice inviting a fresh confirmation; nothing uploads.
func TestRepositoryIDFailureKeepsCollectingWithRedactedNotice(t *testing.T) {
	e := newPromotionEnv(t)
	a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{completeResult("om_p1")}
	e.gh.repoIDErr = errors.New("gh repository id lookup: command failed (exit 1): HTTP 500 token=ghp_leaky_token_xyz")
	e.process()

	if got := e.gh.repoIDCalls; got != 1 {
		t.Fatalf("repo id calls = %d, want 1", got)
	}
	if got := e.gh.uploadCount() + e.gh.createCount(); got != 0 {
		t.Fatalf("github writes = %d, want 0", got)
	}
	if e.intake.State != StateCollecting {
		t.Fatalf("intake state = %s, want collecting", e.intake.State)
	}
	if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentPending {
		t.Errorf("row = %s, want still pending", row.UploadState)
	}
	noticeTexts := e.outboxTexts("notice:")
	joined := strings.Join(noticeTexts, "|")
	if !strings.Contains(joined, "附件上传准备暂时失败") || !strings.Contains(joined, "repository id lookup") ||
		!strings.Contains(joined, "[REDACTED]") || !strings.Contains(joined, "再说一次「可以了」") {
		t.Errorf("preflight notice lacks the redacted cause or fresh-confirmation invite: %v", noticeTexts)
	}
	if strings.Contains(joined, "ghp_leaky_token_xyz") {
		t.Errorf("preflight notice leaks the token: %v", noticeTexts)
	}
	for _, m := range func() []store.Message {
		rows, err := e.db.Messages(context.Background(), e.intake.ID)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}() {
		if !m.Handled {
			t.Errorf("message %s left unhandled after the preflight failure", m.MessageID)
		}
	}
}

// 5. Recovered uploaded URLs are reused without a new POST; a corrupted
// stored URL is never rendered and only listed; manual_required rows stay
// manual and are listed in the receipt.
func TestPromotionReusesRecoveredUploadsAndKeepsManual(t *testing.T) {
	e := newPromotionEnv(t)
	c := e.addAttachment("om_p1", AttachmentKindImage, "recovered.png", []byte("png"))
	d := e.addAttachment("om_p1", AttachmentKindImage, "bad-url.png", []byte("png"))
	notes := e.addAttachment("om_p1", AttachmentKindFile, "notes.txt", []byte("text"))
	e.addAttachment("om_p1", AttachmentKindImage, "fresh.png", []byte("png"))
	e.addUserMessage("om_p1", "看截图")
	// The seeding claim consumes the first batch; the fresh confirmation
	// below re-arms promotion while keeping om_p1's attachments admitted.
	e.seedSettled(c, []string{store.AttachmentUploading, store.AttachmentUploaded}, attSeedURL)
	e.seedSettled(d, []string{store.AttachmentUploading, store.AttachmentUploaded}, "https://evil.example/att.png")
	e.seedSettled(notes, []string{store.AttachmentManualRequired}, "")
	e.addUserMessage("om_p2", "可以了")
	e.ag.results = []Result{completeResult("om_p2")}
	e.process()

	if got := e.gh.uploadCount(); got != 1 {
		t.Fatalf("uploads = %d, want only the fresh pending image", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	body := e.createdBody()
	if !strings.Contains(body, "![recovered.png]("+attSeedURL+")") {
		t.Errorf("body must reuse the recovered uploaded url:\n%s", body)
	}
	if !strings.Contains(body, "![fresh.png]("+canonicalUploadURL(1)+")") {
		t.Errorf("body must contain the freshly uploaded image:\n%s", body)
	}
	if strings.Contains(body, "evil.example") {
		t.Errorf("body must never render an untrusted stored url:\n%s", body)
	}
	if row := e.attachmentByID(d.ID); row.UploadState != store.AttachmentUploaded {
		t.Errorf("corrupted row state = %s, want still uploaded (no transition possible)", row.UploadState)
	}
	if row := e.attachmentByID(notes.ID); row.UploadState != store.AttachmentManualRequired {
		t.Errorf("manual row = %s, want manual_required unchanged", row.UploadState)
	}
	receipt := e.receiptText()
	if !strings.Contains(receipt, "bad-url.png") || !strings.Contains(receipt, "notes.txt") {
		t.Errorf("receipt must list the unrenderable and manual files: %s", receipt)
	}
	if strings.Contains(receipt, "recovered.png") || strings.Contains(receipt, "fresh.png") {
		t.Errorf("receipt must not list uploaded images: %s", receipt)
	}
}

// 6. The reuse path never calls the attachment methods and leaves pending
// rows untouched.
func TestReusePathDoesNotUpload(t *testing.T) {
	be := newFakeStore()
	existing := IssueRef{Number: 7, Title: "登录按钮无反应", URL: "https://github.com/1b-coach/mr-1b/issues/7"}
	ag := &fakeAgent{
		results: []Result{
			{Intent: IntentComplete, Reply: "ok", DecisionMessageID: "om_r1", DecisionSenderOpenID: attRequester,
				Draft: &Draft{Title: "登录按钮无反应", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "登录按钮可点击"}},
			{Intent: IntentComplete, Reply: "沿用", DecisionMessageID: "om_r2", DecisionSenderOpenID: attRequester,
				Draft: &Draft{Title: "x", Goal: "y", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "验证登录"}, DuplicateChoice: DupChoiceReuse, DuplicateIssue: 7},
		},
		dedupeFn: func(r DedupeRequest) (DedupeResult, error) { return DedupeResult{DuplicateIssue: 7}, nil },
	}
	gh := &fakeGH{issues: []IssueRef{existing}}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	if err := svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "om_r1",
		SenderOpenID: attRequester, ChatID: testRoute.ChatID, Text: "请新建 Issue：修复登录按钮无反应", MentionedBot: true,
		Resources: []feishu.Resource{{Key: "img_k1", Kind: "image", Name: "pic.png"}}}); err != nil {
		t.Fatal(err)
	}
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		for _, in := range be.intakes {
			return in.DuplicateIssueKey == "1b-coach/mr-1b#7"
		}
		return false
	})
	deliverFakeScopeByRoot(t, be, "om_r1", "om_r1")
	if err := svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "om_r2", RootID: "om_r1",
		SenderOpenID: attRequester, ChatID: testRoute.ChatID, Text: "沿用", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		_, ok := be.bindings["1b-coach/mr-1b#7"]
		return ok
	})
	if got := gh.uploadCount() + gh.repoIDCalls + gh.createCount(); got != 0 {
		t.Fatalf("reuse performed %d attachment/create calls, want 0", got)
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	for _, a := range be.atts {
		if a.UploadState != store.AttachmentPending || a.AssetURL != "" {
			t.Errorf("reuse changed attachment state: %s/%s", a.UploadState, a.AssetURL)
		}
	}
}

// 7. Route identity holds for every gh operation, the repository-id lookup
// happens before the claim (intake still collecting), and the pending ->
// uploading CAS is durably observed before the POST fires.
func TestPromotionRouteIdentityAndCASBeforePOST(t *testing.T) {
	e := newPromotionEnv(t)
	a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{completeResult("om_p1")}

	var routeMu sync.Mutex
	casObserved := false
	e.gh.onRepositoryID = func() {
		in, err := e.db.IntakeByID(context.Background(), e.intake.ID)
		if err != nil {
			t.Errorf("repo id hook: %v", err)
			return
		}
		if in.State != StateCollecting {
			t.Errorf("repository lookup ran after the claim: state = %s", in.State)
		}
	}
	e.gh.onUpload = func(call uploadCall) {
		routeMu.Lock()
		defer routeMu.Unlock()
		row := e.attachmentByID(a.ID)
		if row.UploadState != store.AttachmentUploading {
			t.Errorf("attachment state at POST time = %s, want uploading (CAS must be persisted first)", row.UploadState)
		}
		casObserved = true
	}
	e.process()

	routeMu.Lock()
	defer routeMu.Unlock()
	if !casObserved {
		t.Fatal("upload hook never observed the persisted CAS state")
	}
	e.gh.mu.Lock()
	defer e.gh.mu.Unlock()
	for i, cfg := range e.gh.cfgDirs {
		if cfg != testRoute.GHConfigDir {
			t.Errorf("gh call %d used cfgDir %q, want %q", i, cfg, testRoute.GHConfigDir)
		}
	}
}

// 8. A canceled request context before dispatching the create aborts
// pre-create: promotion_unknown with the attachment-phase notice, never a
// generic create-unknown card and never a create call.
func TestCanceledContextBeforeCreateAbortsPreCreate(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{}
	gh := &fakeGH{}
	svc, fs, _ := newTestService(t, be, ag, gh)
	ctx := context.Background()
	in, err := fs.CreateIntake(ctx, store.Intake{
		ID: "in_cancel", Bot: testRoute.Bot, ChatID: testRoute.ChatID,
		Repo: testRoute.Repo, RootMessageID: "om_root_cancel",
		RequesterOpenID: attRequester, State: StateCollecting,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: "om_c1", SenderOpenID: attRequester,
		Role: RoleUser, Text: "可以了", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	svc.createIssue(cctx, in, completeResult("om_c1"), "om_c1")

	if got := gh.createCount() + gh.uploadCount() + gh.repoIDCalls; got != 0 {
		t.Fatalf("github calls = %d, want 0 on a canceled context", got)
	}
	got, err := fs.IntakeByID(ctx, in.ID)
	if err != nil || got.State != StatePromotionUnknwn {
		t.Fatalf("intake state = %v (err %v), want promotion_unknown", got, err)
	}
	notice := ""
	fs.mu.Lock()
	for _, o := range fs.outbox {
		if strings.HasPrefix(o.Key, "intake:promotion-unknown:") {
			var p store.OutboundPayload
			_ = json.Unmarshal(o.Payload, &p)
			notice = p.Text
		}
	}
	fs.mu.Unlock()
	if !strings.Contains(notice, "提交 Issue 前") || !strings.Contains(notice, "context canceled") ||
		!strings.Contains(notice, "--resolve-promotion in_cancel --reopen") {
		t.Fatalf("attachment-phase notice lost the canceled cause: %s", notice)
	}
	for _, item := range fs.outbox {
		if strings.HasSuffix(item.Key, "issue-unknown") {
			t.Errorf("generic create-unknown card present: %s", item.Key)
		}
	}
}

// 9. Attachments from messages that were never admitted (downloaded ahead
// of admission) or that escape the attachment directory are never uploaded.
func TestExcludedAndUnsafeAttachmentsAreNotUploaded(t *testing.T) {
	e := newPromotionEnv(t)
	a := e.addAttachment("om_p1", AttachmentKindImage, "admitted.png", []byte("png"))
	ghost := e.addAttachment("om_ghost", AttachmentKindImage, "ghost.png", []byte("png"))
	// A recorded path that escapes the message directory via symlink.
	escape := e.addAttachment("om_p1", AttachmentKindImage, "escape.png", []byte("png"))
	outside := filepath.Join(e.attDir, "outside-secret.png")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(escape.LocalPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, escape.LocalPath); err != nil {
		t.Fatal(err)
	}
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{completeResult("om_p1")}
	e.process()

	if got := e.gh.uploadCount(); got != 1 {
		t.Fatalf("uploads = %d, want only the admitted safe image", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	if row := e.attachmentByID(ghost.ID); row.UploadState != store.AttachmentPending {
		t.Errorf("never-admitted row = %s, want untouched pending", row.UploadState)
	}
	if row := e.attachmentByID(escape.ID); row.UploadState != store.AttachmentManualRequired {
		t.Errorf("symlink-escape row = %s, want manual_required", row.UploadState)
	}
	if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentUploaded {
		t.Errorf("admitted row = %s, want uploaded", row.UploadState)
	}
	if body := e.createdBody(); strings.Contains(body, "ghost.png") || strings.Contains(body, "escape.png") {
		t.Errorf("excluded or unsafe files must not render:\n%s", body)
	}
	if receipt := e.receiptText(); !strings.Contains(receipt, "escape.png") {
		t.Errorf("receipt must list the unsafe file as manual: %s", receipt)
	}
}

// 10. When attachments alone would overflow, excess pending images are
// skipped into manual_required BEFORE any dispatch: they are never
// uploaded, the complete body is preserved within the limit, and the
// success receipt lists their names.
func TestOverflowSkipsExcessPendingImagesIntoManual(t *testing.T) {
	e := newPromotionEnv(t)
	padDraft := func(pad int) *Draft {
		return &Draft{Title: "t", Goal: "g", ProblemEvidence: strings.Repeat("x", pad),
			NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify the result"}
	}
	first := issueAttachment{Name: "fit.png", URL: canonicalAssetURLPlaceholder()}
	target := maxIssueBodyBytes - len(attachmentsSectionHeader) - attachmentLineLen(first)
	// Length-neutral probe: an empty evidence renders as "unknown".
	probe := len("unknown")
	base0 := buildIssueBody(&e.intake, padDraft(probe))
	draft := padDraft(target - len(base0) + probe)
	base := buildIssueBody(&e.intake, draft)
	if len(base) != target {
		t.Fatalf("test setup: padded base = %d, want %d", len(base), target)
	}

	fit := e.addAttachment("om_p1", AttachmentKindImage, "fit.png", []byte("png"))
	extra := e.addAttachment("om_p1", AttachmentKindImage, "extra.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{Result{
		Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: "om_p1", DecisionSenderOpenID: attRequester, Draft: draft,
	}}
	e.process()

	if got := e.gh.uploadCount(); got != 1 {
		t.Fatalf("uploads = %d, want only the fitting image", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	body := e.createdBody()
	if len(body) > maxIssueBodyBytes {
		t.Fatalf("created body length = %d exceeds the limit", len(body))
	}
	if !strings.Contains(body, "![fit.png]("+canonicalUploadURL(1)+")") {
		t.Errorf("body lacks the fitting image:\n%s", body)
	}
	if strings.Contains(body, "extra.png") {
		t.Errorf("skipped image must not render:\n%s", body)
	}
	for _, section := range []string{"## Problem & Evidence", "## Goal", "## Acceptance Criteria"} {
		if !strings.Contains(body, section) {
			t.Errorf("body lost its complete structure (%s):\n%s", section, body)
		}
	}
	if row := e.attachmentByID(extra.ID); row.UploadState != store.AttachmentManualRequired {
		t.Errorf("skipped row = %s, want manual_required", row.UploadState)
	}
	if row := e.attachmentByID(fit.ID); row.UploadState != store.AttachmentUploaded {
		t.Errorf("fitting row = %s, want uploaded", row.UploadState)
	}
	if receipt := e.receiptText(); !strings.Contains(receipt, "extra.png") {
		t.Errorf("receipt must list the skipped file: %s", receipt)
	}
}

// 11. A previously uploaded image that cannot fit stays uploaded (its fact
// never changes) and is only listed for manual inclusion.
func TestUploadedImageThatCannotFitIsListedForManualInclusion(t *testing.T) {
	e := newPromotionEnv(t)
	rec := e.addAttachment("om_p1", AttachmentKindImage, "big-rec.png", []byte("png"))
	padDraft := func(pad int) *Draft {
		return &Draft{Title: "t", Goal: "g", ProblemEvidence: strings.Repeat("x", pad),
			NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify the result"}
	}
	big := issueAttachment{Name: "big-rec.png", URL: attSeedURL}
	target := maxIssueBodyBytes - len(attachmentsSectionHeader) - attachmentLineLen(big) + 1
	// Length-neutral probe: an empty evidence renders as "unknown".
	probe := len("unknown")
	base0 := buildIssueBody(&e.intake, padDraft(probe))
	draft := padDraft(target - len(base0) + probe)
	e.addUserMessage("om_p1", "看截图")
	e.seedSettled(rec, []string{store.AttachmentUploading, store.AttachmentUploaded}, attSeedURL)
	e.addUserMessage("om_p2", "可以了")
	e.ag.results = []Result{Result{
		Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: "om_p2", DecisionSenderOpenID: attRequester, Draft: draft,
	}}
	e.process()

	if got := e.gh.uploadCount(); got != 0 {
		t.Fatalf("uploads = %d, want 0 (recovered image needs no POST)", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	if row := e.attachmentByID(rec.ID); row.UploadState != store.AttachmentUploaded || row.AssetURL != attSeedURL {
		t.Errorf("row = %s/%s, want still uploaded with its committed url", row.UploadState, row.AssetURL)
	}
	if body := e.createdBody(); strings.Contains(body, "## Attachments") || strings.Contains(body, "big-rec.png") {
		t.Errorf("non-fitting uploaded image must not render:\n%s", body)
	}
	if receipt := e.receiptText(); !strings.Contains(receipt, "big-rec.png") {
		t.Errorf("receipt must list the non-fitting uploaded image: %s", receipt)
	}
}

// 12. Path safety: only regular files resolving inside the intended
// per-message attachment directory are usable for uploads.
func TestResolveAttachmentFileSafety(t *testing.T) {
	base := t.TempDir()
	msgDir := filepath.Join(base, "in_x", "om_x")
	if err := os.MkdirAll(msgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	row := func(p string) store.Attachment {
		return store.Attachment{IntakeID: "in_x", MessageID: "om_x", LocalPath: p, FileName: "a.png"}
	}
	p := filepath.Join(msgDir, "a.png")
	if err := os.WriteFile(p, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, rerr := resolveAttachmentFile(base, row(p)); rerr != nil || got != want {
		t.Fatalf("regular file = %q, %v; want %q, nil", got, rerr, want)
	}
	for name, path := range map[string]string{
		"missing":     filepath.Join(msgDir, "gone.png"),
		"directory":   func() string { d := filepath.Join(msgDir, "sub"); os.Mkdir(d, 0o755); return d }(),
		"outside dir": func() string { o := filepath.Join(base, "outside.png"); os.WriteFile(o, []byte("x"), 0o600); return o }(),
		"traversal":   filepath.Join(msgDir, "..", "..", "outside.png"),
		"symlink file": func() string {
			s := filepath.Join(msgDir, "link.png")
			os.Symlink(filepath.Join(base, "outside.png"), s)
			return s
		}(),
	} {
		if _, err := resolveAttachmentFile(base, row(path)); err == nil {
			t.Errorf("%s: expected rejection for %s", name, path)
		}
	}
	// A symlinked message directory pointing outside the workspace must be
	// rejected even though the file inside it is a regular file.
	realDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(realDir, "b.png"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(base, "in_x", "om_link")); err != nil {
		t.Fatal(err)
	}
	linked := store.Attachment{IntakeID: "in_x", MessageID: "om_link",
		LocalPath: filepath.Join(base, "in_x", "om_link", "b.png")}
	if _, err := resolveAttachmentFile(base, linked); err == nil {
		t.Error("symlinked message directory escape must be rejected")
	}
}

// 13. Case-insensitive classification with the explicit MIME mapping.
func TestImageUploadClassification(t *testing.T) {
	cases := []struct {
		name string
		mime string
		ok   bool
	}{
		{"a.png", "image/png", true},
		{"B.JPG", "image/jpeg", true},
		{"c.JPeG", "image/jpeg", true},
		{"d.GIF", "image/gif", true},
		{"e.WebP", "image/webp", true},
		{"noext", "", false},
		{"f.bmp", "", false},
		{"g.png.txt", "", false},
		{"h.tiff", "", false},
	}
	for _, c := range cases {
		mime, ok := imageUploadClassification(c.name)
		if ok != c.ok || (ok && mime != c.mime) {
			t.Errorf("imageUploadClassification(%q) = %q, %v; want %q, %v", c.name, mime, ok, c.mime, c.ok)
		}
	}
}

// 14. A large manual list is never truncated or dropped: every downloaded
// file name (including one longer than 64 runes) appears in full, the
// listing splits into bounded Feishu receipt messages that all carry the
// actual Issue URL, every chunk lands in the CompletePromotion transaction
// under a stable outbox key, and a small list stays the single success
// reply (covered by the other receipt tests).
func TestPromotionReceiptListsAllManualNamesInBoundedChunks(t *testing.T) {
	e := newPromotionEnv(t)
	longName := "超长文件名-" + strings.Repeat("很", 60) + "-report.txt" // 77 runes > 64
	names := []string{longName}
	for i := 1; i <= 39; i++ {
		names = append(names, fmt.Sprintf("附件清单编号%02d-%s.txt", i, strings.Repeat("数", 120)))
	}
	var rows []store.Attachment
	for i, name := range names {
		msgID := fmt.Sprintf("om_f%02d", i)
		rows = append(rows, e.addAttachment(msgID, AttachmentKindFile, name, []byte("text")))
		e.addUserMessage(msgID, "附件来了")
	}
	e.addUserMessage("om_review", "可以了")
	e.ag.results = []Result{completeResult("om_review")}
	e.process()

	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	if got := e.gh.uploadCount(); got != 0 {
		t.Fatalf("uploads = %d, want 0 (all files are unsupported)", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	for i, row := range rows {
		if row := e.attachmentByID(row.ID); row.UploadState != store.AttachmentManualRequired {
			t.Errorf("row %d = %s, want manual_required", i, row.UploadState)
		}
	}
	chunks := e.outboxTexts("notify:")
	if len(chunks) < 2 {
		t.Fatalf("receipt chunks = %d, want the listing split into multiple bounded messages", len(chunks))
	}
	issueURL := "https://github.com/1b-coach/mr-1b/issues/101"
	joined := ""
	for i, chunk := range chunks {
		if n := len([]rune(chunk)); n > receiptChunkRunes {
			t.Errorf("receipt chunk %d = %d runes, exceeds the per-message bound", i, n)
		}
		if !strings.Contains(chunk, "需求已建 Issue："+issueURL) {
			t.Errorf("receipt chunk %d lacks the issue url: %s", i, chunk)
		}
		joined += chunk
	}
	for _, name := range names {
		if !strings.Contains(joined, name) {
			t.Errorf("receipt dropped or truncated the file name %q", name)
		}
	}
	if strings.Contains(joined, "…") {
		t.Errorf("receipt still truncates or elides names: %s", joined)
	}
	if !strings.Contains(chunks[0], longName) {
		t.Errorf("the first receipt chunk must open the listing with the first file: %s", chunks[0])
	}
	wantKeys := []string{"notify:1b-coach/mr-1b#101:promoted"}
	for i := 2; i <= len(chunks); i++ {
		wantKeys = append(wantKeys, fmt.Sprintf("notify:1b-coach/mr-1b#101:promoted:%d", i))
	}
	keys := map[string]bool{}
	for _, k := range e.outboxKeys() {
		keys[k] = true
	}
	for i, want := range wantKeys {
		if !keys[want] {
			t.Errorf("stable receipt key %q missing from outbox keys %v", want, e.outboxKeys())
			continue
		}
		row, err := e.db.OutboxItem(context.Background(), want)
		if err != nil {
			t.Fatal(err)
		}
		var payload store.OutboundPayload
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if (payload.IntakeCard != nil) != (i == 0) {
			t.Errorf("receipt %s must only update the progress card for the first chunk", want)
		}
	}
	if !keys["scan:1b-coach/mr-1b#101"] {
		t.Errorf("scan row missing from outbox keys %v", e.outboxKeys())
	}
}

// 15. A canceled request context during an upload must not discard a known
// outcome: a returned asset URL is settled uploaded and a definitive
// refusal is settled manual_required (never upload_unknown), while the
// create itself still aborts pre-create because cancellation is checked
// before the issue mutation.
type observeUploadSettlement struct {
	Backend
	onSettle func(context.Context)
}

func (s observeUploadSettlement) TransitionAttachmentUpload(ctx context.Context, intakeID string, id int64, from, to, url string) error {
	if from == store.AttachmentUploading {
		s.onSettle(ctx)
	}
	return s.Backend.TransitionAttachmentUpload(ctx, intakeID, id, from, to, url)
}

func TestCanceledUploadSettlesKnownOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal bool
	}{
		{name: "known url", refusal: false},
		{name: "definitive refusal", refusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
			e.addUserMessage("om_p1", "可以了")
			e.reloadIntake()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var uploadReturned time.Time
			e.gh.onUpload = func(uploadCall) {
				cancel()
				uploadReturned = time.Now()
			}
			e.svc.be = observeUploadSettlement{Backend: e.svc.be, onSettle: func(ctx context.Context) {
				if deadline, ok := ctx.Deadline(); !ok || deadline.Before(uploadReturned.Add(settleTimeout)) {
					t.Errorf("settlement deadline %v must give a fresh timeout after the upload", deadline)
				}
			}}
			if tc.refusal {
				e.gh.uploadErr = fmt.Errorf("gh attachment upload failed (HTTP 413): too large: %w", ErrAttachmentRejected)
			}
			e.svc.createIssue(ctx, &e.intake, completeResult("om_p1"), "om_p1")

			if got := e.gh.uploadCount(); got != 1 {
				t.Fatalf("uploads = %d, want exactly one POST", got)
			}
			if got := e.gh.createCount(); got != 0 {
				t.Fatalf("creates = %d, want 0 (canceled before the create mutation)", got)
			}
			row := e.attachmentByID(a.ID)
			if tc.refusal {
				if row.UploadState != store.AttachmentManualRequired || row.AssetURL != "" {
					t.Errorf("refused row = %s/%s, want manual_required (cancellation must not turn a definitive refusal into upload_unknown)",
						row.UploadState, row.AssetURL)
				}
			} else {
				if row.UploadState != store.AttachmentUploaded || row.AssetURL != canonicalUploadURL(1) {
					t.Errorf("uploaded row = %s/%s, want uploaded with the known asset url (cancellation must not discard it)",
						row.UploadState, row.AssetURL)
				}
			}
			fresh, err := e.db.IntakeByID(context.Background(), e.intake.ID)
			if err != nil || fresh.State != StatePromotionUnknwn {
				t.Fatalf("intake state = %v (err %v), want promotion_unknown", fresh, err)
			}
			notice := e.adminNotice()
			for _, want := range []string{"提交 Issue 前", "Issue 尚未创建", "--resolve-promotion in_promo --reopen"} {
				if !strings.Contains(notice, want) {
					t.Errorf("admin notice lacks %q: %s", want, notice)
				}
			}
			for _, key := range e.outboxKeys() {
				if strings.HasSuffix(key, "issue-unknown") {
					t.Errorf("generic create-unknown card present although create never ran: %s", key)
				}
			}
		})
	}
}

// failingTransitionStore injects a non-conflict failure into the local
// intake transition a bounded number of times while delegating everything
// else to the wrapped backend.
type failingTransitionStore struct {
	Backend
	err  error
	fail int
}

func (f *failingTransitionStore) TransitionIntake(ctx context.Context, id, from, to string) error {
	if f.fail > 0 {
		f.fail--
		return f.err
	}
	return f.Backend.TransitionIntake(ctx, id, from, to)
}

// 16. A failed local promoting→promotion_unknown transition never emits
// repair instructions: a row that is still promoting must not be offered
// --reopen (no fallback to the pre-transition snapshot), while a row that
// verifiably IS promotion_unknown after the failed transition still gets
// its once-per-transition notice.
func TestFailedPromotionTransitionEmitsNoRepairNotice(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     string
		wantRows  int
		wantClaim string
	}{
		{name: "still promoting: no repair actions", state: StatePromoting, wantRows: 0},
		{name: "verified promotion_unknown: notice enqueued", state: StatePromotionUnknwn, wantRows: 1,
			wantClaim: "--resolve-promotion in_stuck --reopen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := newFakeStore()
			ag := &fakeAgent{}
			gh := &fakeGH{}
			svc, fs, _ := newTestService(t, be, ag, gh)
			ctx := context.Background()
			if _, err := fs.CreateIntake(ctx, store.Intake{
				ID: "in_stuck", Bot: testRoute.Bot, ChatID: testRoute.ChatID,
				Repo: testRoute.Repo, RootMessageID: "om_root_stuck",
				RequesterOpenID: attRequester, State: tc.state,
				UpdatedAt: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			svc.be = &failingTransitionStore{Backend: fs, fail: 1,
				err: errors.New("sqlite busy: database is locked")}
			svc.recordPromotionUnknown(ctx, store.Intake{
				ID: "in_stuck", Bot: testRoute.Bot, ChatID: testRoute.ChatID,
				State: StatePromoting,
			}, attachmentPhaseCause(errors.New("attachment upload boom")))

			fs.mu.Lock()
			rows := append([]store.Outbox(nil), fs.outbox...)
			state := fs.intakes["in_stuck"].State
			fs.mu.Unlock()
			if len(rows) != tc.wantRows {
				t.Fatalf("outbox rows = %d, want %d (a failed local transition must not emit misleading repair actions)",
					len(rows), tc.wantRows)
			}
			if tc.state == StatePromoting && state != StatePromoting {
				t.Errorf("intake state = %s, want still promoting (the failed transition must not be treated as a state change)", state)
			}
			for _, row := range rows {
				var p store.OutboundPayload
				if err := json.Unmarshal(row.Payload, &p); err != nil {
					t.Fatalf("outbox payload %s: %v", row.Key, err)
				}
				if !strings.HasPrefix(row.Key, "intake:promotion-unknown:in_stuck:") {
					t.Errorf("notice key = %q, want the stable once-per-transition prefix", row.Key)
				}
				if !strings.Contains(p.Text, tc.wantClaim) {
					t.Errorf("notice lacks %q: %s", tc.wantClaim, p.Text)
				}
			}
		})
	}
}

// 17. When every supported pending image definitively cannot fit even on
// an otherwise empty Attachments section, no repository-id preflight GET
// runs and nothing uploads: the overflow images are flagged manual_required
// and the issue is created normally from the full-length base body.
func TestNothingFitsSkipsRepositoryIDPreflight(t *testing.T) {
	e := newPromotionEnv(t)
	padDraft := func(pad int) *Draft {
		return &Draft{Title: "t", Goal: "g", ProblemEvidence: strings.Repeat("x", pad),
			NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify the result"}
	}
	// Length-neutral probe: an empty evidence renders as "unknown".
	probe := len("unknown")
	base0 := buildIssueBody(&e.intake, padDraft(probe))
	draft := padDraft(maxIssueBodyBytes - len(base0) + probe)
	if base := buildIssueBody(&e.intake, draft); len(base) != maxIssueBodyBytes {
		t.Fatalf("test setup: padded base = %d, want exactly the limit", len(base))
	}
	a := e.addAttachment("om_p1", AttachmentKindImage, "big-a.png", []byte("png"))
	b := e.addAttachment("om_p1", AttachmentKindImage, "big-b.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{Result{
		Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: "om_p1", DecisionSenderOpenID: attRequester, Draft: draft,
	}}
	e.process()

	if got := e.gh.repoIDCalls; got != 0 {
		t.Errorf("repository id lookups = %d, want 0 when no image can fit", got)
	}
	if got := e.gh.uploadCount(); got != 0 {
		t.Errorf("uploads = %d, want 0", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1 (create proceeds normally)", got)
	}
	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	body := e.createdBody()
	if strings.Contains(body, "## Attachments") {
		t.Errorf("no image fits; body must not have an Attachments section:\n%s", body)
	}
	if len(body) > maxIssueBodyBytes {
		t.Errorf("created body length = %d exceeds the limit", len(body))
	}
	for _, id := range []int64{a.ID, b.ID} {
		if row := e.attachmentByID(id); row.UploadState != store.AttachmentManualRequired {
			t.Errorf("overflow row = %s, want manual_required", row.UploadState)
		}
	}
	receipt := e.receiptText()
	if !strings.Contains(receipt, "big-a.png") || !strings.Contains(receipt, "big-b.png") {
		t.Errorf("receipt must list the overflow files: %s", receipt)
	}
}

// ---------------------------------------------------------------------------
// Durable issue-create journal wiring: the runner must stamp the marker
// (with the exact manual snapshot) directly before the dispatch, never
// dispatch on a marker failure, and classify the failure phase from the
// durable journal first. The existing-Issue reuse path must never write the
// marker. All offline.
// ---------------------------------------------------------------------------

// markerInterceptingStore intercepts MarkIssueCreateStarted to simulate the
// two failure shapes while delegating everything else to the wrapped
// backend.
type markerInterceptingStore struct {
	Backend
	// commitThenFail simulates an uncertain marker outcome: the write
	// commits durably, then the client observes an error.
	commitThenFail bool
	// calls counts every interception.
	calls int
}

func (f *markerInterceptingStore) MarkIssueCreateStarted(ctx context.Context, id string, manual []string) error {
	f.calls++
	if f.commitThenFail {
		if err := f.Backend.MarkIssueCreateStarted(ctx, id, manual); err != nil {
			return err
		}
		return errors.New("sqlite busy: journal write outcome uncertain")
	}
	return errors.New("sqlite busy: marker write refused")
}

// 18. The marker is stamped with this attempt's exact ordered manual
// snapshot directly before the dispatch — observable at CreateIssue time —
// for issues with manual files AND for issues without any files.
func TestIssueCreateMarkerStampedDirectlyBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withFiles  bool
		wantAtMark []string
	}{
		{name: "with manual files", withFiles: true, wantAtMark: []string{"notes.txt"}},
		{name: "no files at all", withFiles: false, wantAtMark: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			if tc.withFiles {
				e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
				e.addAttachment("om_p1", AttachmentKindFile, "notes.txt", []byte("text"))
			}
			e.addUserMessage("om_p1", "可以了")
			e.ag.results = []Result{completeResult("om_p1")}

			observed := false
			e.gh.onCreate = func() {
				in, err := e.db.IntakeByID(context.Background(), e.intake.ID)
				if err != nil {
					t.Errorf("marker hook: %v", err)
					return
				}
				if in.State != StatePromoting || in.PromotionPhase != store.PromotionIssueCreate {
					t.Errorf("durable journal at dispatch = %s/%q, want promoting/issue_create",
						in.State, in.PromotionPhase)
				}
				if len(in.ManualAttachmentNames) != len(tc.wantAtMark) {
					t.Errorf("manual snapshot at dispatch = %v, want %v", in.ManualAttachmentNames, tc.wantAtMark)
				} else {
					for i, want := range tc.wantAtMark {
						if in.ManualAttachmentNames[i] != want {
							t.Errorf("manual snapshot at dispatch = %v, want %v", in.ManualAttachmentNames, tc.wantAtMark)
							break
						}
					}
				}
				observed = true
			}
			e.process()

			if !observed {
				t.Fatal("the create dispatch never ran; marker hook not observed")
			}
			if got := e.gh.createCount(); got != 1 {
				t.Fatalf("creates = %d, want 1", got)
			}
			if e.intake.State != StatePromoted {
				t.Fatalf("intake state = %s, want promoted", e.intake.State)
			}
		})
	}
}

// 19. A marker write failure never dispatches the create, and the phase is
// classified from the DURABLE JOURNAL first:
//   - still promoting with the pre-create marker ⇒ provably no dispatch:
//     attachment-phase abort with the reopen-only notice;
//   - marker committed but the outcome was observed as an error (or the row
//     is otherwise not provably pre-create) ⇒ conservatively a possible
//     create: the ambiguous notice without --reopen, and never a replay.
func TestMarkerFailureNeverDispatchesAndClassifiesFromDurableJournal(t *testing.T) {
	for _, tc := range []struct {
		name           string
		commitThenFail bool
		wantNotice     []string
		banned         []string
	}{
		{
			name:           "durable journal still pre-create",
			commitThenFail: false,
			wantNotice:     []string{"提交 Issue 前", "Issue 尚未创建", "--resolve-promotion in_promo --reopen"},
			banned:         []string{"可能已创建"},
		},
		{
			name:           "marker committed but outcome uncertain",
			commitThenFail: true,
			wantNotice:     []string{"可能已创建 Issue", "--resolve-promotion"},
			banned:         []string{"附件上传阶段", "--reopen"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
			e.addUserMessage("om_p1", "可以了")
			e.ag.results = []Result{completeResult("om_p1")}
			intercept := &markerInterceptingStore{Backend: e.svc.be, commitThenFail: tc.commitThenFail}
			e.svc.be = intercept
			e.process()

			if got := e.gh.createCount(); got != 0 {
				t.Fatalf("creates = %d, want 0 (a failed marker write must never dispatch)", got)
			}
			if e.intake.State != StatePromotionUnknwn {
				t.Fatalf("intake state = %s, want promotion_unknown", e.intake.State)
			}
			notice := e.adminNotice()
			for _, want := range tc.wantNotice {
				if !strings.Contains(notice, want) {
					t.Errorf("notice lacks %q: %s", want, notice)
				}
			}
			for _, banned := range tc.banned {
				if strings.Contains(notice, banned) {
					t.Errorf("notice must not carry %q: %s", banned, notice)
				}
			}
		})
	}
}

// 20. The existing-Issue reuse path never writes an issue-create marker and
// never changes the journal phase on the way to a completed promotion.
// 21. Regression for the chronological room accounting in the promotion
// preflight (equivalent to TestAuditRecoveredImageConsumesRemainingSpace in
// the intake overlay): the trusted recovered row that really fit is
// accounted before the first pending upload, so a fresh image that cannot
// fit the exact remaining space is deterministically manual overflow — the
// repository-id GET never runs (repoIDErr is a tripwire), nothing POSTs,
// and the create happens exactly once. The manual state is persisted, the
// reused URL renders at exactly the full limit, and the receipt lists the
// overflow file by its actual name.
func TestOverflowPreflightAccountsFittingRecoveredRows(t *testing.T) {
	e := newPromotionEnv(t)
	recovered := e.addAttachment("om_p1", AttachmentKindImage, "old.png", []byte("img"))
	e.addUserMessage("om_p1", "看截图")
	e.seedSettled(recovered, []string{store.AttachmentUploading, store.AttachmentUploaded}, attSeedURL)
	fresh := e.addAttachment("om_p2", AttachmentKindImage, "new.png", []byte("img"))
	e.addUserMessage("om_p2", "可以了")
	res := completeResult("om_p2")
	// Pad the base body so the fitting recovered row consumes the exact
	// remaining space: base + section header + old.png line = limit.
	target := maxIssueBodyBytes - attachmentsSectionLen([]issueAttachment{{Name: recovered.FileName, URL: attSeedURL}})
	// Length-neutral probe: an empty evidence renders as "unknown".
	probe := len(res.Draft.ProblemEvidence)
	res.Draft.ProblemEvidence = strings.Repeat("x", target-len(buildIssueBody(&e.intake, res.Draft))+probe)
	if got := len(buildIssueBody(&e.intake, res.Draft)); got != target {
		t.Fatalf("setup: padded base = %d, want %d", got, target)
	}
	e.gh.repoIDErr = errors.New("fixture repository lookup unavailable")
	e.ag.results = []Result{res}
	e.process()

	if got := e.gh.repoIDCalls; got != 0 {
		t.Errorf("repository id lookups = %d, want 0 (deterministic overflow needs no GET)", got)
	}
	if got := e.gh.uploadCount(); got != 0 {
		t.Errorf("uploads = %d, want 0", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1 (create proceeds normally)", got)
	}
	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	if row := e.attachmentByID(recovered.ID); row.UploadState != store.AttachmentUploaded || row.AssetURL != attSeedURL {
		t.Errorf("recovered row = %s/%s, want still uploaded with the reused url", row.UploadState, row.AssetURL)
	}
	if row := e.attachmentByID(fresh.ID); row.UploadState != store.AttachmentManualRequired || row.AssetURL != "" {
		t.Errorf("overflow row = %s/%s, want persisted manual_required without a url", row.UploadState, row.AssetURL)
	}
	body := e.createdBody()
	if !strings.Contains(body, "![old.png]("+attSeedURL+")") {
		t.Errorf("body must reuse the recovered uploaded url:\n%s", body)
	}
	if strings.Contains(body, "new.png") {
		t.Errorf("the overflow image must not render:\n%s", body)
	}
	if len(body) != maxIssueBodyBytes {
		t.Errorf("created body length = %d, want exactly the limit %d", len(body), maxIssueBodyBytes)
	}
	receipt := e.receiptText()
	if !strings.Contains(receipt, "new.png") || strings.Contains(receipt, "old.png") {
		t.Errorf("receipt must list the overflow image by its actual name only: %s", receipt)
	}
}

// refuseOnceGH lets exactly one upload POST fail definitively (matching the
// real refusal shape) and every later one succeed, while both calls stay
// recorded in the wrapped fake.
type refuseOnceGH struct {
	*fakeGH
	used bool
}

func (g *refuseOnceGH) UploadAttachment(ctx context.Context, cfgDir string, repositoryID int64, name, contentType, localPath string) (string, error) {
	if g.used {
		return g.fakeGH.UploadAttachment(ctx, cfgDir, repositoryID, name, contentType, localPath)
	}
	g.used = true
	g.fakeGH.uploadErr = fmt.Errorf("gh attachment upload failed (HTTP 413): too large: %w", ErrAttachmentRejected)
	defer func() { g.fakeGH.uploadErr = nil }()
	return g.fakeGH.UploadAttachment(ctx, cfgDir, repositoryID, name, contentType, localPath)
}

// 22. Order/unknown-outcome nuance: once a potentially uploadable entry
// exists the repository-id GET is already necessary and later fit decisions
// stay with settlement — a definitive refusal of the first upload frees the
// exact room a later pending image needs, so that image must still be
// POSTed rather than pre-rejected, and the final body stays within the
// limit.
func TestLaterFitDecisionsStayWithSettlement(t *testing.T) {
	e := newPromotionEnv(t)
	recovered := e.addAttachment("om_p1", AttachmentKindImage, "old.png", []byte("img"))
	first := e.addAttachment("om_p1", AttachmentKindImage, "first.png", []byte("img"))
	second := e.addAttachment("om_p2", AttachmentKindImage, "two.png", []byte("img"))
	e.addUserMessage("om_p1", "看截图")
	e.seedSettled(recovered, []string{store.AttachmentUploading, store.AttachmentUploaded}, attSeedURL)
	e.addUserMessage("om_p2", "可以了")
	res := completeResult("om_p2")
	// Pad so that with the recovered row rendered, first.png exactly fills
	// the limit; two.png cannot fit while first.png renders, but fits
	// exactly once first.png's refusal frees its reserved room.
	target := maxIssueBodyBytes - attachmentsSectionLen([]issueAttachment{
		{Name: recovered.FileName, URL: attSeedURL}, {Name: first.FileName, URL: canonicalAssetURLPlaceholder()},
	})
	probe := len(res.Draft.ProblemEvidence)
	res.Draft.ProblemEvidence = strings.Repeat("x", target-len(buildIssueBody(&e.intake, res.Draft))+probe)
	if got := len(buildIssueBody(&e.intake, res.Draft)); got != target {
		t.Fatalf("setup: padded base = %d, want %d", got, target)
	}
	e.svc.opts.GitHub = &refuseOnceGH{fakeGH: e.gh}
	e.ag.results = []Result{res}
	e.process()

	if got := e.gh.repoIDCalls; got != 1 {
		t.Fatalf("repository id lookups = %d, want 1 (the first uploadable image needs the GET)", got)
	}
	if got := e.gh.uploadCount(); got != 2 {
		t.Fatalf("uploads = %d, want 2 (the later image must not be pre-rejected before the refusal is known)", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	if row := e.attachmentByID(first.ID); row.UploadState != store.AttachmentManualRequired || row.AssetURL != "" {
		t.Errorf("refused row = %s/%s, want manual_required without a url", row.UploadState, row.AssetURL)
	}
	if row := e.attachmentByID(second.ID); row.UploadState != store.AttachmentUploaded || row.AssetURL != canonicalUploadURL(2) {
		t.Errorf("later row = %s/%s, want uploaded after the refusal freed its room", row.UploadState, row.AssetURL)
	}
	body := e.createdBody()
	if !strings.Contains(body, "![old.png]("+attSeedURL+")") || !strings.Contains(body, "![two.png]("+canonicalUploadURL(2)+")") {
		t.Errorf("body must render the recovered row and the image that fit after the refusal:\n%s", body)
	}
	if strings.Contains(body, "first.png") {
		t.Errorf("the refused image must not render:\n%s", body)
	}
	if len(body) > maxIssueBodyBytes {
		t.Errorf("created body length = %d exceeds the limit", len(body))
	}
	receipt := e.receiptText()
	if !strings.Contains(receipt, "first.png") || strings.Contains(receipt, "two.png") || strings.Contains(receipt, "old.png") {
		t.Errorf("receipt must list only the refused image: %s", receipt)
	}
}

// 23. A recovered row itself above the limit consumes no room: the pending
// image after it is classified against the space the FITTING recovered
// rows left, so it still uploads (and the repository-id GET still runs —
// skipping it would mean the oversized row was wrongly charged to the
// pending image's room).
func TestRecoveredRowAboveLimitConsumesNoRoom(t *testing.T) {
	e := newPromotionEnv(t)
	recovered := e.addAttachment("om_p1", AttachmentKindImage, "old.png", []byte("img"))
	// At 184 alt bytes the line cannot fit even on an otherwise empty
	// Attachments section.
	oversized := e.addAttachment("om_p1", AttachmentKindImage, strings.Repeat("很", 60)+".png", []byte("img"))
	e.addUserMessage("om_p1", "看截图")
	e.seedSettled(recovered, []string{store.AttachmentUploading, store.AttachmentUploaded}, attSeedURL)
	e.seedSettled(oversized, []string{store.AttachmentUploading, store.AttachmentUploaded}, attSeedURL)
	fresh := e.addAttachment("om_p2", AttachmentKindImage, "new.png", []byte("img"))
	e.addUserMessage("om_p2", "可以了")
	res := completeResult("om_p2")
	// Pad so the fitting recovered row plus the fresh image exactly fill
	// the limit; the oversized row must contribute nothing.
	target := maxIssueBodyBytes - attachmentsSectionLen([]issueAttachment{
		{Name: recovered.FileName, URL: attSeedURL}, {Name: fresh.FileName, URL: canonicalAssetURLPlaceholder()},
	})
	probe := len(res.Draft.ProblemEvidence)
	res.Draft.ProblemEvidence = strings.Repeat("x", target-len(buildIssueBody(&e.intake, res.Draft))+probe)
	if got := len(buildIssueBody(&e.intake, res.Draft)); got != target {
		t.Fatalf("setup: padded base = %d, want %d", got, target)
	}
	e.ag.results = []Result{res}
	e.process()

	if got := e.gh.repoIDCalls; got != 1 {
		t.Errorf("repository id lookups = %d, want 1 (the fresh image is uploadable)", got)
	}
	if got := e.gh.uploadCount(); got != 1 {
		t.Errorf("uploads = %d, want 1", got)
	}
	if got := e.gh.createCount(); got != 1 {
		t.Fatalf("creates = %d, want 1", got)
	}
	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	for _, a := range []store.Attachment{recovered, oversized} {
		if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentUploaded || row.AssetURL != attSeedURL {
			t.Errorf("recovered row %s = %s/%s, want still uploaded with its committed url", a.FileName, row.UploadState, row.AssetURL)
		}
	}
	if row := e.attachmentByID(fresh.ID); row.UploadState != store.AttachmentUploaded || row.AssetURL != canonicalUploadURL(1) {
		t.Errorf("fresh row = %s/%s, want uploaded after the oversized row consumed no room", row.UploadState, row.AssetURL)
	}
	body := e.createdBody()
	if !strings.Contains(body, "![old.png]("+attSeedURL+")") || !strings.Contains(body, "![new.png]("+canonicalUploadURL(1)+")") {
		t.Errorf("body must render the fitting recovered row and the fresh image:\n%s", body)
	}
	if strings.Contains(body, strings.Repeat("很", 60)) {
		t.Errorf("the oversized recovered row must not render:\n%s", body)
	}
	if len(body) > maxIssueBodyBytes {
		t.Errorf("created body length = %d exceeds the limit", len(body))
	}
	receipt := e.receiptText()
	if !strings.Contains(receipt, strings.Repeat("很", 60)+".png") || strings.Contains(receipt, "new.png") || strings.Contains(receipt, "old.png") {
		t.Errorf("receipt must list only the oversized recovered row: %s", receipt)
	}
}

func TestReusePathWritesNoIssueCreateMarker(t *testing.T) {
	be := newFakeStore()
	existing := IssueRef{Number: 7, Title: "登录按钮无反应", URL: "https://github.com/1b-coach/mr-1b/issues/7"}
	ag := &fakeAgent{
		results: []Result{
			{Intent: IntentComplete, Reply: "ok", DecisionMessageID: "om_r1", DecisionSenderOpenID: attRequester,
				Draft: &Draft{Title: "登录按钮无反应", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "登录按钮可点击"}},
			{Intent: IntentComplete, Reply: "沿用", DecisionMessageID: "om_r2", DecisionSenderOpenID: attRequester,
				Draft: &Draft{Title: "x", Goal: "y", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "验证登录"}, DuplicateChoice: DupChoiceReuse, DuplicateIssue: 7},
		},
		dedupeFn: func(r DedupeRequest) (DedupeResult, error) { return DedupeResult{DuplicateIssue: 7}, nil },
	}
	gh := &fakeGH{issues: []IssueRef{existing}}
	svc, fs, _ := newTestService(t, be, ag, gh)
	counter := &markerInterceptingStore{Backend: fs}
	svc.be = counter
	cancel := startRun(svc)
	defer cancel()

	if err := svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "om_r1",
		SenderOpenID: attRequester, ChatID: testRoute.ChatID, Text: "请新建 Issue：修复登录按钮无反应", MentionedBot: true}); err != nil {
		t.Fatal(err)
	}
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		for _, in := range be.intakes {
			return in.DuplicateIssueKey == "1b-coach/mr-1b#7"
		}
		return false
	})
	deliverFakeScopeByRoot(t, be, "om_r1", "om_r1")
	if err := svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "om_r2", RootID: "om_r1",
		SenderOpenID: attRequester, ChatID: testRoute.ChatID, Text: "沿用", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		_, ok := be.bindings["1b-coach/mr-1b#7"]
		return ok
	})
	if got := counter.calls; got != 0 {
		t.Fatalf("issue-create marker writes on the reuse path = %d, want 0", got)
	}
	if got := gh.createCount(); got != 0 {
		t.Fatalf("reuse must not create an issue, got %d", got)
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	for _, in := range be.intakes {
		if in.PromotionPhase == store.PromotionIssueCreate {
			t.Errorf("reuse stamped the issue-create journal: %+v", in)
		}
	}
}

func TestCreateIssueReceiptBoundsUnicodeAndKeepsManualChunks(t *testing.T) {
	e := newPromotionEnv(t)
	ctx := t.Context()
	e.addUserMessage("msg_2", "请新建 Issue：修复导出入口")
	a := e.addAttachment(e.through, AttachmentKindFile, "manual.pdf", []byte("manual"))
	display := strings.Repeat("手🙂", 2000)
	if err := e.db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE attachments SET display_name=? WHERE id=?", display, a.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The production summary validator has a tighter title limit. Drive
	// createIssue directly to verify its independent receipt size guard.
	res := completeResult(e.through)
	res.Draft.Title = "导出\n标题 " + strings.Repeat("测🙂", 100)
	res.Draft.Goal = "提供导出。保证稳定！不应展示第三句。" + strings.Repeat("目🙂", 200)
	e.svc.createIssue(ctx, &e.intake, res, e.through)
	e.reloadIntake()
	chunks := e.outboxTexts("notify:")
	if e.intake.State != StatePromoted || len(e.gh.created) != 1 || len(chunks) != 2 {
		t.Fatalf("state=%s creates=%d receipt chunks=%d", e.intake.State, len(e.gh.created), len(chunks))
	}
	var names strings.Builder
	for _, chunk := range chunks {
		lines := strings.Split(chunk, "\n")
		if !feishu.FitsPlainOutgoingBudget(chunk) || len(lines) != 4 ||
			lines[0] != "需求已建 Issue：https://github.com/1b-coach/mr-1b/issues/101" ||
			!strings.HasPrefix(lines[1], "标题：导出 标题 ") || len([]rune(lines[1])) != 123 ||
			lines[2] != "目标：提供导出。保证稳定！" {
			t.Fatalf("invalid bounded receipt: %.400s", chunk)
		}
		_, name, ok := strings.Cut(lines[3], "：")
		if !ok {
			t.Fatal("manual attachment heading missing")
		}
		names.WriteString(name)
	}
	if names.String() != display {
		t.Fatalf("receipt lost attachment name content: %d of %d runes", len([]rune(names.String())), len([]rune(display)))
	}
}
