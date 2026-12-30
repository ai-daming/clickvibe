package connector

// Joint acceptance for #972 over the real wire: a real Server — with its
// locked decision record, the proposal version token and the proposer rules
// all live — is wired to the real Feishu connector through connector.New.
// The full chain runs through the real HTTP entries only: the Lead proposes
// through the execution API (node client over HTTP), every progress card is
// delivered by the Server's authoritative progress tick to the fake Feishu
// provider, and the proposer decides by POSTing a real card.action.trigger
// webhook to the connector's /feishu/webhook HTTP entry. The assertions
// read the actual business result: the body write on the host, the body
// read-back, the topic receipts and the patched progress card.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// jointBodyHost is the deterministic platform behind the real Server: one
// open issue the Lead may correct through a body proposal (p.BodyEditor).
type jointBodyHost struct {
	jointHost
	mu    sync.Mutex
	edits int
}

func (h *jointBodyHost) UpdateBody(_ context.Context, id, title, body string) (protocol.Issue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.edits++
	for i := range h.issues {
		if h.issues[i].ID == id {
			h.issues[i].Title, h.issues[i].Body = title, body
			return h.issues[i], nil
		}
	}
	return protocol.Issue{}, errors.New("missing issue " + id)
}

func (h *jointBodyHost) editCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.edits
}

func (h *jointBodyHost) issueBody(id string) protocol.Issue {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, i := range h.issues {
		if i.ID == id {
			return i
		}
	}
	return protocol.Issue{}
}

// progressE2EFeishu wraps the shared fake Feishu fixture with a working
// PATCH endpoint: the progress card's in-place updates land as recorded,
// observable card patches without touching the fixture's other tenants.
type progressE2EFeishu struct {
	f       *fakeFeishu
	patches chan string // encoded card JSON of every accepted patch
	drop    atomic.Bool // when set, the provider applies the patch but never answers: a lost HTTP answer
	inner   *httptest.Server
	server  *httptest.Server
}

func newProgressE2EFeishu(t *testing.T) *progressE2EFeishu {
	t.Helper()
	e := &progressE2EFeishu{f: newFakeFeishu("secret-joint"), patches: make(chan string, 64)}
	e.inner = e.f.server(t)
	target, err := url.Parse(e.inner.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	root := http.NewServeMux()
	root.HandleFunc("PATCH /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		var env struct {
			Content string `json:"content"`
		}
		_ = json.Unmarshal(raw, &env)
		// Decide the answer's fate before the content becomes observable: the
		// test clears the flag the moment it sees the patch, so a read after
		// the push would race with the clear and could silently answer the
		// very patch that must stay unanswered.
		dropped := e.drop.Load()
		select {
		case e.patches <- env.Content:
		default:
		}
		if dropped {
			// The in-place update was accepted at the provider boundary, but
			// the HTTP answer is lost: the client only sees the connection
			// close — the exact fsOutcomeUnknown case.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		// The in-place update succeeds at the provider boundary: the fake
		// answers the patch the way Feishu does, without proxying (the inner
		// fixture only serves the POST endpoints).
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"message_id":"om_reply"}}`))
	})
	root.Handle("/", proxy)
	e.server = httptest.NewServer(root)
	t.Cleanup(e.server.Close)
	return e
}

func joint972Setup(t *testing.T) (*server.Server, *jointBodyHost, protocol.Project) {
	t.Helper()
	dir := t.TempDir()
	jointGit(t, dir, "init", "-b", "main")
	jointGit(t, dir, "commit", "--allow-empty", "-m", "base")
	base := jointGit(t, dir, "rev-parse", "HEAD")
	pr := protocol.Project{Name: "demo", Kind: "local", Path: dir, Base: "main", Manual: true}
	h := &jointBodyHost{jointHost: jointHost{
		issues: []protocol.Issue{{ID: "7", Title: "修复登录", Body: "登录超时要修复"}}, base: base}}
	archive := t.TempDir()
	s, err := server.New(archive, []protocol.Project{pr}, map[string]protocol.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h, pr
}

// joint972Announcements is the number of Server issue notifications this
// flow emits: the started notice and one announcement for each of the two
// body proposals. The Server delivers each announcement on an independent
// deferred chain per registered sink; returning from the API entry does not
// mean those callbacks have returned.
const joint972Announcements = 3

// joint972NotifyDesk wraps the real Server only to observe the callbacks
// the connector registers through OnIssueMessageDeferred. All other methods
// and optional capabilities are promoted from the embedded Server, so the
// connector still talks to the real implementation.
type joint972NotifyDesk struct {
	*server.Server
	mu                       sync.Mutex
	sinks, active, completed int
}

func (d *joint972NotifyDesk) OnIssueMessageDeferred(fn func(protocol.Item, protocol.Comment)) {
	d.mu.Lock()
	d.sinks++
	d.mu.Unlock()
	d.Server.OnIssueMessageDeferred(func(it protocol.Item, c protocol.Comment) {
		d.mu.Lock()
		d.active++
		d.mu.Unlock()
		defer func() {
			d.mu.Lock()
			d.active--
			d.completed++
			d.mu.Unlock()
		}()
		fn(it, c)
	})
}

func (d *joint972NotifyDesk) noticeState() (sinks, active, completed int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sinks, d.active, d.completed
}

// joint972Wire attaches the real connector to the Server through
// connector.New — exactly like jointWire, but over the PATCH-enabled fake
// provider — and binds the original group topic "root1" to issue #7.
func joint972Wire(t *testing.T, s *server.Server, ef *progressE2EFeishu) (*Handler, *joint972NotifyDesk) {
	t.Helper()
	cfg := Config{DataDir: t.TempDir(), Feishu: FeishuConfig{
		AppID: "app", AppSecret: ef.f.secret, VerificationToken: "token", BaseURL: ef.server.URL,
		Project: "demo", AllowedUsers: []string{"uid"}}}
	desk := &joint972NotifyDesk{Server: s}
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := h.eng
	// New starts the #958 recovery goroutine immediately; conversation
	// creation mutates the shared state map, so it runs under the engine
	// lock like every production caller of lockedConversation.
	e.mu.Lock()
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root1", "uid"), "grp", "root1")
	c.IssueID = "7"
	// #1142: progress and notices target the issue's dedicated auto topic;
	// pre-bind it so delivery lands on root1 without opening an anchor.
	c.Auto = true
	if err := e.st.save(); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	return h, desk
}

// waitCardContent drains delivered cards until one matches want.
func waitCardContent(t *testing.T, ef *progressE2EFeishu, want func(string) bool, why string) string {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case c := <-ef.f.cards:
			if want(c.content) {
				return c.content
			}
		case p := <-ef.patches:
			if want(p) {
				return p
			}
		case <-deadline:
			t.Fatalf("timed out waiting for a card content: %s", why)
		}
	}
}

// waitPatchContent drains the recorded in-place card patches until one
// contains substr: the observable fact that the provider applied the patch
// whose answer is being lost.
func waitPatchContent(t *testing.T, ef *progressE2EFeishu, substr, why string) string {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case p := <-ef.patches:
			if strings.Contains(p, substr) {
				return p
			}
		case <-deadline:
			t.Fatalf("timed out waiting for a card patch containing %q: %s", substr, why)
		}
	}
}

// waitReplyText drains topic replies until one contains substr.
func waitReplyText(t *testing.T, ef *progressE2EFeishu, substr, why string) string {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case r := <-ef.f.replies:
			if strings.Contains(r.text, substr) {
				return r.text
			}
		case <-deadline:
			t.Fatalf("timed out waiting for a topic reply containing %q: %s", substr, why)
		}
	}
}

// postCardAction drives the real HTTP entry: a signed card.action.trigger
// webhook POST to the connector's /feishu/webhook route. The platform reply
// budget is three seconds, so the connector refuses with a transient toast
// when the engine lock is busy; the driver retries such refusals with a
// fresh event id, exactly like a real client clicking again.
func postCardAction(t *testing.T, apiSrv *httptest.Server, eventID, openID string, b cardBind) (toastKind, toastContent string, rawCard bool) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for attempt := 0; ; attempt++ {
		kind, content, raw := postCardActionOnce(t, apiSrv, fmt.Sprintf("%s-%d", eventID, attempt), openID, b)
		if kind != "error" || !strings.Contains(content, "正在处理其他请求") {
			return kind, content, raw
		}
		select {
		case <-deadline:
			t.Fatalf("the webhook stayed busy for the whole window: %s", content)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func postCardActionOnce(t *testing.T, apiSrv *httptest.Server, eventID, openID string, b cardBind) (toastKind, toastContent string, rawCard bool) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{"event_id": eventID, "event_type": fsCardEvent, "token": "token", "app_id": "app"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": openID},
			"action":   map[string]any{"value": bindMap(t, b)},
			"context":  map[string]any{"open_chat_id": "grp", "open_message_id": "om_reply"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := apiSrv.Client().Post(apiSrv.URL+"/feishu/webhook", "application/json", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("webhook answered %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Toast *struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		} `json:"toast"`
		Card *json.RawMessage `json:"card"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("webhook response: %v (%s)", err, body)
	}
	if out.Toast == nil {
		t.Fatalf("webhook returned no toast: %s", body)
	}
	return out.Toast.Type, out.Toast.Content, out.Card != nil
}

// bindsOf extracts the signed top-level buttons of a progress card JSON.
func bindsOf(t *testing.T, raw string) map[string]cardBind {
	t.Helper()
	var doc struct {
		Schema string `json:"schema"`
		Body   struct {
			Elements []struct {
				Tag       string `json:"tag"`
				Behaviors []struct {
					Value cardBind `json:"value"`
				} `json:"behaviors"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("card json: %v (%s)", err, raw)
	}
	if doc.Schema != "2.0" {
		t.Fatalf("card schema: %s", doc.Schema)
	}
	out := map[string]cardBind{}
	for _, el := range doc.Body.Elements {
		if el.Tag == "button" && len(el.Behaviors) == 1 {
			out[el.Behaviors[0].Value.Action] = el.Behaviors[0].Value
		}
	}
	return out
}

// The full live chain: claim → the authoritative progress card posts; the
// Lead proposes over HTTP; the progress card renders the proposal brief
// with two signed buttons in place; an ordinary reply never decides; the
// proposer rejects and adopts through the webhook entry; every decision's
// truth reaches the topic as a receipt, the host body reads back the
// applied proposal exactly once, and the authoritative tick re-renders the
// shared card without the decided entry.
func TestProgressProposalDecisionJoint972OverRealServer(t *testing.T) {
	t.Parallel()
	s, host, _ := joint972Setup(t)
	ef := newProgressE2EFeishu(t)
	h, notices := joint972Wire(t, s, ef)
	apiSrv := httptest.NewServer(h)
	defer apiSrv.Close()
	web := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer web.Close()
	ctx := t.Context()

	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	// The Runner's Team start marks the claim started; only then may the
	// first progress card post (#951 contract: started-gated first post).
	if err := s.Log(ctx, j.Claim, protocol.Event{ID: "joint-start", Agent: "team", Role: "system", Kind: "start"}); err != nil {
		t.Fatal(err)
	}

	// The Lead proposes through the real execution API; the authoritative
	// tick renders the proposal brief with the two signed decision buttons
	// on the persistent progress card. The start and propose ticks may
	// legally coalesce into one POST, so the wait matches whichever form
	// the authoritative render takes (first post or in-place patch).
	propose := func(title, body string) string {
		t.Helper()
		client := node.NewClient(web.URL, "key", j.Claim, t.TempDir())
		if err := client.Propose(ctx, protocol.Proposal{Title: title, Body: body, Reason: "验收方式改了", Digest: j.Digest}); err != nil {
			t.Fatal(err)
		}
		return body
	}
	propose("修正后的标题一", "## Goal\n- 修复登录超时（第一版）")
	patch1 := waitCardContent(t, ef, func(c string) bool { return strings.Contains(c, "正文修改提案待确认") }, "proposal card")
	buttons := bindsOf(t, patch1)
	reject, ok := buttons["reject_body"]
	if !ok || reject.Digest == "" {
		t.Fatalf("the proposal card must carry a signed reject button: %s", patch1)
	}
	if !strings.Contains(patch1, "修复登录超时（第一版）") {
		t.Fatalf("the card must show the verifiable proposal body: %s", patch1)
	}

	// An ordinary reply never decides: the proposal stays open, the body is
	// untouched.
	if err := s.Act(ctx, protocol.Action{Project: "demo", Issue: "7", Action: "reply", Text: "就按提案来", Source: "feishu"}); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, "demo", "7")
	if err != nil || it.Proposal == nil || host.editCount() != 0 {
		t.Fatalf("an ordinary reply must not decide the proposal: %+v %v edits=%d", it, err, host.editCount())
	}

	// The proposer rejects through the webhook entry: acceptance toast only,
	// no raw replacement card over the shared progress card; the decision
	// truth lands in the topic as a receipt; the body is untouched; the
	// authoritative tick re-renders the shared card without any buttons.
	if kind, content, rawCard := postCardAction(t, apiSrv, "ev-joint-1", "uid", reject); kind != "success" ||
		!strings.Contains(content, "已受理") || rawCard {
		t.Fatalf("reject must be accepted by toast only: kind=%s content=%q rawCard=%v", kind, content, rawCard)
	}
	rej := waitReplyText(t, ef, "已拒绝正文修改提案", "reject receipt")
	if strings.Contains(rej, "正文已按提案更新") {
		t.Fatalf("a rejection receipt must never claim the body was updated: %q", rej)
	}
	if it, err = s.Item(ctx, "demo", "7"); err != nil || it.Proposal != nil || host.editCount() != 0 {
		t.Fatalf("a rejection must clear the proposal and never touch the body: %+v %v edits=%d", it, err, host.editCount())
	}
	if body := host.issueBody("7").Body; body != "登录超时要修复" {
		t.Fatalf("the body must read back unchanged after the rejection: %q", body)
	}
	clean := waitCardContent(t, ef, func(c string) bool {
		return !strings.Contains(c, "reject_body") && strings.Contains(c, "开发进展")
	}, "refreshed progress card after rejection")
	if strings.Contains(clean, "正文修改提案待确认") {
		t.Fatalf("the decided proposal must leave the shared card: %s", clean)
	}

	// A second proposal adopts through the same entry: the host body is
	// written exactly once and reads back the proposal verbatim.
	p2 := propose("修正后的标题二", "## Goal\n- 修复登录超时（最终版）")
	patch2 := waitCardContent(t, ef, func(c string) bool { return strings.Contains(c, "正文修改提案待确认") }, "second proposal card")
	adopt, ok := bindsOf(t, patch2)["adopt_body"]
	if !ok || adopt.Digest == "" {
		t.Fatalf("the second proposal card must carry a signed adopt button: %s", patch2)
	}
	if kind, content, rawCard := postCardAction(t, apiSrv, "ev-joint-2", "uid", adopt); kind != "success" ||
		!strings.Contains(content, "已受理") || rawCard {
		t.Fatalf("adopt must be accepted by toast only: kind=%s content=%q rawCard=%v", kind, content, rawCard)
	}
	waitReplyText(t, ef, "已确认采纳正文修改", "adopt receipt")
	if got := host.issueBody("7"); got.Title != "修正后的标题二" || got.Body != p2 || host.editCount() != 1 {
		t.Fatalf("the adopted proposal must be applied exactly once and read back verbatim: %+v edits=%d", got, host.editCount())
	}
	if it, err = s.Item(ctx, "demo", "7"); err != nil || it.Proposal != nil {
		t.Fatalf("the adopted proposal must be cleared from the item: %+v %v", it, err)
	}
	clean = waitCardContent(t, ef, func(c string) bool {
		return !strings.Contains(c, "adopt_body") && strings.Contains(c, "开发进展") &&
			!strings.Contains(c, "正文修改提案待确认")
	}, "refreshed progress card after adoption")
	if strings.Contains(clean, "修正后的标题二") {
		t.Fatalf("the adopted proposal must leave the shared card: %s", clean)
	}

	// The card_response audit must record exactly what the shared-card
	// callback returned: the acceptance toast, never the unreturned
	// processing card or a version for it. Both decisions answered by toast
	// only, so both facts carry the toast effect and no version.
	// joint972Settle then converges every trailing asynchronous write (the
	// runCardAction goroutines' receipt audits, the sendProgress ticks'
	// patch audits and the deferred issue-message callbacks that persist the
	// connector store) before the test's temp directories are cleaned up.
	joint972Settle(t, s, h, notices, "demo", "7", func(events []protocol.Event) bool {
		cardNotices, patchConfirmed, toastResponses := 0, false, 0
		for _, ev := range events {
			if ev.Audit == nil {
				continue
			}
			switch {
			case ev.Audit.Entry == auditEntryCardNotice && ev.Audit.Outcome != auditAttemptOutcome:
				cardNotices++
			case ev.Audit.Entry == auditEntryProgressEdit && ev.Audit.Outcome == auditConfirmed:
				patchConfirmed = true
			case ev.Audit.Entry == auditEntryCardResponse && ev.Audit.Outcome == auditReturned:
				if ev.Audit.Version != "" || ev.Audit.Effect != "callback response acceptance toast" {
					t.Fatalf("a shared-card callback response must audit the returned toast only, no card version: %+v", ev.Audit)
				}
				toastResponses++
			}
		}
		return cardNotices >= 2 && patchConfirmed && toastResponses >= 2
	}, "both decisions' receipts, the final refresh patch and the two toast-only response audits")
}

// The provider applied the proposal patch (B) but its HTTP answer was lost
// (fsOutcomeUnknown): the connector may not trust its last rendered summary.
// The proposal then ends through another entry and the authoritative summary
// returns to the earlier shape — the recovery must correct the shared card
// in place against the latest authority, so B's decision buttons disappear
// from the card Feishu actually serves, bounded by the same throttle, with
// the lost answer audited as unconfirmed and the recovery as confirmed, and
// never a replacement card or a repeated body write.
func TestProgressJoint972AppliedButAnswerLostRecoversInPlace(t *testing.T) {
	t.Parallel()
	s, host, _ := joint972Setup(t)
	ef := newProgressE2EFeishu(t)
	h, notices := joint972Wire(t, s, ef)
	apiSrv := httptest.NewServer(h)
	defer apiSrv.Close()
	web := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer web.Close()
	ctx := t.Context()

	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if err := s.Log(ctx, j.Claim, protocol.Event{ID: "joint-lost-start", Agent: "team", Role: "system", Kind: "start"}); err != nil {
		t.Fatal(err)
	}
	client := node.NewClient(web.URL, "key", j.Claim, t.TempDir())
	propose := func(title, body string) {
		t.Helper()
		if err := client.Propose(ctx, protocol.Proposal{Title: title, Body: body, Reason: "验收方式改了", Digest: j.Digest}); err != nil {
			t.Fatal(err)
		}
	}

	// The first proposal renders normally, establishing the persistent card.
	propose("修正后的标题一", "## Goal\n- 修复登录超时（第一版）")
	waitCardContent(t, ef, func(c string) bool { return strings.Contains(c, "正文修改提案待确认") }, "first proposal card")

	// The proposal refresh whose answer is lost: the provider applies B but
	// never answers, so the connector's rendered summary is stale. The wait
	// reads the in-place patch channel only: the standalone proposal card a
	// propose also posts carries the same body text, and matching it here
	// would clear the drop before the progress patch ever reaches the
	// provider — the lost answer would never happen.
	ef.drop.Store(true)
	propose("修正后的标题二", "## Goal\n- 修复登录超时（第二版）")
	applied := waitPatchContent(t, ef, "修复登录超时（第二版）", "the applied-but-unanswered proposal patch")
	dg := bindsOf(t, applied)["adopt_body"].Digest
	if dg == "" {
		t.Fatalf("the applied proposal patch must carry a signed adopt button: %s", applied)
	}
	ef.drop.Store(false)

	// The proposal ends through the other entry (a direct decision, exactly
	// like the Web Console's): the body is written once and reads back B.
	if err := s.Act(ctx, protocol.Action{Project: "demo", Issue: "7", Action: "adopt_body",
		Digest: dg, RequestID: "joint-lost-adopt", Source: "web"}); err != nil {
		t.Fatal(err)
	}
	if got := host.issueBody("7"); got.Title != "修正后的标题二" || got.Body != "## Goal\n- 修复登录超时（第二版）" || host.editCount() != 1 {
		t.Fatalf("the other-entry decision writes the body exactly once: %+v edits=%d", host.issueBody("7"), host.editCount())
	}

	// The authoritative tick corrects the shared card in place against the
	// latest authority: the still-served card loses B's decision buttons.
	clean := waitCardContent(t, ef, func(c string) bool {
		return strings.Contains(c, "开发进展") && !strings.Contains(c, "adopt_body") &&
			!strings.Contains(c, "reject_body") && !strings.Contains(c, "正文修改提案待确认")
	}, "the corrected card after the other-entry decision")
	if !strings.Contains(clean, "阶段：") {
		t.Fatalf("the corrected card must keep its progress character: %s", clean)
	}
	if it, err := s.Item(ctx, "demo", "7"); err != nil || it.Proposal != nil || host.editCount() != 1 {
		t.Fatalf("the decision must not repeat: %+v %v edits=%d", it, err, host.editCount())
	}

	// The update audit records the lost answer as unconfirmed and the
	// recovery as confirmed, both in place on the same card message. The
	// read is bounded-polled, and joint972Settle additionally converges the
	// trailing finishAttempt ledger writes of the observed patches and the
	// deferred issue-message callbacks before the test's temp directories
	// are cleaned up.
	joint972Settle(t, s, h, notices, "demo", "7", func(events []protocol.Event) bool {
		unconfirmed, confirmed := false, false
		for _, ev := range events {
			if ev.Audit == nil || ev.Audit.Entry != auditEntryProgressEdit || ev.Audit.MessageID == "" {
				continue
			}
			switch ev.Audit.Outcome {
			case auditUnconfirmed:
				unconfirmed = true
			case auditConfirmed:
				confirmed = true
			}
		}
		return unconfirmed && confirmed
	}, "update audit must carry the unconfirmed lost answer and the confirmed recovery")
}

// joint972Settle waits, without any fixed sleep, for the flow's trailing
// asynchronous writers to finish before the test returns: the Server's
// `go sendProgress` tick and the connector's `go runCardAction` both persist
// their audit facts after their provider call is already observed, and each
// one's final local-ledger write lands after its Server archive write. The
// completion boundary is therefore threefold: the expected terminal audit
// facts are readable back from the Server archive, the connector's local
// audit ledger holds neither pending facts nor open attempts, and every
// deferred issue-message callback registered on the connector has actually
// returned. Those deferred callbacks are an independent Server chain that
// writes the connector store (references and attention) after the Server
// action returned, so archive and ledger state alone cannot prove their
// trailing writes have ended.
func joint972Settle(t *testing.T, s *server.Server, h *Handler, notices *joint972NotifyDesk, project, issue string, want func([]protocol.Event) bool, why string) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		events, err := s.Logs(context.Background(), project, issue)
		if err != nil {
			t.Fatal(err)
		}
		pending, attempts := len(h.eng.auditLedger.pendingSnapshot("", 0)), len(h.eng.auditLedger.attemptSnapshot())
		sinks, active, completed := notices.noticeState()
		noticesSettled := sinks > 0 && active == 0 && completed == joint972Announcements*sinks
		if want(events) && pending == 0 && attempts == 0 && noticesSettled {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("trailing audit writes never settled (%s): ledger pending=%d attempts=%d notices sinks=%d active=%d completed=%d want=%d: %v",
				why, pending, attempts, sinks, active, completed, joint972Announcements*sinks, auditFacts(events))
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// auditFacts collects the bounded audit entry/outcome pairs of an event
// list for failure messages.
func auditFacts(events []protocol.Event) []string {
	var out []string
	for _, ev := range events {
		if ev.Audit == nil {
			continue
		}
		out = append(out, ev.Audit.Entry+"/"+string(ev.Audit.Outcome)+"/"+ev.Audit.MessageID+"/"+protocol.Diagnostic(ev.Audit.Reason))
	}
	return out
}
