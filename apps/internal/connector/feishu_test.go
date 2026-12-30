package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// ---- fake Feishu endpoints ----

type fsReplyReq struct {
	kind   string
	rootID string
	auth   string
	text   string
}

// fsCardReq is one interactive card delivered on the reply endpoint (#783).
type fsCardReq struct {
	uuid    string
	rootID  string
	content string
}

type fsDMReq struct {
	receiveID string
	uuid      string
	kind      string
	text      string
	imageKey  string
	fileKey   string
}

type fakeFeishu struct {
	mu          sync.Mutex
	replies     chan fsReplyReq
	cards       chan fsCardReq // interactive cards delivered in-thread
	failCard    bool           // definite failure: HTTP 500 on a card send
	dropCard    bool           // unknown outcome: card landed, response lost
	dms         []fsDMReq
	roots       chan fsRootReq
	reacts      chan string // message ids that received an emoji reaction
	failReply   bool
	dropReply   bool // response lost after the reply landed on the platform
	replyLanded int
	// emptyReplyID answers a landed reply with code 0 but no echoed message
	// id (an incomplete receipt), and onReply runs at reply receipt time so
	// a test can inject a post-send store failure before the ledger write.
	emptyReplyID bool
	onReply      func()
	// uniqueReplyIDs makes the reply endpoint echo a distinct message id
	// per reply (om_reply-1, om_reply-2, …), like the real platform. The
	// default constant "om_reply" stays for existing tests; with unique ids
	// the fsRef ledger keeps every assistant reply instead of upserting the
	// latest one over the previous (#999 shared-transcript scenarios).
	uniqueReplyIDs bool
	uniqueReplySeq int
	failToken      bool
	failRoot       bool // definite failure: HTTP 500 on a top-level send
	dropRoot       bool // unknown outcome: connection closed without a response
	lostRoot       bool // unknown outcome: the request is lost in transit and never reaches the provider
	bareRoot       bool // code 0 success whose data omits the message_id entirely
	failReact      bool // HTTP 500 on a reaction POST
	rootID         string
	rootIDSet      bool
	secret         string
	// history records every top-level message the server received, even
	// when the receipt never reached the client (drop or HTTP 500), so
	// reconciliation can find a message whose outcome was unknown.
	history []fsHistItem
	// missHistory simulates the original message being absent from history.
	missHistory bool
	// moreHistory makes every history page claim has_more, so a bounded
	// scan exhausts its page cap without proving anything.
	moreHistory bool
	// forged holds user-sent messages whose body copies the bot's text, to
	// prove reconciliation never binds an imposter's message.
	forged []fsHistItem
	// histBase anchors the fake create times; history entries were appended
	// in chronological order, so their slice index fixes each timestamp.
	histBase time.Time
	// Media endpoints for #558: downloadable resources keyed "msgID/key"
	// and the uploads the client performed.
	media       map[string]fsMediaFile
	failMedia   map[string]bool // keys that answer HTTP 500
	uploads     []fsUploadRec
	mediaNoAuth bool // reject resource downloads without a bearer token
	// #999 display-name lookup: official member list per chat id, plus an
	// independent failure switch so tests can prove the tail-only degrade.
	memberNames map[string]map[string]string
	failMembers bool
}

// fsHistItem is one top-level message as served by the fake history API.
type fsHistItem struct {
	MessageID string `json:"message_id"`
	RootID    string `json:"root_id,omitempty"`
	MsgType   string `json:"msg_type"`
	Text      string `json:"text"`
	// Forged marks a user-sent copy of the bot's body text.
	Forged bool `json:"forged,omitempty"`
}

// fsRootReq records one top-level group message (a new topic root).
type fsRootReq struct {
	chat string
	uuid string
	text string
}

// fsMediaFile is one downloadable resource served by the fake.
type fsMediaFile struct {
	name        string
	contentType string
	data        []byte
}

// fsUploadRec is one upload the client performed against the fake.
type fsUploadRec struct {
	kind string // image | file
	name string
	data []byte
}

func newFakeFeishu(secret string) *fakeFeishu {
	return &fakeFeishu{replies: make(chan fsReplyReq, 32), cards: make(chan fsCardReq, 32), roots: make(chan fsRootReq, 32), reacts: make(chan string, 32), secret: secret,
		histBase: time.Now().Add(-89 * time.Minute), media: map[string]fsMediaFile{}, failMedia: map[string]bool{},
		memberNames: map[string]map[string]string{}}
}

// mustJSON marshals or panics test-side; fixtures are compile-time data.
func mustJSONRaw(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func (f *fakeFeishu) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		fail := f.failToken
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			fmt.Fprint(w, `{"code":99991663,"msg":"invalid app_secret, check app_secret field"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"tok-fs-test","expire":3600}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("receive_id_type") == "open_id" {
			var req struct {
				ReceiveID string `json:"receive_id"`
				UUID      string `json:"uuid"`
				MsgType   string `json:"msg_type"`
				Content   string `json:"content"`
			}
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Errorf("open_id envelope: %v", err)
			}
			var obj struct {
				Text     string `json:"text"`
				ImageKey string `json:"image_key"`
				FileKey  string `json:"file_key"`
			}
			_ = json.Unmarshal([]byte(req.Content), &obj)
			f.mu.Lock()
			f.dms = append(f.dms, fsDMReq{receiveID: req.ReceiveID, uuid: req.UUID, kind: req.MsgType,
				text: obj.Text, imageKey: obj.ImageKey, fileKey: obj.FileKey})
			n := len(f.dms)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":"om_dm_%d"}}`, n)
			return
		}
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
			t.Errorf("root envelope: %v", err)
		}
		var obj struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal([]byte(req.Content), &obj)
		f.mu.Lock()
		fail, drop, lost, bare := f.failRoot, f.dropRoot, f.lostRoot, f.bareRoot
		id, idSet := f.rootID, f.rootIDSet
		f.mu.Unlock()
		if lost {
			// The request never reached the provider: nothing is recorded in
			// history and the connection closes without a response.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, _ := hj.Hijack(); conn != nil {
					conn.Close()
				}
			}
			return
		}
		if !idSet {
			id = "om_root"
		}
		// The server received the body: it may have created the topic even
		// when the client never learns of it.
		f.mu.Lock()
		f.history = append(f.history, fsHistItem{MessageID: id, MsgType: "text", Text: obj.Text})
		f.mu.Unlock()
		if !fail && !drop {
			f.roots <- fsRootReq{chat: req.ReceiveID, uuid: req.UUID, text: obj.Text}
		}
		w.Header().Set("Content-Type", "application/json")
		if drop {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("cannot hijack")
			}
			if conn, _, _ := hj.Hijack(); conn != nil {
				conn.Close()
			}
			return
		}
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":99991672,"msg":"internal error from fake feishu"}`)
			return
		}
		if !idSet {
			id = "om_root"
			idSet = true
		}
		if bare {
			// A code-0 success whose data carries no message id at all.
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{}}`)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("container_id_type") != "chat" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Serve the history exactly like Feishu: filter by the requested
		// start_time/end_time window first, then serve at most page_size
		// items per page newest first (ByCreateTimeDesc), with a page_token
		// for the next page so the client must paginate to reach older
		// messages.
		pageSize := 50
		if v := r.URL.Query().Get("page_size"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n < pageSize {
				pageSize = n
			}
		}
		pageToken := r.URL.Query().Get("page_token")
		offset := 0
		if pageToken != "" {
			if n, err := strconv.Atoi(pageToken); err == nil {
				offset = n
			}
		}
		f.mu.Lock()
		chron := append(append([]fsHistItem(nil), f.history...), f.forged...)
		miss := f.missHistory
		f.mu.Unlock()
		if miss {
			chron = nil
		}
		// Apply the time window the way the real API does, before paging.
		var st, et int64
		if v := r.URL.Query().Get("start_time"); v != "" {
			st, _ = strconv.ParseInt(v, 10, 64)
		}
		if v := r.URL.Query().Get("end_time"); v != "" {
			et, _ = strconv.ParseInt(v, 10, 64)
		}
		items := make([]fsHistItem, 0, len(chron))
		for i, h := range chron {
			ct := f.created(i).Unix()
			if (st > 0 && ct < st) || (et > 0 && ct > et) {
				continue
			}
			items = append(items, h)
		}
		// ByCreateTimeDesc: newest entries first, so a message buried under
		// newer traffic only shows up on a later page.
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
		type content struct {
			Text string `json:"text"`
		}
		type body struct {
			Content string `json:"content"`
		}
		type sender struct {
			ID         string `json:"id"`
			SenderType string `json:"sender_type"`
		}
		type item struct {
			MessageID string `json:"message_id"`
			RootID    string `json:"root_id,omitempty"`
			MsgType   string `json:"msg_type"`
			Body      body   `json:"body"`
			Sender    sender `json:"sender"`
		}
		type resp struct {
			Code int `json:"code"`
			Data struct {
				Items     []item `json:"items"`
				HasMore   bool   `json:"has_more"`
				PageToken string `json:"page_token,omitempty"`
			} `json:"data"`
		}
		var out resp
		out.Code = 0
		end := offset + pageSize
		if offset >= len(items) {
			out.Data.Items = []item{}
			if f.moreHistory {
				out.Data.HasMore = true
				out.Data.PageToken = strconv.Itoa(end)
			}
		} else {
			if end > len(items) {
				end = len(items)
			}
			for _, h := range items[offset:end] {
				c, _ := json.Marshal(content{Text: h.Text})
				sn := sender{ID: "cli_x", SenderType: "app"}
				if h.Forged {
					// A group member posted the very same body text: the
					// history entry stays user-sent and must never bind.
					sn = sender{ID: "ou_imposter", SenderType: "user"}
				}
				out.Data.Items = append(out.Data.Items, item{
					MessageID: h.MessageID, RootID: h.RootID, MsgType: h.MsgType,
					Body: body{Content: string(c)}, Sender: sn,
				})
			}
			if end < len(items) || f.moreHistory {
				out.Data.HasMore = true
				out.Data.PageToken = strconv.Itoa(end)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	// The Reactions API: a more specific pattern than the reply prefix,
	// so the mux routes reaction POSTs here.
	mux.HandleFunc("POST /open-apis/im/v1/messages/{id}/reactions", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req struct {
			ReactionType struct {
				EmojiType string `json:"emoji_type"`
			} `json:"reaction_type"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("reaction envelope: %v", err)
		}
		f.mu.Lock()
		fail := f.failReact
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":99991672,"msg":"internal error from fake feishu"}`)
			return
		}
		f.reacts <- id + "\x00" + req.ReactionType.EmojiType
		fmt.Fprint(w, `{"code":0,"data":{"reaction":{"operator_id":"app"}}}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		// The Feishu reply protocol double-encodes message.content: it is a
		// JSON string whose value is itself JSON ({"text":...}).
		var req struct {
			Kind    string `json:"msg_type"`
			Content string `json:"content"`
			UUID    string `json:"uuid"`
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			t.Errorf("reply body: %v", err)
		}
		if uerr := json.Unmarshal(raw, &req); uerr != nil {
			t.Errorf("reply envelope: %v", uerr)
		}
		var obj struct {
			Text string `json:"text"`
		}
		if uerr := json.Unmarshal([]byte(req.Content), &obj); uerr != nil {
			t.Errorf("reply content: %v", uerr)
		}
		// The reply path is /open-apis/im/v1/messages/<root>/reply.
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		f.mu.Lock()
		fail, drop := f.failReply, f.dropReply
		if req.Kind == "interactive" && (f.failCard || f.dropCard) {
			// #783: an independent failure mode for the action-card part, so
			// a test can fail only the card while the text reply succeeds.
			fail, drop = f.failCard, f.dropCard
		}
		emptyID := f.emptyReplyID && req.Kind != "interactive"
		hook := f.onReply
		f.onReply = nil
		if !fail {
			f.replyLanded++
		}
		f.mu.Unlock()
		if !fail && hook != nil {
			hook()
		}
		if !fail {
			f.replies <- fsReplyReq{kind: req.Kind, rootID: parts[4], auth: auth, text: obj.Text}
			if req.Kind == "interactive" {
				f.cards <- fsCardReq{uuid: req.UUID, rootID: parts[4], content: req.Content}
			}
		}
		if drop && !fail {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, _ := hj.Hijack(); conn != nil {
					conn.Close()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":99991672,"msg":"internal error from fake feishu"}`)
			return
		}
		id := "om_reply"
		if f.uniqueReplyIDs {
			f.mu.Lock()
			f.uniqueReplySeq++
			id = fmt.Sprintf("om_reply-%d", f.uniqueReplySeq)
			f.mu.Unlock()
		}
		if emptyID {
			fmt.Fprint(w, `{"code":0,"data":{}}`)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
	})
	mux.HandleFunc("POST /open-apis/im/v1/images", f.handleUpload("image", "image_key", t))
	mux.HandleFunc("POST /open-apis/im/v1/files", f.handleUpload("file", "file_key", t))
	mux.HandleFunc("GET /open-apis/im/v1/chats/{chatID}/members", func(w http.ResponseWriter, r *http.Request) {
		chatID := r.PathValue("chatID")
		f.mu.Lock()
		fail := f.failMembers
		var items []map[string]string
		for id, name := range f.memberNames[chatID] {
			items = append(items, map[string]string{"member_id": id, "name": name})
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"code":99991672,"msg":"permission denied from fake feishu"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"items":`+mustJSONRaw(items)+`,"has_more":false}}`)
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages/{messageID}/resources/{key}", func(w http.ResponseWriter, r *http.Request) {
		if f.mediaNoAuth && r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		msgID, key := r.PathValue("messageID"), r.PathValue("key")
		f.mu.Lock()
		fail := f.failMedia[key]
		mf, ok := f.media[msgID+"/"+key]
		f.mu.Unlock()
		if fail || !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":230001,"msg":"internal error from fake feishu media"}`)
			return
		}
		w.Header().Set("Content-Type", mf.contentType)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", mf.name))
		_, _ = w.Write(mf.data)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeFeishu) setFailReply(v bool) {
	f.mu.Lock()
	f.failReply = v
	f.mu.Unlock()
}

// setEmptyReplyID makes landed text replies answer code 0 without an echoed
// message id, simulating an incomplete provider receipt.
func (f *fakeFeishu) setEmptyReplyID(v bool) {
	f.mu.Lock()
	f.emptyReplyID = v
	f.mu.Unlock()
}

// setOnReply runs fn once at the next accepted reply before the response
// reaches the connector, so tests can change persistent-store health in the
// post-send window.
func (f *fakeFeishu) setOnReply(fn func()) {
	f.mu.Lock()
	f.onReply = fn
	f.mu.Unlock()
}

// setDropReply makes the reply land and then lose the response, the classic
// unknown-outcome write whose effect is real but unconfirmed.
func (f *fakeFeishu) setUniqueReplyIDs(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uniqueReplyIDs = v
}

func (f *fakeFeishu) setDropReply(v bool) {
	f.mu.Lock()
	f.dropReply = v
	f.mu.Unlock()
}

func (f *fakeFeishu) replyLandedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.replyLanded
}

// setFailReact makes every reaction POST answer HTTP 500.
func (f *fakeFeishu) setFailReact(v bool) {
	f.mu.Lock()
	f.failReact = v
	f.mu.Unlock()
}

func (f *fakeFeishu) waitReact(t *testing.T) string {
	t.Helper()
	select {
	case req := <-f.reacts:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Feishu reaction")
		return ""
	}
}

func (f *fakeFeishu) setFailRoot(fail, drop bool) {
	f.mu.Lock()
	f.failRoot, f.dropRoot = fail, drop
	f.mu.Unlock()
}

// setLostRoot makes the top-level send disappear in transit: the client
// sees an unknown outcome and the provider's history records nothing.
func (f *fakeFeishu) setLostRoot(v bool) {
	f.mu.Lock()
	f.lostRoot = v
	f.mu.Unlock()
}

// setBareRoot makes the top-level send succeed with code 0 but no echoed
// message id, while the provider's history records the message normally.
func (f *fakeFeishu) setBareRoot(v bool) {
	f.mu.Lock()
	f.bareRoot = v
	f.mu.Unlock()
}

// created returns the message's creation time: entries in history were
// appended in chronological order, so the slice index fixes the stamp (one
// second apart, anchored inside the widest reconciliation window).
func (f *fakeFeishu) created(i int) time.Time {
	return f.histBase.Add(time.Duration(i) * time.Second)
}

// setRootID overrides the echoed top-level message id; an empty id simulates
// a response that omits it.
func (f *fakeFeishu) setRootID(id string) {
	f.mu.Lock()
	f.rootID, f.rootIDSet = id, true
	f.mu.Unlock()
}

// setMissHistory controls whether the history API reports the original
// messages; set true to simulate a reconciliation with no match.
func (f *fakeFeishu) setMissHistory(v bool) {
	f.mu.Lock()
	f.missHistory = v
	f.mu.Unlock()
}

// setMoreHistory makes the history API claim more pages forever, so a
// bounded scan exhausts its page cap.
func (f *fakeFeishu) setMoreHistory(v bool) {
	f.mu.Lock()
	f.moreHistory = v
	f.mu.Unlock()
}

// addForgedBody inserts a user-sent message whose body copies the bot's
// saved auto-root text, sitting behind filler messages in the chronology.
// Whether the client paginates to it or not, its user sender must keep it
// from ever being bound.
func (f *fakeFeishu) addForgedBody(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < 3; i++ {
		f.history = append(f.history, fsHistItem{MessageID: fmt.Sprintf("om_filler_%d", i), MsgType: "text", Text: fmt.Sprintf("filler %d", i)})
	}
	f.forged = append(f.forged, fsHistItem{MessageID: "om_forged", MsgType: "text", Text: text, Forged: true})
}

func (f *fakeFeishu) waitRoot(t *testing.T) fsRootReq {
	t.Helper()
	select {
	case req := <-f.roots:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Feishu top-level message")
		return fsRootReq{}
	}
}

func (f *fakeFeishu) setFailCard(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failCard = v
}

// setDropCard makes the card land and then lose the response, the classic
// unknown outcome: the provider may have delivered the mention-bearing card.
func (f *fakeFeishu) setDropCard(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropCard = v
}

func (f *fakeFeishu) waitCard(t *testing.T) fsCardReq {
	t.Helper()
	select {
	case req := <-f.cards:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Feishu card")
		return fsCardReq{}
	}
}

func (f *fakeFeishu) waitReply(t *testing.T) fsReplyReq {
	t.Helper()
	select {
	case req := <-f.replies:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Feishu reply")
		return fsReplyReq{}
	}
}

// ---- fixtures ----

type feishuTest struct {
	t      *testing.T
	desk   *mockDesk
	srv    *httptest.Server // intake handler under test
	feishu *fakeFeishu
	eng    *Engine
	hub    *feishuHub
}

func newFeishuTest(t *testing.T, modelJSON string, mutate func(*mockDesk)) *feishuTest {
	t.Helper()
	ft := &feishuTest{t: t, desk: newMockDesk(), feishu: newFakeFeishu("fs-secret-xyz")}
	if mutate != nil {
		mutate(ft.desk)
	}
	cfg := testIntake(t, draftScript(modelJSON))
	cfg.Feishu = FeishuConfig{
		BaseURL:           ft.feishu.server(t).URL,
		AppID:             "cli_x",
		AppSecret:         ft.feishu.secret,
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a", "ou_b", "ou_app", "ou_c", "ou_aaaa1234", "ou_bbbb5678"},
		Approvers:         []string{"ou_app"},
	}
	// Build the engine and hub directly: the webhook under test must share
	// the exact engine instance the tests assert on, and hub.New returns a
	// middleware that must not be type-asserted.
	eng, err := newEngine(ft.desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	ft.eng = eng
	hub := newFeishuHub(eng, cfg.Feishu)
	ft.hub = hub
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	ft.srv = httptest.NewServer(mux)
	t.Cleanup(ft.srv.Close)
	return ft
}

// postEvent sends one webhook body and returns the status code and payload.
func (ft *feishuTest) postEvent(body string) (int, []byte) {
	ft.t.Helper()
	res, err := http.Post(ft.srv.URL+"/feishu/webhook", "application/json", strings.NewReader(body))
	if err != nil {
		ft.t.Fatalf("post webhook: %v", err)
	}
	defer res.Body.Close()
	buf := make([]byte, 8<<10)
	n, _ := res.Body.Read(buf)
	return res.StatusCode, buf[:n]
}

// fsMsgBody builds one im.message.receive_v1 webhook body. senderIDJSON is
// injected verbatim so tests can drop or malform the sender_id object.
func fsMsgBody(evtID, msgID, rootID, chatID, chatType, senderType, senderIDJSON, text string) string {
	content, _ := json.Marshal(map[string]string{"text": text})
	sender := fmt.Sprintf(`{"sender_id":%s,"sender_type":%q}`, senderIDJSON, senderType)
	// message.content is itself a JSON string (double-encoded), matching the
	// real Feishu protocol and the hub's Content string field.
	return fmt.Sprintf(`{"schema":"2.0","header":{"event_id":%q,"event_type":"im.message.receive_v1","token":"vtok-1","tenant_key":"tk"},
"event":{"sender":%s,"message":{"message_id":%q,"root_id":%q,"parent_id":"","chat_id":%q,"chat_type":%q,"message_type":"text","content":%q}}}`,
		evtID, sender, msgID, rootID, chatID, chatType, string(content))
}

const fsOIDA = `{"open_id":"ou_a"}`
const fsOIDB = `{"open_id":"ou_b"}`
const fsOIDC = `{"open_id":"ou_c"}`
const fsOIDApp = `{"open_id":"ou_app"}`

// ---- challenge and token rejection ----

func TestFeishuChallengeAndToken(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	// Correct token echoes the challenge.
	res, raw := ft.postEvent(`{"type":"url_verification","token":"vtok-1","challenge":"ch-9"}`)
	if res != 200 || !strings.Contains(string(raw), `"challenge":"ch-9"`) {
		t.Fatalf("challenge: %d %s", res, raw)
	}
	// Empty or wrong token is rejected.
	res, _ = ft.postEvent(`{"type":"url_verification","token":"","challenge":"ch"}`)
	if res != http.StatusForbidden {
		t.Fatalf("empty token must 403, got %d", res)
	}
	res, _ = ft.postEvent(`{"type":"url_verification","token":"nope","challenge":"ch"}`)
	if res != http.StatusForbidden {
		t.Fatalf("wrong token must 403, got %d", res)
	}
	// Event envelope with a wrong verification token is rejected.
	res, _ = ft.postEvent(strings.Replace(fsMsgBody("e1", "om1", "", "oc1", "p2p", "user", fsOIDA, "你好"), `"token":"vtok-1"`, `"token":"bad"`, 1))
	if res != http.StatusForbidden {
		t.Fatalf("event token must 403, got %d", res)
	}
	cases := map[string]string{
		"missing message":  `{"schema":"2.0","header":{"event_id":"e","event_type":"im.message.receive_v1","token":"vtok-1"},"event":{"sender":{"sender_type":"user"}}}`,
		"missing sender":   `{"schema":"2.0","header":{"event_id":"e","event_type":"im.message.receive_v1","token":"vtok-1"},"event":{"message":{"message_id":"om","chat_id":"oc","chat_type":"p2p"}}}`,
		"nil sender_id":    fsMsgBody("e", "om", "", "oc", "p2p", "user", `null`, "hi"),
		"empty open_id":    fsMsgBody("e", "om", "", "oc", "p2p", "user", `{"open_id":""}`, "hi"),
		"non-user sender":  fsMsgBody("e", "om", "", "oc", "p2p", "app", fsOIDA, "hi"),
		"bad chat_type":    fsMsgBody("e", "om", "", "oc", "cron", "user", fsOIDA, "hi"),
		"empty message_id": fsMsgBody("e", "", "", "oc", "p2p", "user", fsOIDA, "hi"),
	}
	for name, body := range cases {
		res, raw := ft.postEvent(body)
		if res != 200 {
			t.Fatalf("%s: expected 200 ack, got %d %s", name, res, raw)
		}
	}
	// A user outside the whitelist is explicitly rejected.
	if res, _ := ft.postEvent(fsMsgBody("e", "om", "", "oc", "p2p", "user", `{"open_id":"ou_stranger"}`, "hi")); res != http.StatusForbidden {
		t.Fatalf("unauthorized user must 403, got %d", res)
	}
	ft.eng.mu.Lock()
	n := len(ft.eng.st.st.Convs)
	ft.eng.mu.Unlock()
	if n != 0 {
		t.Fatalf("malformed/unauthorized events must not create conversations, got %d", n)
	}
}

func TestFeishuDedupEventAndMessage(t *testing.T) {
	ft := newFeishuTest(t, `目标分支？`, nil)
	body := fsMsgBody("evt-1", "om-1", "", "oc-d", "p2p", "user", fsOIDA, "需求A")
	if res, _ := ft.postEvent(body); res != 200 {
		t.Fatalf("first delivery: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "目标分支") {
		t.Fatalf("first reply: %q", req.text)
	}
	// Same event_id redelivered: deduped, no new processing.
	res, raw := ft.postEvent(body)
	if res != 200 || !strings.Contains(string(raw), `"dedup":true`) {
		t.Fatalf("event redelivery must dedup: %d %s", res, raw)
	}
	// Same message_id under a new event_id: deduped too.
	res, raw = ft.postEvent(strings.Replace(body, `"evt-1"`, `"evt-2"`, 1))
	if res != 200 || !strings.Contains(string(raw), `"dedup":true`) {
		t.Fatalf("message_id redelivery must dedup: %d %s", res, raw)
	}
	// A genuinely different message still goes through.
	if res, _ := ft.postEvent(fsMsgBody("evt-3", "om-2", "", "oc-d", "p2p", "user", fsOIDA, "需求B")); res != 200 {
		t.Fatalf("second message: %d", res)
	}
	ft.feishu.waitReply(t)
}

// ---- full queue: non-200 so the platform can retry, nothing silently lost ----

func TestFeishuQueueFullReturns503(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	// Build a hub with a one-slot queue that nobody drains.
	hub := &feishuHub{
		eng:     ft.eng,
		cfg:     ft.eng.cfg.Feishu,
		cli:     newFSClient(ft.eng.cfg.Feishu),
		queue:   make(chan fsJob, 1),
		secrets: []string{ft.eng.cfg.Feishu.AppSecret, ft.eng.cfg.Feishu.VerificationToken},
		logf:    log.Printf,
	}
	hub.queue <- fsJob{Chat: "oc-full", Root: "om-full", User: "ou_a", Who: fsIdentity("p2p", "oc-full", "om-full", "ou_a"), Kind: "p2p", MsgID: "om-full"}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	res, err := http.Post(srv.URL, "application/json", strings.NewReader(fsMsgBody("evt-q", "om-q", "", "oc-full", "p2p", "user", fsOIDA, "需求")))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("full queue must return 503 for retry, got %d", res.StatusCode)
	}
	// The 503 must not have consumed the event: nothing may be marked seen.
	ft.eng.mu.Lock()
	_, evtSeen := ft.eng.st.st.Events["evt-q"]
	_, midSeen := ft.eng.st.st.Events[fsDedupMid+"om-q"]
	ft.eng.mu.Unlock()
	if evtSeen || midSeen {
		t.Fatal("a 503 on a full queue must leave the event unmarked so the retry can enqueue")
	}
	// Free a slot, start the worker, and redeliver the same event: it must
	// now be accepted (200) and actually processed into a Feishu reply.
	<-hub.queue
	go hub.loop()
	res2, err := http.Post(srv.URL, "application/json", strings.NewReader(fsMsgBody("evt-q", "om-q", "", "oc-full", "p2p", "user", fsOIDA, "需求")))
	if err != nil {
		t.Fatalf("retry post: %v", err)
	}
	defer res2.Body.Close()
	if res2.StatusCode != 200 {
		t.Fatalf("redelivery after freeing a slot must succeed, got %d", res2.StatusCode)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "？") {
		t.Fatalf("redelivered event must actually process and reply, got %q", req.text)
	}
}

// ---- real HTTP draft confirm round trip ----

func TestFeishuDraftConfirmHTTP(t *testing.T) {
	var createCalls int
	ft := newFeishuTest(t, `{"title":"修复登录超时","body":"## Goal\n- 修复"}`, func(d *mockDesk) {
		d.createHook = func() { createCalls++ }
	})
	if res, _ := ft.postEvent(fsMsgBody("evt-c1", "om-c1", "", "oc-c", "p2p", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if req.auth != "Bearer tok-fs-test" {
		t.Fatalf("reply auth %q", req.auth)
	}
	if req.rootID != "om-c1" {
		t.Fatalf("p2p reply must target the message itself, got %q", req.rootID)
	}
	if !strings.Contains(req.text, "修复登录超时") || !strings.Contains(req.text, "可以继续讨论") {
		t.Fatalf("draft reply missing draft or confirm hint: %q", req.text)
	}
	// The model identifies consent. The server supplies the actual draft.
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
	if res, _ := ft.postEvent(fsMsgBody("evt-c2", "om-c2", "", "oc-c", "p2p", "user", fsOIDA, "就按刚才这个做吧")); res != 200 {
		t.Fatalf("confirm message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已创建 Issue") {
		t.Fatalf("confirm reply: %q", req.text)
	}
	if createCalls != 1 || len(ft.desk.created) != 1 || ft.desk.created[0].Title != "修复登录超时" {
		t.Fatalf("create calls %d, created %+v", createCalls, ft.desk.created)
	}
	// After binding (#999), the next message is a private Intake round: it
	// replies in the chat, writes no desk comment and performs no action.
	ft.desk.addItem("demo", protocol.Item{Issue: ft.desk.created[0], Status: "running"})
	ft.eng.cfg.setModel(t, draftScript("已作为讨论记录。"))
	if res, _ := ft.postEvent(fsMsgBody("evt-c3", "om-c3", "", "oc-c", "p2p", "user", fsOIDA, "就按刚才这个做吧")); res != 200 {
		t.Fatalf("bound round message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已作为讨论记录") {
		t.Fatalf("bound round must reply in the chat, got %q", req.text)
	}
	if createCalls != 1 || len(ft.desk.acts) != 0 || len(ft.desk.comments) != 0 {
		t.Fatal(createCalls, ft.desk.acts, ft.desk.comments)
	}
}

// ---- long drafts are delivered completely in segments ----

func TestFeishuLongDraftSegments(t *testing.T) {
	long := strings.Repeat("正文字符", 1200) // 4800 runes, well beyond one segment
	ft := newFeishuTest(t, fmt.Sprintf(`{"title":"长草稿","body":%q}`, long), nil)
	if res, _ := ft.postEvent(fsMsgBody("evt-l1", "om-l1", "", "oc-l", "p2p", "user", fsOIDA, "写一个长需求")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	var joined strings.Builder
	segments := 0
	for {
		req := ft.feishu.waitReply(t)
		if len([]rune(req.text)) > fsMaxReply {
			t.Fatalf("segment exceeds reply budget: %d runes", len([]rune(req.text)))
		}
		// Strip the per-segment header (ends at 正文：\n) and, on the last
		// segment, the trailing confirm hint, so only draft body remains.
		_, body, ok := strings.Cut(req.text, "正文：\n")
		if !ok {
			t.Fatalf("segment missing draft header: %q", req.text)
		}
		if strings.Contains(req.text, "可以继续讨论") {
			var found bool
			body, found = strings.CutSuffix(body, "\n可以继续讨论，确定后直接告诉我是否开工。")
			if !found {
				t.Fatal("final segment must offer natural discussion and confirmation")
			}
		}
		joined.WriteString(body)
		segments++
		if strings.Contains(req.text, "可以继续讨论") {
			break
		}
		if segments > 20 {
			t.Fatal("too many segments")
		}
	}
	if segments < 2 {
		t.Fatalf("long draft must split into >=2 segments, got %d", segments)
	}
	if joined.String() != long {
		t.Fatal("segments minus headers and hints must reassemble the exact full body")
	}
}

// ---- topic and user isolation ----

func TestFeishuTopicAndUserIsolation(t *testing.T) {
	ft := newFeishuTest(t, `{"title":"标题X","body":"正文X"}`, nil)
	// Group chat: same user, two different topics -> two conversations.
	ft.postEvent(fsMsgBody("evt-t1", "om-t1", "", "oc-g", "group", "user", fsOIDA, "@_user_1 话题一需求"))
	ft.feishu.waitReply(t)
	ft.postEvent(fsMsgBody("evt-t2", "om-t2", "om-t1", "oc-g", "group", "user", fsOIDA, "@_user_1: 话题一补充"))
	ft.feishu.waitReply(t)
	ft.postEvent(fsMsgBody("evt-t3", "om-t3", "", "oc-g", "group", "user", fsOIDA, "话题二需求"))
	ft.feishu.waitReply(t)
	// Same topic, different user -> isolated.
	ft.postEvent(fsMsgBody("evt-t4", "om-t4", "om-t1", "oc-g", "group", "user", fsOIDB, "他人发言"))
	ft.feishu.waitReply(t)
	ft.eng.mu.Lock()
	keys := make([]string, 0, len(ft.eng.st.st.Feishu))
	for k := range ft.eng.st.st.Feishu {
		keys = append(keys, k)
	}
	ft.eng.mu.Unlock()
	if len(keys) != 3 {
		t.Fatalf("expected 3 isolated conversations (2 topics x owner + other user), got %v", keys)
	}
	// p2p: messages without root_id continue one conversation; the reply
	// targets the triggering message so the thread stays intact.
	ft.postEvent(fsMsgBody("evt-p1", "om-p1", "", "oc-p", "p2p", "user", fsOIDA, "第一条"))
	ft.feishu.waitReply(t)
	ft.postEvent(fsMsgBody("evt-p2", "om-p2", "", "oc-p", "p2p", "user", fsOIDA, "第二条"))
	req := ft.feishu.waitReply(t)
	if req.rootID != "om-p2" {
		t.Fatalf("p2p reply root %q", req.rootID)
	}
	ft.eng.mu.Lock()
	p2p := len(ft.eng.st.st.Feishu) - 3
	ft.eng.mu.Unlock()
	if p2p != 1 {
		t.Fatalf("p2p must reuse one conversation per chat+user, got %d", p2p)
	}
}

// Chat can never operate an issue: not for a normal user and not for a
// configured approver. The scripted model tries cv_issue_action, but the
// tool is offered in no topic.
func TestFeishuChatCannotOperateEvenForApprover(t *testing.T) {
	ft := newFeishuTest(t, `？`, func(d *mockDesk) {
		d.addItem("demo", protocol.Item{
			Issue:  protocol.Issue{ID: "demo-1", Title: "待批工单"},
			Status: "approval",
			PR:     protocol.PR{Branch: "cv/demo-1", Head: "abc123fullhead", Base: "base1"},
		})
	})
	// A status question is answered by the agent with actual project context.
	ft.eng.cfg.setModel(t, []string{"/bin/sh", "-c", `cat >/dev/null
out=$(curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_issues","arguments":{}}}' "$CLICKVIBE_MCP") || exit 5
case "$out" in *demo-1*abc123fullhead*) echo "demo-1 在等你审核";; *) exit 5;; esac`})
	ft.postEvent(fsMsgBody("evt-a1", "om-a1", "", "oc-a", "p2p", "user", fsOIDA, "有什么待批的吗？"))
	if req := ft.feishu.waitReply(t); !strings.Contains(req.text, "demo-1 在等你审核") {
		t.Fatal(req.text)
	}
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_issue_action", `{"action":"approve","issue":"demo-1"}`, true))
	ft.postEvent(fsMsgBody("evt-a2", "om-a2", "", "oc-a", "p2p", "user", fsOIDA, "我觉得 demo-1 可以合入了"))
	if req := ft.feishu.waitReply(t); strings.Contains(req.text, "已批准") || len(ft.desk.acts) != 0 {
		t.Fatal(req.text, ft.desk.acts)
	}
	ft.postEvent(fsMsgBody("evt-a3", "om-a3", "", "oc-a", "p2p", "user", fsOIDApp, "把 demo-1 当前的改动合进去吧"))
	if req := ft.feishu.waitReply(t); strings.Contains(req.text, "已批准") || len(ft.desk.acts) != 0 {
		t.Fatal("approver chat must not approve", req.text, ft.desk.acts)
	}
}

// ---- reply failure is reported redacted ----

func TestFeishuReplyFailureRedacted(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	ft.feishu.setFailReply(true)
	cli := newFSClient(ft.eng.cfg.Feishu)
	err := cli.reply(context.Background(), "om-x", "key-x", "你好")
	if err == nil {
		t.Fatal("expected a reply failure")
	}
	msg := errMessage(err, []string{ft.feishu.secret})
	if strings.Contains(msg, ft.feishu.secret) || strings.Contains(msg, "tok-fs-test") {
		t.Fatalf("failure message leaks secrets: %q", msg)
	}
	if strings.Contains(msg, "\n") || len([]rune(msg)) > maxCauseRunes {
		t.Fatalf("failure message must stay single-line and bounded: %q", msg)
	}
	// Token-endpoint failure is equally redacted.
	ft.feishu.mu.Lock()
	ft.feishu.failToken = true
	ft.feishu.mu.Unlock()
	// A fresh client avoids the cached tenant_access_token: the token
	// endpoint must actually be hit for this failure path.
	cli = newFSClient(ft.eng.cfg.Feishu)
	err = cli.reply(context.Background(), "om-x", "key-y", "你好")
	if err == nil || strings.Contains(errMessage(err, []string{ft.feishu.secret}), ft.feishu.secret) {
		t.Fatalf("token failure must not leak the secret: %v", err)
	}
}

// ---- reuse blocks controlling someone else's issue ----

func TestFeishuReuseBlocksControl(t *testing.T) {
	ft := newFeishuTest(t, `{"title":"修复登录超时","body":"## Goal","duplicates":["d1"]}`, func(d *mockDesk) {
		d.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "d1", Title: "登录超时修复记录"}})
	})
	if res, _ := ft.postEvent(fsMsgBody("evt-r1", "om-r1", "", "oc-r", "p2p", "user", fsOIDA, "登录超时需要修复")); res != 200 {
		t.Fatalf("draft message: %d", res)
	}
	req := ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "d1") || !strings.Contains(req.text, "沿用已有工单") {
		t.Fatalf("draft must flag the similar issue: %q", req.text)
	}
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", `{"reuse":"d1"}`, true))
	if res, _ := ft.postEvent(fsMsgBody("evt-r2", "om-r2", "", "oc-r", "p2p", "user", fsOIDA, "那就用已有的那一张吧")); res != 200 {
		t.Fatalf("reuse message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if !strings.Contains(req.text, "已沿用") || strings.Contains(req.text, "已创建") {
		t.Fatalf("reuse must say 沿用, never 创建: %q", req.text)
	}
	if len(ft.desk.created) != 0 {
		t.Fatalf("reuse must not create, got %+v", ft.desk.created)
	}
	who := fsIdentity("p2p", "oc-r", "om-r1", "ou_a")
	conv, ok := ft.eng.ConversationByFeishu("oc-r", who)
	if !ok || !conv.Reused || conv.IssueID != "d1" {
		t.Fatalf("reused conversation state: ok=%v reused=%v issue=%q", ok, conv.Reused, conv.IssueID)
	}
	// A reused issue is still bound (#999): the next message is a private
	// Intake round — no chat message can act on someone else's issue.
	ft.eng.cfg.setModel(t, draftScript("已作为讨论记录。"))
	if res, _ := ft.postEvent(fsMsgBody("evt-r3", "om-r3", "", "oc-r", "p2p", "user", fsOIDA, "取消")); res != 200 {
		t.Fatalf("reused round message: %d", res)
	}
	req = ft.feishu.waitReply(t)
	if strings.Contains(req.text, "已取消") || len(ft.desk.acts) != 0 {
		t.Fatalf("control on a reused issue must be blocked: %q %+v", req.text, ft.desk.acts)
	}
	if len(ft.desk.comments) != 0 {
		t.Fatalf("a reused issue's rounds must stay private: %+v", ft.desk.comments)
	}
}

func TestFeishuP2PStaysInDevelopmentAfterBind(t *testing.T) {
	ft := newFeishuTest(t, testDraftJSON, nil)
	send := func(id, text string) string {
		t.Helper()
		if status, _ := ft.postEvent(fsMsgBody("ev"+id, id, "", "oc-n", "p2p", "user", fsOIDA, text)); status != 200 {
			t.Fatal(status)
		}
		return ft.feishu.waitReply(t).text
	}
	if got := send("n1", "先看看方案"); !strings.Contains(got, "草稿 v1") {
		t.Fatal(got)
	}
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
	if got := send("n2", "可以开工了"); !strings.Contains(got, "已创建 Issue") {
		t.Fatal(got)
	}
	// The topic is now bound (#999): every further message is a private
	// Intake round that answers in the chat and never touches the desk.
	ft.desk.addItem("demo", protocol.Item{Issue: ft.desk.created[0], Status: "running"})
	ft.eng.cfg.setModel(t, draftScript("已作为讨论记录。"))
	for n, text := range []string{"确认 v1", "再想想有没有别的办法", "确认新建 v1"} {
		id := fmt.Sprint("n", n+3)
		if status, _ := ft.postEvent(fsMsgBody("ev"+id, id, "", "oc-n", "p2p", "user", fsOIDA, text)); status != 200 {
			t.Fatal(status)
		}
		got := ft.feishu.waitReply(t).text
		if !strings.Contains(got, "已作为讨论记录") {
			t.Fatalf("bound round must answer in the chat: %q", got)
		}
	}
	c, ok := ft.eng.ConversationByFeishu("oc-n", fsIdentity("p2p", "oc-n", "n1", "ou_a"))
	// The pre-binding private messages and the bound rounds all stay local
	// to the sender's own conversation; the desk is never touched.
	if !ok || len(c.Messages) != 10 || len(c.Drafts) != 1 || c.IssueID != "demo-1" || len(ft.desk.created) != 1 || len(ft.desk.acts) != 0 || len(ft.desk.comments) != 0 {
		t.Fatal(c, ft.desk.created, ft.desk.acts, ft.desk.comments)
	}
}

func TestFsDraftSegmentsUnit(t *testing.T) {
	d := &DraftView{Version: 2, Title: "T", Body: strings.Repeat("字", fsMaxReply*2)}
	segs := fsDraftSegments(d, fsMaxReply-fsSegBudget)
	if len(segs) != 3 {
		t.Fatalf("expected 3 segments for %d runes, got %d", len([]rune(d.Body)), len(segs))
	}
	for i, s := range segs {
		if len([]rune(s)) > fsMaxReply {
			t.Fatalf("segment %d exceeds budget: %d", i, len([]rune(s)))
		}
		if !strings.Contains(s, "v2") {
			t.Fatalf("segment %d lost the version marker: %q", i, s)
		}
	}
	if !strings.Contains(segs[len(segs)-1], "可以继续讨论") {
		t.Fatalf("last segment must carry the confirm hint: %q", segs[len(segs)-1])
	}
}

// addMedia registers one downloadable resource for message msgID under key.
func (f *fakeFeishu) addMedia(msgID, key, name, contentType string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.media[msgID+"/"+key] = fsMediaFile{name: name, contentType: contentType, data: data}
}

// failMediaKey makes the resource download for key answer HTTP 500.
func (f *fakeFeishu) setFailMedia(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failMedia[key] = true
}

// handleUpload answers one im/v1/images or im/v1/files upload.
func (f *fakeFeishu) handleUpload(kind, keyField string, t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		field := "image"
		if kind == "file" {
			field = "file"
		}
		file, header, err := r.FormFile(field)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, fsMediaMaxBytes+1))
		if err != nil || len(data) > fsMediaMaxBytes {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.mu.Lock()
		key := fmt.Sprintf("upk_%d", len(f.uploads)+1)
		f.uploads = append(f.uploads, fsUploadRec{kind: kind, name: header.Filename, data: data})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{%q:%q}}`, keyField, key)
	}
}

// uploadedCount reports how many uploads named name the client performed.
func (f *fakeFeishu) uploadedCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, u := range f.uploads {
		if u.name == name {
			n++
		}
	}
	return n
}

// dmSnapshot returns a copy of all private open_id direct messages.
func (f *fakeFeishu) dmSnapshot() []fsDMReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fsDMReq(nil), f.dms...)
}

// uploadsSnapshot returns a copy of all media uploads.
func (f *fakeFeishu) uploadsSnapshot() []fsUploadRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fsUploadRec(nil), f.uploads...)
}
