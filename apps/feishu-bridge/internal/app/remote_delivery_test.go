package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// deliveryFeishuMock serves one bot's token, reply, image, file and read
// endpoints, recording every reply POST so tests can assert which bot saw
// which topic and that restarts never re-send.
type deliveryFeishuMock struct {
	srv         *httptest.Server
	appID       string
	mu          sync.Mutex
	chats       map[string]string   // root -> chat id
	replies     map[string][]string // root -> message ids in post order
	byMsg       map[string]replyRec // message id -> record
	files       []string            // uploaded file names
	images      int
	posts       int
	fileReplies int
	rejectNth   int // 1-based index of the file reply to reject; 0 disables
	dropNth     int // 1-based file reply whose acknowledgement is lost; 0 disables
}

type replyRec struct {
	MessageID string `json:"message_id"`
	RootID    string `json:"root_id"`
	ThreadID  string `json:"thread_id"`
	ChatID    string `json:"chat_id"`
	MsgType   string `json:"msg_type"`
	Content   string `json:"content"`
	SenderID  string `json:"sender_id"`
	MS        int64  `json:"ms"`
}

func newDeliveryFeishuMock(t *testing.T, appID string) *deliveryFeishuMock {
	t.Helper()
	m := &deliveryFeishuMock{appID: appID, chats: map[string]string{}, replies: map[string][]string{}, byMsg: map[string]replyRec{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-del-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/images", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.images++
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"image_key":"img_key_1"}}`)
	})
	mux.HandleFunc("/open-apis/im/v1/files", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		name := r.FormValue("file_name")
		m.mu.Lock()
		m.files = append(m.files, name)
		key := fmt.Sprintf("fk_f%d", len(m.files))
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"file_key":%q}}`, key)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/{id}/reply", func(w http.ResponseWriter, r *http.Request) {
		root := r.PathValue("id")
		var body struct {
			MsgType string `json:"msg_type"`
			Content string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		m.posts++
		reject := false
		drop := false
		if m.rejectNth > 0 && body.MsgType == "file" {
			m.fileReplies++
			reject = m.fileReplies == m.rejectNth
		}
		if m.dropNth > 0 && body.MsgType == "file" {
			m.fileReplies++
			drop = m.fileReplies == m.dropNth
		}
		m.mu.Unlock()
		if reject {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":9499,"msg":"deliver rejected"}`)
			return
		}
		if drop {
			m.addReply(root, body.MsgType, body.Content)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"code":500,"msg":"ack lost"}`)
			return
		}
		m.mu.Lock()
		if _, ok := m.chats[root]; !ok {
			m.chats[root] = "chat/unknown"
		}
		m.mu.Unlock()
		rec := m.addReply(root, body.MsgType, body.Content)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q,"root_id":%q,"thread_id":%q,"create_time":%q}}`,
			rec.MessageID, rec.RootID, rec.ThreadID, strconv.FormatInt(rec.MS, 10))
	})
	mux.HandleFunc("/open-apis/im/v1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		m.mu.Lock()
		defer m.mu.Unlock()
		chat, ok := m.chats[id]
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":0,"data":{"items":[]}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":%q,"root_id":%q,"thread_id":"omt_%s","chat_id":%q,"msg_type":"text","sender":{"id":%q,"id_type":"open_id","sender_type":"app"}}]}}`,
			id, id, id, chat, m.appID)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		thread := r.URL.Query().Get("container_id")
		m.mu.Lock()
		defer m.mu.Unlock()
		var items []string
		for id, rec := range m.byMsg {
			if rec.ThreadID != thread {
				continue
			}
			items = append(items, fmt.Sprintf(`{"message_id":%q,"root_id":%q,"thread_id":%q,"chat_id":%q,"msg_type":%q,"create_time":%q,"deleted":false,"updated":false,"sender":{"id":%q,"id_type":"open_id","sender_type":"app"},"body":{"content":%q}}`,
				id, rec.RootID, rec.ThreadID, rec.ChatID, rec.MsgType, strconv.FormatInt(rec.MS, 10), rec.SenderID, rec.Content))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":0,"data":{"has_more":false,"items":[%s]}}`, strings.Join(items, ","))
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *deliveryFeishuMock) addReply(root, msgType, content string) replyRec {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := fmt.Sprintf("om_%d", len(m.byMsg)+1)
	rec := replyRec{MessageID: id, RootID: root, ThreadID: "omt_" + root, ChatID: m.chats[root], MsgType: msgType, Content: content, SenderID: m.appID, MS: time.Now().UnixMilli()}
	m.byMsg[id] = rec
	m.replies[root] = append(m.replies[root], id)
	return rec
}

// seedReply plants a message as if a lost dispatch had actually landed.
func (m *deliveryFeishuMock) seedReply(root, chat, msgType, content string) string {
	m.mu.Lock()
	m.chats[root] = chat
	m.mu.Unlock()
	return m.addReply(root, msgType, content).MessageID
}

func (m *deliveryFeishuMock) replyIDs(root string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.replies[root]...)
}

func (m *deliveryFeishuMock) registerRoot(root, chat string) {
	m.mu.Lock()
	m.chats[root] = chat
	m.mu.Unlock()
}

// deliveryDaemonMock serves one daemon node's intake listing, per-item
// material content and inputs (receipts), recording everything.
type deliveryDaemonMock struct {
	srv           *httptest.Server
	mu            sync.Mutex
	sessions      []daemonclient.IntakeSession
	mats          map[string][]byte
	hits          []string
	receipts      []daemonclient.IntakeInput
	listFailures  int
	inputFailures int
}

func newDeliveryDaemonMock(t *testing.T) *deliveryDaemonMock {
	t.Helper()
	m := &deliveryDaemonMock{mats: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/intakes", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.listFailures > 0 {
			m.listFailures--
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"intake list down"}`)
			return
		}
		connector := r.URL.Query().Get("connector")
		var out []daemonclient.IntakeSession
		for _, s := range m.sessions {
			if s.Origin != nil && s.Origin.Connector == connector {
				out = append(out, s)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if out == nil {
			out = []daemonclient.IntakeSession{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"intakes": out})
	})
	mux.HandleFunc("/api/v1/intakes/{id}/materials/{mat}/content", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		mat := r.PathValue("mat")
		m.hits = append(m.hits, mat+"|"+r.URL.Query().Get("requester"))
		body, ok := m.mats[mat]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/api/v1/intakes/{id}/inputs", func(w http.ResponseWriter, r *http.Request) {
		var input daemonclient.IntakeInput
		_ = json.NewDecoder(r.Body).Decode(&input)
		m.mu.Lock()
		if m.inputFailures > 0 {
			m.inputFailures--
			m.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"inputs down"}`)
			return
		}
		m.receipts = append(m.receipts, input)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"repo":"example/project","status":"collecting","revision":2}`, r.PathValue("id"))
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *deliveryDaemonMock) sessionReceipts() []daemonclient.IntakeInput {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]daemonclient.IntakeInput(nil), m.receipts...)
}

func deliveryFixture(t *testing.T, fm *deliveryFeishuMock, dm *deliveryDaemonMock, routes ...config.Route) (*App, *store.Store) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	node := daemonclient.New("node-1", dm.srv.URL, "test-token", nil)
	routing := map[string]*daemonclient.Client{}
	for _, r := range routes {
		routing[r.Repo] = node
	}
	bots := map[string]*feishu.Client{}
	for bot, url := range map[string]string{"bot1": fm.srv.URL} {
		bots[bot] = feishu.New(feishu.Options{AppID: "cli_" + bot, AppSecret: "local-test-secret", Domain: url})
	}
	a := &App{
		Config:  &config.Config{Routes: routes},
		Store:   db,
		Routing: routing,
		Nodes:   map[string]*daemonclient.Client{"node-1": node},
		Bots:    bots,
	}
	return a, db
}

func deliveryOutboxPayload(t *testing.T, db *store.Store, key string) (store.Outbox, store.OutboundPayload) {
	t.Helper()
	item, err := db.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatalf("outbox %s: %v", key, err)
	}
	var p store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	return item, p
}

func singleRoute(bot, chat, repo string) config.Route {
	return config.Route{Bot: bot, ChatID: chat, Repo: repo, AllowIntake: true}
}

func assistantMsg(id, text string, atts ...daemonclient.IntakeAttachment) daemonclient.IntakeMessage {
	return daemonclient.IntakeMessage{ID: id, Role: "assistant", Text: text, Attachments: atts}
}

// TestRemoteDeliveryTextAndPerItemArtifacts covers two bots in one node:
// assistant text and per-item artifacts sync into independent outbox rows,
// download from the owning daemon, upload with the right bot, reply in the
// original topic, never cross bots, and report per-item receipts.
func TestRemoteDeliveryTextAndPerItemArtifacts(t *testing.T) {
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	dm := newDeliveryDaemonMock(t)
	dm.mats["mat_html"] = []byte("<html>ok</html>")
	dm.mats["mat_png"] = materialPNG
	dm.sessions = []daemonclient.IntakeSession{
		{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("m1", "版本一好了", daemonclient.IntakeAttachment{ID: "mat_html", Name: "preview.html", ContentType: "text/html"}),
			assistantMsg("m2", "版本二好了"),
		}},
		{ID: "sess-b", Repo: "example/other", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot2", Conversation: "chat2/om_root2", Requester: "ou_r2"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("n1", "", daemonclient.IntakeAttachment{ID: "mat_png", Name: "shot.png", ContentType: "image/png"}),
		}},
	}
	r1, r2 := singleRoute("bot1", "chat1", "example/project"), singleRoute("bot2", "chat2", "example/other")
	fm2 := newDeliveryFeishuMock(t, "cli_bot2")
	a, db := deliveryFixture(t, fm, dm, r1, r2)
	a.Bots["bot2"] = feishu.New(feishu.Options{AppID: "cli_bot2", AppSecret: "local-test-secret", Domain: fm2.srv.URL})
	fm.registerRoot("om_root1", "chat1")
	fm2.registerRoot("om_root2", "chat2")
	ctx := t.Context()

	a.pollRemoteIntake(ctx)
	// Independent rows: two text rows for sess-a and one artifact row even
	// though its message has no text; sess-b contributes an image row.
	item, p := deliveryOutboxPayload(t, db, remoteIntakeKey("sess-a", "artifact/mat_html"))
	if p.RemoteArtifact == nil || p.RemoteArtifact.SessionID != "sess-a" || p.RemoteArtifact.NodeID != "node-1" ||
		p.RemoteArtifact.Repo != "example/project" || p.RemoteArtifact.Requester != "ou_r1" ||
		p.RemoteArtifact.ID != "mat_html" || p.RemoteArtifact.Name != "preview.html" || p.RemoteArtifact.ContentType != "text/html" {
		t.Fatalf("artifact payload = %+v", p)
	}
	if p.ReplyTo != "om_root1" || item.RootMessageID != "om_root1" || item.Bot != "bot1" || item.ChatID != "chat1" {
		t.Fatalf("artifact row = %+v payload %+v", item, p)
	}
	if _, p2 := deliveryOutboxPayload(t, db, remoteIntakeKey("sess-b", "artifact/mat_png")); p2.RemoteArtifact == nil || p2.Text != "" {
		t.Fatalf("image row payload = %+v", p2)
	}
	if _, pt := deliveryOutboxPayload(t, db, remoteIntakeKey("sess-a", "m1")); pt.Text != "版本一好了" || pt.ReplyTo != "om_root1" {
		t.Fatalf("text row payload = %+v", pt)
	}

	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("deliver: %v", err)
	}

	// bot1 delivered both texts and the HTML file; bot2 the image. No bot
	// touched the other's topic.
	got1 := fm.replyIDs("om_root1")
	if len(got1) != 3 || len(fm.replyIDs("om_root2")) != 0 {
		t.Fatalf("bot1 replies = %v bot1 cross = %v", got1, fm.replyIDs("om_root2"))
	}
	got2 := fm2.replyIDs("om_root2")
	if len(got2) != 1 || len(fm2.replyIDs("om_root1")) != 0 {
		t.Fatalf("bot2 replies = %v bot2 cross = %v", got2, fm2.replyIDs("om_root1"))
	}
	if len(fm.files) != 1 || fm.files[0] != "preview.html" || fm.images != 0 || fm2.images != 1 || len(fm2.files) != 0 {
		t.Fatalf("uploads bot1 files=%v images=%d bot2 files=%v images=%d", fm.files, fm.images, fm2.files, fm2.images)
	}
	for _, id := range got1 {
		if rec := fm.byMsg[id]; rec.RootID != "om_root1" {
			t.Fatalf("reply %s root = %s", id, rec.RootID)
		}
	}

	// Each artifact item read exactly once from the owning daemon with the
	// session's original requester.
	dm.mu.Lock()
	hits := append([]string(nil), dm.hits...)
	dm.mu.Unlock()
	if len(hits) != 2 || !strings.Contains(hits[0], "mat_html|ou_r1") || !strings.Contains(hits[1], "mat_png|ou_r2") {
		t.Fatalf("content hits = %v", hits)
	}

	// Per-item receipts reached the daemon with real message ids.
	receipts := dm.sessionReceipts()
	var htmlReceipt, pngReceipt daemonclient.IntakeInput
	for _, r := range receipts {
		if r.Kind != "artifact_receipt" {
			continue
		}
		switch r.ArtifactID {
		case "mat_html":
			htmlReceipt = r
		case "mat_png":
			pngReceipt = r
		}
	}
	fileID := fm.replies["om_root1"][0]
	for _, id := range got1 {
		if fm.byMsg[id].MsgType == "file" {
			fileID = id
		}
	}
	if htmlReceipt.DeliveryState != "delivered" || htmlReceipt.DeliveredMessageID != fileID || htmlReceipt.Actor != "ou_r1" || !strings.Contains(htmlReceipt.ID, "delivered") {
		t.Fatalf("html receipt = %+v (file reply %s)", htmlReceipt, fileID)
	}
	if pngReceipt.DeliveryState != "delivered" || pngReceipt.DeliveredMessageID != got2[0] || pngReceipt.Actor != "ou_r2" {
		t.Fatalf("png receipt = %+v", pngReceipt)
	}

	// Upstream confirmed delivery: a resync must not re-enqueue or re-send.
	dm.mu.Lock()
	for i := range dm.sessions {
		for j := range dm.sessions[i].Messages {
			for k := range dm.sessions[i].Messages[j].Attachments {
				dm.sessions[i].Messages[j].Attachments[k].DeliveryState = "delivered"
			}
		}
	}
	dm.mu.Unlock()
	fm.mu.Lock()
	before := fm.posts
	fm.mu.Unlock()
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	fm.mu.Lock()
	after := fm.posts
	fm.mu.Unlock()
	if after != before {
		t.Fatalf("resend after delivered state: %d -> %d", before, after)
	}
	if len(fm.replyIDs("om_root1")) != 3 || len(fm2.replyIDs("om_root2")) != 1 {
		t.Fatalf("delivered state caused a resend")
	}
}

// TestRemoteDeliveryRestartVerifiesBeforeReplay: a claimed row whose outcome
// the process does not know (crash after the dispatch gate) settles by
// read-only verification only — a unique hit completes, missing evidence
// parks unknown with one bounded notice and an unknown receipt.
func TestRemoteDeliveryRestartVerifiesBeforeReplay(t *testing.T) {
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	dm := newDeliveryDaemonMock(t)
	dm.mats["mat_md"] = []byte("# notes")
	dm.sessions = []daemonclient.IntakeSession{
		{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("m1", "", daemonclient.IntakeAttachment{ID: "mat_md", Name: "notes.md", ContentType: "text/markdown"}),
		}},
	}
	a, db := deliveryFixture(t, fm, dm, singleRoute("bot1", "chat1", "example/project"))
	fm.registerRoot("om_root1", "chat1")
	ctx := t.Context()

	a.pollRemoteIntake(ctx)
	artKey := remoteIntakeKey("sess-a", "artifact/mat_md")
	// Crash simulation: dispatch claimed and journaled, outcome unknown.
	if ok, err := a.Store.ClaimRemoteArtifactDispatch(ctx, artKey, "file", "fk_notes_md"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	// Restart with evidence: the lost dispatch actually landed.
	seeded := fm.seedReply("om_root1", "chat1", "file", `{"file_key":"fk_notes_md"}`)
	restart := &App{Config: a.Config, Store: a.Store, Routing: a.Routing, Nodes: a.Nodes, Bots: a.Bots}
	if err := restart.pollOutbox(ctx); err != nil {
		t.Fatalf("restart deliver: %v", err)
	}
	item, _ := deliveryOutboxPayload(t, db, artKey)
	if item.Status != store.OutboxSent || item.MessageID != seeded {
		t.Fatalf("reconciled row = %+v want sent as %s", item, seeded)
	}
	var delivered daemonclient.IntakeInput
	for _, r := range dm.sessionReceipts() {
		if r.Kind == "artifact_receipt" && r.ArtifactID == "mat_md" {
			delivered = r
		}
	}
	if delivered.DeliveryState != "delivered" || delivered.DeliveredMessageID != seeded {
		t.Fatalf("receipt = %+v", delivered)
	}

	// Second crash without evidence: verification cannot affirm, so the row
	// parks unknown, one notice lands in the topic and the receipt says so.
	att2 := remoteIntakeKey("sess-a", "artifact/mat_md2")
	dm.mu.Lock()
	dm.sessions[0].Messages = append(dm.sessions[0].Messages, assistantMsg("m2", "", daemonclient.IntakeAttachment{ID: "mat_md2", Name: "more.md", ContentType: "text/markdown"}))
	dm.mats["mat_md2"] = []byte("more")
	dm.mu.Unlock()
	a.pollRemoteIntake(ctx)
	if ok, err := a.Store.ClaimRemoteArtifactDispatch(ctx, att2, "file", "fk_more_md"); err != nil || !ok {
		t.Fatalf("claim 2: %v %v", ok, err)
	}
	if err := restart.pollOutbox(ctx); err != nil {
		t.Fatalf("restart deliver 2: %v", err)
	}
	item2, p2 := deliveryOutboxPayload(t, db, att2)
	if item2.Status != store.OutboxParked || p2.RemoteArtifactReceipt != "unknown" {
		t.Fatalf("unknown row = %+v payload %+v", item2, p2)
	}
	var unknownReceipt daemonclient.IntakeInput
	for _, r := range dm.sessionReceipts() {
		if r.Kind == "artifact_receipt" && r.ArtifactID == "mat_md2" {
			unknownReceipt = r
		}
	}
	if unknownReceipt.DeliveryState != "unknown" {
		t.Fatalf("unknown receipt = %+v", unknownReceipt)
	}
	// Exactly one notice text in the original topic explains the outcome.
	found := 0
	items, _ := db.PendingOutbox(ctx, 50)
	for _, it := range items {
		var pp store.OutboundPayload
		_ = json.Unmarshal(it.Payload, &pp)
		if strings.HasPrefix(it.Key, "remote-intake-note:") && pp.ReplyTo == "om_root1" {
			found++
			if !strings.Contains(pp.Text, "未确认") {
				t.Fatalf("notice = %q", pp.Text)
			}
		}
	}
	if found != 1 {
		t.Fatalf("notice rows = %d", found)
	}
	if got := fm.replyIDs("om_root1"); len(got) != 1 {
		t.Fatalf("replies before notice delivery = %v", got)
	}
	// The notice itself delivers once and never produces a second notice.
	if err := restart.pollOutbox(ctx); err != nil {
		t.Fatalf("notice delivery: %v", err)
	}
	if got := fm.replyIDs("om_root1"); len(got) != 2 {
		t.Fatalf("replies after notice delivery = %v", got)
	}
	items2, _ := db.PendingOutbox(ctx, 50)
	for _, it := range items2 {
		if strings.HasPrefix(it.Key, "remote-intake-note:") {
			t.Fatalf("second notice appeared: %s", it.Key)
		}
	}
}

// TestRemoteDeliveryPartialFailure: one artifact of two is definitely
// rejected — it lands failed with a receipt and a single notice while the
// sibling still delivers.
func TestRemoteDeliveryPartialFailure(t *testing.T) {
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	fm.rejectNth = 1 // the first file reply is definitely refused
	dm := newDeliveryDaemonMock(t)
	dm.mats["mat_html"] = []byte("<html>one</html>")
	dm.mats["mat_css"] = []byte("body{}")
	dm.sessions = []daemonclient.IntakeSession{
		{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("m1", "", daemonclient.IntakeAttachment{ID: "mat_html", Name: "one.html", ContentType: "text/html"}, daemonclient.IntakeAttachment{ID: "mat_css", Name: "two.css", ContentType: "text/css"}),
		}},
	}
	a, db := deliveryFixture(t, fm, dm, singleRoute("bot1", "chat1", "example/project"))
	fm.registerRoot("om_root1", "chat1")
	ctx := t.Context()

	a.pollRemoteIntake(ctx)
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	ok1, _ := deliveryOutboxPayload(t, db, remoteIntakeKey("sess-a", "artifact/mat_html"))
	ok2, _ := deliveryOutboxPayload(t, db, remoteIntakeKey("sess-a", "artifact/mat_css"))
	if ok1.Status != store.OutboxFailed && ok2.Status != store.OutboxFailed {
		t.Fatalf("no failed row: %+v / %+v", ok1.Status, ok2.Status)
	}
	var failedID string
	if ok1.Status == store.OutboxFailed {
		failedID = "mat_html"
	} else {
		failedID = "mat_css"
	}
	sentID := "mat_css"
	if failedID == "mat_css" {
		sentID = "mat_html"
	}
	var failedReceipt, sentReceipt daemonclient.IntakeInput
	for _, r := range dm.sessionReceipts() {
		if r.Kind != "artifact_receipt" {
			continue
		}
		if r.ArtifactID == failedID {
			failedReceipt = r
		}
		if r.ArtifactID == sentID {
			sentReceipt = r
		}
	}
	if failedReceipt.DeliveryState != "failed" {
		t.Fatalf("failed receipt = %+v", failedReceipt)
	}
	if sentReceipt.DeliveryState != "delivered" {
		t.Fatalf("sent receipt = %+v", sentReceipt)
	}
	// One notice in the original topic with phase and redacted cause.
	items, err := db.PendingOutbox(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	notices := 0
	for _, it := range items {
		var pp store.OutboundPayload
		_ = json.Unmarshal(it.Payload, &pp)
		if strings.HasPrefix(it.Key, "remote-intake-note:") && pp.ReplyTo == "om_root1" {
			notices++
			if !strings.Contains(pp.Text, "发送失败") || !strings.Contains(pp.Text, "9499") {
				t.Fatalf("notice = %q", pp.Text)
			}
		}
	}
	if notices != 1 {
		t.Fatalf("notices = %d", notices)
	}
	// Redelivering settles the notice and never adds another one.
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	items, _ = db.PendingOutbox(ctx, 50)
	notices = 0
	for _, it := range items {
		var pp store.OutboundPayload
		_ = json.Unmarshal(it.Payload, &pp)
		if strings.HasPrefix(it.Key, "remote-intake-note:") {
			notices++
		}
	}
	if notices != 0 {
		t.Fatalf("notices after settle = %d", notices)
	}
}

func artifactReceipts(receipts []daemonclient.IntakeInput, artifactID string) []daemonclient.IntakeInput {
	var out []daemonclient.IntakeInput
	for _, r := range receipts {
		if r.Kind == "artifact_receipt" && r.ArtifactID == artifactID {
			out = append(out, r)
		}
	}
	return out
}

func setAttachmentState(t *testing.T, dm *deliveryDaemonMock, sessionID, artifactID, state, messageID string) {
	t.Helper()
	dm.mu.Lock()
	defer dm.mu.Unlock()
	for i := range dm.sessions {
		if dm.sessions[i].ID != sessionID {
			continue
		}
		for j := range dm.sessions[i].Messages {
			for k := range dm.sessions[i].Messages[j].Attachments {
				if dm.sessions[i].Messages[j].Attachments[k].ID == artifactID {
					dm.sessions[i].Messages[j].Attachments[k].DeliveryState = state
					dm.sessions[i].Messages[j].Attachments[k].DeliveredMessageID = messageID
				}
			}
		}
	}
}

func noticeTexts(t *testing.T, db *store.Store, root string) []string {
	t.Helper()
	items, err := db.PendingOutbox(t.Context(), 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		var pp store.OutboundPayload
		_ = json.Unmarshal(it.Payload, &pp)
		if strings.HasPrefix(it.Key, "remote-intake-note:") && pp.ReplyTo == root {
			out = append(out, pp.Text)
		}
	}
	return out
}

// TestRemoteDeliveryFailedArtifactAutoRetryOnce: one definitely failed
// artifact of two gets exactly one delayed automatic retry after the
// daemon confirms the failure and the local failed receipt is durable;
// the body, the sibling artifact and the other bot's artifact are never
// resent, the retry success reports a delivered receipt, and a two-bot
// restart neither re-sends nor retries again.
func TestRemoteDeliveryFailedArtifactAutoRetryOnce(t *testing.T) {
	base := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	remoteIntakeNow = func() time.Time { return base }
	t.Cleanup(func() { remoteIntakeNow = func() time.Time { return time.Now() } })
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	fm.rejectNth = 1
	fm2 := newDeliveryFeishuMock(t, "cli_bot2")
	dm := newDeliveryDaemonMock(t)
	dm.mats["mat_html"] = []byte("<html>one</html>")
	dm.mats["mat_css"] = []byte("body{}")
	dm.mats["mat_png"] = materialPNG
	dm.sessions = []daemonclient.IntakeSession{
		{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("m0", "正文好了"),
			assistantMsg("m1", "", daemonclient.IntakeAttachment{ID: "mat_html", Name: "one.html", ContentType: "text/html"}, daemonclient.IntakeAttachment{ID: "mat_css", Name: "two.css", ContentType: "text/css"}),
		}},
		{ID: "sess-b", Repo: "example/other", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot2", Conversation: "chat2/om_root2", Requester: "ou_r2"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("n1", "", daemonclient.IntakeAttachment{ID: "mat_png", Name: "shot.png", ContentType: "image/png"}),
		}},
	}
	r1, r2 := singleRoute("bot1", "chat1", "example/project"), singleRoute("bot2", "chat2", "example/other")
	a, db := deliveryFixture(t, fm, dm, r1, r2)
	a.Bots["bot2"] = feishu.New(feishu.Options{AppID: "cli_bot2", AppSecret: "local-test-secret", Domain: fm2.srv.URL})
	fm.registerRoot("om_root1", "chat1")
	fm2.registerRoot("om_root2", "chat2")
	ctx := t.Context()

	a.pollRemoteIntake(ctx)
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	failedKey, siblingKey := remoteIntakeKey("sess-a", "artifact/mat_html"), remoteIntakeKey("sess-a", "artifact/mat_css")
	item, p := deliveryOutboxPayload(t, db, failedKey)
	if item.Status != store.OutboxFailed || p.RemoteArtifactReceipt != "failed" {
		t.Fatalf("failed row = %+v payload %+v", item, p)
	}
	if sib, _ := deliveryOutboxPayload(t, db, siblingKey); sib.Status != store.OutboxSent {
		t.Fatalf("sibling status = %s", sib.Status)
	}
	if receipts := artifactReceipts(dm.sessionReceipts(), "mat_html"); len(receipts) != 1 || receipts[0].DeliveryState != "failed" {
		t.Fatalf("failed receipts = %+v", receipts)
	}
	notices := noticeTexts(t, db, "om_root1")
	if len(notices) != 1 || !strings.Contains(notices[0], "发送失败") || !strings.Contains(notices[0], "9499") || !strings.Contains(notices[0], "重试") {
		t.Fatalf("notice = %q", notices)
	}

	// The daemon mirrors the confirmed failure; before the delay nothing
	// happens, after it the single retry re-arms exactly this row.
	setAttachmentState(t, dm, "sess-a", "mat_html", "failed", "")
	a.pollRemoteIntake(ctx)
	item, p = deliveryOutboxPayload(t, db, failedKey)
	if item.Status != store.OutboxFailed || p.RemoteArtifactRetryNotBeforeMS == 0 || p.RemoteArtifactRetries != 0 {
		t.Fatalf("pre-delay row = %+v payload %+v", item, p)
	}
	remoteIntakeNow = func() time.Time { return base.Add(time.Minute) }
	a.pollRemoteIntake(ctx)
	item, p = deliveryOutboxPayload(t, db, failedKey)
	if item.Status != store.OutboxPending || !item.FirstAttemptAt.IsZero() || p.RemoteArtifactRetries != 1 ||
		p.RemoteArtifactReceipt != "" || p.RemoteArtifactKind != "" || p.RemoteArtifactResource != "" {
		t.Fatalf("re-armed row = %+v payload %+v", item, p)
	}
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("retry deliver: %v", err)
	}
	item, _ = deliveryOutboxPayload(t, db, failedKey)
	if item.Status != store.OutboxSent || item.MessageID == "" {
		t.Fatalf("retry row = %+v", item)
	}
	retryReceipts := artifactReceipts(dm.sessionReceipts(), "mat_html")
	if len(retryReceipts) != 2 || retryReceipts[1].DeliveryState != "delivered" || retryReceipts[1].DeliveredMessageID != item.MessageID || retryReceipts[1].Actor != "ou_r1" {
		t.Fatalf("retry receipts = %+v row %+v", retryReceipts, item)
	}
	htmlUploads, cssUploads := 0, 0
	for _, name := range fm.files {
		switch name {
		case "one.html":
			htmlUploads++
		case "two.css":
			cssUploads++
		}
	}
	if htmlUploads != 2 || cssUploads != 1 || fm2.images != 1 {
		t.Fatalf("uploads html=%d css=%d png=%d", htmlUploads, cssUploads, fm2.images)
	}
	if got := fm.replyIDs("om_root1"); len(got) != 4 {
		t.Fatalf("bot1 replies = %v want body, css, notice, retry", got)
	}
	for _, id := range fm.replyIDs("om_root1") {
		if rec := fm.byMsg[id]; rec.MsgType == "text" && strings.Contains(rec.Content, "正文好了") {
			if id != fm.replyIDs("om_root1")[0] {
				t.Fatalf("body resent: %v", fm.replyIDs("om_root1"))
			}
		}
	}

	// Two-bot restart: nothing is resent and the retry is never repeated.
	restart := &App{Config: a.Config, Store: a.Store, Routing: a.Routing, Nodes: a.Nodes, Bots: a.Bots}
	fm.mu.Lock()
	before := fm.posts
	fm2.mu.Lock()
	before2 := fm2.posts
	fm.mu.Unlock()
	fm2.mu.Unlock()
	restart.pollRemoteIntake(ctx)
	if err := restart.pollOutbox(ctx); err != nil {
		t.Fatalf("restart deliver: %v", err)
	}
	fm.mu.Lock()
	after := fm.posts
	fm2.mu.Lock()
	after2 := fm2.posts
	fm.mu.Unlock()
	fm2.mu.Unlock()
	if after != before || after2 != before2 {
		t.Fatalf("restart resent: bot1 %d -> %d bot2 %d -> %d", before, after, before2, after2)
	}
	item, p = deliveryOutboxPayload(t, db, failedKey)
	if item.Status != store.OutboxSent || p.RemoteArtifactRetries != 1 || p.RemoteArtifactReceipt != "delivered" {
		t.Fatalf("post-restart row = %+v payload %+v", item, p)
	}
	if receipts := artifactReceipts(dm.sessionReceipts(), "mat_html"); len(receipts) != 2 {
		t.Fatalf("receipts after restart = %+v", receipts)
	}
}

// TestRemoteDeliveryAmbiguousSendVerifiesJournal: an acknowledgement lost
// after the dispatch gate is settled by reading the just-written journal —
// the claimed kind/resource, or the payload text for a legacy claim without
// one — so a landed message completes delivered and a text claim never
// parks or replays.
func TestRemoteDeliveryAmbiguousSendVerifiesJournal(t *testing.T) {
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	fm.dropNth = 1
	dm := newDeliveryDaemonMock(t)
	dm.mats["mat_md"] = []byte("# notes")
	dm.sessions = []daemonclient.IntakeSession{
		{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("m1", "正文好了"),
			assistantMsg("m2", "", daemonclient.IntakeAttachment{ID: "mat_md", Name: "notes.md", ContentType: "text/markdown"}),
		}},
	}
	a, db := deliveryFixture(t, fm, dm, singleRoute("bot1", "chat1", "example/project"))
	fm.registerRoot("om_root1", "chat1")
	ctx := t.Context()

	a.pollRemoteIntake(ctx)
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	artKey := remoteIntakeKey("sess-a", "artifact/mat_md")
	item, _ := deliveryOutboxPayload(t, db, artKey)
	if item.Status != store.OutboxSent || item.MessageID == "" {
		t.Fatalf("ambiguous artifact row = %+v", item)
	}
	var delivered daemonclient.IntakeInput
	for _, r := range artifactReceipts(dm.sessionReceipts(), "mat_md") {
		delivered = r
	}
	if delivered.DeliveryState != "delivered" || delivered.DeliveredMessageID != item.MessageID {
		t.Fatalf("receipt = %+v row %+v", delivered, item)
	}
	if notices := noticeTexts(t, db, "om_root1"); len(notices) != 0 {
		t.Fatalf("unexpected notices = %v", notices)
	}

	// Legacy text claim without a journal: verification falls back to the
	// payload text and completes from the landed reply.
	dm.mu.Lock()
	dm.sessions[0].Messages = append(dm.sessions[0].Messages, assistantMsg("m3", "正文二号"))
	dm.mu.Unlock()
	a.pollRemoteIntake(ctx)
	txtKey := remoteIntakeKey("sess-a", "m3")
	if ok, err := a.Store.ClaimRemoteArtifactDispatch(ctx, txtKey, "", ""); err != nil || !ok {
		t.Fatalf("legacy claim: %v %v", ok, err)
	}
	seeded := fm.seedReply("om_root1", "chat1", "text", `{"text":"正文二号"}`)
	restart := &App{Config: a.Config, Store: a.Store, Routing: a.Routing, Nodes: a.Nodes, Bots: a.Bots}
	if err := restart.pollOutbox(ctx); err != nil {
		t.Fatalf("restart deliver: %v", err)
	}
	item2, _ := deliveryOutboxPayload(t, db, txtKey)
	if item2.Status != store.OutboxSent || item2.MessageID != seeded {
		t.Fatalf("legacy text row = %+v want sent as %s", item2, seeded)
	}
	if got := fm.replyIDs("om_root1"); len(got) != 3 {
		t.Fatalf("replies = %v", got)
	}
}

// TestRemoteDeliveryReceiptReconciliation: the receipt flush only writes
// what the session read proves — a mirrored receipt is marked reported
// without another POST, a conflicting state is never overwritten, only a
// confirmed missing state is re-reported, and a failed read writes nothing.
func TestRemoteDeliveryReceiptReconciliation(t *testing.T) {
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	fm.rejectNth = 2
	dm := newDeliveryDaemonMock(t)
	dm.inputFailures = 3
	dm.mats["mat_a"] = []byte("a")
	dm.mats["mat_b"] = []byte("b")
	dm.mats["mat_c"] = []byte("c")
	dm.sessions = []daemonclient.IntakeSession{
		{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("m1", "", daemonclient.IntakeAttachment{ID: "mat_a", Name: "a.md", ContentType: "text/markdown"}, daemonclient.IntakeAttachment{ID: "mat_b", Name: "b.md", ContentType: "text/markdown"}, daemonclient.IntakeAttachment{ID: "mat_c", Name: "c.md", ContentType: "text/markdown"}),
		}},
	}
	a, db := deliveryFixture(t, fm, dm, singleRoute("bot1", "chat1", "example/project"))
	fm.registerRoot("om_root1", "chat1")
	ctx := t.Context()

	a.pollRemoteIntake(ctx)
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	keyA := remoteIntakeKey("sess-a", "artifact/mat_a")
	keyB := remoteIntakeKey("sess-a", "artifact/mat_b")
	keyC := remoteIntakeKey("sess-a", "artifact/mat_c")
	_, pA := deliveryOutboxPayload(t, db, keyA)
	_, pB := deliveryOutboxPayload(t, db, keyB)
	_, pC := deliveryOutboxPayload(t, db, keyC)
	if pA.RemoteArtifactReceipt != "delivered" || pA.RemoteArtifactReported {
		t.Fatalf("a payload = %+v", pA)
	}
	if pB.RemoteArtifactReceipt != "failed" || pB.RemoteArtifactReported {
		t.Fatalf("b payload = %+v", pB)
	}
	if pC.RemoteArtifactReceipt != "delivered" || pC.RemoteArtifactReported {
		t.Fatalf("c payload = %+v", pC)
	}
	failedB, _ := deliveryOutboxPayload(t, db, keyB)
	if failedB.Status != store.OutboxFailed {
		t.Fatalf("b status = %s", failedB.Status)
	}
	aMsgID := fm.replyIDs("om_root1")[0]
	setAttachmentState(t, dm, "sess-a", "mat_a", "delivered", aMsgID)
	setAttachmentState(t, dm, "sess-a", "mat_b", "delivered", "om_elsewhere")
	setAttachmentState(t, dm, "sess-a", "mat_c", "pending", "")

	a.pollRemoteIntake(ctx)
	_, pA = deliveryOutboxPayload(t, db, keyA)
	if !pA.RemoteArtifactReported {
		t.Fatalf("mirrored receipt not marked reported: %+v", pA)
	}
	_, pB = deliveryOutboxPayload(t, db, keyB)
	if pB.RemoteArtifactReceipt != "failed" || pB.RemoteArtifactReported {
		t.Fatalf("conflict overwrote local state: %+v", pB)
	}
	_, pC = deliveryOutboxPayload(t, db, keyC)
	if !pC.RemoteArtifactReported {
		t.Fatalf("missing receipt not re-reported: %+v", pC)
	}
	bFailed := len(artifactReceipts(dm.sessionReceipts(), "mat_b"))
	if bFailed != 0 {
		t.Fatalf("conflict produced extra receipts: %d", bFailed)
	}

	dm.mu.Lock()
	dm.listFailures = 1
	dm.mu.Unlock()
	a.pollRemoteIntake(ctx)
	if receipts := len(dm.sessionReceipts()); receipts != 1 {
		t.Fatalf("failed read produced writes: %d receipts", receipts)
	}
	if got := fm.replyIDs("om_root1"); len(got) != 2 {
		t.Fatalf("replies = %v", got)
	}
}

// TestRemoteDeliveryRetryConfirmGuards: the retry re-arm only trusts the
// session the bridge's own route, node, requester and assistant-message
// matching vouches for — a cross-bot look-alike session or a non-assistant
// mirror never confirms the failure — and after a retried delivery whose
// receipt submit was lost, the flush only re-reports the receipt instead
// of resending Feishu or freezing on the stale failed mirror. A failed
// text row asks the requester to check with the admin without promising
// an automatic retry.
func TestRemoteDeliveryRetryConfirmGuards(t *testing.T) {
	base := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	remoteIntakeNow = func() time.Time { return base }
	t.Cleanup(func() { remoteIntakeNow = func() time.Time { return time.Now() } })
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	fm.rejectNth = 1
	dm := newDeliveryDaemonMock(t)
	dm.mats["mat_x"] = []byte("x")
	dm.sessions = []daemonclient.IntakeSession{
		{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
			assistantMsg("m1", "", daemonclient.IntakeAttachment{ID: "mat_x", Name: "x.md", ContentType: "text/markdown"}),
		}},
	}
	a, db := deliveryFixture(t, fm, dm, singleRoute("bot1", "chat1", "example/project"))
	fm.registerRoot("om_root1", "chat1")
	ctx := t.Context()

	a.pollRemoteIntake(ctx)
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	key := remoteIntakeKey("sess-a", "artifact/mat_x")
	item, p := deliveryOutboxPayload(t, db, key)
	if item.Status != store.OutboxFailed || p.RemoteArtifactReceipt != "failed" || !p.RemoteArtifactReported {
		t.Fatalf("failed row = %+v payload %+v", item, p)
	}
	setAttachmentState(t, dm, "sess-a", "mat_x", "failed", "")
	a.pollRemoteIntake(ctx)
	if _, p = deliveryOutboxPayload(t, db, key); p.RemoteArtifactRetryNotBeforeMS == 0 {
		t.Fatalf("retry not scheduled: %+v", p)
	}
	remoteIntakeNow = func() time.Time { return base.Add(time.Minute) }

	setRole(t, dm, "sess-a", "m1", "user")
	a.pollRemoteIntake(ctx)
	item, p = deliveryOutboxPayload(t, db, key)
	if item.Status != store.OutboxFailed || p.RemoteArtifactRetries != 0 {
		t.Fatalf("non-assistant mirror re-armed: %+v payload %+v", item, p)
	}

	setRole(t, dm, "sess-a", "m1", "assistant")
	setAttachmentState(t, dm, "sess-a", "mat_x", "pending", "")
	dm.mu.Lock()
	dm.sessions = append(dm.sessions, daemonclient.IntakeSession{ID: "sess-a", Repo: "example/project", Status: "collecting", Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat9/om_root1", Requester: "ou_r1"}, Messages: []daemonclient.IntakeMessage{
		assistantMsg("m1", "", daemonclient.IntakeAttachment{ID: "mat_x", Name: "x.md", ContentType: "text/markdown", DeliveryState: "failed"}),
	}})
	dm.mu.Unlock()
	a.pollRemoteIntake(ctx)
	item, p = deliveryOutboxPayload(t, db, key)
	if item.Status != store.OutboxFailed || p.RemoteArtifactRetries != 0 {
		t.Fatalf("cross-bot look-alike re-armed: %+v payload %+v", item, p)
	}

	setAttachmentState(t, dm, "sess-a", "mat_x", "failed", "")
	a.pollRemoteIntake(ctx)
	item, p = deliveryOutboxPayload(t, db, key)
	if item.Status != store.OutboxPending || p.RemoteArtifactRetries != 1 || p.RemoteArtifactReceipt != "" {
		t.Fatalf("re-armed row = %+v payload %+v", item, p)
	}
	dm.mu.Lock()
	dm.inputFailures = 1
	dm.mu.Unlock()
	if err := a.pollOutbox(ctx); err != nil {
		t.Fatalf("retry deliver: %v", err)
	}
	item, p = deliveryOutboxPayload(t, db, key)
	if item.Status != store.OutboxSent || p.RemoteArtifactReceipt != "delivered" || p.RemoteArtifactReported || p.RemoteArtifactRetries != 1 {
		t.Fatalf("retry row = %+v payload %+v", item, p)
	}
	receipts := artifactReceipts(dm.sessionReceipts(), "mat_x")
	if len(receipts) != 1 || receipts[0].DeliveryState != "failed" {
		t.Fatalf("receipts before flush = %+v", receipts)
	}
	fm.mu.Lock()
	before := fm.posts
	fm.mu.Unlock()
	a.pollRemoteIntake(ctx)
	fm.mu.Lock()
	after := fm.posts
	fm.mu.Unlock()
	if after != before {
		t.Fatalf("flush resent to Feishu: %d -> %d", before, after)
	}
	if _, p = deliveryOutboxPayload(t, db, key); !p.RemoteArtifactReported {
		t.Fatalf("stale failed mirror froze the delivered receipt: %+v", p)
	}
	receipts = artifactReceipts(dm.sessionReceipts(), "mat_x")
	if len(receipts) != 2 || receipts[1].DeliveryState != "delivered" {
		t.Fatalf("receipts after flush = %+v", receipts)
	}

	txtKey := remoteIntakeKey("sess-a", "m_txt")
	if err := a.queueRemoteIntakeText(ctx, txtKey, "bot1", "chat1", "om_root1", "正文"); err != nil {
		t.Fatal(err)
	}
	row, err := a.Store.OutboxItem(ctx, txtKey)
	if err != nil {
		t.Fatal(err)
	}
	a.settleRemoteIntakeFailure(ctx, row, singleRoute("bot1", "chat1", "example/project"), nil, nil, "发送", fmt.Errorf("boom (9499)"))
	var textNotice string
	for _, n := range noticeTexts(t, db, "om_root1") {
		if strings.Contains(n, "9499") && !strings.Contains(n, "重试") {
			textNotice = n
		}
	}
	if textNotice == "" || !strings.Contains(textNotice, "请联系管理员核实") {
		t.Fatalf("text failure notice = %v", noticeTexts(t, db, "om_root1"))
	}
}

func setRole(t *testing.T, dm *deliveryDaemonMock, sessionID, msgID, role string) {
	t.Helper()
	dm.mu.Lock()
	defer dm.mu.Unlock()
	for i := range dm.sessions {
		if dm.sessions[i].ID != sessionID {
			continue
		}
		for j := range dm.sessions[i].Messages {
			if dm.sessions[i].Messages[j].ID == msgID {
				dm.sessions[i].Messages[j].Role = role
			}
		}
	}
}

func TestRemoteDeliveryAttachmentOnlyFilesAndPreview(t *testing.T) {
	fm := newDeliveryFeishuMock(t, "cli_bot1")
	dm := newDeliveryDaemonMock(t)
	fm.registerRoot("om_topic", "chat1")
	dm.mats["doc"] = []byte("<!doctype html><style>.author{color:blue}</style><p class=author>作者</p>")
	dm.mats["preview"] = materialPNG
	dm.mats["notes"] = []byte("# 说明")
	dm.sessions = []daemonclient.IntakeSession{{ID: "artifacts", Repo: "example/project", Status: "collecting",
		Origin: &daemonclient.IntakeOrigin{Connector: "feishu:bot1", Conversation: "chat1/om_topic", Requester: "ou_r1"},
		Messages: []daemonclient.IntakeMessage{
			assistantMsg("m1", "", daemonclient.IntakeAttachment{ID: "doc", Name: "界面.html", ContentType: "text/html"}, daemonclient.IntakeAttachment{ID: "preview", Name: "界面.png", ContentType: "image/png"}),
			assistantMsg("m2", "", daemonclient.IntakeAttachment{ID: "notes", Name: "说明.md", ContentType: "text/markdown"}),
		},
	}}
	a, _ := deliveryFixture(t, fm, dm, singleRoute("bot1", "chat1", "example/project"))
	// A repeated poll with the same pending attachments must not resend them.
	for range 2 {
		a.pollRemoteIntake(t.Context())
		if err := a.pollOutbox(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := fm.replyIDs("om_topic")
	if len(got) != 3 || fm.images != 1 || len(fm.files) != 2 || !slices.Contains(fm.files, "界面.html") || !slices.Contains(fm.files, "说明.md") {
		t.Fatalf("replies=%v files=%v images=%d", got, fm.files, fm.images)
	}
	receipts := dm.sessionReceipts()
	if len(receipts) != 3 {
		t.Fatalf("receipts=%+v", receipts)
	}
	for _, r := range receipts {
		m := fm.byMsg[r.DeliveredMessageID]
		kind := map[string]string{"doc": "file", "preview": "image", "notes": "file"}[r.ArtifactID]
		if m.RootID != "om_topic" || r.DeliveryState != "delivered" || m.MsgType != kind {
			t.Fatalf("receipt=%+v message=%+v", r, m)
		}
	}
}
