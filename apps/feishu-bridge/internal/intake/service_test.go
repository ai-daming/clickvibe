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

// ---- fakes ----

type fakeStore struct {
	mu          sync.Mutex
	intakes     map[string]*store.Intake
	msgs        []store.Message
	atts        []store.Attachment
	bindings    map[string]*store.Binding
	outbox      []store.Outbox
	nextMsg     int
	nextAtt     int64
	completeLog []completeCall
}

type completeCall struct {
	ID      string
	Binding store.Binding
	Items   []store.Outbox
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		intakes:  map[string]*store.Intake{},
		bindings: map[string]*store.Binding{},
	}
}

var errNotFound = store.ErrNotFound

func (f *fakeStore) CreateIntake(ctx context.Context, in store.Intake) (*store.Intake, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := in
	f.intakes[in.ID] = &c
	return &c, nil
}
func (f *fakeStore) IntakeByID(ctx context.Context, id string) (*store.Intake, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.intakes[id]
	if !ok {
		return nil, errNotFound
	}
	c := *in
	return &c, nil
}
func (f *fakeStore) IntakeByThread(ctx context.Context, bot, chat, root, thread string) (*store.Intake, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, in := range f.intakes {
		if in.Bot == bot && in.ChatID == chat && in.RootMessageID == root &&
			(thread == "" || in.ThreadID == "" || in.ThreadID == thread) {
			c := *in
			return &c, nil
		}
	}
	return nil, errNotFound
}
func (f *fakeStore) ListIntakes(ctx context.Context, state string) ([]store.Intake, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Intake
	for _, in := range f.intakes {
		if in.State == state {
			out = append(out, *in)
		}
	}
	return out, nil
}
func (f *fakeStore) SetIntakeThread(ctx context.Context, id, root, thread string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	in := f.intakes[id]
	in.ThreadID = thread
	return nil
}
func (f *fakeStore) SetDuplicate(ctx context.Context, id, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.intakes[id].DuplicateIssueKey = key
	return nil
}
func (f *fakeStore) ClaimPromotion(ctx context.Context, id, through string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.intakes[id]
	if !ok {
		return errNotFound
	}
	if in.State != StateCollecting {
		return store.ErrConflict
	}
	throughIdx := -1
	for i, m := range f.msgs {
		if m.IntakeID == id && m.MessageID == through {
			throughIdx = i
			break
		}
	}
	if throughIdx < 0 {
		return errNotFound
	}
	for i := throughIdx + 1; i < len(f.msgs); i++ {
		m := f.msgs[i]
		if m.IntakeID == id && !m.Handled && m.Role == RoleUser {
			return store.ErrConflict
		}
	}
	in.State = StatePromoting
	// Mirror the real journal-aware claim: every attempt starts from a
	// clean pre-create marker with no manual snapshot.
	in.PromotionPhase = store.PromotionPreCreate
	in.ManualAttachmentNames = nil
	return nil
}
func (f *fakeStore) MarkIssueCreateStarted(ctx context.Context, id string, manual []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.intakes[id]
	if !ok {
		return errNotFound
	}
	// Mirror the real CAS: only a promoting intake carrying the pre-create
	// marker qualifies; the snapshot is committed together with the marker.
	if in.State != StatePromoting || in.PromotionPhase != store.PromotionPreCreate {
		return store.ErrConflict
	}
	in.PromotionPhase = store.PromotionIssueCreate
	in.ManualAttachmentNames = append([]string(nil), manual...)
	return nil
}
func (f *fakeStore) TransitionIntake(ctx context.Context, id, from, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.intakes[id]
	if !ok {
		return errNotFound
	}
	if in.State != from {
		return store.ErrConflict
	}
	in.State = to
	return nil
}
func (f *fakeStore) CompletePromotion(ctx context.Context, id string, b store.Binding, items ...store.Outbox) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.intakes[id]
	if !ok {
		return errNotFound
	}
	if in.State != StatePromoting {
		return store.ErrPromotionPending
	}
	// Atomic: binding first, then outbox, all under one lock.
	in.State = StatePromoted
	in.IssueKey = b.IssueKey
	b.ThreadID = in.ThreadID
	f.bindings[b.IssueKey] = &b
	for i := range items {
		f.outbox = append(f.outbox, items[i])
	}
	f.completeLog = append(f.completeLog, completeCall{ID: id, Binding: b, Items: items})
	return nil
}
func (f *fakeStore) CloseIntakeCards(context.Context, string, string, string) error { return nil }

func (f *fakeStore) RecoverPromotions(ctx context.Context) (int64, error) { return 0, nil }
func (f *fakeStore) AddMessage(ctx context.Context, m store.Message) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.msgs {
		if e.IntakeID == m.IntakeID && e.MessageID == m.MessageID {
			return false, nil
		}
	}
	if m.Role == RoleAssistant {
		m.Handled = true
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now()
	}
	f.msgs = append(f.msgs, m)
	return true, nil
}
func (f *fakeStore) Messages(ctx context.Context, intakeID string) ([]store.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Message
	for _, m := range f.msgs {
		if m.IntakeID == intakeID {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fakeStore) MarkMessagesHandled(ctx context.Context, intakeID, through string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.msgs {
		m := &f.msgs[i]
		if m.IntakeID == intakeID && !m.Handled {
			m.Handled = true
		}
		if m.IntakeID == intakeID && m.MessageID == through {
			break
		}
	}
	return nil
}
func (f *fakeStore) ListPendingIntakes(ctx context.Context) ([]store.Intake, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Intake
	for _, in := range f.intakes {
		if in.State == StateCollecting || in.State == StatePromoting {
			out = append(out, *in)
		}
	}
	return out, nil
}
func (f *fakeStore) AddAttachment(ctx context.Context, a store.Attachment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.atts {
		if e.IntakeID == a.IntakeID && e.MessageID == a.MessageID && e.LocalPath == a.LocalPath {
			return nil
		}
	}
	// Mirror the store defaults: rows always start pending with no URL.
	f.nextAtt++
	a.ID = f.nextAtt
	a.UploadState = store.AttachmentPending
	a.AssetURL = ""
	f.atts = append(f.atts, a)
	return nil
}

func (f *fakeStore) TransitionAttachmentUpload(ctx context.Context, intakeID string, attachmentID int64, from, to, assetURL string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.intakes[intakeID]
	if !ok {
		return errNotFound
	}
	if in.State != StatePromoting {
		return store.ErrConflict
	}
	for i := range f.atts {
		a := &f.atts[i]
		if a.IntakeID != intakeID || a.ID != attachmentID {
			continue
		}
		if a.UploadState != from {
			return store.ErrConflict
		}
		if to == store.AttachmentUploaded && assetURL == "" {
			return store.ErrConflict
		}
		if to != store.AttachmentUploaded && assetURL != "" {
			return store.ErrConflict
		}
		a.UploadState = to
		a.AssetURL = assetURL
		return nil
	}
	return errNotFound
}
func (f *fakeStore) Attachments(ctx context.Context, intakeID string) ([]store.Attachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Attachment
	for _, a := range f.atts {
		if a.IntakeID == intakeID {
			out = append(out, a)
		}
	}
	return out, nil
}
func (f *fakeStore) BindingByIssue(ctx context.Context, key string) (*store.Binding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.bindings[key]
	if !ok {
		return nil, errNotFound
	}
	c := *b
	return &c, nil
}
func (f *fakeStore) BindingByThread(ctx context.Context, bot, chat, root, thread string) (*store.Binding, error) {
	return nil, errNotFound
}
func (f *fakeStore) EnqueueOutbox(ctx context.Context, item store.Outbox) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.outbox {
		if e.Key == item.Key {
			return false, nil
		}
	}
	if item.Status == "" {
		// Faithful to the real store: enqueued rows start pending.
		item.Status = store.OutboxPending
	}
	f.outbox = append(f.outbox, item)
	return true, nil
}

func (f *fakeStore) OutboxItem(_ context.Context, key string) (store.Outbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, item := range f.outbox {
		if item.Key == key {
			return item, nil
		}
	}
	return store.Outbox{}, errNotFound
}

// StagePreflightRecovery mirrors the real store's lazy staging on the fake:
// parked journaled notice with an empty receipt and a qualifying final
// card; the recovery row derives from the shared store derivation and
// dedupes by its stable key.
func (f *fakeStore) StagePreflightRecovery(_ context.Context, noticeKey string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	item := (*store.Outbox)(nil)
	for i := range f.outbox {
		if f.outbox[i].Key == noticeKey {
			item = &f.outbox[i]
			break
		}
	}
	if item == nil {
		return false, errNotFound
	}
	recoveryKey := store.PreflightRecoveryKeyForNotice(noticeKey)
	if recoveryKey == "" || item.Status != store.OutboxParked || item.MessageID != "" {
		return false, store.ErrConflict
	}
	for _, e := range f.outbox {
		if e.Key == recoveryKey {
			return false, nil
		}
	}
	anchor := store.PreflightNoticeCardAnchor(noticeKey)
	var p store.OutboundPayload
	if json.Unmarshal(item.Payload, &p) != nil || p.IntakeCard == nil ||
		p.IntakeCard.Anchor != anchor || !p.IntakeCard.Finished ||
		strings.TrimSpace(p.Text) == "" || p.ExecutionCardPatchMessageID == "" ||
		p.ReplyTo == "" || p.ReplyTo != item.RootMessageID {
		return false, store.ErrConflict
	}
	f.outbox = append(f.outbox, store.Outbox{
		Key: recoveryKey, Bot: item.Bot, ChatID: item.ChatID,
		ThreadID: item.ThreadID, RootMessageID: item.RootMessageID, IssueKey: item.IssueKey,
		Payload: mustMarshal(store.OutboundPayload{Text: p.Text, ReplyTo: p.ReplyTo}),
		Status:  store.OutboxPending,
	})
	return true, nil
}
func (f *fakeStore) notices() []store.Outbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Outbox
	for _, o := range f.outbox {
		if strings.HasPrefix(o.Key, "notice:") {
			out = append(out, o)
		}
	}
	return out
}
func (f *fakeStore) noticeTexts() []string {
	var out []string
	for _, n := range f.notices() {
		var p store.OutboundPayload
		_ = unmarshalPayload(n.Payload, &p)
		out = append(out, p.Text)
	}
	return out
}

func unmarshalPayload(b []byte, v *store.OutboundPayload) error {
	return json.Unmarshal(b, v)
}

type fakeAgent struct {
	mu       sync.Mutex
	calls    []Request
	results  []Result
	dedupeFn func(DedupeRequest) (DedupeResult, error)
}

func (a *fakeAgent) Intake(ctx context.Context, req Request) (Result, error) {
	a.mu.Lock()
	a.calls = append(a.calls, req)
	i := len(a.calls) - 1
	res := Result{Intent: IntentUnclear, Reply: "?"}
	if i < len(a.results) {
		res = a.results[i]
	}
	a.mu.Unlock()
	return res, nil
}
func (a *fakeAgent) Dedupe(ctx context.Context, req DedupeRequest) (DedupeResult, error) {
	if a.dedupeFn != nil {
		return a.dedupeFn(req)
	}
	return DedupeResult{}, nil
}
func (a *fakeAgent) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

type fakeGH struct {
	mu        sync.Mutex
	issues    []IssueRef
	listErr   error
	createErr error
	created   []CreateIssueRequest
	attempts  int
	getCalled int
	cfgDirs   []string

	// Attachment-upload capability recording and controls.
	repoIDCalls int
	repoIDErr   error
	uploads     []uploadCall
	uploadErr   error
	// uploadURL overrides the returned asset URL (empty = canonical).
	uploadURL string
	// onRepositoryID / onUpload / onCreate run inside the respective calls
	// so tests can observe store state at the exact call moments.
	onRepositoryID func()
	onUpload       func(uploadCall)
	onCreate       func()
}

// uploadCall records one UploadAttachment invocation.
type uploadCall struct {
	CfgDir       string
	RepositoryID int64
	Name         string
	ContentType  string
	LocalPath    string
}

func (g *fakeGH) RepositoryID(ctx context.Context, cfgDir, repo string) (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cfgDirs = append(g.cfgDirs, cfgDir)
	g.repoIDCalls++
	if g.onRepositoryID != nil {
		g.onRepositoryID()
	}
	if g.repoIDErr != nil {
		return 0, g.repoIDErr
	}
	return int64(4242 + g.repoIDCalls), nil
}

func (g *fakeGH) UploadAttachment(ctx context.Context, cfgDir string, repositoryID int64, name, contentType, localPath string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cfgDirs = append(g.cfgDirs, cfgDir)
	call := uploadCall{CfgDir: cfgDir, RepositoryID: repositoryID, Name: name, ContentType: contentType, LocalPath: localPath}
	g.uploads = append(g.uploads, call)
	if g.onUpload != nil {
		g.onUpload(call)
	}
	if g.uploadErr != nil {
		return "", g.uploadErr
	}
	if g.uploadURL != "" {
		return g.uploadURL, nil
	}
	return canonicalUploadURL(len(g.uploads)), nil
}

func (g *fakeGH) uploadCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.uploads)
}

// canonicalUploadURL returns a distinct trusted asset URL per index.
func canonicalUploadURL(i int) string {
	return fmt.Sprintf("https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def0123456%02d", i%100)
}

func (g *fakeGH) ListOpenIssues(ctx context.Context, cfgDir, repo string) ([]IssueRef, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cfgDirs = append(g.cfgDirs, cfgDir)
	if g.listErr != nil {
		return nil, g.listErr
	}
	return g.issues, nil
}
func (g *fakeGH) GetIssue(ctx context.Context, cfgDir, repo string, number int) (IssueRef, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.getCalled++
	for _, it := range g.issues {
		if it.Number == number {
			return it, nil
		}
	}
	return IssueRef{}, errNotFound
}
func (g *fakeGH) CreateIssue(ctx context.Context, cfgDir, repo string, in CreateIssueRequest) (IssueRef, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cfgDirs = append(g.cfgDirs, cfgDir)
	g.attempts++
	if g.onCreate != nil {
		g.onCreate()
	}
	if g.createErr != nil {
		return IssueRef{}, g.createErr
	}
	g.created = append(g.created, in)
	return IssueRef{Number: len(g.created) + 100, URL: fmt.Sprintf("https://github.com/%s/issues/%d", repo, len(g.created)+100)}, nil
}
func (g *fakeGH) createCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.created)
}

func newTestService(t *testing.T, be Backend, ag Agent, gh GitHub) (*Service, *fakeStore, string) {
	t.Helper()
	attDir := t.TempDir()
	fs, _ := be.(*fakeStore)
	// The transport Download contract: dest is a DIRECTORY; the transport
	// picks the file name inside it and reports the full path back.
	download := func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
		name := safeAttachmentName(res.Name, res.Kind)
		path := filepath.Join(dest, name)
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			return feishu.Attachment{}, err
		}
		return feishu.Attachment{Path: path, Name: name, Kind: res.Kind, Size: 4}, nil
	}
	svc := New(Options{
		Routes: []config.Route{{
			Bot: "main-bot", ChatID: "oc_chat", Repo: "1b-coach/mr-1b",
			GHConfigDir: "/etc/clickvibe/gh-1b",
			AllowIntake: true, MergeApprovers: []string{"ou_admin"},
		}},
		AttachmentDir:      attDir,
		MaxAttachmentBytes: 1 << 20,
		Debounce:           250 * time.Millisecond,
		Agent:              ag,
		GitHub:             gh,
		DefaultBranch:      fixtureDefaultBranch,
		Download:           download,
		backend:            be,
		pollInterval:       10 * time.Millisecond,
	})
	return svc, fs, attDir
}

func runUntil2(cond func() bool) {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var testRoute = config.Route{
	Bot: "main-bot", ChatID: "oc_chat", Repo: "1b-coach/mr-1b",
	GHConfigDir: "/etc/clickvibe/gh-1b",
	AllowIntake: true, MergeApprovers: []string{"ou_admin"},
}

func startRun(svc *Service) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	go svc.Run(ctx)
	return cancel
}

// ---- tests ----

// 1. Debounce: 3 text lines + 1 image in one quiet window → exactly one
// model call with 4 turns and one attachment.
func TestDebounceCombinesThreeLinesAndImage(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentHold}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	mk := func(id, text string) feishu.Message {
		root := "m1"
		if id == "m1" {
			root = ""
		}
		return feishu.Message{EventID: "e" + id, MessageID: id, RootID: root, SenderOpenID: "ou_requester",
			ChatID: testRoute.ChatID, Text: text, Kind: "text", MentionedBot: true}
	}
	img := feishu.Message{EventID: "e4", MessageID: "m4", RootID: "m1", SenderOpenID: "ou_requester",
		ChatID: testRoute.ChatID, Text: "看截图", Kind: "post", MentionedBot: true,
		Resources: []feishu.Resource{{Key: "img_v2_key1", Kind: "image", Name: "截图.png"}}}
	for _, m := range []feishu.Message{mk("m1", "登录页有bug"), mk("m2", "点按钮没反应"), mk("m3", "很影响使用"), img} {
		if err := svc.Submit(context.Background(), testRoute, m); err != nil {
			t.Fatal(err)
		}
	}
	runUntil2(func() bool { return ag.callCount() >= 1 })
	time.Sleep(150 * time.Millisecond) // allow any stray second call to appear
	if got := ag.callCount(); got != 1 {
		t.Fatalf("model calls = %d, want 1", got)
	}
	req := ag.calls[0]
	if len(req.Turns) != 4 {
		t.Fatalf("turns = %d, want 4", len(req.Turns))
	}
	if len(req.Turns[3].Attachments) != 1 {
		t.Fatalf("image attachments = %d, want 1", len(req.Turns[3].Attachments))
	}
	if !strings.HasSuffix(req.Turns[3].Attachments[0].Path, ".png") {
		t.Fatalf("image path suffix = %s", req.Turns[3].Attachments[0].Path)
	}
}

// 2. Only the original requester's complete authorizes issue creation.
func TestOnlyRequesterCanComplete(t *testing.T) {
	be := newFakeStore()
	// The model (wrongly) treats a non-requester message as complete.
	ag := &fakeAgent{results: []Result{{
		Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: "m2", DecisionSenderOpenID: "ou_other",
		Draft: &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify delivery"},
	}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	if err := svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "我要提需求", MentionedBot: true}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m2", RootID: "m1",
		SenderOpenID: "ou_other", ChatID: testRoute.ChatID, Text: "说完了，开始吧"}); err != nil {
		t.Fatal(err)
	}
	runUntil2(func() bool { return ag.callCount() >= 1 })
	time.Sleep(100 * time.Millisecond)
	if gh.createCount() != 0 {
		t.Fatal("non-requester complete must not create an issue")
	}
	// A clarifying notice must have been sent, watermark advanced.
	if len(be.noticeTexts()) == 0 {
		t.Fatal("expected a notice for non-requester complete")
	}

	if ag.calls[0].phase != phaseDiscussion {
		t.Fatal("non-owner triggered summary")
	}
}

func TestAgentStructuredResultValidation(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: "do_stuff", Reply: "嗯"}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "提个需求", MentionedBot: true})
	runUntil2(func() bool { return len(be.noticeTexts()) >= 1 })
	if gh.createCount() != 0 {
		t.Fatal("invalid intent must not create")
	}

	// complete with no draft and no valid decision evidence
	ag.results = []Result{{Intent: IntentComplete}}
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m2", RootID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "可以了"})
	runUntil2(func() bool { return len(be.noticeTexts()) >= 2 })
	if gh.createCount() != 0 {
		t.Fatal("draft-less complete must not create")
	}
}

func TestMalformedScopeRestatementQueuesSafeRetry(t *testing.T) {
	dir := t.TempDir()
	bare := initOrigin(t)
	output := `{"intent":"supplement","reply":"private-model-reply","scope_restatement":{"private-model-field":true}}`
	fakePi(t, dir, fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, output))
	agent := NewPiAgent(PiOptions{WorkCacheDir: filepath.Join(dir, "cache")})
	agent.bin = filepath.Join(dir, "fakepi")
	agent.githubRepo = func(string) string { return bare }
	fs, gh := newFakeStore(), &fakeGH{}
	route := testRoute
	route.GHConfigDir = ""
	svc := New(Options{Routes: []config.Route{route}, Agent: agent, GitHub: gh, DefaultBranch: func(context.Context, string) (string, error) { return "v2", nil }, backend: fs})

	ctx := t.Context()
	in := store.Intake{
		ID: "bad-restatement", Bot: route.Bot, ChatID: route.ChatID, Repo: route.Repo,
		RootMessageID: "om_scope", RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: in.RootMessageID, SenderOpenID: in.RequesterOpenID,
		Role: RoleUser, Text: "修复登录按钮", CreatedAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	svc.processIntake(ctx, in)

	reply, err := fs.OutboxItem(ctx, "notice:intake:bad-restatement:analysis-retry:om_scope")
	if err != nil {
		t.Fatal(err)
	}
	var payload store.OutboundPayload
	if err := unmarshalPayload(reply.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if (!strings.Contains(payload.Text, "需求澄清") || !strings.Contains(payload.Text, "result schema") || strings.Contains(payload.Text, "\n")) || payload.ReplyTo != in.RootMessageID ||
		payload.IntakeCard == nil || !payload.IntakeCard.Finished {
		t.Fatalf("unexpected retry reply: %+v", payload)
	}
	rows, err := fs.Messages(ctx, in.ID)
	if err != nil || len(rows) != 1 || rows[0].Handled {
		t.Fatalf("expected only the pending user turn, got %+v, err=%v", rows, err)
	}
	current, err := fs.IntakeByID(ctx, in.ID)
	if err != nil || current.State != StateCollecting || gh.attempts != 0 {
		t.Fatalf("expected a collecting intake with no issue creation, got %+v, err=%v, attempts=%d", current, err, gh.attempts)
	}
}

// 4. Binding persisted together with receipt and durable scan items in one
// atomic CompletePromotion; ReplyTo is the root message id; scan payload
// carries scan_repo.
func TestBindingReceiptAndScanAtomically(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: "om_root1", DecisionSenderOpenID: "ou_requester",
		Draft: &Draft{Title: "t", Goal: "g", Background: "b", AcceptanceCriteria: "a",
			NonGoals: "Keep the release process", Dependencies: []string{"#17"}, ArchitectureImpact: "none"}}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "om_root1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "请新建 Issue：修复登录按钮无反应", MentionedBot: true})
	runUntil2(func() bool { return gh.createCount() >= 1 })
	gh.mu.Lock()
	body := gh.created[0].Body
	gh.mu.Unlock()
	for _, want := range []string{"## Problem & Evidence", "## Non-goals", "- [ ] a", "- Depends-on: #17", "**Architecture impact**: none"} {
		if !strings.Contains(body, want) {
			t.Errorf("GitHub write body missing %q", want)
		}
	}
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		return len(be.completeLog) >= 1
	})
	be.mu.Lock()
	if len(be.completeLog) != 1 {
		be.mu.Unlock()
		t.Fatalf("complete calls = %d", len(be.completeLog))
	}
	cc := be.completeLog[0]
	bindingOK := cc.Binding.Bot == testRoute.Bot && cc.Binding.RootMessageID == "om_root1" &&
		cc.Binding.RequesterOpenID == "ou_requester" && be.bindings[cc.Binding.IssueKey] != nil
	items := append([]store.Outbox(nil), cc.Items...)
	be.mu.Unlock()
	if !bindingOK {
		t.Fatalf("binding = %+v", cc.Binding)
	}
	var sawReceipt, sawScan bool
	for _, it := range items {
		var p store.OutboundPayload
		_ = json.Unmarshal(it.Payload, &p)
		if strings.HasPrefix(it.Key, "notify:") {
			sawReceipt = true
			if p.ReplyTo != "om_root1" {
				t.Fatalf("receipt ReplyTo = %q, want root", p.ReplyTo)
			}
		}
		if strings.HasPrefix(it.Key, "scan:") {
			sawScan = true
			if p.ScanRepo != testRoute.Repo {
				t.Fatalf("scan repo = %q", p.ScanRepo)
			}
			if it.Key != "scan:"+testRoute.Repo+"#"+strings.SplitN(cc.Binding.IssueKey, "#", 2)[1] {
				t.Fatalf("scan key = %q, want canonical lower issue key", it.Key)
			}
			if it.RootMessageID != "om_root1" || it.ThreadID != "om_root1" {
				t.Fatalf("scan item must carry intake root and thread metadata, got root=%q thread=%q",
					it.RootMessageID, it.ThreadID)
			}
		}
	}
	if !sawReceipt || !sawScan {
		t.Fatalf("items missing: receipt=%v scan=%v", sawReceipt, sawScan)
	}
	// exactly one receipt row was enqueued anywhere
	receipts := 0
	be.mu.Lock()
	for _, o := range be.outbox {
		if strings.HasPrefix(o.Key, "notify:") {
			receipts++
		}
	}
	be.mu.Unlock()
	if receipts != 1 {
		t.Fatalf("receipt rows = %d, want 1", receipts)
	}
}

// 5. Unknown promotion result is recorded and never replayed.
func TestPromotionUnknownNoReplay(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: "m1", DecisionSenderOpenID: "ou_requester",
		Draft: &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify delivery"}}}}
	gh := &fakeGH{createErr: errors.New("verify created issue #42: HTTP 503, token=secret-fixture")}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "请新建 Issue：修复登录按钮无反应", MentionedBot: true})
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		return len(be.intakes) == 1 && firstState(be) == StatePromotionUnknwn
	})
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		gh.mu.Lock()
		attempts := gh.attempts
		gh.mu.Unlock()
		if attempts != 1 {
			t.Fatalf("uncertain write was attempted %d times, want 1", attempts)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// admin notice enqueued exactly once
	be.mu.Lock()
	admin := 0
	for _, o := range be.outbox {
		if strings.HasPrefix(o.Key, "intake:promotion-unknown:") {
			admin++
			var payload store.OutboundPayload
			if err := json.Unmarshal(o.Payload, &payload); err != nil {
				t.Error(err)
			}
			if !strings.Contains(payload.Text, "HTTP 503") || !strings.Contains(payload.Text, "--resolve-promotion") ||
				strings.Contains(payload.Text, "secret-fixture") || strings.Contains(payload.Text, "/resume") {
				t.Errorf("unexpected promotion failure notice: %s", payload.Text)
			}
		}
	}
	be.mu.Unlock()
	if admin != 1 {
		t.Fatalf("admin notices = %d, want 1", admin)
	}
}

func TestOverlongDraftKeepsIntakeCollecting(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent: IntentComplete, Reply: "ok", DecisionMessageID: "m1", DecisionSenderOpenID: "ou_requester",
		Draft: &Draft{Title: "t", Goal: "g", ProblemEvidence: strings.Repeat("证据", maxIssueBodyBytes),
			NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify the result", Dependencies: []string{"#17"}},
	}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, be, ag, gh)
	if err := svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "请新建 Issue：修复登录按钮无反应", MentionedBot: true}); err != nil {
		t.Fatal(err)
	}
	cancel := startRun(svc)
	defer cancel()
	runUntil2(func() bool {
		for _, notice := range be.noticeTexts() {
			if strings.Contains(notice, "草稿超过正文长度上限") {
				return true
			}
		}
		return false
	})
	be.mu.Lock()
	state := firstState(be)
	be.mu.Unlock()
	gh.mu.Lock()
	attempts := gh.attempts
	gh.mu.Unlock()
	if state != StateCollecting || attempts != 0 {
		t.Fatalf("overlong draft transitioned to %s with %d GitHub writes", state, attempts)
	}
}

func firstState(f *fakeStore) string {
	for _, in := range f.intakes {
		return in.State
	}
	return ""
}

// 6. Duplicate detection: owner chooses reuse of the existing issue; no new
// issue created; binding points at the existing issue.
func TestOwnerChoosesExistingDuplicate(t *testing.T) {
	be := newFakeStore()
	existing := IssueRef{Number: 7, Title: "登录按钮无反应", URL: "https://github.com/1b-coach/mr-1b/issues/7"}
	ag := &fakeAgent{
		results: []Result{
			{Intent: IntentComplete, Reply: "ok", DecisionMessageID: "m1", DecisionSenderOpenID: "ou_requester",
				Draft: &Draft{Title: "登录按钮无反应", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "登录按钮可点击"}},
			{Intent: IntentComplete, Reply: "沿用", DecisionMessageID: "m2", DecisionSenderOpenID: "ou_requester",
				Draft: &Draft{Title: "x", Goal: "y", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "验证登录"}, DuplicateChoice: DupChoiceReuse, DuplicateIssue: 7},
		},
		dedupeFn: func(r DedupeRequest) (DedupeResult, error) { return DedupeResult{DuplicateIssue: 7}, nil },
	}
	gh := &fakeGH{issues: []IssueRef{existing}}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "请新建 Issue：修复登录按钮无反应", MentionedBot: true})
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		for _, in := range be.intakes {
			return in.DuplicateIssueKey == "1b-coach/mr-1b#7"
		}
		return false
	})
	if gh.createCount() != 0 {
		t.Fatal("duplicate detected: must pause before creating")
	}

	deliverFakeScopeByRoot(t, be, "m1", "m1")
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m2", RootID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "沿用", CreatedAt: time.Now()})
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		_, ok := be.bindings["1b-coach/mr-1b#7"]
		return ok
	})
	if gh.createCount() != 0 {
		t.Fatal("reuse must not create a new issue")
	}
	if gh.getCalled == 0 {
		t.Fatal("reuse must validate the existing issue data first")
	}
}

// 7. Negative cases: no arbitrary attachment paths; unsupported message
// outside a real topic is silent; oversize attachment gets one notice;
// non-intake chat is ignored.
func TestNegativeCases(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentHold}}}
	gh := &fakeGH{}
	attDir := t.TempDir()
	var mu sync.Mutex
	var dests []string
	svc := New(Options{
		Routes:        []config.Route{testRoute},
		AttachmentDir: attDir, MaxAttachmentBytes: 10,
		Debounce: 50 * time.Millisecond, Agent: ag, GitHub: gh, DefaultBranch: fixtureDefaultBranch,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			mu.Lock()
			dests = append(dests, dest)
			mu.Unlock()
			if strings.Contains(res.Key, "big") {
				return feishu.Attachment{}, feishu.ErrAttachmentTooLarge
			}
			_ = os.WriteFile(dest, []byte("xx"), 0o600)
			return feishu.Attachment{Path: dest, Name: filepath.Base(dest), Kind: res.Kind, Size: 2}, nil
		},
		backend: be, pollInterval: 10 * time.Millisecond,
	})
	cancel := startRun(svc)
	defer cancel()

	// traversal-style resource key must not escape the attachment dir
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "x", MentionedBot: true,
		Resources: []feishu.Resource{{Key: "../../etc/passwd", Kind: "image"}}})
	// oversize image → notice
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m2", RootID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "y",
		Resources: []feishu.Resource{{Key: "imgbig", Kind: "image", Name: "big.png"}}})
	mu.Lock()
	for _, d := range dests {
		if !strings.HasPrefix(d, attDir+string(filepath.Separator)) {
			t.Fatalf("dest escaped attachment dir: %s", d)
		}
	}
	mu.Unlock()

	// unsupported message with no existing intake and no mention: silent
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m3",
		SenderOpenID: "ou_other", ChatID: testRoute.ChatID, Text: "", Kind: "audio", Unsupported: true})
	// wrong chat: ignored
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m4",
		SenderOpenID: "ou_requester", ChatID: "oc_other", Text: "hi", MentionedBot: true})
	// app sender ignored
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m5",
		SenderOpenID: "ou_bot", SenderType: "app", ChatID: testRoute.ChatID, Text: "loop", MentionedBot: true})
	time.Sleep(150 * time.Millisecond)

	texts := be.noticeTexts()
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "太大") {
		t.Fatalf("expected oversize notice, got %v", texts)
	}
	if strings.Contains(joined, "暂不支持") && len(be.intakes) > 1 {
		t.Fatalf("unsupported messages must not open new intakes; intakes=%d", len(be.intakes))
	}
	if gh.createCount() != 0 {
		t.Fatal("no issue should be created in negative cases")
	}
}

// 8. Unavailable duplicate candidate list: don't publish; state unchanged.
func TestListUnavailableNoPublish(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentComplete, Reply: "ok",
		DecisionMessageID: "m1", DecisionSenderOpenID: "ou_requester",
		Draft: &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify delivery"}}}}
	gh := &fakeGH{listErr: errors.New("gh down")}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "请新建 Issue：修复登录按钮无反应", MentionedBot: true})
	runUntil2(func() bool { return len(be.noticeTexts()) >= 2 })
	if gh.createCount() != 0 {
		t.Fatal("must not publish when candidate list unavailable")
	}
	be.mu.Lock()
	state := firstState(be)
	be.mu.Unlock()
	if state != StateCollecting {
		t.Fatalf("state = %s, want collecting", state)
	}
}

// 9. Full history from two turns is passed to the agent, and a hold
// consumes the messages without sending anything or looping.
func TestHistoryTwoTurnsAndHoldConsumes(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{
		{Intent: IntentSupplement, Reply: "请问在什么环境出现？"},
		{Intent: IntentHold},
	}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "登录有bug", MentionedBot: true})
	runUntil2(func() bool { return len(be.noticeTexts()) >= 2 })

	// Second turn: hold.
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m2", RootID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "先这样吧，我等下再继续"})
	runUntil2(func() bool { return ag.callCount() >= 2 })
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		handled := 0
		for _, m := range be.msgs {
			if m.Handled {
				handled++
			}
		}
		return handled == 4 // both user and assistant turns
	})

	// The second call carries the full ordered history incl. prior
	// assistant reply, with role/handled flags and requester identity.
	req := ag.calls[1]
	if req.RequesterOpenID != "ou_requester" || req.GHConfigDir != testRoute.GHConfigDir {
		t.Fatalf("request identity missing: %+v", req)
	}
	if len(req.Turns) != 3 {
		t.Fatalf("history turns = %d, want 3", len(req.Turns))
	}
	if req.Turns[0].Role != RoleUser || !req.Turns[0].Handled {
		t.Fatalf("turn0 = %+v", req.Turns[0])
	}
	if req.Turns[1].Role != RoleAssistant || !req.Turns[1].Handled {
		t.Fatalf("turn1 = %+v", req.Turns[1])
	}
	if req.Turns[2].Role != RoleUser || req.Turns[2].Handled {
		t.Fatalf("turn2 = %+v", req.Turns[2])
	}
	// Hold consumes without any further outbound row and no model loop.
	if n := ag.callCount(); n > 3 {
		t.Fatalf("hold caused model loop: %d calls", n)
	}
	time.Sleep(120 * time.Millisecond)
	if n := len(be.noticeTexts()); n != 2 {
		t.Fatalf("notices = %d, want 2 (opening and clarification, hold must not send)", n)
	}
}

// 10. A transient failure on the SECOND resource after the first was
// persisted still ends with both resources downloaded and registered.
func TestTransientSecondAttachmentStillDownloadsBoth(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentHold}}}
	gh := &fakeGH{}
	attDir := t.TempDir()
	var attempts int
	var mu sync.Mutex
	svc := New(Options{
		Routes:        []config.Route{testRoute},
		AttachmentDir: attDir, MaxAttachmentBytes: 1 << 20,
		Debounce: 50 * time.Millisecond, Agent: ag, GitHub: gh, DefaultBranch: fixtureDefaultBranch,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			mu.Lock()
			attempts++
			n := attempts
			mu.Unlock()
			name := safeAttachmentName(res.Name, res.Kind)
			path := filepath.Join(dest, name)
			// First attempt: first resource ok, second transiently fails.
			if n == 2 {
				return feishu.Attachment{}, errors.New("transient network error")
			}
			if err := os.WriteFile(path, []byte("d"), 0o600); err != nil {
				return feishu.Attachment{}, err
			}
			return feishu.Attachment{Path: path, Name: name, Kind: res.Kind, Size: 1}, nil
		},
		backend: be, pollInterval: 10 * time.Millisecond,
	})
	ctx := context.Background()
	msg := feishu.Message{MessageID: "m1", SenderOpenID: "ou_requester",
		ChatID: testRoute.ChatID, Text: "两张截图", MentionedBot: true,
		Resources: []feishu.Resource{
			{Key: "img_k1", Kind: "image", Name: "a.png"},
			{Key: "img_k2", Kind: "image", Name: "b.png"},
		}}
	// First attempt fails after the first resource was persisted.
	if err := svc.Submit(ctx, testRoute, msg); err == nil {
		t.Fatal("expected transient submit error")
	}
	// Retry (same message id): both resources end up registered.
	if err := svc.Submit(ctx, testRoute, msg); err != nil {
		t.Fatal(err)
	}
	atts, err := svc.be.Attachments(ctx, "whatever")
	_ = atts
	_ = err
	runUntil2(func() bool {
		be.mu.Lock()
		defer be.mu.Unlock()
		count := 0
		for _, a := range be.atts {
			if a.MessageID == "m1" {
				count++
			}
		}
		return count == 2
	})
	be.mu.Lock()
	count := 0
	for _, a := range be.atts {
		if a.MessageID == "m1" {
			count++
		}
	}
	be.mu.Unlock()
	if count != 2 {
		t.Fatalf("registered attachments = %d, want 2", count)
	}
	// The message row exists exactly once and is eventually consumed by hold.
	be.mu.Lock()
	msgs := 0
	for _, m := range be.msgs {
		if m.MessageID == "m1" {
			msgs++
		}
	}
	be.mu.Unlock()
	if msgs != 1 {
		t.Fatalf("message rows = %d, want 1", msgs)
	}
}

// 11. A superseding requester message in the same window overrides an
// earlier complete: no issue is created, the batch is re-asked.
func TestSupersedingUserMessageDelaysPromotion(t *testing.T) {
	be := newFakeStore()
	ag := &fakeAgent{results: []Result{{Intent: IntentComplete, Reply: "好的",
		DecisionMessageID: "m1", DecisionSenderOpenID: "ou_requester",
		Draft: &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Verify delivery"}}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, be, ag, gh)
	cancel := startRun(svc)
	defer cancel()

	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "可以了，开始吧", MentionedBot: true})
	_ = svc.Submit(context.Background(), testRoute, feishu.Message{MessageID: "m2", RootID: "m1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "等等，我再补充一点"})
	runUntil2(func() bool { return ag.callCount() >= 1 })
	time.Sleep(150 * time.Millisecond)
	if gh.createCount() != 0 {
		t.Fatal("superseded complete must not create an issue")
	}
	be.mu.Lock()
	state := ""
	for _, in := range be.intakes {
		state = in.State
	}
	be.mu.Unlock()
	if state != StateCollecting {
		t.Fatalf("state = %s, want collecting", state)
	}
	// The model must have seen both turns, with m2 as the latest evidence.
	req := ag.calls[0]
	if len(req.Turns) != 2 || req.Turns[1].MessageID != "m2" {
		t.Fatalf("turns = %+v", req.Turns)
	}
}

// 12. Real SQLite end-to-end: hold consumes via *store.Store, no outbox rows.
func TestSQLiteSubmitHoldConsumes(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ag := &fakeAgent{results: []Result{{Intent: IntentHold}}}
	gh := &fakeGH{}
	attDir := t.TempDir()
	svc := New(Options{
		Routes:        []config.Route{testRoute},
		AttachmentDir: attDir, MaxAttachmentBytes: 1 << 20,
		Debounce: 40 * time.Millisecond, Agent: ag, GitHub: gh, DefaultBranch: fixtureDefaultBranch,
		Download: func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error) {
			return feishu.Attachment{}, nil
		},
		Store:        db,
		pollInterval: 10 * time.Millisecond,
	})
	ctx := context.Background()
	if err := svc.Submit(ctx, testRoute, feishu.Message{MessageID: "sm1",
		SenderOpenID: "ou_requester", ChatID: testRoute.ChatID, Text: "提个需求", MentionedBot: true}); err != nil {
		t.Fatal(err)
	}
	cancel := startRun(svc)
	defer cancel()
	runUntil2(func() bool { return ag.callCount() >= 1 })
	runUntil2(func() bool {
		msgs, err := db.Messages(ctx, "sm1-root")
		_ = msgs
		_ = err
		rows, merr := db.Messages(ctx, intakeIDForRoot(t, db))
		if merr != nil {
			return false
		}
		handled := 0
		for _, m := range rows {
			if m.Handled {
				handled++
			}
		}
		return handled == 2 // user row + assistant history row
	})
	items, err := db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || !strings.HasSuffix(items[0].Key, ":opening:sm1") {
		t.Fatalf("hold must leave only the opening receipt, got %+v", items)
	}
	// Once consumed, no further model calls happen (no loop).
	time.Sleep(80 * time.Millisecond)
	if n := ag.callCount(); n != 1 {
		t.Fatalf("model calls = %d, want 1", n)
	}
}

func intakeIDForRoot(t *testing.T, db *store.Store) string {
	t.Helper()
	ins, err := db.ListIntakes(context.Background(), StateCollecting)
	if err != nil || len(ins) == 0 {
		ins, err = db.ListIntakes(context.Background(), StatePromoting)
	}
	if err != nil || len(ins) == 0 {
		t.Fatal("no intake found")
	}
	return ins[0].ID
}

func fixtureDefaultBranch(context.Context, string) (string, error) { return "main", nil }
