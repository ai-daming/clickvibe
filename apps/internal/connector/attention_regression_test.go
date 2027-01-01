package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Valid Feishu open_id fixtures (ou_ + 32 alphanumeric).
const (
	attnTestProp = "ou_9af8d2b7c3e54f01a2d4e6b8c0a9d7f3"
	attnTestApp  = "ou_1b2c3d4e5f60718293a4b5c6d7e8f9a0"
	attnTestApp2 = "ou_a1b2c3d4e5f60718293a4b5c6d7e8f9e"
)

type attnCardReq struct {
	root    string
	uuid    string
	cardRaw string
}

type attnFake struct {
	mu            sync.Mutex
	tokenFails    int // remaining definite token-endpoint rejections
	postFail      bool
	postFailAfter int // 1-based: fail text replies from this count on (0 never)
	postCount     int
	gates         map[string]chan struct{} // per-uuid (or "token") send gates
	entered       chan string              // provider-bound requests that reached their send
	cards         chan attnCardReq
	replies       chan string
	patches       chan string
	server        *httptest.Server
}

// holdGate blocks the caller until its uuid's gate closes when one is
// configured. It reports the request as entered first, so a test can
// observe the request sitting inside its send window deterministically.
func (f *attnFake) holdGate(uuid string) {
	f.mu.Lock()
	g := f.gates[uuid]
	f.mu.Unlock()
	if g == nil {
		return
	}
	select {
	case f.entered <- "post:" + uuid:
	default:
	}
	<-g
}

func newAttnFake(t *testing.T) *attnFake {
	t.Helper()
	f := &attnFake{
		entered: make(chan string, 64),
		cards:   make(chan attnCardReq, 128),
		replies: make(chan string, 512),
		patches: make(chan string, 128),
		gates:   map[string]chan struct{}{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+fsTokenPath, func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		waitGate := f.gates["token"]
		f.mu.Unlock()
		if waitGate != nil {
			select {
			case f.entered <- "token":
			default:
			}
			<-waitGate
		}
		f.mu.Lock()
		fail := f.tokenFails > 0
		if fail {
			f.tokenFails--
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":1,"msg":"token rejected secret-card"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"tok-attn","expire":3600}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MsgType string `json:"msg_type"`
			Content string `json:"content"`
			UUID    string `json:"uuid"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		root := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[4]
		f.mu.Lock()
		f.postCount++
		count := f.postCount
		failTok := f.postFail
		start := f.postFailAfter
		f.mu.Unlock()
		f.mu.Lock()
		gated := req.UUID != "" && f.gates[req.UUID] != nil
		f.mu.Unlock()
		f.holdGate(req.UUID)
		if gated {
			// A request released from the gate re-reads the failure switch, so
			// a test can fail it while it sits in its send window.
			f.mu.Lock()
			failTok = f.postFail
			f.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		if failTok || (start > 0 && count >= start) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"code":1,"msg":"post failed tok-attn secret-card"}`)
			return
		}
		id := fmt.Sprintf("om_attn_%d", count)
		if req.MsgType == "interactive" {
			f.cards <- attnCardReq{root: root, uuid: req.UUID, cardRaw: req.Content}
		} else {
			var obj struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal([]byte(req.Content), &obj)
			f.replies <- strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(obj.Text)
		}
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
	})
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.patches <- string(raw)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0}`)
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func newAttnHub(t *testing.T, f *attnFake, dir string, approvers []string) (*feishuHub, *mockDesk) {
	t.Helper()
	desk := newMockDesk()
	desk.projects = []string{"demo"}
	cfg := Config{DataDir: dir}
	cfg.Feishu = FeishuConfig{
		BaseURL: f.server.URL, AppID: "cli_attn", AppSecret: "attn-card-secret",
		VerificationToken: "vtok-attn", Project: "demo",
		AllowedUsers: []string{attnTestProp, attnTestApp, attnTestApp2},
		Approvers:    approvers,
	}
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return newFeishuHub(eng, cfg.Feishu), desk
}

func attnWaitCard(t *testing.T, f *attnFake) string {
	t.Helper()
	select {
	case c := <-f.cards:
		return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(c.cardRaw)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for card")
		return ""
	}
}

func attnWaitReply(t *testing.T, f *attnFake) string {
	t.Helper()
	select {
	case s := <-f.replies:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reply")
		return ""
	}
}

func attnNoCard(t *testing.T, f *attnFake) {
	t.Helper()
	time.Sleep(80 * time.Millisecond)
	select {
	case c := <-f.cards:
		t.Fatalf("unexpected card: %s", c.cardRaw)
	default:
	}
}

func attnNoReply(t *testing.T, f *attnFake) {
	t.Helper()
	time.Sleep(80 * time.Millisecond)
	select {
	case s := <-f.replies:
		t.Fatalf("unexpected reply: %s", s)
	default:
	}
}

func attnState(t *testing.T, h *feishuHub, root, issue string) string {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == root && c.IssueID == issue {
			return c.Attention
		}
	}
	return ""
}

// attnAutoBind marks the bound conversation auto (#1142): notices and
// progress then target its bound root directly, without opening an anchor.
func attnAutoBind(t *testing.T, h *feishuHub, root string) {
	t.Helper()
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == root {
			c.Auto = true
		}
	}
	if err := h.eng.st.save(); err != nil {
		t.Fatalf("persist auto binding: %v", err)
	}
	h.eng.mu.Unlock()
}

func attnItem(issue, status, head string) protocol.Item {
	return protocol.Item{Issue: protocol.Issue{ID: issue}, Status: status, PR: protocol.PR{Head: head}}
}

func attnSetDeskItem(t *testing.T, desk *mockDesk, it protocol.Item) {
	t.Helper()
	desk.mu.Lock()
	defer desk.mu.Unlock()
	for i := range desk.items["demo"] {
		if desk.items["demo"][i].Issue.ID == it.Issue.ID {
			desk.items["demo"][i] = it
			return
		}
	}
	it.Project = "demo"
	desk.items["demo"] = append(desk.items["demo"], it)
}

// Target selection: proposer for holds, approver fallback on auto-topic,
// approvers directly for approval, invalid ids dropped, duplicates removed.
func TestAttentionTargetsAndSilenceRegression(t *testing.T) {
	f := newAttnFake(t)
	h, desk := newAttnHub(t, f, t.TempDir(), []string{"auto", attnTestApp, attnTestApp, attnTestApp2, "ou_bad"})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	// proposer for needs_input / paused
	for _, status := range []string{"needs_input", "paused"} {
		it := attnItem("d1", status, "")
		it.Project = "demo"
		desk.addItem("demo", it)
		if _, err := h.sendActions(context.Background(), "om_root", "k-"+status, it); err != nil {
			t.Fatal(err)
		}
		raw := attnWaitCard(t, f)
		if !strings.Contains(raw, "<at id="+attnTestProp+"></at>") || strings.Contains(raw, attnTestApp) {
			t.Fatalf("%s card mentions: %s", status, raw)
		}
	}
	// approval directly mentions distinct valid approvers only
	appr := attnItem("d1", "approval", "head1")
	appr.Project = "demo"
	if _, err := h.sendActions(context.Background(), "om_root", "k-appr", appr, time.Now()); err != nil {
		t.Fatal(err)
	}
	raw := attnWaitCard(t, f)
	if strings.Count(raw, "<at id="+attnTestApp+"></at>") != 1 || strings.Count(raw, "<at id="+attnTestApp2+"></at>") != 1 ||
		strings.Contains(raw, attnTestProp) || strings.Contains(raw, "auto") || strings.Contains(raw, "ou_bad") {
		t.Fatalf("approval card mentions: %s", raw)
	}
	// auto topic falls back to approvers for a hold
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root" {
			c.Auto = true
		}
	}
	h.eng.st.save()
	h.eng.mu.Unlock()
	hold := attnItem("d1", "needs_input", "")
	hold.Project = "demo"
	if _, err := h.sendActions(context.Background(), "om_root", "k-auto", hold, time.Now().Add(1*time.Minute)); err != nil {
		t.Fatal(err)
	}
	raw = attnWaitCard(t, f)
	if !strings.Contains(raw, "<at id="+attnTestApp+"></at>") || strings.Contains(raw, attnTestProp) {
		t.Fatalf("auto-topic card mentions: %s", raw)
	}
	// non-intervention statuses and silent progress card never mention
	for _, status := range []string{"running", "blocked", "closed", "succeeded"} {
		it := attnItem("d2", status, "")
		it.Project = "demo"
		bindConv(t, h, "oc_g", "om_root2", attnTestProp, "d2", false)
		// #1142: progress targets the dedicated auto topic; pre-bind it so
		// the tick PATCHes/posts on om_root2 without opening an anchor.
		h.eng.mu.Lock()
		for _, c := range h.eng.st.st.Convs {
			if c.Root == "om_root2" {
				c.Auto = true
			}
		}
		h.eng.mu.Unlock()
		if _, err := h.sendActions(context.Background(), "om_root2", "k-"+status, it); err != nil {
			t.Fatal(err)
		}
		attnNoCard(t, f)
	}
	h.onProgress("demo", "d2", protocol.ProgressSummary{Stage: "等待人工拍板", NeedsAction: true}, true)
	select {
	case c := <-f.cards:
		if strings.Contains(c.cardRaw, "<at") {
			t.Fatalf("progress card must stay silent: %s", c.cardRaw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected progress card")
	}
}

// Repeats, restart and >64 historical events never re-enable a reminder,
// including unstamped Lead questions; producer ordering rejects unseen stale
// callbacks while a repeated label with a newer stamp is a new round.
func TestAttentionDurableIdentityNoEvictionRegression(t *testing.T) {
	f := newAttnFake(t)
	dir := t.TempDir()
	h, desk := newAttnHub(t, f, dir, []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	// #1142: notices target the dedicated auto topic; on it, hold and ask
	// mentions fall back to the approvers (no proposer on an auto topic).
	autoBind := func(h *feishuHub) {
		h.eng.mu.Lock()
		for _, c := range h.eng.st.st.Convs {
			if c.Root == "om_root" {
				c.Auto = true
			}
		}
		h.eng.mu.Unlock()
	}
	autoBind(h)
	base := time.Now()
	it := attnItem("d1", "needs_input", "")
	it.Project = "demo"
	desk.addItem("demo", it)
	notice := func(status, key string, at time.Time) {
		cur := attnItem("d1", status, "")
		cur.Project = "demo"
		attnSetDeskItem(t, desk, cur)
		h.notifyIssue(cur, protocol.Comment{Role: "server", Text: "状态：" + status, RequestID: key, At: at})
	}
	notice("needs_input", "evtF", base)
	attnWaitReply(t, f)
	if raw := attnWaitCard(t, f); !strings.Contains(raw, "<at id="+attnTestApp+"></at>") {
		t.Fatalf("first hold missing mention: %s", raw)
	}
	// An unseen stale callback cannot mention or retire.
	notice("needs_input", "evt-stale", base.Add(-time.Minute))
	attnWaitReply(t, f)
	if raw := attnWaitCard(t, f); strings.Contains(raw, "<at") {
		t.Fatalf("stale callback mentioned: %s", raw)
	}
	notice("running", "evt-stale-run", base.Add(-2*time.Minute))
	attnWaitReply(t, f)
	if s := attnState(t, h, "om_root", "d1"); s != "needs_input:evtF" {
		t.Fatalf("stale resolution retired marker: %q", s)
	}
	// Fresh resolution retires, then >64 rounds fill the ledger.
	notice("running", "evt-run", base.Add(time.Second))
	attnWaitReply(t, f)
	for i := 0; i < 70; i++ {
		ts := base.Add(time.Duration(i+2) * time.Second)
		notice("needs_input", fmt.Sprintf("evtF%d", i), ts)
		attnWaitReply(t, f)
		attnWaitCard(t, f)
		notice("running", fmt.Sprintf("evtR%d", i), ts.Add(500*time.Millisecond))
		attnWaitReply(t, f)
	}
	// Replay an ancient stamped key, and the last resolution key, after restart.
	h2, _ := newAttnHub(t, f, dir, []string{attnTestApp})
	noticeOld := func(h *feishuHub, status, key string, at time.Time) {
		cur := attnItem("d1", status, "")
		cur.Project = "demo"
		attnSetDeskItem(t, desk, cur)
		h.notifyIssue(cur, protocol.Comment{Role: "server", Text: "状态：" + status, RequestID: key, At: at})
	}
	noticeOld(h2, "needs_input", "evtF", base)
	attnWaitReply(t, f)
	if raw := attnWaitCard(t, f); strings.Contains(raw, "<at") {
		t.Fatalf("evicted stamped replay mentioned after restart: %s", raw)
	}
	// Repeated lease label with newer stamp is a new round.
	lastTS := base.Add(72 * time.Second)
	noticeOld(h2, "needs_input", "evtF70", lastTS)
	attnWaitReply(t, f)
	if raw := attnWaitCard(t, f); !strings.Contains(raw, "<at id="+attnTestApp+"></at>") {
		t.Fatalf("same label with newer stamp must remind: %s", raw)
	}
	// Flash >64 more Lead questions and replay q0 after restart: unstamped
	// identities must never be evicted.
	q0 := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q0"}
	h3, desk3 := newAttnHub(t, f, dir, []string{attnTestApp})
	autoBind(h3)
	attnSetDeskItem(t, desk3, q0)
	h3.notifyIssue(q0, protocol.Comment{Role: "lead", Text: "question zero?", RequestID: "q0"})
	if s := attnWaitReply(t, f); !strings.Contains(s, `<at user_id="`+attnTestApp+`"></at>`) {
		t.Fatalf("q0 must mention: %q", s)
	}
	for i := 1; i <= 70; i++ {
		q := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: fmt.Sprintf("q%d", i)}
		attnSetDeskItem(t, desk3, q)
		h3.notifyIssue(q, protocol.Comment{Role: "lead", Text: "question", RequestID: fmt.Sprintf("q%d", i)})
		attnWaitReply(t, f)
	}
	// Restart and replay q0 with the desk read confirming it again: the
	// durable unstamped identity ledger must still keep it silent.
	attnSetDeskItem(t, desk3, q0)
	h4, _ := newAttnHub(t, f, dir, []string{attnTestApp})
	h4.notifyIssue(q0, protocol.Comment{Role: "lead", Text: "question zero?", RequestID: "q0"})
	if s := attnWaitReply(t, f); strings.Contains(s, "<at") {
		t.Fatalf("q0 replay after >64 events must be silent: %q", s)
	}
}

// Lead questions confirm the live unanswered QuestionID through the existing
// connector read; a delayed/stale or already answered ask delivers plain text
// without mentioning, and valid asks mention once across replays/restarts.
func TestAttentionLeadQuestionOrderingAndFallbackRegression(t *testing.T) {
	f := newAttnFake(t)
	dir := t.TempDir()
	h, desk := newAttnHub(t, f, dir, []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	h.eng.mu.Lock()
	for _, c := range h.eng.st.st.Convs {
		if c.Root == "om_root" {
			c.Auto = true
		}
	}
	h.eng.mu.Unlock()
	q1 := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q1"}
	attnSetDeskItem(t, desk, q1)
	h.notifyIssue(q1, protocol.Comment{Role: "lead", Text: "需要确认？", RequestID: "q1"})
	if s := attnWaitReply(t, f); !strings.Contains(s, `<at user_id="`+attnTestApp+`"></at>`) {
		t.Fatalf("fresh question must mention: %q", s)
	}
	if s := attnState(t, h, "om_root", "d1"); s != "question:q1" {
		t.Fatalf("marker = %q", s)
	}
	// Replay same ask: plain text, no mention.
	h.notifyIssue(q1, protocol.Comment{Role: "lead", Text: "需要确认？", RequestID: "q1"})
	if s := attnWaitReply(t, f); strings.Contains(s, "<at") {
		t.Fatalf("question replay mentioned: %q", s)
	}
	// Delayed unseen ask whose live QuestionID already moved on: plain, no @.
	q2 := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q2"}
	attnSetDeskItem(t, desk, q2)
	h.notifyIssue(q1, protocol.Comment{Role: "lead", Text: "旧问题", RequestID: "q1-old"})
	if s := attnWaitReply(t, f); strings.Contains(s, "<at") {
		t.Fatalf("stale question mentioned: %q", s)
	}
	// Fresh question q2 mentions.
	h.notifyIssue(q2, protocol.Comment{Role: "lead", Text: "新问题？", RequestID: "q2"})
	if s := attnWaitReply(t, f); !strings.Contains(s, `<at user_id="`+attnTestApp+`"></at>`) {
		t.Fatalf("q2 must mention: %q", s)
	}
	// Already answered question (desk read has empty QuestionID) stays plain.
	answered := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running"}
	attnSetDeskItem(t, desk, answered)
	h.notifyIssue(q2, protocol.Comment{Role: "lead", Text: "已回答？", RequestID: "q2-again"})
	if s := attnWaitReply(t, f); strings.Contains(s, "<at") {
		t.Fatalf("answered question mentioned: %q", s)
	}
}

// Explicit rejection rolls state back and lets a retry mention; uncertain
// outcomes keep state and suppress a second mention; partial text keeps the
// round consumed; plain fallback preserves the question on definite reject.
func TestAttentionFailurePathsRegression(t *testing.T) {
	// Card definite rejection (token endpoint before POST) -> retry mentions.
	f := newAttnFake(t)
	h, desk := newAttnHub(t, f, t.TempDir(), []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	it := attnItem("d1", "needs_input", "")
	it.Project = "demo"
	desk.addItem("demo", it)
	f.tokenFails = 1
	if _, err := h.sendActions(context.Background(), "om_root", "k1", it, time.Now()); err == nil {
		t.Fatal("expected rejection")
	}
	if s := attnState(t, h, "om_root", "d1"); s != "" {
		t.Fatalf("definite rejection consumed marker: %q", s)
	}
	if _, err := h.sendActions(context.Background(), "om_root", "k1", it, time.Now()); err != nil {
		t.Fatal(err)
	}
	if raw := attnWaitCard(t, f); !strings.Contains(raw, "<at id="+attnTestProp+"></at>") {
		t.Fatalf("retry after rejection must mention: %s", raw)
	}
	// Unknown card send outcome keeps marker; retry stays silent.
	f2 := newAttnFake(t)
	h2, desk2 := newAttnHub(t, f2, t.TempDir(), []string{attnTestApp})
	bindConv(t, h2, "oc_g", "om_root", attnTestProp, "d1", false)
	it2 := attnItem("d1", "needs_input", "")
	it2.Project = "demo"
	desk2.addItem("demo", it2)
	f2.postFail = true
	if _, err := h2.sendActions(context.Background(), "om_root", "k1", it2, time.Now()); err == nil {
		t.Fatal("expected unknown failure")
	}
	f2.mu.Lock()
	f2.postFail = false
	f2.mu.Unlock()
	if s := attnState(t, h2, "om_root", "d1"); s != "needs_input:k1" {
		t.Fatalf("unknown outcome must keep marker: %q", s)
	}
	if _, err := h2.sendActions(context.Background(), "om_root", "k1", it2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if raw := attnWaitCard(t, f2); strings.Contains(raw, "<at") {
		t.Fatalf("retry after unknown outcome must be silent: %s", raw)
	}

	// Lead question definite rejection -> plain fallback, round consumed.
	f3 := newAttnFake(t)
	h3, desk3 := newAttnHub(t, f3, t.TempDir(), []string{attnTestApp})
	bindConv(t, h3, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h3, "om_root")
	q := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q1"}
	attnSetDeskItem(t, desk3, q)
	f3.tokenFails = 1 // mention request definitely rejected; fallback token succeeds
	h3.notifyIssue(q, protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"})
	if s := attnWaitReply(t, f3); strings.Contains(s, "<at") || !strings.Contains(s, "需要确认") {
		t.Fatalf("plain fallback failed: %q", s)
	}
	if s := attnState(t, h3, "om_root", "d1"); s != "question:q1" {
		t.Fatalf("plain fallback must keep round consumed: %q", s)
	}
	h3.notifyIssue(q, protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"})
	if s := attnWaitReply(t, f3); strings.Contains(s, "<at") {
		t.Fatalf("replay after plain fallback mentioned: %q", s)
	}

	// Total definite failure (mention + fallback both rejected): state rolls
	// back so a later retry can still mention the question once.
	f4 := newAttnFake(t)
	h4, desk4 := newAttnHub(t, f4, t.TempDir(), []string{attnTestApp})
	bindConv(t, h4, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h4, "om_root")
	attnSetDeskItem(t, desk4, q)
	f4.tokenFails = 2
	h4.notifyIssue(q, protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"})
	attnNoReply(t, f4)
	if s := attnState(t, h4, "om_root", "d1"); s != "" {
		t.Fatalf("total definite rejection must roll back marker: %q", s)
	}
	h4.notifyIssue(q, protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"})
	if s := attnWaitReply(t, f4); !strings.Contains(s, `<at user_id="`+attnTestApp+`"></at>`) {
		t.Fatalf("retry after total rejection must mention: %q", s)
	}

	// Partial delivery: mention chunk delivered, later chunk failed; marker
	// stays and replay never mentions again.
	f5 := newAttnFake(t)
	h5, desk5 := newAttnHub(t, f5, t.TempDir(), []string{attnTestApp})
	bindConv(t, h5, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h5, "om_root")
	qp := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q-partial"}
	attnSetDeskItem(t, desk5, qp)
	// Token succeeds once, then postFailAfter fails the second reply POST on.
	f5.postFailAfter = 2
	long := strings.Repeat("补充信息：", 800)
	h5.notifyIssue(qp, protocol.Comment{Role: "lead", Text: long, RequestID: "q-partial"})
	if s := attnWaitReply(t, f5); !strings.Contains(s, `<at user_id="`+attnTestApp+`"></at>`) {
		t.Fatalf("first chunk must carry mention")
	}
	if s := attnState(t, h5, "om_root", "d1"); s != "question:q-partial" {
		t.Fatalf("partial delivery must keep marker: %q", s)
	}
	f5.mu.Lock()
	f5.postFailAfter = 0
	f5.mu.Unlock()
	h5.notifyIssue(qp, protocol.Comment{Role: "lead", Text: long, RequestID: "q-partial"})
	for i := 0; i < 2; i++ {
		if s := attnWaitReply(t, f5); strings.Contains(s, "<at") {
			t.Fatalf("partial replay mentioned: %q", s[:80])
		}
	}
}

// Deferred approval result arriving with only Comment.ID (the real server
// path) retires the open round; a replayed old result cannot retire a newer
// round; persistence failure fails closed before any send.
func TestAttentionDeferredReceiptAndPersistenceRegression(t *testing.T) {
	f := newAttnFake(t)
	dir := t.TempDir()
	h, desk := newAttnHub(t, f, dir, []string{attnTestApp})
	bindConv(t, h, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h, "om_root")
	it := attnItem("d1", "approval", "headA")
	it.Project = "demo"
	desk.addItem("demo", it)
	h.notifyIssue(it, protocol.Comment{Role: "server", Text: "等待批准", RequestID: "evtA", At: time.Now()})
	attnWaitReply(t, f)
	if raw := attnWaitCard(t, f); !strings.Contains(raw, "<at id="+attnTestApp+"></at>") {
		t.Fatalf("approval missing mention: %s", raw)
	}
	h.eng.mu.Lock()
	h.eng.st.st.Events[fsDedupMid+"card-receipt"] = eventRecord{At: time.Now()}
	h.eng.st.save()
	h.eng.mu.Unlock()
	done := attnItem("d1", "closed", "headA")
	done.Project = "demo"
	done.PR.Merged = true
	done.Issue.Closed = true
	attnSetDeskItem(t, desk, done)
	h.notifyIssue(done, protocol.Comment{Role: "server", ID: "card-receipt", Text: "已完成", At: time.Now().Add(time.Second)})
	if s := attnState(t, h, "om_root", "d1"); s != "" {
		t.Fatalf("receipt update must retire round: %q", s)
	}
	// New approval round B, then replay old receipt cannot retire B.
	itB := attnItem("d1", "approval", "headB")
	itB.Project = "demo"
	h.notifyIssue(itB, protocol.Comment{Role: "server", Text: "等待批准", RequestID: "evtB", At: time.Now().Add(2 * time.Second)})
	attnWaitReply(t, f)
	attnWaitCard(t, f)
	h.notifyIssue(done, protocol.Comment{Role: "server", ID: "card-receipt", Text: "已完成", At: time.Now().Add(time.Second)})
	if s := attnState(t, h, "om_root", "d1"); s != "approval:headB" {
		t.Fatalf("replayed old receipt retired newer round: %q", s)
	}

	// Persistence failure fails closed before card/ask send.
	f2 := newAttnFake(t)
	h2, desk2 := newAttnHub(t, f2, t.TempDir(), []string{attnTestApp})
	bindConv(t, h2, "oc_g", "om_root", attnTestProp, "d1", false)
	attnAutoBind(t, h2, "om_root")
	it2 := attnItem("d1", "needs_input", "")
	it2.Project = "demo"
	desk2.addItem("demo", it2)
	h2.eng.mu.Lock()
	h2.eng.st.path = t.TempDir() + "/missing/connector-state.json"
	h2.eng.mu.Unlock()
	if _, err := h2.sendActions(context.Background(), "om_root", "k1", it2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if raw := attnWaitCard(t, f2); strings.Contains(raw, "<at") {
		t.Fatalf("unpersisted card marked: %s", raw)
	}
	q := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "d1"}, Status: "running", QuestionID: "q1"}
	attnSetDeskItem(t, desk2, q)
	h2.notifyIssue(q, protocol.Comment{Role: "lead", Text: "需要确认", RequestID: "q1"})
	if s := attnWaitReply(t, f2); strings.Contains(s, "<at") || !strings.Contains(s, "需要确认") {
		t.Fatalf("unpersisted ask mentioned: %q", s)
	}
}
