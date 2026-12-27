package connector

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func auditSnapshot(t *testing.T, d *mockDesk) []protocol.Event {
	t.Helper()
	return d.auditSnapshot()
}

func waitAudit(t *testing.T, d *mockDesk, match func(protocol.Event) bool) protocol.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, e := range auditSnapshot(t, d) {
			if e.Audit != nil && match(e) {
				return e
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for audit event; got %+v", auditSnapshot(t, d))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func countAudit(d *mockDesk, match func(protocol.Event) bool) int {
	n := 0
	for _, e := range d.auditSnapshot() {
		if e.Audit != nil && match(e) {
			n++
		}
	}
	return n
}

// Every observed Feishu entry, routing decision, reply segment receipt and
// duplicate callback lands in the audit trail with the identified actor,
// platform message id and correlation key; a replay records one dedup fact
// and never posts a second message.
func TestFeishuAuditReceiveRouteSegmentsAndDedup(t *testing.T) {
	long := strings.Repeat("正文字符", 1200)
	ft := newFeishuTest(t, `{"title":"长草稿","body":`+mustJSON(t, long)+`}`, nil)
	body := fsMsgBody("evt-l1", "om-l1", "", "oc-l", "p2p", "user", fsOIDA, "写一个长需求")
	if res, _ := ft.postEvent(body); res != 200 {
		t.Fatalf("post: %d", res)
	}
	segments := 0
	for {
		req := ft.feishu.waitReply(t)
		segments++
		if strings.Contains(req.text, "可以继续讨论") {
			break
		}
		if segments > 20 {
			t.Fatal("too many segments")
		}
	}
	recv := waitAudit(t, ft.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_webhook" && e.Audit.Outcome == "enqueued"
	})
	if recv.Project != "demo" || recv.Audit.Actor != "feishu:ou_a" || recv.Audit.RequestID != "evt-l1" ||
		recv.Audit.MessageID != "om-l1" || recv.Audit.Source != "feishu" || recv.Role != "connector" ||
		recv.Agent != "feishu" || recv.Kind != "channel" {
		t.Fatalf("receive audit lost facts: %+v audit=%+v", recv, recv.Audit)
	}
	route := waitAudit(t, ft.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_route" && e.Audit.Outcome == "discussion"
	})
	if route.Project != "demo" || route.Issue != "" || route.Audit.Actor != "feishu:ou_a" || route.Audit.MessageID != "om-l1" {
		t.Fatalf("route audit lost facts: %+v audit=%+v", route, route.Audit)
	}
	for i := 0; i < segments; i++ {
		got := waitAudit(t, ft.desk, func(e protocol.Event) bool {
			return e.Audit.Entry == "reply_segment" && e.Audit.Outcome == "sent" &&
				strings.HasPrefix(e.Audit.RequestID, "feishu-om-l1")
		})
		if got.Audit.MessageID != "om_reply" || got.Audit.Outcome != "sent" ||
			!strings.Contains(got.Audit.Effect, "segment ") {
			t.Fatalf("segment audit lost receipt: %+v audit=%+v", got, got.Audit)
		}
	}
	// Duplicate redelivery: acknowledged as dedup, recorded once even when
	// the platform repeats it, and no new message is posted.
	if res, raw := ft.postEvent(body); res != 200 || !strings.Contains(string(raw), `"dedup":true`) {
		t.Fatalf("duplicate: %d %s", res, raw)
	}
	waitAudit(t, ft.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_webhook" && e.Audit.Outcome == "dedup"
	})
	beforeReplies := ft.feishu.replyLandedCount()
	if res, _ := ft.postEvent(body); res != 200 {
		t.Fatalf("second duplicate: %d", res)
	}
	if n := countAudit(ft.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_webhook" && e.Audit.Outcome == "dedup" &&
			e.Audit.RequestID == "evt-l1" && e.Audit.MessageID == "om-l1"
	}); n != 1 {
		t.Fatalf("repeated duplicate callback recorded %d times, want one idempotent fact", n)
	}
	select {
	case r := <-ft.feishu.replies:
		t.Fatalf("duplicate callback posted another message: %+v", r)
	case <-time.After(250 * time.Millisecond):
	}
	if ft.feishu.replyLandedCount() != beforeReplies {
		t.Fatal("duplicate callback changed landed reply count")
	}
	// Unauthorized sender is explicitly refused and recorded with the known
	// actor/message facts but no guessed issue or conversation.
	if res, _ := ft.postEvent(fsMsgBody("evt-u1", "om-u1", "", "oc-l", "p2p", "user", `{"open_id":"ou_stranger"}`, "hi")); res != http.StatusForbidden {
		t.Fatalf("unauthorized: %d", res)
	}
	rej := waitAudit(t, ft.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_webhook" && e.Audit.Outcome == "rejected"
	})
	if rej.Audit.Actor != "feishu:ou_stranger" || rej.Audit.MessageID != "om-u1" || rej.Audit.Reason == "" {
		t.Fatalf("reject audit lost facts: %+v", rej.Audit)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The reply lands on the platform but its HTTP response is lost: the audit
// records one unconfirmed segment with the bounded redacted cause, the
// process does not retry, and no duplicate message is posted.
func TestFeishuAuditReplyUnknownOutcomeNoRetry(t *testing.T) {
	ft := newFeishuTest(t, `？`, nil)
	ft.feishu.setDropReply(true)
	if res, _ := ft.postEvent(fsMsgBody("evt-drop", "om-drop", "", "oc-drop", "p2p", "user", fsOIDA, "你好")); res != 200 {
		t.Fatalf("post: %d", res)
	}
	if rep := ft.feishu.waitReply(t); !strings.Contains(rep.text, "？") {
		t.Fatalf("reply did not land: %+v", rep)
	}
	ev := waitAudit(t, ft.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "reply_segment" && e.Audit.Outcome == "unconfirmed"
	})
	if ev.Audit.MessageID != "" || ev.Audit.Reason == "" || ev.Audit.RequestID != "feishu-om-drop" {
		t.Fatalf("unknown outcome must be visible without a fabricated receipt: %+v", ev.Audit)
	}
	if strings.Contains(ev.Audit.Reason, ft.feishu.secret) || strings.Contains(ev.Audit.Reason, "tok-fs-test") {
		t.Fatalf("unconfirmed cause leaked credentials: %q", ev.Audit.Reason)
	}
	time.Sleep(150 * time.Millisecond)
	if n := ft.feishu.replyLandedCount(); n != 1 {
		t.Fatalf("unknown outcome triggered a duplicate send: landed=%d", n)
	}
}

// Card sends and every in-place result version carry the platform message id
// and exact card version; duplicate and stale callbacks are distinct audit
// outcomes and never write the desk twice.
func TestFeishuAuditCardVersionsDuplicateAndStale(t *testing.T) {
	fake := newCardFake()
	dir := t.TempDir()
	h, desk := newCardHub(t, fake, dir)
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"},
		Status: "approval", PR: protocol.PR{Branch: "cv/d1", Head: "h1full", Base: "b1"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	card := waitChan(t, fake.cards)
	buttons := cardButtons(t, card.cardRaw)
	sent := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_send" && e.Audit.Outcome == "sent"
	})
	if sent.Audit.MessageID != card.msgID || sent.Candidate != "h1full" || sent.Audit.RequestID != "k1/actions" ||
		sent.Audit.Version == "" || sent.Project != "demo" || sent.Issue != "d1" {
		t.Fatalf("card send receipt lost: %+v audit=%+v", sent, sent.Audit)
	}
	if resp := h.handleCardAction(cardEvent(t, "ev-a1", "cli_card", "oc_g", "om_c1", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	waitChan(t, fake.patches)
	waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_patch" && e.Audit.Outcome == "confirmed"
	})
	acc := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_card_callback" && e.Audit.Outcome == "accepted" && e.Audit.RequestID == "om_c1"
	})
	if acc.Audit.Actor != "feishu:ou_app" || acc.Audit.MessageID != "om_c1" || acc.Candidate != "h1full" ||
		acc.Audit.Version != "" || acc.Audit.Source != "feishu" || acc.Issue != "d1" {
		t.Fatalf("callback audit lost facts: %+v", acc.Audit)
	}
	respEv := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_response" && e.Audit.RequestID == "om_c1"
	})
	if respEv.Audit.Outcome != "returned" || respEv.Audit.Version == "" || respEv.Audit.MessageID != "om_c1" {
		t.Fatalf("processing card version not recorded: %+v", respEv.Audit)
	}
	actEv := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_action" && e.Audit.RequestID == "om_c1" && e.Audit.Outcome == "accepted"
	})
	if actEv.Audit.Actor != "feishu:ou_app" || actEv.Candidate != "h1full" ||
		!strings.Contains(actEv.Audit.Effect, "已批准当前候选") {
		t.Fatalf("action outcome audit lost facts: %+v", actEv.Audit)
	}
	patchEv := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_patch" && e.Audit.MessageID == "om_c1" && e.Audit.Outcome == "confirmed"
	})
	if patchEv.Audit.Version == "" || patchEv.Candidate != "h1full" || patchEv.Audit.RequestID != "om_c1" {
		t.Fatalf("patch version lost: %+v", patchEv.Audit)
	}
	// Replaying the same event, then the same card message under a new
	// callback id: both dedup, no second desk action or patch.
	beforeActs := len(waitActs(t, desk, 1))
	for i, tt := range []struct{ eventID, msgID string }{{"ev-a1", "om_c1"}, {"ev-a2", "om_c1"}} {
		if resp := h.handleCardAction(cardEvent(t, tt.eventID, "cli_card", "oc_g", tt.msgID, "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "已提交过") {
			t.Fatalf("duplicate %d: %+v", i, resp)
		}
	}
	dedup := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_card_callback" && e.Audit.Outcome == "dedup" && e.Audit.RequestID == "om_c1"
	})
	if dedup.Audit.MessageID != "om_c1" || dedup.Audit.Actor != "feishu:ou_app" {
		t.Fatalf("dedup audit lost facts: %+v", dedup.Audit)
	}
	if n := countAudit(desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_card_callback" && e.Audit.Outcome == "dedup" && e.Audit.RequestID == "om_c1"
	}); n != 1 {
		t.Fatalf("repeated duplicates recorded %d audit facts, want 1", n)
	}
	if len(waitActs(t, desk, 1)) != beforeActs {
		t.Fatal("duplicate callback executed another desk action")
	}
	// Candidate moved after the card was sent: the stale click is a distinct
	// rejected audit fact with the seen head, and performs no action.
	patchItem(t, desk, "demo", "d1", func(it *protocol.Item) { it.PR.Head = "h2full" })
	if resp := h.handleCardAction(cardEvent(t, "ev-stale", "cli_card", "oc_g", "om_c2", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale toast: %+v", resp)
	}
	staleCard := waitChan(t, fake.patches)
	checkReadOnlyCard(t, staleCard.cardRaw)
	for _, w := range []string{"#d1", "候选已更新", "操作未执行"} {
		if !strings.Contains(staleCard.cardRaw, w) {
			t.Fatalf("stale refusal card must contain %q: %s", w, staleCard.cardRaw)
		}
	}
	for _, a := range []string{"已进入合并队列", "已批准，已进入合并队列", "card-secret", "vtok-card"} {
		if strings.Contains(staleCard.cardRaw, a) {
			t.Fatalf("stale refusal card must not contain %q: %s", a, staleCard.cardRaw)
		}
	}
	stale := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_action" && e.Audit.Outcome == "rejected" && e.Audit.MessageID == "om_c2"
	})
	if stale.Candidate != "h1full" || !strings.Contains(stale.Audit.Reason, "候选已更新") ||
		stale.Audit.Version != "" || stale.Audit.RequestID != "om_c2" {
		t.Fatalf("stale refusal must carry the seen candidate/reason: %+v", stale.Audit)
	}
	for _, field := range []string{stale.Audit.Reason, stale.Audit.Effect} {
		for _, a := range []string{"card-secret", "vtok-card", "\n"} {
			if strings.Contains(field, a) {
				t.Fatalf("stale refusal audit leaked %q: %+v", a, stale.Audit)
			}
		}
	}
	if len(waitActs(t, desk, 1)) != beforeActs {
		t.Fatal("stale click executed a desk action")
	}
	// Restart: the persisted dedup still refuses the same click and adds a
	// dedup record on the new process, never a second action or patch.
	h2, desk2 := newCardHub(t, fake, dir)
	cardItem(t, desk2, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "approval",
		PR: protocol.PR{Head: "h2full", Base: "b1"}})
	if resp := h2.handleCardAction(cardEvent(t, "ev-a1", "cli_card", "oc_g", "om_c1", "ou_app", bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "error", "已提交过") {
		t.Fatalf("post-restart duplicate: %+v", resp)
	}
	if n := countAudit(desk2, func(e protocol.Event) bool {
		return e.Audit.Entry == "feishu_card_callback" && e.Audit.Outcome == "dedup"
	}); n != 1 {
		t.Fatalf("post-restart duplicate audit: %d", n)
	}
	if len(desk2.acts) != 0 || len(fake.patches) != 0 {
		t.Fatalf("post-restart duplicate executed work: acts=%d patches=%d", len(desk2.acts), len(fake.patches))
	}
}

// A card patch failure keeps its unconfirmed outcome visible (HTTP 503 is an
// unknown outcome, not a definite non-send) and posts one fallback notice
// whose receipt is recorded; the desk action is not repeated.
func TestFeishuAuditCardPatchFailureFallback(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"}, Status: "needs_input"})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	fake.mu.Lock()
	fake.patchFail = true
	fake.mu.Unlock()
	if resp := h.handleCardAction(cardEvent(t, "ev-f1", "cli_card", "oc_g", "om_f1", "ou_a", bindMap(t, buttons["resume"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("resume toast: %+v", resp)
	}
	waitChan(t, fake.patches)
	notice := waitChan(t, fake.replies)
	if !strings.Contains(notice, "已提交恢复请求") {
		t.Fatalf("fallback notice lost result: %q", notice)
	}
	failed := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_patch" && e.Audit.Outcome == "unconfirmed" && e.Audit.MessageID == "om_f1"
	})
	if failed.Audit.Version == "" || failed.Audit.Reason == "" || failed.Audit.RequestID != "card-ev-f1" {
		t.Fatalf("unconfirmed patch lost version/cause: %+v", failed.Audit)
	}
	fallback := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_notice" && e.Audit.Outcome == "sent"
	})
	if fallback.Audit.MessageID == "" || fallback.Audit.RequestID != "cardres-ev-f1" ||
		!strings.Contains(fallback.Audit.Effect, "card patch unconfirmed") {
		t.Fatalf("fallback notice receipt lost: %+v", fallback.Audit)
	}
	if n := countAudit(desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_action" && e.Audit.Outcome == "accepted" && e.Audit.RequestID == "card-ev-f1"
	}); n != 1 {
		t.Fatalf("action accepted audit count %d", n)
	}
	assertActCount(t, desk, 1)
}

// Attachment send failures stay visible with their bounded redacted cause and
// one fallback notice receipt; a successful send preserves the platform reply
// message id. No failed upload is retried.
func TestFeishuAuditAttachmentReceiptsAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failUpload bool
		attempts   *int32
	}{
		{"failure", true, new(int32)},
		{"success", false, new(int32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := tc.attempts
			var notices atomic.Int32
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == fsTokenPath:
					w.Write([]byte(`{"code":0,"tenant_access_token":"fake","expire":3600}`))
				case r.URL.Path == "/open-apis/im/v1/files":
					atomic.AddInt32(attempts, 1)
					if tc.failUpload {
						http.Error(w, "token=secret-cannot-leak", 503)
						return
					}
					w.Write([]byte(`{"code":0,"data":{"file_key":"file_v2_up"}}`))
				case strings.HasSuffix(r.URL.Path, "/reply"):
					var d struct {
						Content string
					}
					if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
						t.Error(err)
					}
					if strings.Contains(d.Content, "未确认送达") {
						notices.Add(1)
						if strings.Contains(d.Content, "secret-cannot-leak") || !strings.Contains(d.Content, "503") {
							t.Error(d.Content)
						}
						w.Write([]byte(`{"code":0,"data":{"message_id":"om_notice"}}`))
						return
					}
					w.Write([]byte(`{"code":0,"data":{"message_id":"om_media_reply"}}`))
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer mock.Close()
			cfg := testConfig(t, "fake")
			cfg.setModel(t, []string{writeScript(t, "note.sh", `cat >/dev/null
curl --noproxy '*' -fsS -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"cv_attach","arguments":{"name":"note.md","content":"hello"}}}' "$CLICKVIBE_MCP" >/dev/null`)})
			cfg.Feishu.BaseURL = mock.URL
			desk := newMockDesk()
			e, err := newEngine(desk, cfg)
			if err != nil {
				t.Fatal(err)
			}
			h := &feishuHub{eng: e, cfg: cfg.Feishu, cli: newFSClient(cfg.Feishu), logf: log.Printf}
			h.process(fsJob{Chat: "oc_a", Root: "om_topic", MsgID: "om_in", Who: "user", Text: "只发附件"})
			if atomic.LoadInt32(attempts) != 1 {
				t.Fatalf("upload attempts = %d, want 1", atomic.LoadInt32(attempts))
			}
			if tc.failUpload {
				fail := waitAudit(t, desk, func(e protocol.Event) bool {
					return e.Audit.Entry == "media_send" && e.Audit.Outcome == "unconfirmed"
				})
				if fail.Audit.RequestID != "feishu-om_in-material-0" || fail.Audit.Reason == "" ||
					strings.Contains(fail.Audit.Reason, "secret-cannot-leak") {
					t.Fatalf("media failure audit lost facts: %+v", fail.Audit)
				}
				notice := waitAudit(t, desk, func(e protocol.Event) bool {
					return e.Audit.Entry == "media_send_notice" && e.Audit.Outcome == "sent"
				})
				if notice.Audit.MessageID != "om_notice" || notice.Audit.RequestID != "feishu-om_in-material-0-notice" {
					t.Fatalf("media notice receipt lost: %+v", notice.Audit)
				}
				if notices.Load() != 1 {
					t.Fatalf("notice count %d", notices.Load())
				}
				return
			}
			ok := waitAudit(t, desk, func(e protocol.Event) bool {
				return e.Audit.Entry == "media_send" && e.Audit.Outcome == "sent"
			})
			if ok.Audit.MessageID != "om_media_reply" || !strings.Contains(ok.Audit.Effect, "file_v2_up") {
				t.Fatalf("media send receipt lost: %+v", ok.Audit)
			}
			if notices.Load() != 0 {
				t.Fatalf("unexpected failure notice: %d", notices.Load())
			}
		})
	}
}

// Each progress/intake card version carries its platform message id and
// content version, and the terminal fold is recorded on the same card.
func TestFeishuAuditCardVersionsProgressAndIntake(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "收集需求"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first progress card: %s", r.kind)
	}
	first := waitAudit(t, pt.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "progress_card_send" && e.Audit.Outcome == "sent"
	})
	if first.Audit.MessageID != "om_prog_1" || first.Audit.Version == "" ||
		first.Project != "demo" || first.Issue != "demo-1" || first.Audit.RequestID != fsProgressSendKey("om_r1", "demo-1") {
		t.Fatalf("progress send receipt lost: %+v", first.Audit)
	}
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "实现中"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("progress patch: %+v", r)
	}
	second := waitAudit(t, pt.desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "progress_card_patch" && e.Audit.Outcome == "confirmed"
	})
	if second.Audit.MessageID != "om_prog_1" || second.Audit.Version == "" || second.Audit.Version == first.Audit.Version {
		t.Fatalf("progress patch version/receipt lost: %+v vs %+v", second.Audit, first.Audit)
	}

	it := newIntakeTest(t, "", nil)
	c := it.bindConv("oc1", "om_r1", "ou_a")
	it.update(c, RoundState{Seq: 1, State: RoundRunning})
	if r := it.waitReq(); r.kind != "post" {
		t.Fatalf("first intake card: %s", r.kind)
	}
	desk := it.eng.desk.(*mockDesk)
	sent := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "intake_card_send" && e.Audit.Outcome == "sent"
	})
	if sent.Audit.MessageID != "om_prog_1" || sent.Audit.Version == "" ||
		sent.Audit.Actor != "feishu:ou_a" || sent.Project != "demo" {
		t.Fatalf("intake send audit lost facts: %+v", sent.Audit)
	}
	it.clock.Add(5 * time.Second)
	it.update(c, RoundState{Seq: 1, State: RoundRunning, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseReadFile, Summary: "读取代码文件"}}})
	if r := it.waitReq(); r.kind != "patch" {
		t.Fatalf("intake patch: %s", r.kind)
	}
	edit := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "intake_card_patch" && e.Audit.Outcome == "confirmed"
	})
	if edit.Audit.MessageID != "om_prog_1" || edit.Audit.Version == "" || edit.Audit.Version == sent.Audit.Version {
		t.Fatalf("intake patch audit lost version/receipt: %+v", edit.Audit)
	}
	it.update(c, RoundState{Seq: 1, State: RoundDone, Events: []RoundEvent{
		{Seq: 1, Phase: roundPhaseOrganize, Summary: "整理需求草稿"}}})
	if r := it.waitReq(); r.kind != "patch" {
		t.Fatalf("intake fold: %s", r.kind)
	}
	fold := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "intake_card_fold" && e.Audit.Outcome == "confirmed"
	})
	if fold.Audit.MessageID != "om_prog_1" || fold.Audit.Version == "" || !strings.Contains(fold.Audit.Effect, "attempt 1/") {
		t.Fatalf("intake fold audit lost facts: %+v", fold.Audit)
	}
}

// A delivery completion notification keeps the Server's stable RequestID in
// its channel audit, with the Feishu message receipt; a replayed notice
// records one dedup fact and posts no duplicate message.
func TestFeishuAuditNotificationCorrelatesFinishRequestID(t *testing.T) {
	dir := t.TempDir()
	d, f, _, _ := dedupSetup(t, dir)
	done := doneItem()
	cm := protocol.Comment{Role: "server", Text: "本次执行结束。" + done.Reply(), RequestID: "finish-correlate"}
	d.send(done, cm)
	if rep := f.waitReply(t); rep.rootID != "original" {
		t.Fatalf("completion reply: %+v", rep)
	}
	f.waitReact(t)
	sent := waitAudit(t, d.mockDesk, func(e protocol.Event) bool {
		return e.Audit.Entry == "topic_reply" && e.Audit.Outcome == "sent"
	})
	if sent.Audit.RequestID != "finish-correlate" || sent.Audit.MessageID != "om_reply" ||
		sent.Project != "demo" || sent.Issue != "7" {
		t.Fatalf("completion notice audit lost correlation: %+v", sent.Audit)
	}
	// Replay the same stable request id after a restart: no message/reaction,
	// and the dedup outcome remains correlated to the same request id.
	d2, f2, _, _ := dedupSetup(t, dir)
	d2.send(doneItem(), cm)
	noReply(t, f2)
	noReact(t, f2)
	dedup := waitAudit(t, d2.mockDesk, func(e protocol.Event) bool {
		return e.Audit.Entry == "topic_reply" && e.Audit.Outcome == "dedup"
	})
	if dedup.Audit.RequestID != "finish-correlate" {
		t.Fatalf("replay audit lost request correlation: %+v", dedup.Audit)
	}
	// Same replay twice still yields one idempotent audit fact.
	d2.send(doneItem(), cm)
	if n := countAudit(d2.mockDesk, func(e protocol.Event) bool {
		return e.Audit.Entry == "topic_reply" && e.Audit.Outcome == "dedup" &&
			e.Audit.RequestID == "finish-correlate"
	}); n != 1 {
		t.Fatalf("repeated replay recorded %d dedup facts", n)
	}
}
