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
	for _, url := range []string{"https://secret-value@example.test/pull/1", "https://example.test/a)(x", "file:///tmp/1", "https://example.test/?token=hidden"} {
		it.PR.URL = url
		check(t, it, nil, nil, nil, []string{"查看 PR", "secret-value", "hidden"})
	}
}

// Approval writes can merge the PR and still fail during closure.
type cardMergeDesk struct{ *mockDesk }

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
