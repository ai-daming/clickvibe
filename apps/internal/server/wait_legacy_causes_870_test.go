package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	legacyReadStage870  = "项目外部状态读取暂时失败"
	legacyModelStage870 = "模型服务暂时不可用"
	legacyReadCause870  = "issue: HTTP 503: upstream read unavailable"
	legacyModelCause870 = "Error: 429 resource_exhausted: Quota exceeded for streaming requests"
	legacyHint870       = "2026-12-22 14:06:39"
	legacyProgress870   = "已写入执行记录的过程与结论会保留"
)

func legacyProviderSummary870(stage, cause string, padding int) string {
	return fmt.Sprintf("%s，本次执行已自动暂停；系统将按退避计划到时重新检查；若届时仍符合领取条件将自动继续，无需人工介入。\n预计恢复时间：%s\n原因：%s Authorization: Bearer %s\n%s\n%s；尚未记录的进行中工作不会保留，恢复后的执行从已保存的记录继续。",
		stage, legacyHint870, strings.Repeat("诊", padding), waitSecret870, cause, legacyProgress870)
}

func assertLegacyProvider870(t *testing.T, item p.Item, notice, stage, cause, state string, scheduled bool) {
	t.Helper()
	if (item.WaitNext != nil) != scheduled || (item.WaitKind == "model") != scheduled ||
		len([]rune(item.Detail)) > waitBudget || strings.ContainsAny(item.Detail, "\r\n") {
		t.Fatalf("invalid Console wait: %+v", item)
	}
	absent := []string{legacyHint870, "预计恢复时间", "若届时仍符合领取条件将自动继续", waitSecret870}
	if !scheduled {
		absent = append(absent, "将于", "无需人工介入")
	}
	assertWaitText870(t, "Console", item.Detail, []string{stage, cause, legacyProgress870, "[redacted]", state}, absent)
	if notice != "" {
		// The stored wait notice keeps rendering the same fields on Feishu.
		assertWaitText870(t, "Feishu", notice, []string{stage, cause, legacyProgress870, "[redacted]", state}, absent)
	}
	if scheduled {
		next := item.WaitNext.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")
		if strings.Contains(item.Detail, next) || (notice != "" && strings.Count(notice, next) != 1) {
			t.Errorf("schedule must come from the Server once: %+v %q", item, notice)
		}
	}
}

func TestWaitLegacyProviderHandoff870(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stage, cause, state string
	}{
		{"scheduled", legacyModelStage870, legacyModelCause870, "自动退避"},
		{"unknown", legacyReadStage870, legacyReadCause870, "领取资格暂时无法确认"},
		{"excluded", legacyReadStage870, legacyReadCause870, "原生阻塞工单 42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			h := &waitNativeHost870{fixture: f}
			s.hosts[pr.Name] = h
			web, replies := waitChannels870(t, s)
			now, _ := waitClock870(s)
			j := waitClaim(t, s)
			switch tc.name {
			case "unknown":
				h.lost.Store(true)
			case "excluded":
				f.mu.Lock()
				f.issues[0].OpenBlockers = []string{"42"}
				f.mu.Unlock()
			}
			result := p.Result{Status: "wait", RetryAt: now.Add(90 * time.Second),
				Summary: legacyProviderSummary870(tc.stage, tc.cause, 500)}
			if err := s.Finish(t.Context(), j.Claim, result); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
			if d.Wait == nil || d.Wait.Count != 1 || d.Wait.Kind != "model" ||
				!d.Wait.Next.Equal(result.RetryAt.Add(retryAtBuffer)) || len([]rune(d.Wait.Reason)) > waitBudget {
				t.Fatalf("unexpected stored wait: %+v", d.Wait)
			}
			assertLegacyProvider870(t, webWait870(t, web), feishuWait870(t, replies),
				tc.stage, tc.cause, tc.state, tc.name == "scheduled")
		})
	}
}

func TestWaitStoredLegacyProviderPause870(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"human", "exhausted"} {
		t.Run(action, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			now, _ := waitClock870(s)
			j := waitClaim(t, s)
			result := p.Result{Status: "wait", RetryAt: now.Add(90 * time.Second),
				Summary: legacyProviderSummary870(legacyReadStage870, legacyReadCause870, 180)}
			if err := s.Finish(t.Context(), j.Claim, result); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
			// An older Server stored the combined summary, including the hint.
			d.Wait.Reason = p.DiagnosticTail(result.Summary)
			if !strings.HasPrefix(d.Wait.Reason, legacyReadStage870) || !strings.Contains(d.Wait.Reason, legacyHint870) {
				t.Fatalf("fixture lost the available legacy fields: %q", d.Wait.Reason)
			}
			if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
				t.Fatal(err)
			}
			h := &waitNativeHost870{fixture: f}
			restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
			if err != nil {
				t.Fatal(err)
			}
			_, setTime := waitClock870(restarted)
			web, replies := waitChannels870(t, restarted)
			item := webWait870(t, web)
			if item.WaitNext == nil || !item.WaitNext.Equal(d.Wait.Next) {
				t.Fatalf("restart changed the stored schedule: %+v", item)
			}
			assertWaitText870(t, "loaded wait", item.Detail,
				[]string{legacyReadStage870, legacyReadCause870, legacyProgress870},
				[]string{legacyHint870, "若届时仍符合领取条件将自动继续"})
			h.lost.Store(true)
			assertStoredLegacyAdmission870(t, webWait870(t, web), "领取资格暂时无法确认")
			h.lost.Store(false)
			f.mu.Lock()
			f.issues[0].OpenBlockers = []string{"42"}
			f.mu.Unlock()
			assertStoredLegacyAdmission870(t, webWait870(t, web), "原生阻塞工单 42")
			f.mu.Lock()
			f.issues[0].OpenBlockers = nil
			f.mu.Unlock()

			state := "等待人工处理"
			if action == "human" {
				state = "操作员核对配额"
				if err := restarted.Act(t.Context(), p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause",
					Text: strings.Repeat("注", waitBudget) + state}); err != nil {
					t.Fatal(err)
				}
			} else {
				setTime(d.Wait.First.Add(maxExplicitWaitWindow + 2*time.Minute))
				if job, err := restarted.Claim(t.Context()); err != nil || job.Claim != "" {
					t.Fatalf("expired provider wait should pause: %+v %v", job, err)
				}
			}
			queryFeishuWait870(t, web)
			item, kept := webWait870(t, web), feishuWait870(t, replies)
			if item.Status != "paused" {
				t.Fatalf("expected human hold: %+v", item)
			}
			assertLegacyProvider870(t, item, "", legacyReadStage870, legacyReadCause870, state, false)
			// #999: the plain chat query is a private Intake round; with
			// Intake unconfigured the input is kept without any template.
			assertWaitText870(t, "Feishu kept input", kept, []string{"讨论未启用", "已保留"}, []string{legacyReadCause870})
		})
	}
}

func assertStoredLegacyAdmission870(t *testing.T, item p.Item, state string) {
	t.Helper()
	if item.WaitNext != nil || item.WaitKind != "" {
		t.Errorf("limited wait exposed a schedule: %+v", item)
	}
	assertWaitText870(t, "loaded wait", item.Detail,
		[]string{legacyReadStage870, legacyReadCause870, legacyProgress870, state},
		[]string{legacyHint870, "无需人工介入", "将于"})
}

func TestWaitLegacyTruncatedPreamble870(t *testing.T) {
	w := &extWait{Kind: "model", Count: 1,
		Reason: "…仍符合领取条件将自动继续，无需人工介入。 预计恢复时间：" + legacyHint870 +
			" 原因：" + legacyReadCause870 + " " + legacyProgress870}
	for _, text := range []string{waitLine(w), waitUnknownEligibilityLine(w), manualWaitPauseLine(w, "")} {
		assertWaitText870(t, "truncated legacy wait", text,
			[]string{legacyReadCause870, legacyProgress870},
			[]string{legacyHint870, "将自动继续", "项目外部状态读取暂时失败"})
	}
}
