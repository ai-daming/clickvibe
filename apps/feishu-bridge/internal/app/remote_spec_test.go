package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type specDaemon struct {
	mu      sync.Mutex
	fields  map[string]daemonclient.IntakeSession
	inputs  []daemonclient.IntakeInput
	hidden  bool
	seesGet map[string]int
}

func newSpecDaemon(fields map[string]daemonclient.IntakeSession) *specDaemon {
	return &specDaemon{fields: fields, seesGet: map[string]int{}}
}

func (d *specDaemon) handler(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.URL.Path == "/api/v1/intakes/pending" {
		_ = json.NewEncoder(w).Encode(struct{ Pending bool }{false})
		return
	}
	if r.URL.Path == "/api/v1/intakes" && r.Method == http.MethodGet {
		list := []daemonclient.IntakeSession{}
		connector := r.URL.Query().Get("connector")
		if !d.hidden {
			for _, s := range d.fields {
				if s.Origin != nil && s.Origin.Connector == connector {
					list = append(list, s)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(struct{ Intakes []daemonclient.IntakeSession }{list})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/intakes/") && r.Method == http.MethodPost {
		var in daemonclient.IntakeInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		d.inputs = append(d.inputs, in)
		_ = json.NewEncoder(w).Encode(d.fields["sess-9"])
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/intakes/")
	if r.Method == http.MethodGet {
		d.seesGet[id]++
		s, ok := d.fields[id]
		if !ok {
			http.Error(w, "missing", 404)
			return
		}
		_ = json.NewEncoder(w).Encode(s)
		return
	}
	http.NotFound(w, r)
}

func (d *specDaemon) recorded() []daemonclient.IntakeInput {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]daemonclient.IntakeInput(nil), d.inputs...)
}

func specUserInputs(d *specDaemon) []daemonclient.IntakeInput {
	var out []daemonclient.IntakeInput
	for _, in := range d.recorded() {
		if in.Kind != "bound" {
			out = append(out, in)
		}
	}
	return out
}

func countInputs(d *specDaemon, kind string) int {
	n := 0
	for _, in := range d.recorded() {
		if in.Kind == kind {
			n++
		}
	}
	return n
}

func specSession(id string) daemonclient.IntakeSession {
	return daemonclient.IntakeSession{
		ID: id, Repo: "example/project", Revision: 3, Status: "completed",
		SpecStatus: "question", SpecQuestion: "目标用户是谁？", SpecSummary: "需求小结A",
		IssueKey: "example/project#5",
		Origin:   &daemonclient.IntakeOrigin{Connector: "feishu:bot", Conversation: "chat/root", Requester: "owner"},
		Actions:  []string{"confirm", "approve_issue_edit"},
	}
}

func specFixture(t *testing.T, h http.HandlerFunc, routes ...config.Route) (*App, *specDaemon) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	node := daemonclient.New("node-1", ts.URL, "test-token", nil)
	routing := map[string]*daemonclient.Client{}
	for _, r := range routes {
		routing[lowerRepo(r.Repo)] = node
	}
	cfg := &config.Config{Routes: routes}
	svc := &bridge.Service{Config: cfg, Store: db, Owners: map[string]*daemonclient.Client{routes[0].Repo: node}, Logger: testLogger()}
	a := &App{Config: cfg, Store: db, Routing: routing, Bridge: svc, Logger: testLogger()}
	return a, newSpecDaemon(nil)
}

func reserveSpecBinding(t *testing.T, a *App, bot, chat, root, requester, taskID string) {
	t.Helper()
	b := store.Binding{IssueKey: "example/project#5", DaemonNodeID: "node-1", Bot: bot, ChatID: chat, RootMessageID: root, RequesterOpenID: requester}
	if _, err := a.Store.ReserveExternalBinding(t.Context(), b, store.Outbox{Key: "bind:" + root, Bot: bot, ChatID: chat, RootMessageID: root, Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if taskID != "" {
		if err := a.Store.UpdateBindingTask(t.Context(), "example/project#5", "node-1", taskID); err != nil {
			t.Fatal(err)
		}
	}
}

func seedSpecWatch(t *testing.T, a *App, bot, chat, root, thread string) {
	t.Helper()
	if err := a.Store.UpsertRemoteSpecWatch(t.Context(), store.RemoteSpecWatch{
		SessionID: "sess-9", NodeID: "node-1", Bot: bot, ChatID: chat, RootMessageID: root, ThreadID: thread,
		Repo: "example/project", Requester: "owner", IssueKey: "example/project#5",
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteSpecBoundTopicContinuesOriginalSession(t *testing.T) {
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")})
	a, _ := specFixture(t, d.handler, config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true})
	reserveSpecBinding(t, a, "bot", "chat", "root", "owner", "")
	seedSpecWatch(t, a, "bot", "chat", "root", "")
	msg := feishu.Message{RootID: "root", MessageID: "m2", ChatID: "chat", SenderOpenID: "colleague", Text: "补充说明", ParentID: "root"}
	consumed, err := a.handleInbound(t.Context(), "bot", msg, false)
	if err != nil || !consumed {
		t.Fatalf("consumed=%v err=%v", consumed, err)
	}
	inputs := specUserInputs(d)
	if len(inputs) != 1 || inputs[0].Kind != "message" || inputs[0].Actor != "colleague" || inputs[0].Text != "补充说明" {
		t.Fatalf("unexpected inputs: %+v", inputs)
	}
}

func TestRemoteSpecTwoBotsAndSlashStayOnOriginalBridge(t *testing.T) {
	routes := []config.Route{
		{Bot: "bot-a", ChatID: "chat", Repo: "example/project", AllowIntake: true},
		{Bot: "bot-b", ChatID: "chat", Repo: "example/project", AllowIntake: true},
	}
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")})
	a, _ := specFixture(t, d.handler, routes...)
	reserveSpecBinding(t, a, "bot-a", "chat", "root", "owner", "")
	seedSpecWatch(t, a, "bot-a", "chat", "root", "")
	other := feishu.Message{RootID: "root", MessageID: "mb", ChatID: "chat", SenderOpenID: "owner", Text: "看看"}
	if _, err := a.handleInbound(t.Context(), "bot-b", other, false); err != nil {
		t.Fatal(err)
	}
	slash := feishu.Message{RootID: "root", MessageID: "ms", ChatID: "chat", SenderOpenID: "owner", Text: "/状态"}
	if _, err := a.handleInbound(t.Context(), "bot-a", slash, false); err != nil {
		t.Fatal(err)
	}
	reserved := feishu.Message{RootID: "root", MessageID: "mr", ChatID: "chat", SenderOpenID: "owner", Text: "继续"}
	if _, err := a.handleInbound(t.Context(), "bot-a", reserved, true); err != nil && !strings.Contains(err.Error(), "not found") && !strings.Contains(err.Error(), "binding") {
		t.Fatalf("reserved slot: %v", err)
	}
	if inputs := d.recorded(); len(inputs) != 0 {
		t.Fatalf("cross-bot/slash/reserved traffic reached the spec session: %+v", inputs)
	}
}

func TestRemoteSpecWatchResumesAfterRestartAndStopsOnTerminal(t *testing.T) {
	fields := map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")}
	d := newSpecDaemon(fields)
	a, route := func() (*App, config.Route) {
		db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ts := httptest.NewServer(http.HandlerFunc(d.handler))
		t.Cleanup(ts.Close)
		node := daemonclient.New("node-1", ts.URL, "test-token", nil)
		route := config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true}
		cfg := &config.Config{Routes: []config.Route{route}}
		svc := &bridge.Service{Config: cfg, Store: db, Owners: map[string]*daemonclient.Client{route.Repo: node}, Logger: testLogger()}
		a := &App{Config: cfg, Store: db, Routing: map[string]*daemonclient.Client{route.Repo: node}, Bridge: svc, Logger: testLogger()}
		return a, route
	}()
	seedSpecWatch(t, a, route.Bot, route.ChatID, "root", "")
	d.mu.Lock()
	d.hidden = true
	d.mu.Unlock()
	a.pollRemoteIntake(t.Context())
	if d.seesGet["sess-9"] == 0 {
		t.Fatal("watched session was not polled after restart")
	}
	summaryKey := remoteSpecPromptKey("sess-9", "summary", "需求小结A")
	questionKey := remoteSpecPromptKey("sess-9", "question", "目标用户是谁？")
	for _, key := range []string{summaryKey, questionKey} {
		if _, err := a.Store.OutboxItem(t.Context(), key); err != nil {
			t.Fatalf("spec prompt %s missing: %v", key, err)
		}
	}
	edited, err := a.Store.OutboxItem(t.Context(), remoteIntakeKey("sess-9", "spec-edit-confirm/3"))
	if err != nil {
		t.Fatalf("edit confirm prompt missing: %v", err)
	}
	var ep store.OutboundPayload
	if json.Unmarshal(edited.Payload, &ep) != nil || !strings.Contains(ep.Text, "请原提出人回复「确认修改 Issue 正文 3」") {
		t.Fatalf("edit confirm prompt = %+v (%v)", ep, err)
	}
	d.mu.Lock()
	noEdit := specSession("sess-9")
	noEdit.Revision = 4
	noEdit.Actions = []string{"confirm"}
	d.fields["sess-9"] = noEdit
	d.mu.Unlock()
	a.pollRemoteIntake(t.Context())
	if _, err := a.Store.OutboxItem(t.Context(), remoteIntakeKey("sess-9", "spec-edit-confirm/4")); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("edit prompt queued without the approve_issue_edit action")
	}
	d.mu.Lock()
	withPrompt := specSession("sess-9")
	withPrompt.Revision = 5
	withPrompt.Messages = []daemonclient.IntakeMessage{{ID: "am5", Role: "assistant", Text: "请回复「确认修改 Issue 正文 5」完成确认。"}}
	d.fields["sess-9"] = withPrompt
	d.mu.Unlock()
	a.pollRemoteIntake(t.Context())
	if _, err := a.Store.OutboxItem(t.Context(), remoteIntakeKey("sess-9", "spec-edit-confirm/5")); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("edit prompt duplicated the assistant's own confirmation line")
	}
	d.mu.Lock()
	gets := d.seesGet["sess-9"]
	d.fields["sess-9"] = specSession("sess-9")
	d.mu.Unlock()
	a.pollRemoteIntake(t.Context())
	if _, err := a.Store.OutboxItem(t.Context(), summaryKey); err != nil {
		t.Fatal("spec summary prompt disappeared")
	}
	d.mu.Lock()
	d.fields["sess-9"] = func() daemonclient.IntakeSession {
		s := specSession("sess-9")
		s.SpecStatus = "done"
		return s
	}()
	d.mu.Unlock()
	a.pollRemoteIntake(t.Context())
	if _, err := a.Store.RemoteSpecWatch(t.Context(), route.Bot, route.ChatID, "root", ""); err == nil {
		t.Fatal("watch survived terminal spec status")
	}
	_ = gets
}

func TestRemoteSpecCompletedUnboundSessionStillContinues(t *testing.T) {
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")})
	a, _ := specFixture(t, d.handler, config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true})
	msg := feishu.Message{RootID: "root", MessageID: "m3", ChatID: "chat", SenderOpenID: "owner", Text: "就这样，可以确认"}
	consumed, err := a.handleInbound(t.Context(), "bot", msg, false)
	if err != nil || !consumed {
		t.Fatalf("consumed=%v err=%v", consumed, err)
	}
	inputs := specUserInputs(d)
	if len(inputs) != 1 || inputs[0].Kind != "message" {
		t.Fatalf("completed spec session did not continue: %+v", inputs)
	}
}

func TestRemoteSpecOfficialActions(t *testing.T) {
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")})
	a, _ := specFixture(t, d.handler, config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true})
	reserveSpecBinding(t, a, "bot", "chat", "root", "owner", "")
	seedSpecWatch(t, a, "bot", "chat", "root", "")
	ctx := t.Context()
	send := func(sender, text string, mentions bool) {
		t.Helper()
		msg := feishu.Message{RootID: "root", MessageID: text + sender + "id", ChatID: "chat", SenderOpenID: sender, Text: text, MentionsOthers: mentions, ParentID: "root"}
		if _, err := a.handleInbound(ctx, "bot", msg, false); err != nil {
			t.Fatal(err)
		}
	}
	send("owner", "确认只建单", false)
	send("colleague", "确认只建单", false)
	send("owner", "确认修改 Issue 正文 3", false)
	send("owner", "确认修改 Issue 正文 2", false)
	send("owner", "确认修改 Issue 正文 3", true)
	inputs := d.recorded()
	var got []string
	for _, in := range inputs {
		if in.Kind == "bound" {
			continue
		}
		switch in.Kind {
		case "approve_issue_edit":
			if in.Revision != 3 {
				t.Fatalf("bad approve: %+v", in)
			}
			got = append(got, "approve")
		case "message":
			got = append(got, "message")
		default:
			got = append(got, in.Kind)
		}
	}
	joined := strings.Join(got, ",")
	if user := specUserInputs(d); len(user) == 0 || !user[len(user)-1].MentionsOthers {
		t.Fatal("lost mention evidence")
	}
	if joined != "message,message,approve,message" {
		t.Fatalf("official action routing = %q (inputs %+v)", joined, inputs)
	}
	if _, err := a.Store.OutboxItem(t.Context(), remoteIntakeKey("sess-9", "spec-edit-hint/2")); err != nil {
		t.Fatalf("version mismatch hint missing: %v", err)
	}
}

func TestRemoteSpecUnboundConfirmForwardsOriginalText(t *testing.T) {
	s := specSession("sess-9")
	s.Status = "awaiting_confirmation"
	s.SpecStatus, s.SpecQuestion, s.SpecSummary = "", "", ""
	s.Revision = 5
	s.Actions = []string{"confirm"}
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": s})
	a, _ := specFixture(t, d.handler, config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true})
	msg := feishu.Message{RootID: "root", MessageID: "m10", ChatID: "chat", SenderOpenID: "owner", Text: "确认只建单", ParentID: "root", CreatedAt: time.UnixMilli(1700000000000)}
	consumed, err := a.handleInbound(t.Context(), "bot", msg, false)
	if err != nil || !consumed {
		t.Fatalf("consumed=%v err=%v", consumed, err)
	}
	inputs := specUserInputs(d)
	if len(inputs) != 1 {
		t.Fatalf("expected one input, got %+v", inputs)
	}
	in := inputs[0]
	if in.Kind != "message" || in.CreateOnly || in.Revision != 0 || in.Actor != "owner" || in.Text != "确认只建单" || in.SentAt != 1700000000000 || in.ParentMessageID != "" {
		t.Fatalf("bad confirm input: %+v", in)
	}
}

func TestRemoteSpecCurrentOfferSupersedesOldFailure(t *testing.T) {
	session := specSession("sess-9")
	session.Messages = []daemonclient.IntakeMessage{
		{ID: "old", Role: "assistant", Attachments: []daemonclient.IntakeAttachment{{ID: "old-document", DeliveryState: "failed"}}},
		{ID: "reply", Role: "user", Text: "改成文字核对"},
		{ID: "new", Role: "assistant", Text: "规格核对：" + session.SpecSummary + "\n" + session.SpecQuestion},
	}
	if latestSpecProposalUndelivered(session) {
		t.Error("old failure blocked the new text-only proposal")
	}
	route := config.Route{Bot: "bot", ChatID: "chat", Repo: session.Repo, AllowIntake: true}
	app, _ := specFixture(t, newSpecDaemon(nil).handler, route)
	if err := app.syncRemoteSpecPrompts(t.Context(), route, "root", session); err != nil {
		t.Fatal(err)
	}
	for kind, content := range map[string]string{"summary": session.SpecSummary, "question": session.SpecQuestion} {
		if _, err := app.Store.OutboxItem(t.Context(), remoteSpecPromptKey(session.ID, kind, content)); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("duplicate %s: %v", kind, err)
		}
	}
}

func TestRemoteSpecUndeliveredAttachmentBlocksConfirm(t *testing.T) {
	s := specSession("sess-9")
	s.Status = "awaiting_confirmation"
	s.SpecStatus, s.SpecQuestion, s.SpecSummary = "", "", ""
	s.Actions = []string{"confirm"}
	s.Messages = []daemonclient.IntakeMessage{{ID: "pm", Role: "assistant", Text: "整理好的范围文档", Attachments: []daemonclient.IntakeAttachment{{ID: "a1", Name: "scope.pdf", DeliveryState: "failed"}}}}
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": s})
	a, _ := specFixture(t, d.handler, config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true})
	ctx := t.Context()
	confirm := feishu.Message{RootID: "root", MessageID: "mc", ChatID: "chat", SenderOpenID: "owner", Text: "确认只建单", ParentID: "root"}
	if consumed, err := a.handleInbound(ctx, "bot", confirm, false); err != nil || !consumed {
		t.Fatalf("consumed=%v err=%v", consumed, err)
	}
	if inputs := specUserInputs(d); len(inputs) != 1 || inputs[0].Kind != "message" || inputs[0].CreateOnly || inputs[0].Text != confirm.Text {
		t.Fatalf("undelivered attachment must not become consent: %+v", inputs)
	}
	note := feishu.Message{RootID: "root", MessageID: "mn", ChatID: "chat", SenderOpenID: "owner", Text: "补充一句背景", ParentID: "root"}
	if consumed, err := a.handleInbound(ctx, "bot", note, false); err != nil || !consumed {
		t.Fatalf("consumed=%v err=%v", consumed, err)
	}
	inputs := specUserInputs(d)
	if len(inputs) != 2 || inputs[1].Kind != "message" || inputs[1].Text != "补充一句背景" {
		t.Fatalf("ordinary supplement blocked: %+v", inputs)
	}
}

func TestRemoteSpecThreadOnlyFollowUpKeepsWatch(t *testing.T) {
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")})
	a, _ := specFixture(t, d.handler, config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true})
	ctx := t.Context()
	b := store.Binding{IssueKey: "example/project#5", DaemonNodeID: "node-1", Bot: "bot", ChatID: "chat", RootMessageID: "root", ThreadID: "th-1", RequesterOpenID: "owner"}
	if _, err := a.Store.ReserveExternalBinding(ctx, b, store.Outbox{Key: "bind:root", Bot: "bot", ChatID: "chat", RootMessageID: "root", Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	seedSpecWatch(t, a, "bot", "chat", "root", "th-1")
	msg := feishu.Message{ThreadID: "th-1", MessageID: "mt", ChatID: "chat", SenderOpenID: "colleague", Text: "补充说明"}
	consumed, err := a.handleInbound(ctx, "bot", msg, false)
	if err != nil || !consumed {
		t.Fatalf("consumed=%v err=%v", consumed, err)
	}
	inputs := specUserInputs(d)
	if len(inputs) != 1 || inputs[0].Kind != "message" || inputs[0].Actor != "colleague" || inputs[0].Text != "补充说明" {
		t.Fatalf("thread-only follow-up did not reach the spec session: %+v", inputs)
	}
	if _, err := a.Store.RemoteSpecWatch(ctx, "bot", "chat", "root", "th-1"); err != nil {
		t.Fatalf("thread-only follow-up deleted the spec watch: %v", err)
	}
	if n := countInputs(d, "bound"); n != 1 {
		t.Fatalf("bound replayed %d times", n)
	}
}

func TestRemoteSpecBoundOnceAcrossRestartAndStopsWhenAdmitted(t *testing.T) {
	route := config.Route{Bot: "bot", ChatID: "chat", Repo: "Example/Project", AllowIntake: true}
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")})
	a, _ := specFixture(t, d.handler, route)
	ctx := t.Context()
	a.pollRemoteIntake(ctx)
	if n := countInputs(d, "bound"); n != 1 {
		t.Fatalf("first sync submitted bound %d times", n)
	}
	w, err := a.Store.RemoteSpecWatch(ctx, route.Bot, route.ChatID, "root", "")
	if err != nil || w.NodeID != "node-1" || w.IssueKey != "example/project#5" || w.Requester != "owner" {
		t.Fatalf("watch identity = %+v, %v", w, err)
	}
	if b, err := a.Store.BindingByIssue(ctx, "example/project#5"); err != nil || b.RootMessageID != "root" {
		t.Fatalf("binding missing after first sync: %+v, %v", b, err)
	}
	d.mu.Lock()
	d.hidden = true
	gets := d.seesGet["sess-9"]
	d.mu.Unlock()
	a.pollRemoteIntake(ctx)
	if n := countInputs(d, "bound"); n != 1 {
		t.Fatalf("restart replayed bound %d times", n)
	}
	d.mu.Lock()
	grew := d.seesGet["sess-9"] > gets
	d.mu.Unlock()
	if !grew {
		t.Fatal("watched session was not polled after restart")
	}
	bound := &store.Binding{IssueKey: "example/project#5", DaemonNodeID: "node-2", Bot: "bot", ChatID: "chat", RootMessageID: "root", RequesterOpenID: "owner"}
	consumed, err := a.continueRemoteSpecInbound(ctx, "bot", feishu.Message{RootID: "root", MessageID: "mg", ChatID: "chat", SenderOpenID: "owner", Text: "再补一条", ParentID: "root"}, bound, "root", "")
	if err != nil || consumed {
		t.Fatalf("foreign daemon node consumed the topic: %v, %v", consumed, err)
	}
	if n := countInputs(d, "message"); n != 0 {
		t.Fatalf("foreign daemon node submitted %d messages", n)
	}
	badIssue := store.RemoteSpecWatch{SessionID: "sess-9", NodeID: "node-1", Bot: route.Bot, ChatID: route.ChatID, RootMessageID: "root", Repo: route.Repo, Requester: "owner", IssueKey: "example/project#7", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := a.Store.UpsertRemoteSpecWatch(ctx, badIssue); err != nil {
		t.Fatal(err)
	}
	a.pollRemoteIntake(ctx)
	if _, err := a.Store.RemoteSpecWatch(ctx, route.Bot, route.ChatID, "root", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("watch survived issue mismatch: %v", err)
	}
	badRequester := badIssue
	badRequester.IssueKey = "example/project#5"
	badRequester.Requester = "someone"
	if err := a.Store.UpsertRemoteSpecWatch(ctx, badRequester); err != nil {
		t.Fatal(err)
	}
	a.pollRemoteIntake(ctx)
	if _, err := a.Store.RemoteSpecWatch(ctx, route.Bot, route.ChatID, "root", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("watch survived requester mismatch: %v", err)
	}
	good := badRequester
	good.Requester = "owner"
	if err := a.Store.UpsertRemoteSpecWatch(ctx, good); err != nil {
		t.Fatal(err)
	}
	a.pollRemoteIntake(ctx)
	if _, err := a.Store.RemoteSpecWatch(ctx, route.Bot, route.ChatID, "root", ""); err != nil {
		t.Fatalf("watch dropped without cause: %v", err)
	}
	d.mu.Lock()
	admitted := specSession("sess-9")
	admitted.Status = "completed"
	admitted.SpecStatus = "admitted"
	d.fields["sess-9"] = admitted
	d.mu.Unlock()
	a.pollRemoteIntake(ctx)
	if _, err := a.Store.RemoteSpecWatch(ctx, route.Bot, route.ChatID, "root", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("watch survived admitted spec status: %v", err)
	}
	d.mu.Lock()
	gets = d.seesGet["sess-9"]
	d.mu.Unlock()
	a.pollRemoteIntake(ctx)
	d.mu.Lock()
	grew = d.seesGet["sess-9"] != gets
	d.mu.Unlock()
	if grew {
		t.Fatal("polled a watch that no longer exists")
	}
}

// Discovery may assign a TaskID before the scheduler has actually admitted
// the task. A reply in that window still belongs to the same discussion.
func TestLeadTopicWaitsForAdmissionAfterTaskDiscovery(t *testing.T) {
	d := newSpecDaemon(map[string]daemonclient.IntakeSession{"sess-9": specSession("sess-9")})
	a, _ := specFixture(t, d.handler, config.Route{Bot: "bot", ChatID: "chat", Repo: "example/project", AllowIntake: true})
	reserveSpecBinding(t, a, "bot", "chat", "root", "owner", "t-1")
	seedSpecWatch(t, a, "bot", "chat", "root", "")
	b, err := a.Store.BindingByIssue(t.Context(), "example/project#5")
	if err != nil {
		t.Fatal(err)
	}
	msg := feishu.Message{RootID: "root", MessageID: "extra", ChatID: "chat", SenderOpenID: "owner", Text: "只改帖子里的名字", ParentID: "proposal"}
	handled, err := a.continueRemoteSpecInbound(t.Context(), "bot", msg, b, "root", "")
	if err != nil || !handled {
		t.Fatalf("queued input not routed to Lead: handled=%v err=%v", handled, err)
	}
	inputs := specUserInputs(d)
	if len(inputs) != 1 || inputs[0].Text != msg.Text || inputs[0].ParentMessageID != msg.ParentID {
		t.Fatalf("lost or duplicated input: %+v", inputs)
	}
	d.mu.Lock()
	s := d.fields["sess-9"]
	s.SpecStatus = "admitted"
	d.fields["sess-9"] = s
	d.mu.Unlock()
	msg.MessageID = "during-execution"
	handled, err = a.continueRemoteSpecInbound(t.Context(), "bot", msg, b, "root", "")
	if err != nil || handled || len(specUserInputs(d)) != 1 {
		t.Fatalf("execution input captured by stale discussion: %v, %v", handled, err)
	}
}
