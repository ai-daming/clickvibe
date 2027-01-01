package connector

// #1144 regression: a message posted inside an issue's dedicated Feishu
// auto topic (conv.Auto && conv.IssueID != "") goes straight to the Server
// desk as one issue comment — Intake is never called. Ordinary and
// historical demand topics keep their Intake discussion round. Replays of
// the same Feishu message id dedupe, failed and unknown desk receipts give
// a bounded user-visible failure without ever falling back to Intake, and
// plain text never triggers an approval action.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// intakeStub is a real local HTTP intake boundary that records every
// discuss call it receives and always answers 503: enough to prove at the
// transport boundary which topic reached Intake and which never did.
type intakeStub struct {
	mu   sync.Mutex
	hits int
}

func (s *intakeStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

func newAutoFeishuTest(t *testing.T) (*feishuTest, *intakeStub) {
	t.Helper()
	stub := &intakeStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/discuss", func(w http.ResponseWriter, _ *http.Request) {
		stub.mu.Lock()
		stub.hits++
		stub.mu.Unlock()
		http.Error(w, "intake unavailable", http.StatusServiceUnavailable)
	})
	intakeSrv := httptest.NewServer(mux)
	t.Cleanup(intakeSrv.Close)

	ft := &feishuTest{t: t, desk: newMockDesk(), feishu: newFakeFeishu("fs-secret-xyz")}
	ft.desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "demo-1", Title: "登录页"}, Status: "running"})
	// The registry and token come from the standard intake fixture; only
	// the discuss endpoint points at the recording stub.
	cfg := testIntake(t, draftScript("？"))
	cfg.DataDir = t.TempDir()
	cfg.Intake = Endpoint{URL: intakeSrv.URL, Timeout: 10}
	cfg.Feishu = FeishuConfig{
		BaseURL: ft.feishu.server(t).URL, AppID: "cli_x", AppSecret: ft.feishu.secret, VerificationToken: "vtok-1",
		Project: "demo", AllowedUsers: []string{"ou_a", "ou_b", "ou_app", "ou_c"}, Approvers: []string{"ou_app"},
	}
	eng, err := newEngine(ft.desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	ft.eng = eng
	ft.hub = newFeishuHub(eng, cfg.Feishu)
	muxFeishu := http.NewServeMux()
	muxFeishu.Handle("/feishu/webhook", ft.hub)
	ft.srv = httptest.NewServer(muxFeishu)
	t.Cleanup(ft.srv.Close)
	// Message workers finish after the webhook already answered: drain the
	// hub before assertions and before the managed TempDir goes away.
	drainHub(t, ft.hub)
	t.Cleanup(func() { drainHub(t, ft.hub) })
	return ft, stub
}

// drainHub waits until no inbound work is queued or in flight.
func drainHub(t *testing.T, h *feishuHub) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !h.idle() {
		if time.Now().After(deadline) {
			t.Fatalf("hub did not drain: %d in flight, %d queued", h.inflight.Load(), len(h.queue))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// seedAutoConv plants one dedicated auto topic conversation with the real
// persisted record shape ensureAutoRoot writes (fsAutoUser owner, trusted
// bot attribution): the binding an inbound message must match exactly to
// take the direct desk-comment path.
func seedAutoConv(t *testing.T, ft *feishuTest, chat, root, openID, issue string) *conversation {
	t.Helper()
	ft.eng.mu.Lock()
	defer ft.eng.mu.Unlock()
	c := fsOwnedConv(ft.eng, fsAutoUser, ft.eng.cfg.Feishu.Project, chat)
	c.Root, c.IssueID, c.Auto = root, issue, true
	if err := ft.eng.st.save(); err != nil {
		t.Fatalf("save auto conv: %v", err)
	}
	return c
}

// autoEventBody builds one group im.message.receive_v1 webhook body.
func autoEventBody(evtID, msgID, rootID, chatID, text string) string {
	return fsMsgBody(evtID, msgID, rootID, chatID, fsChatGrp, "user", fsOIDA, text)
}

// assertNoIntakeCall fails when the Intake boundary received a call: the
// direct comment path must never reach Intake.
func assertNoIntakeCall(t *testing.T, stub *intakeStub) {
	t.Helper()
	if got := stub.count(); got != 0 {
		t.Fatalf("Intake must not be called for an auto-topic message, got %d discuss calls", got)
	}
}

// TestAutoTopicTextGoesStraightToDesk drives the real webhook boundary: a
// text message in the dedicated auto topic lands as exactly one user
// comment on the desk, with no Intake round and no demand conversation.
func TestAutoTopicTextGoesStraightToDesk(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	before := fsConvCount(t, ft)

	if code := ft.postAndWait(autoEventBody("evt_auto1", "om_in1", root, chat, "登录页复现步骤已补充，请继续")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	assertNoIntakeCall(t, stub)

	if len(ft.desk.comments) != 1 {
		t.Fatalf("want exactly one desk comment, got %+v", ft.desk.comments)
	}
	c := ft.desk.comments[0]
	if c.Role != "user" || c.Text != "登录页复现步骤已补充，请继续" || c.RequestID == "" {
		t.Fatalf("comment fields wrong: %+v", c)
	}
	if len(ft.desk.acts) != 0 || len(ft.desk.actAttempts) != 0 {
		t.Fatalf("a plain comment must never run an approval action: %+v", ft.desk.actAttempts)
	}
	if got := fsConvCount(t, ft); got != before {
		t.Fatalf("the direct path must not create conversations: %d -> %d", before, got)
	}
}

// TestAutoTopicAttachmentReachesDesk: a screenshot posted in the auto topic
// downloads through the shared media path, lands as one comment, and the
// original bytes stay attached to the conversation for the owner.
func TestAutoTopicAttachmentReachesDesk(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	ft.feishu.addMedia("om_att1", "ik_shot", "shot.png", "image/png", fsPNG)

	if code := ft.postAndWait(fsMediaBody("evt_autoatt", "om_att1", root, chat, "group", "image", `{"image_key":"ik_shot"}`)); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	assertNoIntakeCall(t, stub)

	if len(ft.desk.comments) != 1 || ft.desk.comments[0].Text != "[附件]" {
		t.Fatalf("attachment-only message must comment once as [附件], got %+v", ft.desk.comments)
	}
	ft.eng.mu.Lock()
	var atts []Attachment
	for _, m := range ft.eng.st.st.Convs {
		if m.Auto {
			for _, msg := range m.Messages {
				atts = append(atts, msg.Attachments...)
			}
		}
	}
	ft.eng.mu.Unlock()
	if len(atts) != 1 || atts[0].Name != "image.png" {
		t.Fatalf("the original must stay attached to the conversation: %+v", atts)
	}
	b, err := ft.eng.readFile(atts[0])
	if err != nil || string(b) != string(fsPNG) {
		t.Fatalf("attachment bytes: %v %q", err, b)
	}
}

// TestDemandTopicStillGoesToIntake: a historical demand topic bound to an
// issue (the weak #1142 association, no Auto flag) keeps its Intake
// discussion round and never writes a desk comment.
func TestDemandTopicStillGoesToIntake(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_demand", "om_demand_root"
	bindDemandTopic(t, ft.hub, chat, root, "ou_a", "demo-1")

	if code := ft.postAndWait(autoEventBody("evt_demand1", "om_dem1", root, chat, "再看一下这个需求的范围")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	rep := ft.feishu.waitReply(t)
	if got := stub.count(); got != 1 {
		t.Fatalf("the demand topic must reach Intake exactly once, got %d discuss calls; reply %q", got, rep.text)
	}
	if rep.rootID != root {
		t.Fatalf("reply must land in the demand topic, got %q", rep.rootID)
	}
	if len(ft.desk.comments) != 0 {
		t.Fatalf("a demand-topic message must never write a desk comment: %+v", ft.desk.comments)
	}
}

// TestAutoTopicReplayDedupesByMsgID: the same Feishu message delivered
// twice under different event ids writes exactly one comment.
func TestAutoTopicReplayDedupesByMsgID(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")

	for i := 0; i < 2; i++ {
		if code := ft.postAndWait(autoEventBody("evt_replay_"+string(rune('a'+i)), "om_same", root, chat, "同一条消息的事件重放")); code != http.StatusOK {
			t.Fatalf("webhook rejected delivery %d: %d", i, code)
		}
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.commentAttempts) != 1 || len(ft.desk.comments) != 1 {
		t.Fatalf("a replayed message must write exactly one comment: attempts=%d comments=%+v",
			len(ft.desk.commentAttempts), ft.desk.comments)
	}
}

// TestAutoTopicCommentFailureNoIntakeFallback: a definite desk write
// failure gives the topic a bounded failure reply, keeps Intake out of it,
// and does not report success.
func TestAutoTopicCommentFailureNoIntakeFallback(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	ft.desk.commentErr = failStatus(500, "comment", "desk 写入被拒绝")

	if code := ft.postAndWait(autoEventBody("evt_fail1", "om_fail1", root, chat, "这次写入应当失败")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	rep := ft.feishu.waitReply(t)
	if !strings.Contains(rep.text, "处理失败") {
		t.Fatalf("the topic must see a failure notice, got %q", rep.text)
	}
	if got := stub.count(); got != 0 {
		t.Fatalf("a failed comment must never fall back to Intake, got %d discuss calls", got)
	}
	if len(ft.desk.commentAttempts) != 1 || len(ft.desk.comments) != 0 {
		t.Fatalf("the failed write must stay a failure: attempts=%d comments=%+v",
			len(ft.desk.commentAttempts), ft.desk.comments)
	}
	// The bounded diagnostic is on the audit ledger with the desk cause.
	found := false
	for _, e := range ft.desk.auditSnapshot() {
		if e.Audit != nil && strings.Contains(e.Audit.Reason, "desk 写入被拒绝") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the bounded redacted cause must be audited")
	}
	// The failure notice must quote the verified not-written fact, not the
	// web request_id retry rule.
	if strings.Contains(rep.text, "request_id") || !strings.Contains(rep.text, "可原样重发") {
		t.Fatalf("the verified not-written wording must reach the topic: %q", rep.text)
	}
	// The verified not-written outcome is actually resendable: once the
	// desk recovers, a new message through the real webhook entry lands as
	// exactly one comment — the earlier attempt contributed nothing.
	ft.desk.mu.Lock()
	ft.desk.commentErr = nil
	ft.desk.mu.Unlock()
	if code := ft.postAndWait(autoEventBody("evt_fail2", "om_fail2", root, chat, "重发：这次写入应当成功")); code != http.StatusOK {
		t.Fatalf("webhook rejected resend: %d", code)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.commentAttempts) != 2 || len(ft.desk.comments) != 1 ||
		ft.desk.comments[0].Text != "重发：这次写入应当成功" {
		t.Fatalf("the resend must land exactly once after recovery: attempts=%d comments=%+v",
			len(ft.desk.commentAttempts), ft.desk.comments)
	}
}

// TestAutoTopicUnknownReceiptReconcilesWithoutRewrite: the desk processed
// the comment but the caller never learned it. The same message replayed
// after the desk recovers must reconcile against the discussion and never
// write a second comment.
func TestAutoTopicUnknownReceiptReconcilesWithoutRewrite(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	ft.desk.commentErr = failStatus(503, "comment", "网关超时")
	ft.desk.commentFailAfterWrite = true

	if code := ft.postAndWait(autoEventBody("evt_unknown1", "om_unk1", root, chat, "结果未知的写入")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.comments) != 1 {
		t.Fatalf("the desk holds the comment, got %+v", ft.desk.comments)
	}
	// The desk recovers; the event replays.
	ft.desk.mu.Lock()
	ft.desk.commentErr, ft.desk.commentFailAfterWrite = nil, false
	ft.desk.mu.Unlock()
	if code := ft.postAndWait(autoEventBody("evt_unknown2", "om_unk1", root, chat, "结果未知的写入")); code != http.StatusOK {
		t.Fatalf("webhook rejected replay: %d", code)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.commentAttempts) != 1 || len(ft.desk.comments) != 1 {
		t.Fatalf("reconciliation must never rewrite: attempts=%d comments=%+v",
			len(ft.desk.commentAttempts), ft.desk.comments)
	}
}

// TestAutoTopicUnknownWordingLongCauseKeepsGuidance (#1144 regression):
// the unknown-outcome notice puts the verify-before-resend guidance before
// the desk cause, because the final topic notice clips the whole line to
// one bounded redacted message. With a desk read failure long enough to
// fill that budget on its own, the guidance must still reach the topic in
// full, the cause must stay redacted and bounded, Intake must stay out,
// and nothing may be reported as delivered.
func TestAutoTopicUnknownWordingLongCauseKeepsGuidance(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	long := strings.Repeat("工单读取失败：网关持续超时。", 30) + "token=fs-secret-xyz"
	ft.desk.commentErr = failStatus(503, "comment", "写入被网关拒绝")
	ft.desk.itemErr = failStatus(503, "desk", long)

	if code := ft.postAndWait(autoEventBody("evt_long1", "om_long1", root, chat, "未知结果长原因")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	rep := ft.feishu.waitReply(t)
	for _, want := range []string{"结果未知", "核对同一工单的评论", "确认没有送达后再重发", "确认前请勿重发以免重复"} {
		if !strings.Contains(rep.text, want) {
			t.Fatalf("the verify-and-resend guidance must reach the topic even behind a long desk cause, missing %q: %q", want, rep.text)
		}
	}
	if strings.Contains(rep.text, "fs-secret-xyz") || strings.Contains(rep.text, "token=abc") {
		t.Fatalf("the diagnostic must stay redacted: %q", rep.text)
	}
	if n := len([]rune(rep.text)); n > dialog.MaxCauseRunes+len("处理失败：") {
		t.Fatalf("the failure notice must stay bounded, got %d runes: %q", n, rep.text)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.comments) != 0 {
		t.Fatalf("nothing must land while the desk is down: %+v", ft.desk.comments)
	}
	if got := len(ft.desk.commentAttempts); got != 1 {
		t.Fatalf("want exactly one write attempt, got %d", got)
	}
}

// TestAutoTopicUnconfirmableThenRetry: the write outcome stays unknown and
// cannot be checked either — the topic gets the explicit unconfirmed +
// retry wording; a later replay after the desk recovers (still nothing on
// the desk) completes the original write exactly once.
func TestAutoTopicUnconfirmableThenRetry(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	ft.desk.commentErr = failStatus(503, "comment", "网关超时")
	ft.desk.itemErr = failStatus(503, "desk", "无法核对")

	if code := ft.postAndWait(autoEventBody("evt_unc1", "om_unc1", root, chat, "无法核对的写入")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	rep := ft.feishu.waitReply(t)
	if !strings.Contains(rep.text, "结果未知") || !strings.Contains(rep.text, "核对同一工单的评论") || !strings.Contains(rep.text, "重发") || strings.Contains(rep.text, "request_id") {
		t.Fatalf("the topic must be told the delivery is unconfirmed and how to verify before resending: %q", rep.text)
	}
	if got := stub.count(); got != 0 {
		t.Fatalf("an unconfirmed comment must never fall back to Intake, got %d discuss calls", got)
	}
	if len(ft.desk.comments) != 0 {
		t.Fatalf("nothing must land while the desk is down: %+v", ft.desk.comments)
	}
	// The desk recovers. A platform replay of the same MsgID is deduped at
	// webhook admission, so the retry reaches the engine the way a restored
	// queue entry does: the same message identity through the same entry
	// point. The pending send ledger reconciles and completes the original
	// write exactly once.
	ft.desk.mu.Lock()
	ft.desk.commentErr, ft.desk.itemErr = nil, nil
	ft.desk.mu.Unlock()
	turn, err := ft.eng.TalkByFeishuIssue(context.Background(),
		FeishuRef{Chat: chat, Root: root, OpenID: "ou_a", MsgID: "om_unc1"},
		"ou_a", "无法核对的写入")
	if err != nil {
		t.Fatalf("the retried write must succeed once the desk recovers: %v", err)
	}
	if turn.Item == nil || turn.Item.Issue.ID != "demo-1" {
		t.Fatalf("the retry must return the desk item: %+v", turn.Item)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.commentAttempts) != 2 || len(ft.desk.comments) != 1 {
		t.Fatalf("the retry must complete the original write once: attempts=%d comments=%+v",
			len(ft.desk.commentAttempts), ft.desk.comments)
	}
}

// postAndWait sends one webhook event and waits until its inbound work
// finished, so assertions read settled state, not racing workers.
func (ft *feishuTest) postAndWait(body string) int {
	ft.t.Helper()
	code, _ := ft.postEvent(body)
	drainHub(ft.t, ft.hub)
	return code
}

// TestAutoTopicOldUserBindingCannotShadow: a legacy per-user binding (the
// conversation index has no explicit root comparison) and even a same-topic
// weak demand association must never shadow or answer for the persisted
// dedicated topic. Only the exact Auto record takes the desk path.
func TestAutoTopicOldUserBindingCannotShadow(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	// The weak demand association bound to the exact same (chat, root): a
	// per-user or first-match traversal would return this record instead.
	bindDemandTopic(t, ft.hub, chat, root, "ou_a", "demo-1")

	if code := ft.postAndWait(autoEventBody("evt_shadow1", "om_shadow1", root, chat, "旧绑定不得覆盖专属话题")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.comments) != 1 || ft.desk.comments[0].Text != "旧绑定不得覆盖专属话题" {
		t.Fatalf("the dedicated topic must answer exactly once, got %+v", ft.desk.comments)
	}
}

// TestAutoTopicBindingBoundaries: the exact-match resolver refuses to
// answer for a record of another bot, another project or another root —
// none of them may write a desk comment.
func TestAutoTopicBindingBoundaries(t *testing.T) {
	ft, _ := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")

	ctx := context.Background()
	// Another bot: the record on file is not routable by this app.
	ft.eng.mu.Lock()
	for _, c := range ft.eng.st.st.Convs {
		if c.Auto {
			c.Bot = "cli_other"
		}
	}
	ft.eng.mu.Unlock()
	if _, err := ft.eng.TalkByFeishuIssue(ctx, FeishuRef{Chat: chat, Root: root, OpenID: "ou_a", MsgID: "om_b1"}, "ou_a", "x"); err == nil {
		t.Fatal("another bot's dedicated record must never answer")
	}
	// Restore the bot, then move the record to another project.
	ft.eng.mu.Lock()
	for _, c := range ft.eng.st.st.Convs {
		if c.Auto {
			c.Bot = ft.eng.cfg.Feishu.AppID
			c.Project = "other"
		}
	}
	ft.eng.mu.Unlock()
	if _, err := ft.eng.TalkByFeishuIssue(ctx, FeishuRef{Chat: chat, Root: root, OpenID: "ou_a", MsgID: "om_b2"}, "ou_a", "x"); err == nil {
		t.Fatal("another project's dedicated record must never answer")
	}
	// Restore the project, then address another root.
	ft.eng.mu.Lock()
	for _, c := range ft.eng.st.st.Convs {
		if c.Auto {
			c.Project = ft.eng.cfg.Feishu.Project
		}
	}
	ft.eng.mu.Unlock()
	if _, err := ft.eng.TalkByFeishuIssue(ctx, FeishuRef{Chat: chat, Root: "om_other", OpenID: "ou_a", MsgID: "om_b3"}, "ou_a", "x"); err == nil {
		t.Fatal("another root must never reach this dedicated record")
	}
	if len(ft.desk.comments) != 0 {
		t.Fatalf("no boundary probe may write a comment: %+v", ft.desk.comments)
	}
	// The sender outside the whitelist is refused at webhook admission and
	// can never write a desk comment through the topic.
	if code := ft.postAndWait(strings.Replace(autoEventBody("evt_b4", "om_b4", root, chat, "局外人"), fsOIDA, `{"open_id":"ou_stranger"}`, 1)); code != http.StatusForbidden {
		t.Fatalf("non-whitelisted sender must be refused: %d", code)
	}
	if len(ft.desk.comments) != 0 {
		t.Fatalf("a non-whitelisted sender must never write a comment: %+v", ft.desk.comments)
	}
}

// TestAutoTopicWrittenButUnverifiable: the desk processed the comment but
// the receipt was lost and the desk cannot be read either. The topic gets
// the explicit unconfirmed wording (verify on the issue or ask the team,
// resend only after nothing arrived), Intake stays out, and once the desk
// recovers the pending write completes exactly once — a webhook replay of
// the same MsgID dedupes, so the retry enters like a restored queue entry.
func TestAutoTopicWrittenButUnverifiable(t *testing.T) {
	ft, stub := newAutoFeishuTest(t)
	const chat, root = "oc_auto", "om_anchor"
	seedAutoConv(t, ft, chat, root, "ou_a", "demo-1")
	ft.desk.commentErr = failStatus(503, "comment", "网关超时")
	ft.desk.commentFailAfterWrite = true
	ft.desk.itemErr = failStatus(503, "desk", "无法核对")

	if code := ft.postAndWait(autoEventBody("evt_wu1", "om_wu1", root, chat, "写入成功但回执丢失且无法核对")); code != http.StatusOK {
		t.Fatalf("webhook rejected: %d", code)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.comments) != 1 {
		t.Fatalf("the desk holds the comment, got %+v", ft.desk.comments)
	}
	rep := ft.feishu.waitReply(t)
	if !strings.Contains(rep.text, "处理失败") || !strings.Contains(rep.text, "结果未知") ||
		!strings.Contains(rep.text, "核对同一工单的评论") || strings.Contains(rep.text, "request_id") {
		t.Fatalf("the topic must be told to verify before resending: %q", rep.text)
	}
	// The desk recovers; the retry enters through the engine like a
	// restored queue entry. The pending ledger reconciles against the
	// discussion and never writes a second comment.
	ft.desk.mu.Lock()
	ft.desk.commentErr, ft.desk.commentFailAfterWrite, ft.desk.itemErr = nil, false, nil
	ft.desk.mu.Unlock()
	if _, err := ft.eng.TalkByFeishuIssue(context.Background(),
		FeishuRef{Chat: chat, Root: root, OpenID: "ou_a", MsgID: "om_wu1"}, "ou_a", "写入成功但回执丢失且无法核对"); err != nil {
		t.Fatalf("the recovered write must reconcile: %v", err)
	}
	assertNoIntakeCall(t, stub)
	if len(ft.desk.commentAttempts) != 1 || len(ft.desk.comments) != 1 {
		t.Fatalf("reconciliation must never rewrite: attempts=%d comments=%+v",
			len(ft.desk.commentAttempts), ft.desk.comments)
	}
}
