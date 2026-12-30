package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// cardFake is a fake Feishu endpoint capturing interactive cards and notices.
type cardPost struct {
	uuid, root, cardRaw string
	msgID               string    // the platform-assigned message id of this delivered card
	at                  time.Time // the platform create time of this delivered message
}

type cardFake struct {
	mu         sync.Mutex
	fail       bool
	failStatus int // HTTP status used when fail is set (0 means 500)
	// deliverThenFail makes the POST handler record the card into the chat
	// history (the platform processed the request) and then answer 503, so
	// the client's receipt is lost while the card was actually delivered.
	deliverThenFail bool
	// histDenied makes the GET history/detail endpoints answer 403: the
	// bounded fact-check has no read capability and nothing about the
	// receipt is provable.
	histDenied bool
	// corruptCreateTime makes the thread listing emit an unparsable create
	// time, so no entry's window membership can be proven.
	corruptCreateTime bool
	// forceHasMore makes the thread listing always report another page, so
	// the bounded scan runs into its page cap.
	forceHasMore bool
	// rootWithoutThread makes the message detail answer thread_id "" for
	// every root: the thread cannot be addressed.
	rootWithoutThread bool
	// rootChatID, when set, is the chat_id the message detail reports for
	// the root (the real interface field the fact-check validates the
	// root's conversation against). Empty: the field is omitted.
	rootChatID string
	// forcePageSize, when > 0, caps the listing's server-side page size
	// below the client's request, so one listing turns into several real
	// pages the client must follow through page_token.
	forcePageSize int
	// hasMoreNoToken makes the listing report has_more=true without a
	// page_token: an answer that proves nothing about completeness.
	hasMoreNoToken bool
	// stripSender makes the thread listing omit the sender identity on
	// every entry: a suspect entry no send-side proof can rest on.
	stripSender bool
	// blankMessageID makes the thread listing report an empty message_id
	// on every entry.
	blankMessageID bool
	// threadQ and chatQ record the query of every history listing request
	// in order: "thread" entries from thread-container reads, "chat"
	// entries from chat-container reads.
	threadQ, chatQ []url.Values
	// history records the interactive cards the platform actually holds,
	// serving the GET /open-apis/im/v1/messages fact-check endpoint.
	history     []cardPost
	patchFail   bool
	patchStatus int // HTTP status used when patchFail is set (0 means 503, i.e. outcome unknown)
	// patchFailIDs fails PATCHes to exactly these message ids, so a fixture
	// can break one card's delivery while another card's writes succeed.
	patchFailIDs map[string]bool
	sent         int // delivered message counter for platform-assigned ids
	patches      chan cardPost
	replyRoots   chan string
	cards        chan cardPost
	replies      chan string
	// reacts records completion reactions as "<messageID>\x00<emoji>":
	// the Reactions API is a distinct endpoint the messages prefix pattern
	// would otherwise swallow as an empty notice, so the fixture must
	// register it explicitly to let tests tell a DONE reaction from a
	// delivered card.
	reacts chan string
	// patchGate, when set, holds every PATCH response open until the gate is
	// closed (the handler also bails out if the request context dies), so a
	// test can deliver traffic while a patch is provably still in flight.
	patchGate chan struct{}
}

func newCardFake() *cardFake {
	return &cardFake{patches: make(chan cardPost, 16), replyRoots: make(chan string, 16), cards: make(chan cardPost, 16), replies: make(chan string, 16), reacts: make(chan string, 16)}
}

func (f *cardFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"tok-card","expire":3600}`)
	})
	// The real anchor POST targets the collection endpoint without a trailing
	// slash (receive_id_type=chat_id), so the reply subtree below never
	// matches it; this handler mirrors its text-send branch.
	mux.HandleFunc("POST /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("receive_id_type") != "chat_id" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			ReceiveID string `json:"receive_id"`
			UUID      string `json:"uuid"`
			Content   string `json:"content"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("anchor envelope: %v", err)
		}
		var obj struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(req.Content), &obj)
		f.mu.Lock()
		f.sent++
		id := fmt.Sprintf("om_card%d", f.sent)
		f.mu.Unlock()
		f.replyRoots <- req.ReceiveID
		f.replies <- obj.Text
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MsgType string `json:"msg_type"`
			Content string `json:"content"`
			UUID    string `json:"uuid"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("post envelope: %v", err)
		}
		f.mu.Lock()
		fail := f.fail
		deliverThenFail := f.deliverThenFail
		f.sent++
		// The platform assigns a fresh message id to every delivered message;
		// a retry after a failure must ride on a card that was really sent.
		msgID := fmt.Sprintf("om_card%d", f.sent)
		root := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[4]
		if req.MsgType == "interactive" && (deliverThenFail || !fail) {
			// The platform processed the request: the card is in the thread
			// history whether or not the client ever learns the receipt.
			f.history = append(f.history, cardPost{uuid: req.UUID, root: root, cardRaw: req.Content, msgID: msgID, at: time.Now()})
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			status := f.failStatus
			if status == 0 {
				if deliverThenFail {
					status = http.StatusServiceUnavailable
				} else {
					status = http.StatusInternalServerError
				}
			}
			w.WriteHeader(status)
			fmt.Fprint(w, `{"code":1,"msg":"boom from fake"}`)
			return
		}
		if req.MsgType == "interactive" {
			f.cards <- cardPost{uuid: req.UUID, root: root, cardRaw: req.Content, msgID: msgID}
		} else {
			var obj struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal([]byte(req.Content), &obj); err != nil {
				t.Errorf("notice content: %v", err)
			}
			f.replyRoots <- strings.Split(strings.Trim(r.URL.Path, "/"), "/")[4]
			f.replies <- obj.Text
		}
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, msgID)
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		// Message detail: the verified root read the thread id is resolved
		// from (the message id is not the thread id).
		f.mu.Lock()
		denied, noThread := f.histDenied, f.rootWithoutThread
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if denied {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"code":99991679,"msg":"no detail permission"}`)
			return
		}
		threadID := ""
		if !noThread {
			// A thread id is a distinct platform id, never the message id.
			threadID = "ot_" + r.PathValue("id")
		}
		f.mu.Lock()
		chatID := f.rootChatID
		f.mu.Unlock()
		if chatID == "" {
			fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":%q,"thread_id":%q}]}}`, r.PathValue("id"), threadID)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":%q,"thread_id":%q,"chat_id":%q}]}}`,
			r.PathValue("id"), threadID, chatID)
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		denied, corrupt, more := f.histDenied, f.corruptCreateTime, f.forceHasMore
		hasMoreNoToken, stripSender, blankID := f.hasMoreNoToken, f.stripSender, f.blankMessageID
		forceCap := f.forcePageSize
		switch q.Get("container_id_type") {
		case "thread":
			f.threadQ = append(f.threadQ, q)
		case "chat":
			f.chatQ = append(f.chatQ, q)
		}
		hist := append([]cardPost(nil), f.history...)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if denied {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"code":99991679,"msg":"no history permission"}`)
			return
		}
		type sender struct {
			ID         string `json:"id"`
			SenderType string `json:"sender_type"`
		}
		type item struct {
			MessageID  string `json:"message_id"`
			RootID     string `json:"root_id"`
			ThreadID   string `json:"thread_id"`
			MsgType    string `json:"msg_type"`
			CreateTime string `json:"create_time"`
			Body       struct {
				Content string `json:"content"`
			} `json:"body"`
			Sender sender `json:"sender"`
		}
		type resp struct {
			Code int `json:"code"`
			Data struct {
				Items     []item `json:"items"`
				HasMore   bool   `json:"has_more"`
				PageToken string `json:"page_token"`
			} `json:"data"`
		}
		out := resp{}
		out.Data.Items = []item{} // the real listing always carries an items array
		// Real contract: the listing returns the platform's CONVERTED content
		// unless the caller explicitly requests the original card body via
		// card_msg_content_type=user_card_content — the default answer can
		// never semantically match the card the send carried.
		origCard := q.Get("card_msg_content_type") == "user_card_content"
		content := func(raw string) string {
			if origCard {
				return raw
			}
			b, _ := json.Marshal(map[string]string{"text_plaintext": "【卡片】" + raw})
			return string(b)
		}
		switch q.Get("container_id_type") {
		case "chat":
			// Real contract: the chat history of a normal group returns ONLY
			// thread roots — never the replies inside a thread.
			for _, hp := range hist {
				if hp.root != "" {
					continue
				}
				it := item{MessageID: hp.msgID, MsgType: "interactive", Sender: sender{ID: "cli_card", SenderType: "app"}}
				it.Body.Content = content(hp.cardRaw)
				out.Data.Items = append(out.Data.Items, it)
			}
		case "thread":
			// The thread container does not support server-side time filters.
			if q.Has("start_time") || q.Has("end_time") {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":1,"msg":"time filter unsupported"}`)
				return
			}
			for _, hp := range hist {
				if "ot_"+hp.root != q.Get("container_id") {
					continue
				}
				var it item
				it.RootID, it.ThreadID, it.MsgType = hp.root, "ot_"+hp.root, "interactive"
				if !blankID {
					it.MessageID = hp.msgID
				}
				it.Body.Content = content(hp.cardRaw)
				if !stripSender {
					it.Sender = sender{ID: "cli_card", SenderType: "app"}
				}
				it.CreateTime = "bogus"
				if !corrupt {
					it.CreateTime = strconv.FormatInt(hp.at.UnixMilli(), 10)
				}
				out.Data.Items = append(out.Data.Items, it)
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"code":1,"msg":"bad container"}`)
			return
		}
		// Real paging: serve at most the effective page size per page and
		// hand out a page_token for the rest, so the client must follow the
		// pagination through to reach later entries.
		pageSize := 50
		if n, err := strconv.Atoi(q.Get("page_size")); err == nil && n > 0 && n < pageSize {
			pageSize = n
		}
		if forceCap > 0 && forceCap < pageSize {
			pageSize = forceCap
		}
		start := 0
		if pt := q.Get("page_token"); pt != "" {
			if n, err := strconv.Atoi(strings.TrimPrefix(pt, "off_")); err == nil && n >= 0 {
				start = n
			}
		}
		total := len(out.Data.Items)
		if start+pageSize < total || (start > 0 && start < total) {
			end := start + pageSize
			if end > total {
				end = total
			}
			out.Data.Items = out.Data.Items[start:end]
			if end < total {
				out.Data.HasMore = true
				out.Data.PageToken = "off_" + strconv.Itoa(end)
			}
		}
		if more {
			out.Data.HasMore = true
			out.Data.PageToken = "p2"
		}
		if hasMoreNoToken {
			out.Data.HasMore = true
			out.Data.PageToken = ""
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/{id}/reactions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ReactionType struct {
				EmojiType string `json:"emoji_type"`
			} `json:"reaction_type"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<10))
		if err := json.Unmarshal(raw, &req); err != nil || req.ReactionType.EmojiType == "" {
			t.Errorf("bad reaction envelope: %v", err)
		}
		f.reacts <- r.PathValue("id") + "\x00" + req.ReactionType.EmojiType
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"reaction_id":"re_1"}}`)
	})
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Content == "" {
			t.Errorf("bad PATCH envelope: %v", err)
		}
		f.patches <- cardPost{root: r.PathValue("id"), cardRaw: req.Content}
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		gate, patchFail := f.patchGate, f.patchFail
		if idFail := f.patchFailIDs[r.PathValue("id")]; idFail {
			patchFail = true
		}
		f.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		if patchFail {
			status := f.patchStatus
			if status == 0 {
				status = http.StatusServiceUnavailable
			}
			w.WriteHeader(status)
			fmt.Fprint(w, `{"code":1}`)
			return
		}
		fmt.Fprint(w, `{"code":0}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (f *cardFake) waitPatch(t *testing.T, msgID string) string {
	t.Helper()
	p := waitChan(t, f.patches)
	if p.root != msgID {
		t.Fatalf("PATCH to %q, want %q", p.root, msgID)
	}
	checkReadOnlyCard(t, p.cardRaw)
	return p.cardRaw
}

func checkReadOnlyCard(t *testing.T, raw string) {
	t.Helper()
	var doc struct {
		Schema string
		Config struct {
			Shared bool `json:"update_multi"`
		}
		Body struct{ Elements []json.RawMessage }
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || doc.Schema != "2.0" || !doc.Config.Shared || len(doc.Body.Elements) == 0 {
		t.Fatalf("invalid result card: %v %s", err, raw)
	}
	for _, bad := range []string{`"button"`, `"form"`, `"input"`, `"behaviors"`, `"sig"`} {
		if strings.Contains(raw, bad) {
			t.Fatalf("card still interactive: %s", raw)
		}
	}
}

func (f *cardFake) setFail(v bool) { f.mu.Lock(); f.deliverThenFail, f.fail = false, v; f.mu.Unlock() }

// setDeliverThenFail records every interactive POST into the chat history
// (the platform processed it) and answers 503: the receipt is unknown while
// the card may have been delivered.
func (f *cardFake) setDeliverThenFail(v bool) {
	f.mu.Lock()
	f.fail, f.deliverThenFail = v, v
	f.mu.Unlock()
}

// setHistDenied makes the bounded history/detail fact-check fail with 403.
func (f *cardFake) setHistDenied(v bool) { f.mu.Lock(); f.histDenied = v; f.mu.Unlock() }

// setCorruptCreateTime makes the thread listing emit unparsable create
// times: no entry's window membership is provable.
func (f *cardFake) setCorruptCreateTime(v bool) { f.mu.Lock(); f.corruptCreateTime = v; f.mu.Unlock() }

// setForceHasMore makes the thread listing always report another page, so
// the bounded scan runs into its page cap.
func (f *cardFake) setForceHasMore(v bool) { f.mu.Lock(); f.forceHasMore = v; f.mu.Unlock() }

// setRootWithoutThread makes the message detail answer an empty thread id:
// the topic's thread cannot be addressed.
func (f *cardFake) setRootWithoutThread(v bool) { f.mu.Lock(); f.rootWithoutThread = v; f.mu.Unlock() }

// setRootChatID sets the chat_id the message detail reports for the root.
func (f *cardFake) setRootChatID(id string) { f.mu.Lock(); f.rootChatID = id; f.mu.Unlock() }

// setForcePageSize caps the listing's server-side page size.
func (f *cardFake) setForcePageSize(n int) { f.mu.Lock(); f.forcePageSize = n; f.mu.Unlock() }

// setHasMoreNoToken makes the listing report has_more=true with no
// page_token: an answer proving nothing about completeness.
func (f *cardFake) setHasMoreNoToken(v bool) { f.mu.Lock(); f.hasMoreNoToken = v; f.mu.Unlock() }

// setStripSender makes the thread listing omit sender identities.
func (f *cardFake) setStripSender(v bool) { f.mu.Lock(); f.stripSender = v; f.mu.Unlock() }

// setBlankMessageID makes the thread listing report empty message ids.
func (f *cardFake) setBlankMessageID(v bool) { f.mu.Lock(); f.blankMessageID = v; f.mu.Unlock() }

// ageHistory shifts every recorded history create time by d (negative
// backdates), modeling entries delivered before the reservation window.
func (f *cardFake) ageHistory(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.history {
		f.history[i].at = f.history[i].at.Add(d)
	}
}

// historyQueries snapshots the recorded thread/chat listing queries.
func (f *cardFake) historyQueries() (threadQ, chatQ []url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.threadQ...), append([]url.Values(nil), f.chatQ...)
}

// setPatchFailID fails every PATCH to exactly this message id while set.
func (f *cardFake) setPatchFailID(id string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fail {
		if f.patchFailIDs == nil {
			f.patchFailIDs = map[string]bool{}
		}
		f.patchFailIDs[id] = true
		return
	}
	delete(f.patchFailIDs, id)
}

// holdPatches blocks all PATCH responses until releasePatches.
func (f *cardFake) holdPatches() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.patchGate == nil {
		f.patchGate = make(chan struct{})
	}
}

func (f *cardFake) releasePatches() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.patchGate != nil {
		close(f.patchGate)
		f.patchGate = nil
	}
}

func waitChan[T any](t *testing.T, ch chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a feishu post")
		var zero T
		return zero
	}
}

func (f *cardFake) assertNoCard(t *testing.T) {
	t.Helper()
	time.Sleep(120 * time.Millisecond)
	select {
	case p := <-f.cards:
		t.Fatalf("unexpected card post: %+v", p)
	default:
	}
}

func newCardHub(t *testing.T, fake *cardFake, dir string) (*feishuHub, *mockDesk) {
	t.Helper()
	desk := newMockDesk()
	desk.projects = []string{"demo"}
	cfg := Config{DataDir: dir}
	cfg.Feishu = FeishuConfig{
		BaseURL: fake.server(t).URL, AppID: "cli_card", AppSecret: "card-secret", VerificationToken: "vtok-card",
		Project: "demo", AllowedUsers: []string{"ou_a", "ou_b", "ou_app"}, Approvers: []string{"ou_app"},
	}
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	h := newFeishuHub(eng, cfg.Feishu)
	// Card clicks spawn runCardAction goroutines whose trailing store
	// writes race the managed TempDir removal even when the test fails
	// early and never reaches its own drain. No new callback can arrive
	// after the test body ends, so one drained observation is a stable
	// end signal before cleanup deletes the directory.
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for !h.idle() {
			if time.Now().After(deadline) {
				t.Logf("hub did not drain before cleanup: %d in flight, %d queued", h.inflight.Load(), len(h.queue))
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	return h, desk
}

func bindConv(t *testing.T, h *feishuHub, chat, root, openID, issue string, reused bool) {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	c := fsOwnedConv(h.eng, fsIdentity(fsChatGrp, chat, root, openID), h.cfg.Project, chat)
	c.Root, c.IssueID, c.Reused = root, issue, reused
}

func cardItem(t *testing.T, desk *mockDesk, project string, it protocol.Item) protocol.Item {
	t.Helper()
	desk.addItem(project, it)
	got, err := desk.Item(context.Background(), project, it.Issue.ID)
	if err != nil {
		t.Fatalf("desk.Item: %v", err)
	}
	return got
}

func patchItem(t *testing.T, desk *mockDesk, project, issue string, patch func(*protocol.Item)) {
	t.Helper()
	desk.mu.Lock()
	defer desk.mu.Unlock()
	for i := range desk.items[project] {
		if desk.items[project][i].Issue.ID == issue {
			patch(&desk.items[project][i])
			return
		}
	}
	t.Fatal("item not found")
}

func waitActs(t *testing.T, desk *mockDesk, n int) []protocol.Action {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		desk.mu.Lock()
		acts := append([]protocol.Action(nil), desk.acts...)
		desk.mu.Unlock()
		if len(acts) >= n {
			return acts
		}
	}
	t.Fatalf("timed out waiting for %d desk acts", n)
	return nil
}

func assertActCount(t *testing.T, desk *mockDesk, want int) {
	t.Helper()
	// Callers have the HTTP response, a synchronous rejection, or the final card update.
	desk.mu.Lock()
	defer desk.mu.Unlock()
	if len(desk.acts) != want {
		t.Fatalf("desk acts = %d, want %d: %+v", len(desk.acts), want, desk.acts)
	}
}

// waitActAttempts waits for n recorded Act calls, including ones the desk
// refused (actErr): a refusal still carries the credential the card showed.
func waitActAttempts(t *testing.T, desk *mockDesk, n int) []protocol.Action {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		desk.mu.Lock()
		tried := append([]protocol.Action(nil), desk.actAttempts...)
		desk.mu.Unlock()
		if len(tried) >= n {
			return tried
		}
	}
	desk.mu.Lock()
	defer desk.mu.Unlock()
	t.Fatalf("timed out waiting for %d desk act attempts, got %d", n, len(desk.actAttempts))
	return nil
}

// toastDesc renders a card-action response for failure messages: the toast's
// actual type and text (not a pointer) plus whether a card update rode along.
func toastDesc(resp *larkcallback.CardActionTriggerResponse) string {
	if resp == nil {
		return "<nil response>"
	}
	if resp.Toast == nil {
		return fmt.Sprintf("toast=<nil> card=%+v", resp.Card)
	}
	return fmt.Sprintf("toast %s: %q", resp.Toast.Type, resp.Toast.Content)
}

// cardEvent builds one card.action.trigger callback via the JSON shape the
// SDK deserializes.
func cardEvent(t *testing.T, eventID, appID, chat, msgID, openID string, value, formValue map[string]any) *larkcallback.CardActionTriggerEvent {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{"event_id": eventID, "event_type": fsCardEvent, "token": "vtok-card", "app_id": appID},
		"event": map[string]any{
			"operator": map[string]any{"open_id": openID},
			"action":   map[string]any{"value": value, "form_value": formValue},
			"context":  map[string]any{"open_chat_id": chat, "open_message_id": msgID},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var ev larkcallback.CardActionTriggerEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	return &ev
}

func wantToast(resp *larkcallback.CardActionTriggerResponse, kind, content string) bool {
	return resp != nil && resp.Toast != nil && resp.Toast.Type == kind && strings.Contains(resp.Toast.Content, content) && (kind != "error" || resp.Card == nil)
}

func bindMap(t *testing.T, b cardBind) map[string]any {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// cardButtons pulls the real signed button values out of a delivered card,
// keyed by action. Callbacks in every test use only these fields.
func cardButtons(t *testing.T, raw string) map[string]cardBind {
	t.Helper()
	var doc struct {
		Schema string `json:"schema"`
		Config struct {
			Shared *bool `json:"update_multi"`
		} `json:"config"`
		Body struct {
			Elements []struct {
				Tag       string `json:"tag"`
				FormAs    string `json:"form_action_type"`
				Behaviors []struct {
					Value cardBind `json:"value"`
				} `json:"behaviors"`
				Elements []struct {
					Tag       string `json:"tag"`
					Name      string `json:"name"`
					FormAs    string `json:"form_action_type"`
					Behaviors []struct {
						Value cardBind `json:"value"`
					} `json:"behaviors"`
				} `json:"elements"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("card json: %v", err)
	}
	if doc.Config.Shared == nil || !*doc.Config.Shared {
		t.Fatal("Feishu Card JSON 2.0 only accepts shared cards")
	}
	if doc.Schema != "2.0" {
		t.Fatalf("card schema: %s", doc.Schema)
	}
	out, input := map[string]cardBind{}, false
	for _, el := range doc.Body.Elements {
		if el.Tag == "button" && len(el.Behaviors) == 1 {
			out[el.Behaviors[0].Value.Action] = el.Behaviors[0].Value
		}
		if el.Tag != "form" {
			continue
		}
		for _, fe := range el.Elements {
			if fe.Tag == "input" && fe.Name == "feedback" {
				input = true
			}
			if fe.Tag == "button" && fe.Name == "submit_feedback" && len(fe.Behaviors) == 1 {
				if fe.FormAs != "submit" {
					t.Fatalf("form submit button lost form_action_type: %s", raw)
				}
				out[fe.Behaviors[0].Value.Action] = fe.Behaviors[0].Value
			}
		}
	}
	if !input || len(out) != 2 || out["reply"].Sig == "" || out["resume"].Sig == "" && out["approve"].Sig == "" {
		t.Fatalf("card must carry the feedback input and two signed buttons: %s", raw)
	}
	return out
}

// ---- delivery: schema, signed buttons, stable uuid, binding gate, failure ----

func TestCardSendAndSchema(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	ctx := context.Background()
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "修复登录超时"}, Status: "needs_input", Detail: "缺少测试账号"})
	if _, err := h.sendActions(ctx, "om_root1", "card-key-1", item); err != nil {
		t.Fatalf("sendActions: %v", err)
	}
	p := waitChan(t, fake.cards)
	if p.root != "om_root1" || p.uuid != replyUUID("card-key-1/actions") {
		t.Fatalf("card must reply in the bound topic with the /actions uuid: %+v", p)
	}
	if strings.Contains(p.cardRaw, "修复登录超时") || strings.Contains(p.cardRaw, "缺少测试账号") || strings.Contains(p.cardRaw, "等待输入") {
		t.Fatalf("card must not repeat untrusted title/detail/status text: %s", p.cardRaw)
	}
	buttons := cardButtons(t, p.cardRaw)
	for act, b := range buttons {
		if !b.verify("card-secret") || b.App != "cli_card" || b.Project != "demo" || b.Issue != "d1" || b.Root != "om_root1" || b.Status != "needs_input" {
			t.Fatalf("button %s badly bound: %+v", act, b)
		}
	}
	if !strings.Contains(p.cardRaw, "Web Console") {
		t.Fatal("card must note the Web fallback")
	}
	if _, err := h.sendActions(ctx, "om_root1", "card-key-1", item); err != nil {
		t.Fatal(err)
	}
	if again := waitChan(t, fake.cards); again.uuid != p.uuid {
		t.Fatalf("stable uuid required: %q vs %q", again.uuid, p.uuid)
	}
	// Continuation chat (#999): a reused binding still receives cards for
	// its associated issues; other statuses, an approval without an open
	// candidate and foreign projects send nothing.
	bindConv(t, h, "oc_g", "om_root2", "ou_a", "e1", true)
	if _, err := h.sendActions(ctx, "om_root2", "k-reuse", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "e1"}, Status: "paused"}); err != nil {
		t.Fatalf("reused binding card: %v", err)
	}
	if p := waitChan(t, fake.cards); p.root != "om_root2" {
		t.Fatalf("reused binding card must reach its own topic: %+v", p)
	}
	for _, it := range []protocol.Item{
		{Issue: protocol.Issue{ID: "d2"}, Status: "running"},
		{Issue: protocol.Issue{ID: "d3"}, Status: "approval"},
		{Project: "other", Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"},
	} {
		if _, err := h.sendActions(ctx, "om_root2", "k-skip", it); err != nil {
			t.Fatalf("skip must be silent: %v", err)
		}
	}
	fake.assertNoCard(t)
	fake.setFail(true)
	_, err := h.sendActions(ctx, "om_root1", "card-key-4", item)
	fake.setFail(false)
	if err == nil {
		t.Fatal("expected a card send failure")
	}
	if msg := errMessage(err, h.secrets); strings.Contains(msg, "card-secret") || strings.Contains(msg, "tok-card") || strings.Contains(msg, "\n") || len([]rune(msg)) > maxCauseRunes {
		t.Fatalf("failure must stay bounded and redacted: %q", msg)
	}
}

// ---- approval: approver only, exact signed head, dups, stale, rework reply ----

func TestCardApproveFlow(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	ctx := context.Background()
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "approval", PR: protocol.PR{Branch: "cv/d1", Head: "h1full", Base: "b1"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(ctx, "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	if buttons["approve"].Head != "h1full" || buttons["reply"].Head != "h1full" {
		t.Fatalf("approval buttons must bind the candidate head: %+v", buttons)
	}
	if resp := h.handleCardAction(cardEvent(t, "ev-a0", "cli_card", "oc_g", "om_c0", "ou_a", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "审批名单") {
		t.Fatalf("non-approver must be refused: %+v", resp)
	}
	// Webhook approval requires both membership and explicit approval rights.
	h.cfg.Approvers = append(h.cfg.Approvers, "removed")
	if resp := h.handleCardAction(cardEvent(t, "ev-removed", "cli_card", "oc_g", "om_c1", "removed", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "未授权用户") {
		t.Fatal(resp)
	}
	// A tampered value never passes the signature check.
	tamper := bindMap(t, buttons["approve"])
	tamper["head"] = "h2full"
	if resp := h.handleCardAction(cardEvent(t, "ev-a0b", "cli_card", "oc_g", "om_c0b", "ou_app", tamper, nil)); !wantToast(resp, "error", "卡片数据校验失败") {
		t.Fatalf("tampered head: %+v", resp)
	}
	assertActCount(t, desk, 0)
	if resp := h.handleCardAction(cardEvent(t, "ev-a1", "cli_card", "oc_g", "om_c1", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	if a := waitActs(t, desk, 1)[0]; a.Action != "approve" || a.Issue != "d1" || a.Head != "h1full" || a.ExpectedStatus != "approval" || a.RequestID != "om_c1" {
		t.Fatalf("approve act: %+v", a)
	}
	if n := fake.waitPatch(t, "om_c1"); !strings.Contains(n, "已批准当前候选") || !strings.Contains(n, "#d1") {
		t.Fatalf("result notice: %q", n)
	}
	// Redelivery of the same event, and any replay reusing the card message, refused.
	for _, tt := range []struct{ eventID, msgID string }{{"ev-a1", "om_c1"}, {"ev-a2", "om_c1"}} {
		if resp := h.handleCardAction(cardEvent(t, tt.eventID, "cli_card", "oc_g", tt.msgID, "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "已提交过") {
			t.Fatalf("duplicate %s: %+v", tt.eventID, resp)
		}
	}
	// An approval rework reply (退回意见) carries the same signed head.
	if resp := h.handleCardAction(cardEvent(t, "ev-a3", "cli_card", "oc_g", "om_c3", "ou_a", bindMap(t, buttons["reply"]), map[string]any{"feedback": "请补回归测试"})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("rework toast: %+v", resp)
	}
	if a := waitActs(t, desk, 2)[1]; a.Action != "reply" || a.Head != "h1full" || a.ExpectedStatus != "approval" || a.Text != "请补回归测试" {
		t.Fatalf("rework act: %+v", a)
	}
	if n := fake.waitPatch(t, "om_c3"); !strings.Contains(n, "已提交补充要求") || strings.Contains(n, "团队") {
		t.Fatalf("rework notice: %q", n)
	}
	// A candidate that moved after the card was sent is never approved.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) { it.PR.Head = "h2full" })
	if resp := h.handleCardAction(cardEvent(t, "ev-a4", "cli_card", "oc_g", "om_c4", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale-head toast: %+v", resp)
	}
	if n := fake.waitPatch(t, "om_c4"); !strings.Contains(n, "候选已更新") || strings.Contains(n, "已批准") {
		t.Fatalf("stale-head notice: %q", n)
	}
	assertActCount(t, desk, 2)
}

// ---- resume and reply: proposer only, text preserved, stale state refused ----

func TestCardResumeAndReply(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	ctx := context.Background()
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(ctx, "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	long := strings.Repeat("长", 400)
	if resp := h.handleCardAction(cardEvent(t, "ev-r0", "cli_card", "oc_g", "om_c0", "ou_a", bindMap(t, buttons["reply"]), nil)); !wantToast(resp, "error", "请输入补充内容") {
		t.Fatalf("empty feedback: %+v", resp)
	}
	assertActCount(t, desk, 0)
	if resp := h.handleCardAction(cardEvent(t, "ev-r1", "cli_card", "oc_g", "om_c1", "ou_a", bindMap(t, buttons["resume"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("resume toast: %+v", resp)
	}
	if a := waitActs(t, desk, 1)[0]; a.Action != "resume" || a.ExpectedStatus != "needs_input" || a.Text != "" {
		t.Fatalf("resume act: %+v", a)
	}
	if n := fake.waitPatch(t, "om_c1"); !strings.Contains(n, "已提交恢复请求") {
		t.Fatalf("resume notice: %q", n)
	}
	// The form text reaches the desk verbatim, never truncated.
	if resp := h.handleCardAction(cardEvent(t, "ev-r2", "cli_card", "oc_g", "om_c2", "ou_a", bindMap(t, buttons["reply"]), map[string]any{"feedback": long})); !wantToast(resp, "success", "已受理") {
		t.Fatalf("reply toast: %+v", resp)
	}
	if a := waitActs(t, desk, 2)[1]; a.Action != "reply" || a.ExpectedStatus != "needs_input" || a.Text != long {
		t.Fatalf("reply act lost text: len=%d", len([]rune(a.Text)))
	}
	fake.waitPatch(t, "om_c2")
	// A status move after the card was sent blocks the stale answer.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) { it.Status = "running" })
	if resp := h.handleCardAction(cardEvent(t, "ev-r3", "cli_card", "oc_g", "om_c3", "ou_a", bindMap(t, buttons["resume"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale toast: %+v", resp)
	}
	if n := fake.waitPatch(t, "om_c3"); !strings.Contains(n, "进行中") || !strings.Contains(n, "操作未执行") {
		t.Fatalf("stale notice: %q", n)
	}
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) { it.Status = "needs_input" })
	// Authority: bystanders, foreign chats and strangers click real buttons.
	for _, tt := range []struct {
		evID, chat, openID, want string
	}{
		{"ev-x1", "oc_g", "ou_b", "仅原提出人"},
		{"ev-x3", "oc_other", "ou_a", "仅原提出人"},
		{"ev-x4", "oc_g", "ou_z", "未授权用户"},
	} {
		if resp := h.handleCardAction(cardEvent(t, tt.evID, "cli_card", tt.chat, "om_"+tt.evID, tt.openID, bindMap(t, buttons["resume"]), nil)); !wantToast(resp, "error", tt.want) {
			t.Fatalf("%+v: %+v", tt, resp)
		}
	}
	// Continuation chat (#999): a reused binding's own card keeps working —
	// the conversation still owns the association and the proposer identity.
	e1 := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "e1"}, Status: "needs_input"})
	bindConv(t, h, "oc_g", "om_root2", "ou_a", "e1", false)
	if _, err := h.sendActions(ctx, "om_root2", "k2", e1); err != nil {
		t.Fatal(err)
	}
	e1buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root2" {
			c.Reused = true
		}
	}
	h.eng.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-x2", "cli_card", "oc_g", "om_x2", "ou_a", bindMap(t, e1buttons["resume"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("reused topic must keep working: %+v", resp)
	}
	if a := waitActs(t, desk, 3)[2]; a.Action != "resume" || a.Issue != "e1" {
		t.Fatalf("reused topic resume act: %+v", a)
	}
}

// ---- desk failure is reported redacted in the original topic ----

func TestCardFailureRedacted(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	desk.mu.Lock()
	desk.actErr = errors.New("upstream down\napp_secret=card-secret token=vtok-card")
	desk.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-f1", "cli_card", "oc_g", "om_c1", "ou_a", bindMap(t, buttons["resume"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("accept toast: %+v", resp)
	}
	if n := fake.waitPatch(t, "om_c1"); !strings.Contains(n, "操作失败") || strings.Contains(n, "card-secret") || strings.Contains(n, "vtok-card") || strings.Contains(n, "\n") || strings.Contains(n, `\n`) {
		t.Fatalf("failure notice must be redacted and single-line: %q", n)
	}
	assertActCount(t, desk, 0)
}

// ---- webhook transport: token and app verification, routing ownership ----

func TestCardWebhookVerification(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	body := func(mutate func(map[string]any)) []byte {
		m := map[string]any{
			"schema": "2.0",
			"header": map[string]any{"event_id": "ev-w1", "event_type": fsCardEvent, "token": "vtok-card", "app_id": "cli_card"},
			"event": map[string]any{
				"operator": map[string]any{"open_id": "ou_a"},
				"action":   map[string]any{"value": bindMap(t, buttons["resume"])},
				"context":  map[string]any{"open_chat_id": "oc_g", "open_message_id": "om_cw"},
			},
		}
		if mutate != nil {
			mutate(m)
		}
		b, _ := json.Marshal(m)
		return b
	}
	rec := httptest.NewRecorder()
	if h.cardWebhook(rec, []byte(fsMsgBody("ev-m1", "om1", "", "oc1", "p2p", "user", fsOIDA, "你好"))) || rec.Body.Len() != 0 {
		t.Fatal("message events must not be claimed by cardWebhook")
	}
	for _, m := range []func(map[string]any){
		func(m map[string]any) { m["header"].(map[string]any)["token"] = "nope" },
		func(m map[string]any) { m["header"].(map[string]any)["app_id"] = "cli_other" },
		func(m map[string]any) { delete(m["header"].(map[string]any), "app_id") },
	} {
		rec = httptest.NewRecorder()
		if !h.cardWebhook(rec, body(m)) || rec.Code != http.StatusForbidden {
			t.Fatalf("tampered header must be rejected: %d %s", rec.Code, rec.Body.String())
		}
	}
	assertActCount(t, desk, 0)
	rec = httptest.NewRecorder()
	if !h.cardWebhook(rec, body(nil)) || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "已受理") {
		t.Fatalf("verified callback: %d %s", rec.Code, rec.Body.String())
	}
	var resp larkcallback.CardActionTriggerResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Card == nil || resp.Card.Type != "raw" {
		t.Fatal(rec.Body.String())
	}
	doc, _ := json.Marshal(resp.Card.Data)
	checkReadOnlyCard(t, string(doc))
	if !strings.Contains(string(doc), "正在处理恢复执行") {
		t.Fatal(string(doc))
	}
	waitActs(t, desk, 1)
	fake.waitPatch(t, "om_cw")
}

// ---- socket transport routes signed callbacks per chat ----

func TestSocketCardRoute(t *testing.T) {
	fake := newCardFake()
	desk := newMockDesk()
	desk.projects = []string{"demo", "second"}
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "approval", PR: protocol.PR{Head: "h1full"}})
	cfg := SocketConfig{AppID: "cli_card", OpenID: "bot", Groups: map[string]SocketGroup{
		"oc_a": {Project: "demo", Approvers: []string{"ou_app"}},
		"oc_b": {Project: "second"},
		"oc_c": {Project: "demo", Approvers: []string{"ou_app"}},
	}}
	hubs, err := socketRoutes(desk, Config{DataDir: t.TempDir()}, cfg, "socket-secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, hh := range hubs {
		hh.cli.base = fake.server(t).URL
	}
	bindConv(t, hubs["oc_a"], "oc_a", "om_roota", "ou_a", "d1", false)
	if _, err := hubs["oc_a"].sendActions(context.Background(), "om_roota", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	if resp := cfg.deliverCard(hubs, cardEvent(t, "ev-s0", "cli_card", "oc_z", "om_c0", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "未绑定") {
		t.Fatalf("unknown chat: %+v", resp)
	}
	if resp := cfg.deliverCard(hubs, cardEvent(t, "ev-s1", "cli_other", "oc_a", "om_c1", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "应用不匹配") {
		t.Fatalf("wrong app: %+v", resp)
	}
	// A card carried into another group fails that hub's signature check:
	// its own project binding differs, so the click is unusable there.
	if resp := cfg.deliverCard(hubs, cardEvent(t, "ev-s2", "cli_card", "oc_b", "om_c2", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "卡片数据校验失败") {
		t.Fatalf("cross group card: %+v", resp)
	}
	// Same project name never substitutes for the original topic: oc_c runs
	// demo with the same approver but binds no topic, so oc_a's card stays
	// unusable there.
	if resp := cfg.deliverCard(hubs, cardEvent(t, "ev-s2c", "cli_card", "oc_c", "om_c2c", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "仅原提出人") {
		t.Fatalf("same-project other group: %+v", resp)
	}
	if resp := cfg.deliverCard(hubs, cardEvent(t, "ev-s3", "cli_card", "oc_a", "om_c3", "ou_a", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "审批名单") {
		t.Fatalf("foreign approver: %+v", resp)
	}
	if resp := cfg.deliverCard(hubs, cardEvent(t, "ev-s4", "cli_card", "oc_a", "om_c4", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	if a := waitActs(t, desk, 1)[0]; a.Action != "approve" || a.Head != "h1full" || a.Project != "demo" {
		t.Fatalf("socket approve act: %+v", a)
	}
	if n := fake.waitPatch(t, "om_c4"); !strings.Contains(n, "已批准当前候选") || !strings.Contains(n, "#d1") {
		t.Fatalf("socket notice: %q", n)
	}
	// A socket-mode hub never accepts HTTP card webhooks: no token exists.
	rec := httptest.NewRecorder()
	raw, _ := json.Marshal(map[string]any{"header": map[string]any{"event_type": fsCardEvent}})
	if !hubs["oc_a"].cardWebhook(rec, raw) || rec.Code != http.StatusForbidden {
		t.Fatalf("socket hub webhook: %d %s", rec.Code, rec.Body.String())
	}
}

// ---- three-second budget: a busy engine lock must not stall the reply ----

func TestCardActionBusyLock(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	// Another request holds the engine lock for a long while; the card
	// callback must still answer within 500ms instead of queueing behind it.
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		h.eng.mu.Lock()
		close(held)
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		h.eng.mu.Unlock()
	}()
	<-held
	start := time.Now()
	resp := h.handleCardAction(cardEvent(t, "ev-lock1", "cli_card", "oc_g", "om_l1", "ou_a", bindMap(t, buttons["resume"]), nil))
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("card callback blocked %v behind the engine lock: %+v", elapsed, resp)
	}
	if !wantToast(resp, "error", "正在处理其他请求") {
		t.Fatalf("busy lock must refuse with a retry hint: %+v", resp)
	}
	assertActCount(t, desk, 0)
	// After the lock is freed the same click can be retried successfully.
	close(release)
	for deadline := time.Now().Add(5 * time.Second); ; {
		if h.eng.mu.TryLock() {
			h.eng.mu.Unlock()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("engine lock never released")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if resp := h.handleCardAction(cardEvent(t, "ev-lock2", "cli_card", "oc_g", "om_l2", "ou_a", bindMap(t, buttons["resume"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("retry after release: %+v", resp)
	}
	waitActs(t, desk, 1)
	fake.waitPatch(t, "om_l2")
}

func TestCardProcessingResponse(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	it := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "541"}, Status: "approval", PR: protocol.PR{Head: "h1"}})
	bindConv(t, h, "group", "root", "ou_a", "541", false)
	b := h.sign(it, "root", "approve")
	payload := bindMap(t, b)

	// 未授权用户点击：卡片不变
	resp := h.handleCardAction(cardEvent(t, "ev-x", "cli_card", "group", "msg-1", "ou_b", payload, nil))
	if !wantToast(resp, "error", "") || resp.Card != nil {
		t.Fatalf("unauthorized user should not update card")
	}

	// 提出人（非审批者）：仅 toast error
	resp = h.handleCardAction(cardEvent(t, "ev-y", "cli_card", "group", "msg-1", "ou_a", payload, nil))
	if !wantToast(resp, "error", "") || resp.Card != nil {
		t.Fatalf("proposer should not update card")
	}

	// 有效审批：toast success + raw 卡片
	resp = h.handleCardAction(cardEvent(t, "ev-1", "cli_card", "group", "msg-1", "ou_app", payload, nil))
	if !wantToast(resp, "success", "已受理") {
		t.Fatal(resp)
	}
	if resp.Card == nil || resp.Card.Type != "raw" {
		t.Fatalf("expected raw card, got %+v", resp.Card)
	}
	raw, err := json.Marshal(resp.Card.Data)
	if err != nil {
		t.Fatal(err)
	}
	checkReadOnlyCard(t, string(raw))
	if !strings.Contains(string(raw), "正在处理批准") {
		t.Fatalf("card should show processing text: %s", raw)
	}

	// 相同消息 ID 不同 event ID 重复点击：不更新卡片
	resp = h.handleCardAction(cardEvent(t, "ev-2", "cli_card", "group", "msg-1", "ou_app", payload, nil))
	if !wantToast(resp, "error", "") || resp.Card != nil {
		t.Fatalf("duplicate click should not update card")
	}

	fake.waitPatch(t, "msg-1")
	assertActCount(t, desk, 1)
	if len(fake.replies) != 0 || len(fake.patches) != 0 || len(fake.cards) != 0 {
		t.Fatal("extra update or reply")
	}
}
