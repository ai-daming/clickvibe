package connector

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// socketTestCfg builds a socket-group hub configuration pointed at the fake
// Feishu server with a persistent data directory.
func socketTestCfg(t *testing.T, f *fakeFeishu, dir string, approvers []string) Config {
	t.Helper()
	return Config{DataDir: dir, Feishu: FeishuConfig{
		socketChat: "oc_g", BaseURL: f.server(t).URL, AppID: "cli_x",
		AppSecret: f.secret, Project: "demo", Approvers: approvers,
	}}
}

// newSocketHub builds one socket-group hub over a fresh engine.
func newSocketHub(t *testing.T, f *fakeFeishu, dir string, d *notifyDesk) (*feishuHub, *Engine) {
	t.Helper()
	cfg := socketTestCfg(t, f, dir, []string{"ou_b"})
	eng, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return newFeishuHub(eng, cfg.Feishu), eng
}

// autoConv returns the auto conversation for issue 5, if any.
func autoConv(t *testing.T, eng *Engine) *conversation {
	t.Helper()
	eng.mu.Lock()
	defer eng.mu.Unlock()
	for _, c := range eng.st.st.Convs {
		if c.Auto && c.IssueID == "5" {
			return c
		}
	}
	return nil
}

func startComment(requestID string) (protocol.Item, protocol.Comment) {
	it := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "5", Title: "修一个缺陷", URL: "https://example.test/demo/issues/5"}, Status: "running"}
	return it, protocol.Comment{Role: "server", RequestID: requestID, Text: "开始干活了"}
}

// drainRoots drops the top-level send records received so far.
func drainRoots(f *fakeFeishu) {
	for {
		select {
		case <-f.roots:
			continue
		default:
		}
		return
	}
}

func TestAutoRootAnchorsOnceAndGathersReplies(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	h, eng := newSocketHub(t, f, t.TempDir(), d)
	it, msg := startComment("e1")
	d.send(it, msg)
	root := f.waitRoot(t)
	if root.chat != "oc_g" || !strings.Contains(root.text, "#5") ||
		!strings.Contains(root.text, "修一个缺陷") || !strings.Contains(root.text, it.Issue.URL) ||
		!strings.Contains(root.text, "已开工") {
		t.Fatalf("root %+v", root)
	}
	if got := f.waitReply(t); got.rootID != "om_root" || got.text != "开始干活了" {
		t.Fatalf("reply %+v", got)
	}
	// A follow-up notice must reuse the bound root: no new top-level message.
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "进展更新"})
	if got := f.waitReply(t); got.rootID != "om_root" {
		t.Fatalf("follow-up root %q", got.rootID)
	}
	// A progress card gathers in the same topic.
	h.onProgress("demo", "5", protocol.ProgressSummary{Stage: "编码中"}, true)
	if got := f.waitReply(t); got.rootID != "om_root" || got.kind != "interactive" {
		t.Fatalf("progress card %+v", got)
	}
	// The binding is persisted with no pending request left.
	c := autoConv(t, eng)
	if c == nil || c.Root != "om_root" || c.RootPending != nil || c.Chat != "oc_g" || c.Reused {
		t.Fatalf("binding %+v", c)
	}
}

func TestAutoRootSurvivesRestartWithoutDuplicate(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	dir := t.TempDir()
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng1 := newSocketHub(t, f, dir, d)
	it, msg := startComment("e1")
	d.send(it, msg)
	f.waitRoot(t)
	f.waitReply(t)
	if c := autoConv(t, eng1); c == nil || c.Root != "om_root" || c.RootPending != nil {
		t.Fatalf("binding after first notice: %+v", c)
	}

	// A fresh hub over the same persisted state must reuse the binding.
	_, eng2 := newSocketHub(t, f, dir, d)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "重启后的进展"})
	if got := f.waitReply(t); got.rootID != "om_root" {
		t.Fatalf("after restart root %q", got.rootID)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("restart re-anchored a topic: %+v", r)
	default:
	}
	if c := autoConv(t, eng2); c == nil || c.Root != "om_root" || c.RootPending != nil {
		t.Fatalf("reopened binding %+v", autoConv(t, eng2))
	}
}

func TestAutoRootDefiniteFailureAllowsFreshRecovery(t *testing.T) {
	// A failure before the request ever leaves the process (the tenant token
	// cannot be obtained) is a definite non-send: the saved request clears
	// so a later notice may start a fresh attempt with a new uuid.
	f := newFakeFeishu("fs-secret-xyz")
	dir := t.TempDir()
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng := newSocketHub(t, f, dir, d)
	f.failToken = true
	it, msg := startComment("e1")
	d.send(it, msg)
	if c := autoConv(t, eng); c == nil || c.Root != "" || c.RootPending != nil {
		t.Fatalf("after definite failure binding %+v pending %+v", c, c.RootPending)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("failed send still recorded: %+v", r)
	default:
	}
	// Nothing was sent, so a later notice starts a fresh attempt with a new
	// uuid and recovers the topic.
	f.failToken = false
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "再次通知"})
	f.waitRoot(t)
	f.waitReply(t)
	if c := autoConv(t, eng); c == nil || c.Root != "om_root" || c.RootPending != nil {
		t.Fatalf("after recovery binding %+v", c)
	}
	// A restart reuses the recovered binding without a new top-level send.
	_, eng2 := newSocketHub(t, f, dir, d)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e3", Text: "重启后进展"})
	if got := f.waitReply(t); got.rootID != "om_root" {
		t.Fatalf("post-recovery root %q", got.rootID)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("duplicate anchor after recovery: %+v", r)
	default:
	}
	if c := autoConv(t, eng2); c == nil || c.Root != "om_root" || c.RootPending != nil {
		t.Fatalf("reopened binding %+v", c)
	}
}

func TestAutoRootUnknownOutcomeNeverResends(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	dir := t.TempDir()
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng := newSocketHub(t, f, dir, d)
	f.setFailRoot(false, true)
	it, msg := startComment("e1")
	d.send(it, msg)
	var key string
	if c := autoConv(t, eng); c == nil || c.Root != "" || c.RootPending == nil || c.RootPending.Key == "" {
		t.Fatalf("unknown outcome must keep the saved request: %+v", c)
	} else {
		key = c.RootPending.Key
	}
	select {
	case r := <-f.roots:
		t.Fatalf("dropped connection still recorded: %+v", r)
	default:
	}
	// Inside the uuid validity window a retry reuses the same uuid; the
	// provider dedups and echoes the original message, which then binds.
	f.setFailRoot(false, false)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "窗口内重试"})
	if got := f.waitRoot(t); got.uuid != replyUUID(key) {
		t.Fatalf("retry uuid %q, want %q", got.uuid, replyUUID(key))
	}
	f.waitReply(t)
	if c := autoConv(t, eng); c.Root != "om_root" || c.RootPending != nil {
		t.Fatalf("after in-window retry binding %+v", c)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("extra top-level send: %+v", r)
	default:
	}
}

func TestAutoRootExpiredReconcilesOriginalMessage(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng := newSocketHub(t, f, t.TempDir(), d)
	f.setFailRoot(false, true) // outcome unknown: the message may exist
	it, msg := startComment("e1")
	d.send(it, msg)
	c := autoConv(t, eng)
	if c == nil || c.Root != "" || c.RootPending == nil || c.RootPending.Key == "" || c.RootPending.Content == "" {
		t.Fatalf("unknown outcome must keep the saved request: %+v", c)
	}
	// Past the uuid window the saved body drives reconciliation: the exact
	// original message is found in the chat history and re-bound, with no
	// top-level resend.
	eng.mu.Lock()
	c.RootPending.First = eng.st.now().Add(-fsRootWindow - time.Minute)
	eng.mu.Unlock()
	f.setFailRoot(false, false)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "超窗后通知"})
	select {
	case r := <-f.roots:
		t.Fatalf("resend past the uuid window: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if got := f.waitReply(t); got.rootID != "om_root" {
		t.Fatalf("reconciled reply root %q", got.rootID)
	}
	if c = autoConv(t, eng); c.Root != "om_root" || c.RootPending != nil {
		t.Fatalf("after reconciliation binding %+v", c)
	}
}

// TestAutoRootExpiredReconcilesAcrossPages pushes the original message onto
// the last page of a multi-page history: only a client that follows the
// page tokens through the whole relevant time range can re-bind it.
func TestAutoRootExpiredReconcilesAcrossPages(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng := newSocketHub(t, f, t.TempDir(), d)
	f.setFailRoot(false, true) // outcome unknown: the message may exist
	it, msg := startComment("e1")
	d.send(it, msg)
	c := autoConv(t, eng)
	if c == nil || c.RootPending == nil {
		t.Fatalf("unknown outcome must keep the saved request: %+v", c)
	}
	eng.mu.Lock()
	c.RootPending.First = eng.st.now().Add(-fsRootWindow - time.Minute)
	eng.mu.Unlock()
	// The original om_root is the oldest entry; newer filler pages must be
	// walked past before it is reachable.
	f.mu.Lock()
	for i := 0; i < 60; i++ {
		f.history = append(f.history, fsHistItem{MessageID: fmt.Sprintf("om_filler_%d", i), MsgType: "text", Text: fmt.Sprintf("filler %d", i)})
	}
	f.mu.Unlock()
	f.setFailRoot(false, false)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "超窗跨页核对"})
	select {
	case r := <-f.roots:
		t.Fatalf("resend past the uuid window: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if got := f.waitReply(t); got.rootID != "om_root" {
		t.Fatalf("reconciled reply root %q", got.rootID)
	}
	if c = autoConv(t, eng); c.Root != "om_root" || c.RootPending != nil {
		t.Fatalf("after reconciliation binding %+v", c)
	}
}

// TestAutoRootExpiredForgedBodyNotBound puts a user-sent message with the
// byte-identical body into the history while the bot's original is missing:
// the body alone proves nothing, so the imposter's message must not be
// bound and the request must stay pending.
func TestAutoRootExpiredForgedBodyNotBound(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng := newSocketHub(t, f, t.TempDir(), d)
	f.setFailRoot(false, true)
	it, msg := startComment("e1")
	d.send(it, msg)
	c := autoConv(t, eng)
	if c == nil || c.RootPending == nil {
		t.Fatalf("unknown outcome must keep the saved request: %+v", c)
	}
	eng.mu.Lock()
	c.RootPending.First = eng.st.now().Add(-fsRootWindow - time.Minute)
	// Only the imposter's copy exists in history: the original is absent.
	var body struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(c.RootPending.Content), &body); err != nil {
		t.Fatalf("pending content %q: %v", c.RootPending.Content, err)
	}
	eng.mu.Unlock()
	f.mu.Lock()
	f.history = nil
	f.mu.Unlock()
	f.addForgedBody(body.Text)
	f.setFailRoot(false, false)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "超窗伪冒正文"})
	select {
	case r := <-f.roots:
		t.Fatalf("resend past the uuid window: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if c = autoConv(t, eng); c.Root != "" || c.RootPending == nil || c.RootPending.Key == "" || c.RootPending.Content == "" {
		t.Fatalf("imposter body must never bind and must keep the request: %+v", c)
	}
}

func TestAutoRootExpiredNoMatchKeepsRequest(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	hub, eng := newSocketHub(t, f, t.TempDir(), d)
	f.setFailRoot(false, true)
	it, msg := startComment("e1")
	d.send(it, msg)
	c := autoConv(t, eng)
	if c == nil || c.RootPending == nil {
		t.Fatalf("unknown outcome must keep the saved request: %+v", c)
	}
	eng.mu.Lock()
	c.RootPending.First = eng.st.now().Add(-fsRootWindow - time.Minute)
	eng.mu.Unlock()
	f.setFailRoot(false, false)
	f.setMissHistory(true) // the original message cannot be found
	logs := captureProgressLogs(t, hub)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "超窗无结果"})
	select {
	case r := <-f.roots:
		t.Fatalf("resend past the uuid window: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if c = autoConv(t, eng); c.Root != "" || c.RootPending == nil || c.RootPending.Key == "" || c.RootPending.Content == "" {
		t.Fatalf("unresolved request must stay untouched: %+v", c)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), "核对未找到原消息") {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "核对未找到原消息") {
		t.Fatalf("clean no-match must log the not-found diagnosis: %q", logs.String())
	}
	if strings.Contains(logs.String(), "翻页达到上限") {
		t.Fatalf("no-match must not report the page cap: %q", logs.String())
	}
}

// TestAutoRootPageCapExhaustedKeepsRequest runs the reconciliation against a
// history that claims more pages forever: exhausting the bounded scan is
// not a clean no-match — the original may exist behind the cap — so the
// diagnostic must name the page cap, the request must stay pending and
// nothing may be resent or bound.
func TestAutoRootPageCapExhaustedKeepsRequest(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	hub, eng := newSocketHub(t, f, t.TempDir(), d)
	f.setFailRoot(false, true)
	it, msg := startComment("e1")
	d.send(it, msg)
	c := autoConv(t, eng)
	if c == nil || c.RootPending == nil {
		t.Fatalf("unknown outcome must keep the saved request: %+v", c)
	}
	eng.mu.Lock()
	c.RootPending.First = eng.st.now().Add(-fsRootWindow - time.Minute)
	eng.mu.Unlock()
	f.setFailRoot(false, false)
	f.mu.Lock()
	f.history = nil // the original is not reachable; pages come back empty
	f.mu.Unlock()
	f.setMoreHistory(true) // every page claims has_more, never proven absent
	logs := captureProgressLogs(t, hub)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "超窗翻页上限"})
	select {
	case r := <-f.roots:
		t.Fatalf("resend past the uuid window: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	if c = autoConv(t, eng); c.Root != "" || c.RootPending == nil || c.RootPending.Key == "" || c.RootPending.Content == "" {
		t.Fatalf("cap-exhausted request must stay untouched: %+v", c)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), "翻页达到上限") {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "翻页达到上限") {
		t.Fatalf("cap exhaustion must log its own diagnosis: %q", logs.String())
	}
	if strings.Contains(logs.String(), "核对未找到原消息") {
		t.Fatalf("cap exhaustion must not log a clean no-match: %q", logs.String())
	}
}

func TestAutoRootMissingMessageIDKeepsRequest(t *testing.T) {
	// A response whose receipt is unusable (missing message id, malformed
	// body, HTTP 5xx) may still have created the topic: the saved request
	// and its uuid stay so a retry dedups against the original send.
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng := newSocketHub(t, f, t.TempDir(), d)
	f.setRootID("")
	it, msg := startComment("e1")
	d.send(it, msg)
	var key string
	if c := autoConv(t, eng); c == nil || c.Root != "" || c.RootPending == nil || c.RootPending.Key == "" {
		t.Fatalf("missing message id must keep the saved request: %+v", c)
	} else {
		key = c.RootPending.Key
	}
	// The provider dedups by uuid, so the next attempt reuses it once the
	// echo is fixed and then binds the echoed id.
	f.setRootID("om_fixed")
	d.send(it, protocol.Comment{Role: "server", RequestID: "e2", Text: "再次通知"})
	if got := f.waitRoot(t); got.uuid != replyUUID(key) {
		t.Fatalf("retry uuid %q, want %q", got.uuid, replyUUID(key))
	}
	f.waitReply(t)
	if c := autoConv(t, eng); c == nil || c.Root != "om_fixed" || c.RootPending != nil {
		t.Fatalf("binding after echo fix: %+v", c)
	}
	// Drain the root records of the earlier sends before asserting that no
	// later notice re-anchors.
	drainRoots(f)
	// A transient reply failure after the root is bound must not unbind or
	// re-anchor the topic.
	f.setFailReply(true)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e3", Text: "临时失败"})
	select {
	case r := <-f.roots:
		t.Fatalf("transient reply failure re-anchored: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	f.setFailReply(false)
	d.send(it, protocol.Comment{Role: "server", RequestID: "e4", Text: "恢复后通知"})
	if got := f.waitReply(t); got.rootID != "om_fixed" {
		t.Fatalf("after reply recovery root %q", got.rootID)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("late duplicate anchor: %+v", r)
	default:
	}
	if c := autoConv(t, eng); c.Root != "om_fixed" || c.RootPending != nil {
		t.Fatalf("binding after transient failures: %+v", c)
	}
}

func TestAutoRootOpensDespiteOriginalDemandTopic(t *testing.T) {
	// #1142: an original demand-topic binding never blocks or hosts the
	// dedicated topic — not even when its proposer filter would have
	// rejected the notice. The unified rule opens exactly one auto topic in
	// the bound group and the demand topics stay silent.
	f := newFakeFeishu("fs-secret-xyz")
	d := &notifyDesk{mockDesk: newMockDesk()}
	_, eng := newSocketHub(t, f, t.TempDir(), d)
	eng.mu.Lock()
	o := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_orig", "ou_owner"), "demo", "oc_other")
	o.Root, o.IssueID = "om_orig", "5"
	// A second original topic in the bound chat whose proposer is empty is
	// equally not a target; it does not block the anchor either.
	n := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_orig2", ""), "demo", "oc_g")
	n.Root, n.IssueID = "om_orig2", "5"
	eng.mu.Unlock()
	it, msg := startComment("e1")
	d.send(it, msg)
	root := f.waitRoot(t)
	if root.chat != "oc_g" || !strings.Contains(root.text, "#5") {
		t.Fatalf("root %+v", root)
	}
	if got := f.waitReply(t); got.rootID != "om_root" {
		t.Fatalf("reply %+v", got)
	}
	// Exactly one auto topic exists for the issue.
	count := 0
	eng.mu.Lock()
	for _, c := range eng.st.st.Convs {
		if c.Auto && c.IssueID == "5" {
			count++
		}
	}
	eng.mu.Unlock()
	if count != 1 {
		t.Fatalf("exactly one dedicated topic expected, got %d", count)
	}
}

func TestAutoRootPermissions(t *testing.T) {
	f := newFakeFeishu("fs-secret-xyz")
	cfg := Config{Feishu: FeishuConfig{socketChat: "oc_g", BaseURL: f.server(t).URL, AppID: "cli_x", AppSecret: f.secret, Project: "demo", Approvers: []string{"ou_b"}}}
	eng, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := newFeishuHub(eng, cfg.Feishu)
	eng.mu.Lock()
	c := fsOwnedConv(eng, fsAutoUser, "demo", "oc_g")
	c.Auto, c.Root, c.IssueID = true, "om_root", "541"
	eng.mu.Unlock()

	sign := func(action string) cardBind {
		return cardBind{App: "cli_x", Project: "demo", Issue: "541", Root: "om_root",
			Status: "approval", Head: "h1", Action: action}.signed(f.secret)
	}
	if msg := h.reject("ou_a", "oc_g", sign("reply"), "补充说明"); msg != "" {
		t.Fatalf("allowed member reply denied: %s", msg)
	}
	if msg := h.reject("ou_a", "oc_g", cardBind{App: "cli_x", Project: "demo", Issue: "541", Root: "om_root",
		Status: "needs_input", Head: "h1", Action: "resume"}.signed(f.secret), ""); msg != "" {
		t.Fatalf("allowed member resume denied: %s", msg)
	}
	if msg := h.reject("ou_b", "oc_g", sign("approve"), ""); msg != "" {
		t.Fatalf("approver denied: %s", msg)
	}
	if msg := h.reject("ou_a", "oc_g", sign("approve"), ""); !strings.Contains(msg, "审批名单") {
		t.Fatalf("non-approver approve: %q", msg)
	}
	if msg := h.reject("ou_a", "oc_g", cardBind{App: "cli_x", Project: "demo", Issue: "541", Root: "om_root",
		Status: "approval", Head: "h1", Action: "reply", Sig: "forged"}, "x"); msg == "" {
		t.Fatal("forged signature accepted")
	}
	// A non-auto original topic still requires its original proposer.
	eng.mu.Lock()
	o := fsOwnedConv(eng, fsIdentity(fsChatGrp, "oc_g", "om_orig", "ou_owner"), "demo", "oc_g")
	o.Root, o.IssueID = "om_orig", "541"
	eng.mu.Unlock()
	bind := cardBind{App: "cli_x", Project: "demo", Issue: "541", Root: "om_orig",
		Status: "approval", Head: "h1", Action: "reply"}.signed(f.secret)
	if msg := h.reject("ou_a", "oc_g", bind, "x"); !strings.Contains(msg, "原提出人") {
		t.Fatalf("non-owner on original topic: %q", msg)
	}
	if msg := h.reject("ou_owner", "oc_g", bind, "x"); msg != "" {
		t.Fatalf("original proposer denied: %s", msg)
	}
}
