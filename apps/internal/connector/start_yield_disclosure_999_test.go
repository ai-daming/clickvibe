package connector

import (
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func readDump(t *testing.T, sink *fixtureSink, slot string) string {
	t.Helper()
	return sink.get(t, slot)
}

// 开工展示让位路径（#954 既有失败/并发 fixture）的引用与披露语义：
// known-item 回执只经由话题通知（cardNotice）向话题展示「已建单 #ID」。
// 引用归属（#954）来自持久 slot 与已确认送达的原开工卡片，与通知无关；
// 通知是披露依据（#999）：确认送达后台账条目才 Disclosed（正例）；通知
// 丢失或未确认时引用保持归属但披露零值，SharedIssues 为空（负例）。
// 全部走真实卡片点击入口。
func TestStartYieldNoticeDisclosure999(t *testing.T) {
	old := fsProgressHoldWait
	fsProgressHoldWait = 150 * time.Millisecond
	defer func() { fsProgressHoldWait = old }()

	run := func(noticeFails bool) (refIssue string, sharedIDs []string, refs []fsRef) {
		fake := newCardFake()
		h, desk := newCardHub(t, fake, t.TempDir())
		h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
		p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
		h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

		gate := make(chan struct{})
		gateClosed := false
		closeGate := func() {
			desk.mu.Lock()
			desk.itemGate = nil
			desk.mu.Unlock()
			if !gateClosed {
				gateClosed = true
				close(gate)
			}
		}
		defer closeGate()
		desk.mu.Lock()
		desk.itemGate = gate
		desk.mu.Unlock()

		if resp := h.handleCardAction(cardEvent(t, "ev-y3", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
			t.Fatalf("proposer click must be accepted: %+v", resp)
		}
		for deadline := time.Now().Add(5 * time.Second); ; {
			if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot == p.msgID {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("slot never claimed: %q", progressSlotOf(t, h, "om_root1", "demo-1"))
			}
			time.Sleep(2 * time.Millisecond)
		}
		// 负例注入必须先于唯一一次进展 PATCH：话题通知发送失败，且同卡
		// 进展 PATCH 结果未明（503 unknown）——话题内没有任何一次确认展
		// 示过工单编号。
		fake.mu.Lock()
		sentBefore := fake.sent
		if noticeFails {
			fake.fail = true
			fake.patchFail = true
		}
		fake.mu.Unlock()
		progressDone := make(chan struct{})
		go func() {
			defer close(progressDone)
			desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
		}()
		pr := waitChan(t, fake.patches)
		if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "编码中") {
			t.Fatalf("expired wait must PATCH progress onto the clicked card: %+v", pr)
		}
		closeGate()
		if noticeFails {
			// The notice POST was injected to fail: nothing may appear in the
			// topic, so never wait for a reply here.
			fake.mu.Lock()
			failed := fake.fail
			fake.mu.Unlock()
			if !failed {
				t.Fatalf("notice failure injection lost")
			}
		} else {
			notice := waitChan(t, fake.replies)
			if !strings.Contains(notice, "已建单 #demo-1") {
				t.Fatalf("the yielded start result must name the issue: %q", notice)
			}
		}
		select {
		case <-progressDone:
		case <-time.After(5 * time.Second):
			t.Fatal("the delivered progress tick never finished")
		}
		// 卡片回调 goroutine 在派发前登记 h.inflight（cards.go），idle() 覆盖
		// 回调路径尾部的引用台账写入：在这里等待它真正完成，才能既保证负例
		// 的失败注入先于唯一一次通知尝试被观察到，又保证随后读取台账时
		// bindStartCardFSRef 已经落库（不能以 fake.replies/sent 这类平台请求
		// 回执替代处理完成的边界）。
		for deadline := time.Now().Add(5 * time.Second); !h.idle(); {
			if time.Now().After(deadline) {
				t.Fatalf("card callback never drained: %d in flight, %d queued",
					h.inflight.Load(), len(h.queue))
			}
			time.Sleep(2 * time.Millisecond)
		}
		if noticeFails {
			// The notice POST attempt (counted even when it fails) must be
			// observed before the injection is lifted.
			for deadline := time.Now().Add(5 * time.Second); ; {
				fake.mu.Lock()
				attempted := fake.sent > sentBefore
				fake.mu.Unlock()
				if attempted {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the notice POST was never attempted")
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
		fake.mu.Lock()
		fake.fail = false
		fake.patchFail = false
		fake.mu.Unlock()
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		c := h.eng.st.st.Convs["c1"]
		if c == nil {
			t.Fatalf("conversation missing")
		}
		for _, r := range h.eng.st.st.Refs {
			if r.MsgID == p.msgID && r.Kind == fsRefCard {
				refIssue = r.Issue
			}
		}
		return refIssue, h.eng.feishuSharedIssueIDsLocked(c.Bot, c.Project, c.Chat, c.Root), append([]fsRef(nil), h.eng.st.st.Refs...)
	}

	// 正例：确认送达的「已建单 #demo-1」通知是披露事实，开工卡片引用重
	// 绑（归属本就由 slot 与已确认原卡给出）且披露恰为 [demo-1]。fixture
	// 补齐 AppID 后，本轮入站消息与助手回执也按真实入口入账。
	refIssue, ids, refs := run(false)
	if refIssue != "demo-1" {
		t.Fatalf("confirmed notice must leave the start-card ref bound to demo-1, got %q", refIssue)
	}
	if len(ids) != 1 || ids[0] != "demo-1" {
		t.Fatalf("confirmed notice must make exactly demo-1 disclosed, got %v", ids)
	}
	var sawUser, sawAssistant bool
	for _, r := range refs {
		if r.AppID != "cli_card" || r.Chat != "oc_g" {
			t.Fatalf("every recorded ref must carry the entry's bot/chat scope: %+v", r)
		}
		switch r.Kind {
		case fsRefUser:
			sawUser = true
		case fsRefAssistant:
			sawAssistant = true
		}
	}
	if !sawUser || !sawAssistant {
		t.Fatalf("the real entry's user message and assistant reply must be recorded: %+v", refs)
	}
	// 负例：同一让位路径，话题通知未确认送达，同卡进展 PATCH 结果未明（503
	// unknown，不重绑不披露）——台账引用保持归属（#954 slot 证据）但披露零
	// 值，SharedIssues 为空：内部已知绑定不是披露事实。
	refIssue, ids, _ = run(true)
	if refIssue != "demo-1" {
		t.Fatalf("the slot evidence must keep the start-card ref attributed, got %q", refIssue)
	}
	if len(ids) != 0 {
		t.Fatalf("an unconfirmed notice must not create disclosed facts, got %v", ids)
	}
}
