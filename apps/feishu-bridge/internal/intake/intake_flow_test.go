package intake

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func Test311PaceWordCannotCreateIssue(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent: IntentComplete, DecisionMessageID: "om_continue", DecisionSenderOpenID: "ou_req",
		Draft: &Draft{Title: "Change logo", Goal: "Show the new logo in the web console", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "Console shows new logo"},
	}}}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)
	ctx := t.Context()
	in := store.Intake{ID: "repro311", Bot: "main-bot", ChatID: "oc_chat", Repo: "1b-coach/mr-1b",
		RootMessageID: "om_logo", RequesterOpenID: "ou_req", State: StateCollecting}
	if _, err := fs.CreateIntake(ctx, in); err != nil {
		t.Fatal(err)
	}
	for _, row := range []store.Message{
		{MessageID: "om_logo", Text: "把网页控制台的 logo 换成新版"},
		{MessageID: "om_continue", Text: "继续"},
	} {
		row.IntakeID, row.SenderOpenID, row.Role = in.ID, in.RequesterOpenID, RoleUser
		row.CreatedAt = time.Now().Add(-time.Second)
		if _, err := fs.AddMessage(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	svc.processIntake(ctx, in)
	if got := gh.createCount(); got != 0 {
		t.Fatalf("unauthorized CreateIssue calls = %d, want 0", got)
	}
}

// seedSQLiteScope establishes a confirmed response for fixtures testing later
// lifecycle stages. Use CompleteOutbox so the same durable receipt and sender
// ordering checks exercise the actual authorization gate.
func seedSQLiteScope(t *testing.T, s *Service, db *store.Store, in store.Intake, through string) {
	t.Helper()
	ctx := t.Context()
	s.recordScopeReply(ctx, &in, "已核对业务范围，请回复确认建单。", through, scopeIntent)
	key := "notice:intake:" + in.ID + ":scope:" + through
	if err := db.CompleteOutbox(ctx, key, "delivered-"+through); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE intake_messages SET created_at=? WHERE intake_id=? AND message_id=?",
			pfReceiptAt().UnixMilli(), in.ID, store.IntakeScopeReceiptMessageID(key))
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func deliverFakeScopeByRoot(t *testing.T, fs *fakeStore, root, through string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		fs.mu.Lock()
		var id string
		for _, in := range fs.intakes {
			if in.RootMessageID == root {
				id = in.ID
				break
			}
		}
		key := "notice:intake:" + id + ":scope:" + through
		for i := range fs.outbox {
			item := &fs.outbox[i]
			if item.Key == key {
				item.Status, item.MessageID = store.OutboxSent, "delivered-"+through
				fs.mu.Unlock()
				if _, err := fs.AddMessage(t.Context(), store.Message{
					IntakeID: id, Role: RoleAssistant, Intent: store.IntakeScopeReceiptIntent,
					MessageID: store.IntakeScopeReceiptMessageID(key), CreatedAt: pfReceiptAt(),
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		fs.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no scope reply to deliver")
}

func Test311BackgroundCannotEstablishPendingPreflight(t *testing.T) {
	fs, gh := newFakeStore(), &fakeGH{}
	ag := &fakeAgent{results: []Result{pfHitResult()}}
	s, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "background-only")
	pfAddUser(t, fs, in.ID, "background", in.RequesterOpenID, "背景：我们有一个网页控制台，今天先说一下情况。", false)
	s.processIntake(t.Context(), in)
	if ag.callCount() != 1 || ag.calls[0].checkRepo || ag.calls[0].phase != phaseDiscussion {
		t.Fatalf("background discussion request = %+v", ag.calls)
	}
	if _, ok := pfMessageIntent(t, fs, in.ID, "preflight:background"); ok {
		t.Fatal("adversarial preflight output created a pending preflight marker")
	}
	if len(gh.cfgDirs) != 0 {
		t.Fatal("background reached GitHub")
	}
}

func Test311FreshScopeThenOwnerConfirmation(t *testing.T) {
	fs, gh := newFakeStore(), &fakeGH{}
	ag := &fakeAgent{results: []Result{
		{Intent: IntentSupplement, Reply: "请继续说明。"},
		{Intent: IntentSupplement, Reply: "请核对。", ScopeRestatement: "把 logo 放在 web-console 上"},
		{Intent: IntentComplete, DecisionMessageID: "confirmed", DecisionSenderOpenID: "ou_req", Draft: pfValidDraft("更换 Logo")},
	}}
	s, _, _ := newTestService(t, fs, ag, gh)
	in := pfSeedIntake(t, fs, "new-logo")
	pfAddUser(t, fs, in.ID, "background", in.RequesterOpenID, "代码库里有 logo，dark/light 都有", false)
	s.processIntake(t.Context(), in)
	pfAddUser(t, fs, in.ID, "logo", in.RequesterOpenID, "把 logo 放在 web-console 上", false)
	pfAddUser(t, fs, in.ID, "pace", in.RequesterOpenID, "继续", false)
	s.processIntake(t.Context(), in)
	s.processIntake(t.Context(), in)
	if ag.callCount() != 2 || ag.calls[0].phase != phaseDiscussion || ag.calls[0].checkRepo ||
		ag.calls[1].phase != phaseDiscussion || ag.calls[1].checkRepo || len(gh.cfgDirs) != 0 {
		t.Fatalf("discussion reached summary or repository work: calls=%+v GitHub=%v", ag.calls, gh.cfgDirs)
	}
	item, err := fs.OutboxItem(t.Context(), "notice:intake:"+in.ID+":scope:pace")
	var payload store.OutboundPayload
	if err != nil || item.Status != store.OutboxPending || unmarshalPayload(item.Payload, &payload) != nil ||
		!strings.Contains(payload.Text, "把 logo 放在 web-console 上") || !strings.Contains(payload.Text, "确认建单") {
		t.Fatalf("scope confirmation awaiting delivery = %+v, payload=%+v, err=%v", item, payload, err)
	}
	deliverFakeScopeByRoot(t, fs, in.RootMessageID, "pace")
	add := time.Now().Add(-time.Second)
	if _, err := fs.AddMessage(t.Context(), store.Message{
		IntakeID: in.ID, MessageID: "confirmed", SenderOpenID: in.RequesterOpenID, Role: RoleUser,
		Text: confirmIssueText, SentAt: add, CreatedAt: add,
	}); err != nil {
		t.Fatal(err)
	}
	s.processIntake(t.Context(), in)
	s.processIntake(t.Context(), in)
	if ag.callCount() != 3 || ag.calls[2].phase != phaseSummary || gh.createCount() != 1 || len(fs.completeLog) != 1 {
		t.Fatalf("confirmed phase sequence or replay mismatch: calls=%+v creates=%d binds=%d", ag.calls, gh.createCount(), len(fs.completeLog))
	}
}

type openingFailureStore struct {
	*fakeStore
	fail bool
}

func (f *openingFailureStore) EnqueueOutbox(ctx context.Context, item store.Outbox) (bool, error) {
	if f.fail && strings.Contains(item.Key, ":opening:") {
		return false, errors.New("local enqueue unavailable\ntoken=secret-fixture")
	}
	return f.fakeStore.EnqueueOutbox(ctx, item)
}

func TestOpeningReceiptEnqueueFailureAndReplay(t *testing.T) {
	f := &openingFailureStore{fakeStore: newFakeStore(), fail: true}
	ag, gh := &fakeAgent{}, &fakeGH{}
	s, _, _ := newTestService(t, f, ag, gh)
	msg := feishu.Message{MessageID: "first", SenderOpenID: "owner", ChatID: testRoute.ChatID,
		MentionedBot: true, Text: "请支持导出图片"}
	if err := s.Submit(t.Context(), testRoute, msg); err == nil || strings.ContainsAny(err.Error(), "\r\n") ||
		strings.Contains(err.Error(), "secret-fixture") {
		t.Fatalf("expected redacted enqueue error, got %v", err)
	}
	in, err := f.IntakeByThread(t.Context(), testRoute.Bot, testRoute.ChatID, msg.MessageID, "")
	if err != nil {
		t.Fatal(err)
	}
	s.processIntake(t.Context(), *in)
	if ag.callCount() != 0 || len(f.msgs) != 0 {
		t.Fatal("failed opening reply admitted a model turn")
	}
	// Run the same submission against a new service after the failed attempt.
	f.fail = false
	s, _, _ = newTestService(t, f, ag, gh)
	for range 2 {
		if err := s.Submit(t.Context(), testRoute, msg); err != nil {
			t.Fatal(err)
		}
	}
	items := f.notices()
	var reply store.OutboundPayload
	if len(items) != 1 || !strings.HasSuffix(items[0].Key, ":opening:first") ||
		unmarshalPayload(items[0].Payload, &reply) != nil || reply.IntakeCard != nil || reply.ReplyTo != msg.MessageID ||
		reply.Text != "收到！欢迎用文字、截图或文件补充需求。补充完毕后，需求提出人可以告诉我创建 Issue。" ||
		len(f.msgs) != 1 || ag.callCount() != 0 {
		t.Fatalf("opening delivery/replay = %+v, payload=%+v, history=%+v, model=%d", items, reply, f.msgs, ag.callCount())
	}
}

func TestUnsupportedOpeningKeepsExistingReply(t *testing.T) {
	fs := newFakeStore()
	s, _, _ := newTestService(t, fs, &fakeAgent{}, &fakeGH{})
	msg := feishu.Message{MessageID: "first", SenderOpenID: "owner", ChatID: testRoute.ChatID,
		MentionedBot: true, Unsupported: true}
	for range 2 {
		if err := s.Submit(t.Context(), testRoute, msg); err != nil {
			t.Fatal(err)
		}
	}
	items := fs.notices()
	if len(items) != 1 || !strings.HasSuffix(items[0].Key, ":unsupported:first") || len(fs.msgs) != 0 {
		t.Fatalf("unsupported opening = %+v, history=%+v", items, fs.msgs)
	}
}
