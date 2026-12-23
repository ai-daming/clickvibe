package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func legacyQuotaResult870(hint time.Time) p.Result {
	cause := fmt.Sprintf(`exit status 1 429: {"code":"1308","message":"已达到 5 小时的使用上限。您的限额将在 %s 重置。"}`, hint.Format("2006-01-02 15:04:05"))
	summary := fmt.Sprintf("模型服务暂时不可用，本次执行已自动暂停；系统将按退避计划到时重新检查；若届时仍符合领取条件将自动继续，无需人工介入。\n预计恢复时间：%s\n原因：%s\n已写入执行记录的过程与结论会保留；尚未记录的进行中工作不会保留，恢复后的执行从已保存的记录继续。", hint.Format("2006-01-02 15:04:05"), cause)
	return p.Result{Status: "wait", Summary: summary, RetryAt: hint}
}

func assertLegacyQuota870(t *testing.T, text string) {
	t.Helper()
	assertWaitText870(t, "legacy quota", text,
		[]string{"模型服务暂时不可用", "1308", "已写入执行记录的过程与结论会保留"},
		[]string{"预计恢复时间", "若届时仍符合领取条件将自动继续"})
}

func TestWaitLegacyQuota870(t *testing.T) {
	t.Parallel()
	s, _, pr, root := setup(t, false)
	web, replies := waitChannels870(t, s)
	now, _ := waitClock870(s)
	j := waitClaim(t, s)
	hint := now.Add(90 * time.Second)
	r := legacyQuotaResult870(hint)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	item, notice := webWait870(t, web), feishuWait870(t, replies)
	if item.WaitNext == nil || !item.WaitNext.Equal(hint.Add(retryAtBuffer)) {
		t.Fatalf("incorrect test schedule: %+v", item)
	}
	assertLegacyQuota870(t, item.Detail)
	assertLegacyQuota870(t, notice)
	if next := item.WaitNext.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00"); strings.Count(notice, next) != 1 {
		t.Fatalf("Feishu should show the Server schedule once: %q", notice)
	}
	// The old Server persisted the combined summary as a single line.
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	d.Wait.Reason = p.DiagnosticTail(r.Summary)
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	assertLegacyQuota870(t, webWait870(t, web).Detail)
	if err := s.Act(t.Context(), p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause", Text: "等我确认配额"}); err != nil {
		t.Fatal(err)
	}
	assertLegacyQuota870(t, webWait870(t, web).Detail)

	// The old Server could also have saved the time in a paused Detail.
	d = readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	d.Detail = composeWaitLine(d.Wait, "已人工暂停自动等待：", legacyWaitPromises.Replace(d.Wait.Reason),
		"。暂停备注：等我确认配额。可通过恢复入口继续，或取消任务。")
	if !strings.Contains(d.Detail, "预计恢复时间") {
		t.Fatalf("test premise: no hint in historical detail: %q", d.Detail)
	}
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: s.hosts[pr.Name]}, true)
	if err != nil {
		t.Fatal(err)
	}
	web, replies = waitChannels870(t, s2)
	queryFeishuWait870(t, web)
	it, notice := webWait870(t, web), feishuWait870(t, replies)
	waitForFeishuStatusAudit870(t, s2)
	if it.WaitNext != nil || it.WaitKind != "" || it.Status != "paused" {
		t.Fatalf("restarted pause exposes an automatic schedule: %+v", it)
	}
	assertLegacyQuota870(t, it.Detail)
	assertLegacyQuota870(t, notice)
	assertWaitText870(t, "Feishu", notice, []string{"等我确认配额"}, []string{"将于", "无需人工介入"})
}

func TestWaitLegacyQuotaExhausted870(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	web, replies := waitChannels870(t, s)
	_, setTime := waitClock870(s)
	var notice string
	for attempt := 1; attempt <= maxWaitCount+1; attempt++ {
		j := waitClaim(t, s)
		if err := s.Finish(t.Context(), j.Claim, legacyQuotaResult870(s.now().Add(90*time.Second))); err != nil {
			t.Fatal(err)
		}
		notice = feishuWait870(t, replies)
		d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
		if d.Wait == nil || d.Wait.Count != attempt {
			t.Fatalf("legacy quota changed the attempt budget: %+v", d.Wait)
		}
		setTime(d.Wait.Next)
	}
	item := webWait870(t, web)
	if item.Status != "paused" || item.WaitNext != nil || item.WaitKind != "" {
		t.Fatalf("exhausted quota exposes a schedule: %+v", item)
	}
	assertLegacyQuota870(t, item.Detail)
	assertLegacyQuota870(t, notice)
	assertWaitText870(t, "Feishu", notice, []string{"等待人工处理"}, []string{"将于", "无需人工介入"})
}

// GitHub detail reads leave native blockers to the separate endpoint.
// List may already have the same facts prefetched.
type waitNativeHost870 struct {
	*fixture
	lost atomic.Bool
}

func (h *waitNativeHost870) Get(ctx context.Context, id string) (p.Issue, error) {
	i, err := h.fixture.Get(ctx, id)
	i.OpenBlockers = nil
	return i, err
}

func (h *waitNativeHost870) Blockers(ctx context.Context, id string) ([]string, error) {
	if h.lost.Load() {
		return nil, errors.New("native blocker read lost")
	}
	i, err := h.fixture.Get(ctx, id)
	return i.OpenBlockers, err
}

func TestWaitNativeAdmission870(t *testing.T) {
	t.Parallel()
	for _, prefetched := range []bool{true, false} {
		t.Run(fmt.Sprintf("prefetched=%t", prefetched), func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			if !prefetched {
				s.hosts[pr.Name] = &waitNativeHost870{fixture: f}
			}
			web, replies := waitChannels870(t, s)
			_, setTime := waitClock870(s)
			j := waitClaim(t, s)
			setBlockers := func(refs ...string) {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.issues[0].OpenBlockers = refs
			}
			setBlockers("42")
			if err := s.Finish(t.Context(), j.Claim, resultWait870()); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
			item, notice := webWait870(t, web), feishuWait870(t, replies)
			checkBlocked := func(source string, it p.Item) {
				t.Helper()
				if it.Status != "blocked" || it.WaitNext != nil || it.WaitKind != "" ||
					len(it.BlockedBy) != 1 || it.BlockedBy[0] != "demo#42" {
					t.Fatalf("%s did not expose the current blocker: %+v", source, it)
				}
				assertWaitText870(t, source, it.Detail, []string{"原生阻塞工单 42", "模型", waitCause870},
					[]string{"将于", "无需人工介入"})
			}
			checkBlocked("Console", item)
			items, err := s.Items(t.Context(), pr.Name)
			if err != nil || len(items) != 1 {
				t.Fatalf("list waiting issue: %+v %v", items, err)
			}
			checkBlocked("list", items[0])
			assertWaitText870(t, "Feishu handoff", notice, []string{"原生阻塞工单 42", "模型", waitCause870},
				[]string{"将于", "无需人工介入"})

			setBlockers()
			item = webWait870(t, web)
			if item.WaitNext == nil || !item.WaitNext.Equal(d.Wait.Next) || len(item.BlockedBy) != 0 {
				t.Fatalf("clearing the blocker did not restore the original schedule: %+v", item)
			}
			if !prefetched {
				queryFeishuWait870(t, web)
				notice = feishuWait870(t, replies)
				waitForFeishuStatusAudit870(t, s)
				assertWaitText870(t, "Feishu after clearance", notice,
					[]string{d.Wait.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")},
					[]string{"原生阻塞工单"})
			}

			setTime(d.Wait.Next.Add(-time.Nanosecond))
			if job, err := s.Claim(t.Context()); job.Claim != "" || err != nil {
				t.Fatalf("blocker clearance bypassed the backoff: %+v %v", job, err)
			}
			setBlockers("42")
			checkBlocked("Console after a new blocker", webWait870(t, web))
			if prefetched {
				queryFeishuWait870(t, web)
				notice = feishuWait870(t, replies)
				waitForFeishuStatusAudit870(t, s)
				assertWaitText870(t, "Feishu after a new blocker", notice,
					[]string{"原生阻塞工单 42", waitCause870}, []string{"将于", "无需人工介入"})
			}
			setTime(d.Wait.Next)
			if job, err := s.Claim(t.Context()); job.Claim != "" || err != nil {
				t.Fatalf("blocked issue was claimed or read failed: %+v %v", job, err)
			}
			item = webWait870(t, web)
			if item.WaitNext != nil || len(item.WaitingFor) != 1 || item.WaitingFor[0] != "demo#42" {
				t.Fatalf("due Claim did not leave its usual blocker result: %+v", item)
			}
			setBlockers()
			if job := waitClaim(t, s); job.Issue.ID != j.Issue.ID {
				t.Fatalf("wrong issue reclaimed: %+v", job)
			}
		})
	}
}

func TestWaitNativeLookupUnknown870(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &waitNativeHost870{fixture: f}
	s.hosts[pr.Name] = h
	web, replies := waitChannels870(t, s)
	_, setTime := waitClock870(s)
	j := waitClaim(t, s)
	h.lost.Store(true)
	if err := s.Finish(t.Context(), j.Claim, resultWait870()); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
	item, notice := webWait870(t, web), feishuWait870(t, replies)
	for source, text := range map[string]string{"Console": item.Detail, "Feishu handoff": notice} {
		assertWaitText870(t, source, text, []string{"领取资格暂时无法确认", waitCause870},
			[]string{"原生阻塞工单", "将于", "无需人工介入"})
	}
	if item.WaitNext != nil || item.WaitKind != "" {
		t.Fatalf("Console published a schedule with unknown blockers: %+v", item)
	}
	items, err := s.Items(t.Context(), pr.Name)
	if err != nil || len(items) != 1 || items[0].WaitNext != nil {
		t.Fatalf("list published a schedule with unknown blockers: %+v %v", items, err)
	}
	assertWaitText870(t, "list", items[0].Detail, []string{"领取资格暂时无法确认"}, nil)
	h.lost.Store(false)
	if item = webWait870(t, web); item.WaitNext == nil || !item.WaitNext.Equal(d.Wait.Next) {
		t.Fatalf("recovered blocker read lost the persisted schedule: %+v", item)
	}
	setTime(d.Wait.Next)
	if job := waitClaim(t, s); job.Issue.ID != j.Issue.ID {
		t.Fatalf("wrong issue reclaimed: %+v", job)
	}
}
