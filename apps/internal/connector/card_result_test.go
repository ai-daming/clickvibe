package connector

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	larkcallback "github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

func TestCardApprovalResult(t *testing.T) {
	h := &feishuHub{secrets: []string{"secret-value"}, logf: log.Printf}

	check := func(t *testing.T, it protocol.Item, actErr, readErr error, want, avoid []string) {
		t.Helper()
		b := cardBind{Issue: "541", Head: "h1", Action: "approve"}
		card := h.approvalResult(b, it, actErr, readErr).card()
		data, err := json.Marshal(card)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		got := string(data)
		checkReadOnlyCard(t, got)
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("expected %q in card: %s", w, got)
			}
		}
		for _, a := range avoid {
			if strings.Contains(got, a) {
				t.Errorf("unexpected %q in card: %s", a, got)
			}
		}
	}

	it := protocol.Item{
		Issue: protocol.Issue{ID: "541", Closed: true}, TargetBranch: "dev", Status: "closed",
		PR: protocol.PR{Head: "h1", Merged: true, URL: "https://example.test/pull/1"},
	}
	check(t, it, nil, nil, []string{"#541", "已合并到 dev", "已完成", "[查看 PR](https://example.test/pull/1)"}, nil)
	check(t, it, nil, errors.New("read failed"), []string{"未确认", "read failed"}, []string{"已完成"})
	it.PR.Head = "h2"
	check(t, it, nil, nil, []string{"候选已更新"}, []string{"已完成", "已批准", "查看 PR"})
	it.PR.Head = "h1"
	it.Issue.Closed = false
	it.Status = "needs_input"
	check(t, it, errors.New("close failed secret-value"), nil, []string{"已部分交付", "close failed", "Web Console"}, []string{"已完成", "secret-value"})
	it.PR.Merged = false
	check(t, it, nil, nil, []string{"交付未完成"}, []string{"已批准", "已完成"})
	it.Status = "blocked"
	check(t, it, nil, nil, []string{"等待 CI 检查", "已批准当前候选"}, []string{"已完成"})
	// Approved into the merge queue (#664): a normal non-red state naming
	// the queue entry and its reason, never "批准操作未确认".
	it.Status = "queue"
	it.Detail = "已进入合并队列：合入前目标分支已推进，候选需要按序重验。"
	check(t, it, nil, nil, []string{"已批准，已进入合并队列", "已进入合并队列：合入前目标分支已推进", `"template":"blue"`}, []string{"批准操作未确认", "#ff0000"})
	check(t, it, errors.New("act failed secret-value"), nil, []string{"批准操作未确认", "[已脱敏]"}, []string{"已进入合并队列", "secret-value"})
	check(t, it, nil, errors.New("read failed secret-value"), []string{"合并结果未确认", "读取工单失败", "read failed", "[已脱敏]"}, []string{"已进入合并队列", "已批准", "批准操作未确认", "secret-value"})
	it.Status = "queue"
	it.Detail = "已进入合并队列：secret-value 触发重验。"
	check(t, it, nil, nil, []string{"已批准，已进入合并队列", "[已脱敏]"}, []string{"secret-value", "批准操作未确认"})
	it.Detail = "已进入合并队列：等待前序候选按序合入。"
	check(t, it, nil, nil, []string{"已批准，已进入合并队列", "等待前序候选按序合入"}, []string{"批准操作未确认"})
	// A queue-status readback naming another head is not this candidate's
	// queue entry: the channel reports the changed candidate instead.
	mismatch := it
	mismatch.PR.Head = "h2"
	check(t, mismatch, nil, nil, []string{"候选已更新"}, []string{"已批准，已进入合并队列", "已进入合并队列"})
	it.Detail = ""
	for _, url := range []string{"https://secret-value@example.test/pull/1", "https://example.test/a)(x", "file:///tmp/1", "https://example.test/?token=hidden"} {
		it.PR.URL = url
		check(t, it, nil, nil, nil, []string{"查看 PR", "secret-value", "hidden"})
	}
}

// Approval writes can merge the PR and still fail during closure.
type cardMergeDesk struct{ *mockDesk }

// cardQueueDesk parks the candidate in the merge queue on approve (#664):
// the action succeeds and the readback shows the parked exact candidate.
type cardQueueDesk struct{ *mockDesk }

func (d cardQueueDesk) Act(ctx context.Context, a protocol.Action) error {
	if err := d.mockDesk.Act(ctx, a); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	it := &d.items[a.Project][0]
	it.Status = "queue"
	it.Detail = "已进入合并队列：合入前目标分支已推进，候选需要按序重验。"
	return nil
}

// An approve that ends in the merge queue renders a non-red queued card and
// audits as accepted — never the red "批准操作未确认" failure wording.
func TestCardApprovalQueueEntry664(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	it := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "541"},
		Status: "approval", PR: protocol.PR{Head: "h1"}})
	bindConv(t, h, "oc_g", "om_root", "ou_a", "541", false)
	h.eng.desk = cardQueueDesk{desk}
	v := bindMap(t, h.sign(it, "om_root", "approve"))
	if resp := h.handleCardAction(cardEvent(t, "ev-q", "cli_card", "oc_g", "om_q", "ou_app", v, nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	patched := fake.waitPatch(t, "om_q")
	for _, w := range []string{"已批准，已进入合并队列", "已进入合并队列：合入前目标分支已推进", `"template":"blue"`} {
		if !strings.Contains(patched, w) {
			t.Fatalf("queued card must contain %q: %s", w, patched)
		}
	}
	if strings.Contains(patched, "批准操作未确认") {
		t.Fatalf("queued card must not read as unconfirmed: %s", patched)
	}
	actEv := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_action" && e.Audit.RequestID == "om_q"
	})
	if actEv.Audit.Outcome != "accepted" || actEv.Candidate != "h1" ||
		!strings.Contains(actEv.Audit.Effect, "已进入合并队列") {
		t.Fatalf("queue entry must audit accepted: %+v", actEv.Audit)
	}
}

// cardReadbackFailDesk lets Act succeed and then loses the post-action
// readback, so the channel must report an unconfirmed result rather than
// queue success.
type cardReadbackFailDesk struct {
	*mockDesk
	failErr error
	acted   bool
}

func (d *cardReadbackFailDesk) Act(ctx context.Context, a protocol.Action) error {
	if err := d.mockDesk.Act(ctx, a); err != nil {
		return err
	}
	d.mu.Lock()
	d.acted = true
	d.mu.Unlock()
	return nil
}

func (d *cardReadbackFailDesk) Item(ctx context.Context, project, issue string) (protocol.Item, error) {
	d.mu.Lock()
	fail := d.acted && d.failErr != nil
	err := d.failErr
	d.mu.Unlock()
	if fail {
		return protocol.Item{}, err
	}
	return d.mockDesk.Item(ctx, project, issue)
}

// A successful approve whose readback fails renders the unconfirmed card
// and records an unconfirmed card_action with the redacted cause — never a
// queue-success card or accepted audit.
func TestCardApprovalReadbackFailure664(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"},
		Status: "approval", PR: protocol.PR{Head: "h1full", Branch: "cv/d1", Base: "b1"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	h.eng.desk = &cardReadbackFailDesk{mockDesk: desk,
		failErr: errors.New("readback lost\napp_secret=card-secret token=vtok-card")}
	v := bindMap(t, h.sign(item, "om_root1", "approve"))
	if resp := h.handleCardAction(cardEvent(t, "ev-r1", "cli_card", "oc_g", "om_r1", "ou_app", v, nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	card := fake.waitPatch(t, "om_r1")
	for _, w := range []string{"#d1", "合并结果未确认", "读取工单失败", "readback lost", "[已脱敏]"} {
		if !strings.Contains(card, w) {
			t.Fatalf("unconfirmed readback card must contain %q: %s", w, card)
		}
	}
	for _, a := range []string{"card-secret", "vtok-card", "\n", "已进入合并队列", "已批准，已进入合并队列", "批准操作未确认"} {
		if strings.Contains(card, a) {
			t.Fatalf("unconfirmed readback card must not contain %q: %s", a, card)
		}
	}
	waitActs(t, desk, 1)
	ev := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_action" && e.Audit.RequestID == "om_r1"
	})
	if ev.Audit.Outcome != "unconfirmed" || ev.Candidate != "h1full" ||
		!strings.Contains(ev.Audit.Reason, "readback lost") ||
		!strings.Contains(ev.Audit.Effect, "合并结果未确认") {
		t.Fatalf("readback failure must audit unconfirmed with its cause: %+v", ev.Audit)
	}
	for _, field := range []string{ev.Audit.Reason, ev.Audit.Effect} {
		for _, a := range []string{"card-secret", "vtok-card", "\n"} {
			if strings.Contains(field, a) {
				t.Fatalf("readback audit leaked %q: %+v", a, ev.Audit)
			}
		}
	}
}

// A real approve failure renders the red "批准操作未确认" card and records a
// failed card_action whose cause is bounded and redacted.
func TestCardApprovalActFailureRedacted664(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	item := cardItem(t, desk, "demo", protocol.Item{Issue: protocol.Issue{ID: "d1"},
		Status: "approval", PR: protocol.PR{Head: "h1full", Branch: "cv/d1", Base: "b1"}})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	desk.mu.Lock()
	desk.actErr = errors.New("upstream down\napp_secret=card-secret token=vtok-card")
	desk.mu.Unlock()
	v := bindMap(t, h.sign(item, "om_root1", "approve"))
	if resp := h.handleCardAction(cardEvent(t, "ev-f1", "cli_card", "oc_g", "om_f1", "ou_app", v, nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("approve toast: %+v", resp)
	}
	card := fake.waitPatch(t, "om_f1")
	for _, w := range []string{"#d1", "批准操作未确认", "upstream down", "[已脱敏]"} {
		if !strings.Contains(card, w) {
			t.Fatalf("failed approve card must contain %q: %s", w, card)
		}
	}
	for _, a := range []string{"card-secret", "vtok-card", "\n", "已进入合并队列", "已批准，已进入合并队列"} {
		if strings.Contains(card, a) {
			t.Fatalf("failed approve card must not contain %q: %s", a, card)
		}
	}
	assertActCount(t, desk, 0)
	ev := waitAudit(t, desk, func(e protocol.Event) bool {
		return e.Audit.Entry == "card_action" && e.Audit.RequestID == "om_f1"
	})
	if ev.Audit.Outcome != "failed" || ev.Candidate != "h1full" ||
		!strings.Contains(ev.Audit.Reason, "upstream down") ||
		!strings.Contains(ev.Audit.Effect, "批准操作未确认") {
		t.Fatalf("failed approve must audit failed with its cause: %+v", ev.Audit)
	}
	for _, field := range []string{ev.Audit.Reason, ev.Audit.Effect} {
		for _, a := range []string{"card-secret", "vtok-card", "\n"} {
			if strings.Contains(field, a) {
				t.Fatalf("failed approve audit leaked %q: %+v", a, ev.Audit)
			}
		}
	}
}

func (d cardMergeDesk) Act(ctx context.Context, a protocol.Action) error {
	if err := d.mockDesk.Act(ctx, a); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	it := &d.items[a.Project][0]
	it.PR.Merged = true
	it.Status = "needs_input"
	return errors.New("close: timeout token=hidden")
}

func TestCardPatchFailureAndRestart(t *testing.T) {
	dir := t.TempDir()
	fake := newCardFake()
	fake.patchFail = true
	h, d := newCardHub(t, fake, dir)
	h.eng.desk = cardMergeDesk{d}
	it := cardItem(t, d, "demo", protocol.Item{Issue: protocol.Issue{ID: "541"}, Status: "approval", TargetBranch: "release", PR: protocol.PR{Head: "h1", URL: "https://example.test/pull/7"}})
	bindConv(t, h, "oc_a", "om_root", "ou_a", "541", false)
	payload := bindMap(t, h.sign(it, "om_root", "approve"))
	click := func(h *feishuHub, id string) *larkcallback.CardActionTriggerResponse {
		return h.handleCardAction(cardEvent(t, id, "cli_card", "oc_a", "om_card", "ou_app", payload, nil))
	}
	if resp := click(h, "ev1"); !wantToast(resp, "success", "已受理") || resp.Card == nil {
		t.Fatal(resp)
	}
	raw := fake.waitPatch(t, "om_card")
	text := waitChan(t, fake.replies)
	for _, msg := range []string{raw, text} {
		if !strings.Contains(msg, "已合并到 release") || !strings.Contains(msg, "已部分交付") || !strings.Contains(msg, "close: timeout") || !strings.Contains(msg, "Web Console") || strings.Contains(msg, "hidden") || strings.Contains(msg, "已完成") {
			t.Fatal(msg)
		}
	}
	if root := waitChan(t, fake.replyRoots); root != "om_root" {
		t.Fatal(root)
	}
	assertActCount(t, d, 1)
	h2, d2 := newCardHub(t, fake, dir)
	cardItem(t, d2, "demo", it)
	if resp := click(h2, "ev2"); !wantToast(resp, "error", "已提交过") {
		t.Fatal(resp)
	}
	assertActCount(t, d2, 0)
	if len(fake.patches) != 0 || len(fake.replies) != 0 {
		t.Fatal("replayed card after restart")
	}
}

func TestCardProcessingBeforeRead(t *testing.T) {
	cases := []struct {
		status, action, word string
	}{
		{"approval", "approve", "批准"},
		{"paused", "resume", "恢复"},
		{"needs_input", "reply", "补充"},
		{"approval", "reply", "返工"},
	}
	for _, tc := range cases {
		t.Run(tc.status+"/"+tc.action, func(t *testing.T) {
			fake := newCardFake()
			h, desk := newCardHub(t, fake, t.TempDir())
			it := cardItem(t, desk, "demo", protocol.Item{
				Issue:  protocol.Issue{ID: "541"},
				Status: tc.status,
				PR:     protocol.PR{Head: "h1"},
			})
			bindConv(t, h, "group", "root", "ou_a", "541", false)
			v := bindMap(t, h.sign(it, "root", tc.action))
			user := "ou_a"
			if tc.action == "approve" {
				user = "ou_app"
			}
			ev := cardEvent(t, "e", "cli_card", "group", "msg", user, v, map[string]any{"feedback": "具体答复"})

			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			defer release()
			h.eng.desk = &gatedCardDesk{mockDesk: desk, gate: gate}

			respCh := make(chan *larkcallback.CardActionTriggerResponse, 1)
			go func() {
				respCh <- h.handleCardAction(ev)
			}()

			// The gate keeps the desk read blocked indefinitely, so receiving
			// any response at all proves the callback answers without waiting
			// on the desk. The watchdog below only bounds a regression where
			// the desk read moved back inline (the callback would block on the
			// gate forever); it is not a latency assertion.
			var resp *larkcallback.CardActionTriggerResponse
			select {
			case resp = <-respCh:
			case <-time.After(10 * time.Second):
				t.Fatal("handleCardAction never answered while the desk Item read stayed blocked on the gate")
			}

			if !wantToast(resp, "success", "已受理") {
				t.Fatalf("unexpected toast response: %+v", resp)
			}
			if resp.Card == nil || resp.Card.Type != "raw" {
				t.Fatalf("expected raw card %+v", resp.Card)
			}
			raw, err := json.Marshal(resp.Card.Data)
			if err != nil {
				t.Fatalf("marshal card data: %v", err)
			}
			rawStr := string(raw)
			checkReadOnlyCard(t, rawStr)
			if !strings.Contains(rawStr, tc.word) {
				t.Fatalf("card data %s does not contain word %q", rawStr, tc.word)
			}

			release()

			final := fake.waitPatch(t, "msg")
			if tc.action == "approve" {
				if !strings.Contains(final, "已批准") || strings.Contains(final, "已完成") {
					t.Fatal(final)
				}
				return
			}
			if !strings.Contains(final, "已提交") {
				t.Fatalf("final patch %s does not contain 已提交", final)
			}
			if strings.Contains(final, "已启动") || strings.Contains(final, "已开工") {
				t.Fatalf("final patch %s must not contain 已启动/已开工", final)
			}
		})
	}
}

type gatedCardDesk struct {
	*mockDesk
	gate <-chan struct{}
}

func (g *gatedCardDesk) Item(ctx context.Context, project, issue string) (protocol.Item, error) {
	select {
	case <-g.gate:
	case <-ctx.Done():
		return protocol.Item{}, ctx.Err()
	}
	return g.mockDesk.Item(ctx, project, issue)
}
