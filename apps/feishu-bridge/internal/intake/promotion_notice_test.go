package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// ---------------------------------------------------------------------------
// Offline promotion-notice tests: the durable admin notice for an unknown
// promotion must name the phase the failure is provably in. No network, no
// remote reads: attachment classification is a scoped SQLite-style read
// against fakes below.
// ---------------------------------------------------------------------------

// noticeDB is the minimal persistence fake for EnqueuePromotionUnknown:
// the outbox enqueue plus the scoped attachment read, both counted so
// tests can assert when attachment state is (or is not) fetched.
type noticeDB struct {
	mu          sync.Mutex
	atts        []store.Attachment
	attachErr   error
	attachCalls int
	enqueued    []store.Outbox
	enqueueErr  error
}

func (n *noticeDB) EnqueueOutbox(_ context.Context, item store.Outbox) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.enqueueErr != nil {
		return false, n.enqueueErr
	}
	n.enqueued = append(n.enqueued, item)
	return true, nil
}

func (n *noticeDB) Attachments(_ context.Context, _ string) ([]store.Attachment, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.attachCalls++
	if n.attachErr != nil {
		return nil, n.attachErr
	}
	return append([]store.Attachment(nil), n.atts...), nil
}

func (n *noticeDB) reads() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.attachCalls
}

func (n *noticeDB) text() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.enqueued) == 0 {
		return ""
	}
	var p store.OutboundPayload
	if err := json.Unmarshal(n.enqueued[0].Payload, &p); err != nil {
		return ""
	}
	return p.Text
}

func unknownNoticeIntake() store.Intake {
	return store.Intake{
		ID:              "in_att1",
		Bot:             testRoute.Bot,
		ChatID:          testRoute.ChatID,
		Repo:            testRoute.Repo,
		RootMessageID:   "om_root_att",
		RequesterOpenID: "ou_requester",
		State:           StatePromotionUnknwn,
		CreatedAt:       time.Now().Add(-time.Hour),
		UpdatedAt:       time.Now(),
	}
}

func attRow(intakeID, state string) store.Attachment {
	return store.Attachment{
		IntakeID: intakeID, MessageID: "om_m1", FileType: AttachmentKindImage,
		FileName: "a.png", LocalPath: "/att/in_att1/om_m1/a.png",
		UploadState: state,
	}
}

// The startup (crash recovery) path passes no cause; a durable
// upload_unknown row is authoritative: the notice reports the attachment
// upload phase with the explanatory fallback and only the --reopen repair.
func TestEnqueuePromotionUnknownDurableUploadUnknownReportsAttachmentPhase(t *testing.T) {
	db := &noticeDB{atts: []store.Attachment{
		attRow("in_att1", store.AttachmentUploadUnknown),
		attRow("in_att1", store.AttachmentUploaded),
	}}
	in := unknownNoticeIntake()
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, nil); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	db.mu.Lock()
	if len(db.enqueued) != 1 {
		t.Fatalf("outbox rows = %d, want 1", len(db.enqueued))
	}
	item := db.enqueued[0]
	hasPrefix := strings.HasPrefix(item.Key, "intake:promotion-unknown:in_att1:")
	var p store.OutboundPayload
	_ = json.Unmarshal(item.Payload, &p)
	payloadLen := len(item.Payload)
	reads := db.attachCalls
	db.mu.Unlock()
	text := p.Text
	if !hasPrefix {
		t.Errorf("notice key = %q, want the stable once-per-transition prefix", item.Key)
	}
	for _, want := range []string{
		"附件上传阶段",                               // names the upload phase
		"Issue 尚未创建",                           // never implies an issue exists
		"--resolve-promotion in_att1 --reopen", // the only valid repair, with the id
		"人工补传",                                 // uncertain file needs manual re-attach
		"重新明确确认",                               // after a fresh requester confirmation
		"服务在附件上传完成前重启",                         // explanatory crash fallback (nil cause)
	} {
		if !strings.Contains(text, want) {
			t.Errorf("attachment-phase notice lacks %q: %s", want, text)
		}
	}
	for _, banned := range []string{"可能已创建", "--issue", "沿用已有", "关联"} {
		if strings.Contains(text, banned) {
			t.Errorf("attachment-phase notice must not suggest issue binding (%q): %s", banned, text)
		}
	}
	if reads != 1 {
		t.Errorf("attachment reads = %d, want 1 scoped SQLite read", reads)
	}
	if payloadLen > 2048 {
		t.Errorf("notice payload is unbounded: %d bytes", payloadLen)
	}
}

// A live pre-create failure (uploading still in flight on a local store
// error) classifies from the rows and surfaces the cause redacted and
// bounded.
func TestEnqueuePromotionUnknownLiveUploadingRedactsCause(t *testing.T) {
	t.Setenv("GH_TOKEN", "super-secret-token")
	db := &noticeDB{atts: []store.Attachment{attRow("in_att1", store.AttachmentUploading)}}
	in := unknownNoticeIntake()
	cause := errors.New("upload attachment failed: HTTP 503 from https://open.feishu.cn/open-apis/drive?token=super-secret-token with GH_TOKEN=super-secret-token")
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, cause); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	text := db.text()
	for _, want := range []string{"附件上传阶段", "Issue 尚未创建", "--resolve-promotion in_att1 --reopen", "原因：", "503", "[REDACTED]", "[URL]"} {
		if !strings.Contains(text, want) {
			t.Errorf("live attachment-phase notice lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "super-secret-token") || strings.Contains(text, "https://") {
		t.Errorf("live attachment-phase notice leaks secrets or URLs: %s", text)
	}
	if strings.Contains(text, "可能已创建") {
		t.Errorf("pre-create failure must not claim the issue may exist: %s", text)
	}
}

// A cause tagged with the issue-create phase is genuinely ambiguous:
// attachment rows are never fetched and never reclassify the notice, even
// when uncertain rows exist.
func TestEnqueuePromotionUnknownIssueCreatePhaseSkipsAttachmentRead(t *testing.T) {
	db := &noticeDB{atts: []store.Attachment{attRow("in_att1", store.AttachmentUploadUnknown)}}
	in := unknownNoticeIntake()
	cause := issueCreatePhaseCause(errors.New("gh issue create: command failed: HTTP 503"))
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, cause); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if got := db.reads(); got != 0 {
		t.Errorf("attachment reads = %d, want 0 for the issue-create phase", got)
	}
	text := db.text()
	if !strings.Contains(text, "可能已创建 Issue") || !strings.Contains(text, "--resolve-promotion") {
		t.Errorf("issue-create phase lost the ambiguous notice: %s", text)
	}
	if strings.Contains(text, "附件上传阶段") || strings.Contains(text, "--reopen") {
		t.Errorf("issue-create phase must keep the legacy prompt: %s", text)
	}
}

// A cause tagged with the pre-create attachment phase skips the read too:
// the runner already knows create was never dispatched.
func TestEnqueuePromotionUnknownAttachmentPhaseMarkSkipsRead(t *testing.T) {
	db := &noticeDB{atts: []store.Attachment{attRow("in_att1", store.AttachmentUploaded)}}
	in := unknownNoticeIntake()
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in,
		attachmentPhaseCause(errors.New("attachment upload: store down"))); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if got := db.reads(); got != 0 {
		t.Errorf("attachment reads = %d, want 0 for the tagged attachment phase", got)
	}
	text := db.text()
	if !strings.Contains(text, "附件上传阶段") || !strings.Contains(text, "原因：attachment upload: store down") {
		t.Errorf("tagged attachment-phase notice lost the diagnostic: %s", text)
	}
	if strings.Contains(text, "可能已创建") {
		t.Errorf("tagged pre-create failure must not claim the issue may exist: %s", text)
	}
}

// Settled rows (uploaded / manual_required / pending) never prove the
// pre-create phase: the ambiguous issue notice is kept unchanged.
func TestEnqueuePromotionUnknownSettledUploadsStayAmbiguous(t *testing.T) {
	db := &noticeDB{atts: []store.Attachment{
		attRow("in_att1", store.AttachmentUploaded),
		{IntakeID: "in_att1", UploadState: store.AttachmentManualRequired},
		{IntakeID: "in_att1", UploadState: store.AttachmentPending},
	}}
	in := unknownNoticeIntake()
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, errors.New("gh create boom")); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if got := db.reads(); got != 1 {
		t.Errorf("attachment reads = %d, want 1", got)
	}
	text := db.text()
	if !strings.Contains(text, "可能已创建 Issue") || !strings.Contains(text, "--resolve-promotion") {
		t.Errorf("settled uploads must keep the legacy ambiguous notice: %s", text)
	}
	if strings.Contains(text, "附件上传阶段") {
		t.Errorf("settled uploads must not claim the attachment phase: %s", text)
	}
}

// When the attachment read fails the phase cannot be proven: fall back to
// the ambiguous notice instead of guessing.
func TestEnqueuePromotionUnknownReadFailureFallsBackToAmbiguous(t *testing.T) {
	db := &noticeDB{attachErr: errors.New("sqlite busy")}
	in := unknownNoticeIntake()
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, nil); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	text := db.text()
	if !strings.Contains(text, "可能已创建 Issue") || strings.Contains(text, "附件上传阶段") {
		t.Errorf("read failure must fall back to the ambiguous notice: %s", text)
	}
}

// The notice stays once per transition: the stable key anchors on the
// intake id and UpdatedAt.
func TestEnqueuePromotionUnknownOncePerTransition(t *testing.T) {
	be := newFakeStore()
	in := unknownNoticeIntake()
	ctx := context.Background()
	if err := EnqueuePromotionUnknown(ctx, be, testRoute, in, nil); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := EnqueuePromotionUnknown(ctx, be, testRoute, in, nil); err != nil {
		t.Fatalf("re-enqueue: %v", err)
	}
	be.mu.Lock()
	rows := len(be.outbox)
	key := ""
	if rows == 1 {
		key = be.outbox[0].Key
	}
	be.mu.Unlock()
	wantKey := "intake:promotion-unknown:" + in.ID + ":" + strconv.FormatInt(in.UpdatedAt.UnixMilli(), 10)
	if rows != 1 || key != wantKey {
		t.Fatalf("outbox rows = %d key = %q, want 1 row keyed %q", rows, key, wantKey)
	}
	// A new transition (UpdatedAt moved) notifies again.
	in.UpdatedAt = in.UpdatedAt.Add(2 * time.Millisecond)
	if err := EnqueuePromotionUnknown(ctx, be, testRoute, in, nil); err != nil {
		t.Fatalf("enqueue new transition: %v", err)
	}
	be.mu.Lock()
	rows = len(be.outbox)
	be.mu.Unlock()
	if rows != 2 {
		t.Fatalf("outbox rows after new transition = %d, want 2", rows)
	}
}

// The phase markers forward the underlying cause so wrapped diagnostics
// (errors.Is/As) keep working.
func TestPromotionPhaseCauseWrapsUnderlyingCause(t *testing.T) {
	inner := errors.New("boom")
	att := attachmentPhaseCause(inner)
	if !errors.Is(att, inner) {
		t.Error("attachmentPhaseCause must preserve errors.Is")
	}
	if phase, ok := markedPromotionPhase(att); !ok || phase != phaseAttachmentUpload {
		t.Errorf("marked phase = %d %v, want phaseAttachmentUpload", phase, ok)
	}
	create := issueCreatePhaseCause(inner)
	if !errors.Is(create, inner) {
		t.Error("issueCreatePhaseCause must preserve errors.Is")
	}
	if phase, ok := markedPromotionPhase(create); !ok || phase != phaseIssueCreate {
		t.Errorf("marked phase = %d %v, want phaseIssueCreate", phase, ok)
	}
	if _, ok := markedPromotionPhase(inner); ok {
		t.Error("unmarked cause must not carry a phase")
	}
	if attachmentPhaseCause(nil) != nil || issueCreatePhaseCause(nil) != nil {
		t.Error("nil causes must stay unmarked")
	}
}

// ---------------------------------------------------------------------------
// Durable promotion-journal classification: the startup notice consults the
// same journal the app's ResolvePromotion repair does. A pre-create marker
// proves no issue could exist (reopen-only repair, with the file guidance
// only when uncertain uploads remain); an issue-create marker keeps the
// conservative possible-create prompt without ever reading attachment rows;
// a legacy empty phase keeps the attachment-state inference.
// ---------------------------------------------------------------------------

func journalNoticeIntake(phase string) store.Intake {
	in := unknownNoticeIntake()
	in.PromotionPhase = phase
	return in
}

// A durable pre-create marker with every upload settled: generic
// pre-create interruption — the reopen-only notice without the file
// guidance and without any issue implication.
func TestEnqueuePromotionUnknownPreCreateJournalGenericInterrupt(t *testing.T) {
	db := &noticeDB{atts: []store.Attachment{
		attRow("in_att1", store.AttachmentUploaded),
		attRow("in_att1", store.AttachmentManualRequired),
	}}
	in := journalNoticeIntake(store.PromotionPreCreate)
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, issueCreatePhaseCause(errors.New("local completion failed"))); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	text := db.text()
	for _, want := range []string{"提交 Issue 前", "Issue 尚未创建", "--resolve-promotion in_att1 --reopen", "local completion failed"} {
		if !strings.Contains(text, want) {
			t.Errorf("generic pre-create notice lacks %q: %s", want, text)
		}
	}
	for _, banned := range []string{"可能已创建", "--issue", "人工补传", "上传结果未知"} {
		if strings.Contains(text, banned) {
			t.Errorf("generic pre-create notice must not carry %q: %s", banned, text)
		}
	}
	if got := db.reads(); got != 1 {
		t.Errorf("attachment reads = %d, want the one scoped read for the guidance distinction", got)
	}
}

// A durable pre-create marker WITH an uncertain upload row (a crash mid
// upload reclassified by recovery): the existing file guidance applies.
func TestEnqueuePromotionUnknownPreCreateJournalWithUncertainUploads(t *testing.T) {
	db := &noticeDB{atts: []store.Attachment{
		attRow("in_att1", store.AttachmentUploadUnknown),
		attRow("in_att1", store.AttachmentUploaded),
	}}
	in := journalNoticeIntake(store.PromotionPreCreate)
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, nil); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	text := db.text()
	for _, want := range []string{"附件上传阶段", "Issue 尚未创建", "--resolve-promotion in_att1 --reopen", "人工补传", "重新明确确认"} {
		if !strings.Contains(text, want) {
			t.Errorf("pre-create notice with uncertain uploads lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "可能已创建") {
		t.Errorf("pre-create notice must not claim the issue may exist: %s", text)
	}
}

// A durable issue-create marker means a write may have occurred: the
// ambiguous prompt is kept and attachment rows are never fetched, even
// when uncertain-looking rows exist.
func TestEnqueuePromotionUnknownIssueCreateJournalSkipsAttachmentRead(t *testing.T) {
	db := &noticeDB{atts: []store.Attachment{attRow("in_att1", store.AttachmentUploadUnknown)}}
	in := journalNoticeIntake(store.PromotionIssueCreate)
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, nil); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if got := db.reads(); got != 0 {
		t.Errorf("attachment reads = %d, want 0 for the durable issue-create phase", got)
	}
	text := db.text()
	if !strings.Contains(text, "可能已创建 Issue") || !strings.Contains(text, "--resolve-promotion") {
		t.Errorf("issue-create journal lost the ambiguous prompt: %s", text)
	}
	if strings.Contains(text, "附件上传阶段") || strings.Contains(text, "--reopen") {
		t.Errorf("issue-create journal must not claim pre-create: %s", text)
	}
}

// A legacy empty phase with a FAILED attachment read: the diagnostic is
// preserved (logged) and the fallback prompt prescribes no specific repair.
func TestEnqueuePromotionUnknownLegacyReadFailureLogsDiagnostic(t *testing.T) {
	var buf safeLogBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db := &noticeDB{attachErr: errors.New("sqlite busy: locked")}
	in := unknownNoticeIntake() // no phase: legacy
	if err := EnqueuePromotionUnknown(context.Background(), db, testRoute, in, nil); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if got := db.reads(); got != 1 {
		t.Errorf("attachment reads = %d, want the legacy inference attempt", got)
	}
	text := db.text()
	if !strings.Contains(text, "可能已创建 Issue") || strings.Contains(text, "附件上传阶段") {
		t.Errorf("legacy read failure must fall back to the ambiguous prompt: %s", text)
	}
	if !strings.Contains(text, "--resolve-promotion") {
		t.Errorf("legacy read failure must keep the verify-and-handle prompt: %s", text)
	}
	logged := buf.String()
	if !strings.Contains(logged, "could not read attachment rows") || !strings.Contains(logged, "sqlite busy: locked") {
		t.Errorf("read-failure diagnostic not preserved in the log: %s", logged)
	}
}

// safeLogBuffer is a concurrency-safe bytes.Buffer for log capture.
type safeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
