package connector

// The real transport path of the #783 approval notice: a scripted HTTP
// server stands in for Feishu and the hub posts through fsClient itself, so
// every receipt class below is driven by an actual provider answer — an
// explicit refusal (HTTP 4xx or a non-zero Feishu code, a provable non-send
// the replay retries), a 5xx (the send may have landed, fail-safe unknown),
// or a success. Persistence-failure and lost-receipt dedup are covered on
// the same real path.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// approvalTransport is the scripted Feishu endpoint. textF and cardF return
// the HTTP status and body for the n-th POST of that kind; nil, nil means a
// success with a fresh message id. Counters record every POST the client
// actually issued, so a test proves resends and suppressions exactly.
type approvalTransport struct {
	mu    sync.Mutex
	textN int
	cardN int
	textF func(n int) (int, string)
	cardF func(n int) (int, string)
	srv   *httptest.Server
}

func (s *approvalTransport) answer(kind string, n int) (int, string) {
	f := s.cardF
	if kind == "text" {
		f = s.textF
	}
	if f == nil {
		return 0, ""
	}
	return f(n)
}

func (s *approvalTransport) count(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if kind == "text" {
		return s.textN
	}
	return s.cardN
}

func newApprovalTransport(t *testing.T) *approvalTransport {
	t.Helper()
	s := &approvalTransport{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+fsTokenPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"tenant_access_token":"tok-transport","expire":7200}`)
	})
	imPost := func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MsgType string `json:"msg_type"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("unreadable message body: %v", err)
		}
		s.mu.Lock()
		kind := "text"
		if req.MsgType != "text" {
			kind = "card"
		}
		if kind == "text" {
			s.textN++
		} else {
			s.cardN++
		}
		nPost := 0
		if kind == "text" {
			nPost = s.textN
		} else {
			nPost = s.cardN
		}
		status, body := s.answer(kind, nPost)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status == 0 {
			id := fmt.Sprintf("om_tx_%d", nPost)
			if kind == "card" {
				id = fmt.Sprintf("om_tc_%d", nPost)
			}
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
			return
		}
		w.WriteHeader(status)
		if body != "" {
			fmt.Fprint(w, body)
		}
	}
	// The reply endpoint rides the message-id subtree; the anchor POST (the
	// real anchor has no trailing slash, receive_id_type=chat_id) must hit
	// the same scripted endpoint so anchoring and replies follow one
	// transport. The anchor is a plain text send: it consumes no scripted
	// reply/text scenario slot (textF stays reserved for the notice parts
	// the receipt tracks).
	mux.HandleFunc("POST /open-apis/im/v1/messages/", imPost)
	mux.HandleFunc("POST /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("receive_id_type") != "chat_id" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_anchor"}}`)
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func transportSetup(t *testing.T, dir string, s *approvalTransport) (*approvalDesk, *Engine, *feishuHub) {
	t.Helper()
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		AppID: "test", AppSecret: "transport-secret", VerificationToken: "token",
		BaseURL: s.srv.URL, AllowedUsers: []string{"uid"}, Project: "demo",
		Approvers: []string{"ou_" + approverTail}}}
	d := &approvalDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original")
	c.IssueID = "7"
	hub := newFeishuHub(e, cfg.Feishu)
	if d.approval == nil {
		t.Fatal("the receipt-bearing approval-notice subscription is not wired")
	}
	return d, e, hub
}

// A reply refused with HTTP 400 is a provable non-send: the receipt names
// it not_sent, no card attempt follows, and the replayed notice re-delivers
// the missing reply — and only it — before settling confirmed.
func TestApprovalTransportReply4xxNotSentThenRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newApprovalTransport(t)
	s.mu.Lock()
	s.textF = func(n int) (int, string) {
		if n == 1 {
			return http.StatusBadRequest, ""
		}
		return 0, ""
	}
	s.mu.Unlock()
	d, _, hub := transportSetup(t, dir, s)
	it, cm := approvalItem(), approvalNotice("approval:tr1")

	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptNotSent {
		t.Fatalf("a refused reply must report not_sent: %+v", rc)
	}
	if got := s.count("text"); got != 1 {
		t.Fatalf("one reply attempt expected, got %d", got)
	}
	if got := s.count("card"); got != 0 {
		t.Fatalf("a failed reply aborts before the card, got %d card POSTs", got)
	}

	// The replay delivers exactly the missing part and settles.
	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("recovery replay must confirm: %+v", rc)
	}
	if got := s.count("text"); got != 2 {
		t.Fatalf("exactly the missing reply resent, got %d text POSTs", got)
	}
	if got := s.count("card"); got != 1 {
		t.Fatalf("the card belongs to the recovery round, got %d card POSTs", got)
	}

	// A settled notice replays nothing, in this process or after a restart.
	for _, dh := range []func(protocol.Item, protocol.Comment) protocol.NoticeReceipt{
		d.approval,
		func(it protocol.Item, c protocol.Comment) protocol.NoticeReceipt {
			_, _, hub2 := transportSetup(t, dir, s)
			return hub2.notifyApproval(it, c)
		},
	} {
		if rc := dh(it, cm); rc.Status != protocol.ReceiptConfirmed {
			t.Fatalf("settled replay must stay confirmed: %+v", rc)
		}
	}
	if got := s.count("text"); got != 2 || s.count("card") != 1 {
		t.Fatalf("settled notice must resend nothing: text=%d card=%d", s.count("text"), s.count("card"))
	}
}

// A reply confirmed with the card explicitly refused (HTTP 200, non-zero
// Feishu code) is a partial success: the receipt reports not_sent, the
// replay sends only the missing card with its approver @, and after a
// restart over the same state nothing is ever duplicated.
func TestApprovalTransportCardRefusalReplaysCardOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newApprovalTransport(t)
	s.mu.Lock()
	s.cardF = func(n int) (int, string) {
		if n == 1 {
			return http.StatusOK, `{"code":99991663,"msg":"refused"}`
		}
		return 0, ""
	}
	s.mu.Unlock()
	_, _, hub := transportSetup(t, dir, s)
	it, cm := approvalItem(), approvalNotice("approval:tr2")

	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptNotSent {
		t.Fatalf("an explicitly refused card must report not_sent: %+v", rc)
	}
	if s.count("text") != 1 || s.count("card") != 1 {
		t.Fatalf("partial success: text=%d card=%d", s.count("text"), s.count("card"))
	}

	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("card-only replay must confirm: %+v", rc)
	}
	if s.count("text") != 1 {
		t.Fatalf("the confirmed reply must never be duplicated: text=%d", s.count("text"))
	}
	if s.count("card") != 2 {
		t.Fatalf("exactly the missing card resent: card=%d", s.count("card"))
	}

	// Restart over the same persisted state: settled, nothing resent.
	_, _, hub2 := transportSetup(t, dir, s)
	if rc := hub2.notifyApproval(approvalItem(), cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("restart replay must confirm: %+v", rc)
	}
	if s.count("text") != 1 || s.count("card") != 2 {
		t.Fatalf("restart must resend nothing: text=%d card=%d", s.count("text"), s.count("card"))
	}
}

// A 5xx card answer may hide a delivered card: the receipt stays unknown,
// no replay resends or re-@s, in this process or across a restart.
func TestApprovalTransportCard5xxStaysUnknown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newApprovalTransport(t)
	s.mu.Lock()
	s.cardF = func(int) (int, string) { return http.StatusInternalServerError, "boom" }
	s.mu.Unlock()
	_, _, hub := transportSetup(t, dir, s)
	it, cm := approvalItem(), approvalNotice("approval:tr3")

	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("a 5xx card answer must stay unknown: %+v", rc)
	}
	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("replay with an unknown card claim stays unknown: %+v", rc)
	}
	_, _, hub2 := transportSetup(t, dir, s)
	if rc := hub2.notifyApproval(approvalItem(), cm); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("restart replay stays unknown: %+v", rc)
	}
	if s.count("text") != 1 || s.count("card") != 1 {
		t.Fatalf("an unknown part is never resent: text=%d card=%d", s.count("text"), s.count("card"))
	}
}

// When one part's outcome is unknown and another part is provably not sent,
// the replay re-delivers exactly the not_sent part and leaves the unknown
// claim — and the attention round it may have consumed — untouched. The
// unknown card claim is left by the first round below; the missing reply is
// reached by releasing its confirmed claim, which is exactly the state a
// definite reply refusal in an intermediate replay window produces.
func TestApprovalTransportUnknownAndNotSentMixed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newApprovalTransport(t)
	_, e, hub := transportSetup(t, dir, s)
	it, cm := approvalItem(), approvalNotice("approval:tr4")

	// Round 1: reply confirmed, card 5xx → unknown claim, receipt unknown.
	s.mu.Lock()
	s.cardF = func(int) (int, string) { return http.StatusInternalServerError, "" }
	s.mu.Unlock()
	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("round 1 must stay unknown: %+v", rc)
	}

	// Release the reply claim: a definite reply refusal elsewhere in a
	// replay window provably did not send, and only that part's claim is
	// released, so the reply is now the missing part.
	// The reply rides the dedicated auto topic (#1142): its outbound claim
	// keys on the anchored topic root, which the transport fake fixes at
	// om_anchor.
	key := fmt.Sprintf("%s/%s/%s/%d", cm.Role, "om_anchor", cm.RequestID, 0)
	e.mu.Lock()
	delete(e.st.st.Events, fsDedupOut+key)
	err := e.st.save()
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	// Round 2: the missing reply is resent; the unknown card claim keeps
	// its suppression and the receipt stays unknown (no re-@).
	s.mu.Lock()
	s.cardF = nil
	s.mu.Unlock()
	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptUnknown {
		t.Fatalf("mixed replay must keep the unknown class: %+v", rc)
	}
	if got := s.count("text"); got != 2 {
		t.Fatalf("the not_sent reply part must be re-delivered: text=%d", got)
	}
	if got := s.count("card"); got != 1 {
		t.Fatalf("the unknown card part must never be resent: card=%d", got)
	}
}

// A claim that cannot be written to disk cancels the send before any POST:
// the part is provably not sent, the receipt says so, and once persistence
// recovers the replayed notice delivers the full notice.
func TestApprovalTransportClaimPersistFailureCancelsSend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newApprovalTransport(t)
	_, e, hub := transportSetup(t, dir, s)
	it, cm := approvalItem(), approvalNotice("approval:tr5")

	broken := e.st.path
	e.st.path = dir + "/missing/connector-state.json"
	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptNotSent {
		t.Fatalf("a cancelled claim must report not_sent: %+v", rc)
	}
	if s.count("text") != 0 || s.count("card") != 0 {
		t.Fatalf("nothing may be sent while the claim cannot persist: text=%d card=%d",
			s.count("text"), s.count("card"))
	}

	e.st.path = broken
	if rc := hub.notifyApproval(it, cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("recovered replay must confirm: %+v", rc)
	}
	if s.count("text") != 1 || s.count("card") != 1 {
		t.Fatalf("recovered delivery: text=%d card=%d", s.count("text"), s.count("card"))
	}
}

// The hub confirmed the full delivery but the receipt never reached the
// Server (lost after send): the replay over the persisted claims sends
// nothing again and reports confirmed, so the Server settles exactly once.
func TestApprovalTransportLostReceiptAfterSend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newApprovalTransport(t)
	_, _, hub := transportSetup(t, dir, s)
	cm := approvalNotice("approval:tr6")

	if rc := hub.notifyApproval(approvalItem(), cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("first delivery must confirm: %+v", rc)
	}
	// The Server never saw that receipt and replays after a restart.
	_, _, hub2 := transportSetup(t, dir, s)
	if rc := hub2.notifyApproval(approvalItem(), cm); rc.Status != protocol.ReceiptConfirmed {
		t.Fatalf("lost-receipt replay must confirm: %+v", rc)
	}
	if s.count("text") != 1 || s.count("card") != 1 {
		t.Fatalf("a sent notice is never sent again: text=%d card=%d", s.count("text"), s.count("card"))
	}
}
