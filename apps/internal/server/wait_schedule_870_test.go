package server

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestStructuredWaitSurvivesRestart870(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"auto", "pause", "exhausted"} {
		t.Run(action, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			ctx := t.Context()
			now := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }
			const cause = "source read ended with HTTP 503: upstream-deadline-870"
			const note = "先暂停，等值班同事确认"
			const summary = "执行进度已保存；旧版摘要预言任务必定自行继续。"
			r := p.Result{
				Status: "wait", Summary: summary,
				Wait: &p.WaitFailure{
					Stage:  p.WaitStageProjectStateRead,
					Reason: strings.Repeat("检查日志\n", 150) + cause + " Authorization: Bearer abcdef12345",
				},
			}
			tries := 1
			if action == "exhausted" {
				tries = maxWaitCount + 1
			}
			var issue string
			var next time.Time
			for attempt := 1; attempt <= tries; attempt++ {
				j := waitClaim(t, s)
				issue = j.Issue.ID
				r.RetryAt = now.Add(5 * time.Minute)
				if err := s.Finish(ctx, j.Claim, r); err != nil {
					t.Fatal(err)
				}
				d := readDecisionOr(t, ctx, pr, issue)
				if d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != attempt {
					t.Fatalf("attempt %d: %+v", attempt, d.Wait)
				}
				next = d.Wait.Next
				if attempt <= maxWaitCount && !next.Equal(r.RetryAt.Add(retryAtBuffer)) {
					t.Fatalf("unexpected retry time: %v", next)
				}
				if attempt < tries {
					now = next
				}
			}
			if action == "pause" {
				if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: issue, Action: "pause", Text: note}); err != nil {
					t.Fatal(err)
				}
			}
			s2, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
			if err != nil {
				t.Fatal(err)
			}
			s2.now = func() time.Time { return now }
			it, err := s2.Item(ctx, pr.Name, issue)
			if err != nil {
				t.Fatal(err)
			}
			if line := it.Detail; len([]rune(line)) > waitBudget || strings.ContainsAny(line, "\r\n") || strings.Contains(line, "abcdef12345") || strings.Contains(line, "旧版摘要") || !strings.Contains(line, "项目状态读取阶段") || !strings.Contains(line, cause) {
				t.Fatalf("detail must preserve both failure facts within the budget: %q", line)
			}
			if action == "auto" {
				if it.Status != "blocked" || it.WaitNext == nil || !it.WaitNext.Equal(next) {
					t.Fatalf("unexpected automatic wait after restart: %+v", it)
				}
				if early, err := s2.Claim(ctx); err != nil || early.Claim != "" {
					t.Fatalf("claimed before backoff: %+v, %v", early, err)
				}
				now = next
			} else {
				if it.Status != "paused" || it.WaitNext != nil || it.WaitKind != "" || strings.Contains(it.Detail, "无需人工介入") || !strings.Contains(it.Detail, "恢复") {
					t.Fatalf("unexpected human pause after restart: %+v", it)
				}
				if action == "pause" && !strings.Contains(it.Detail, note) {
					t.Fatalf("operation note lost in %q", it.Detail)
				}
				now = next.Add(time.Minute)
				if paused, err := s2.Claim(ctx); err != nil || paused.Claim != "" {
					t.Fatalf("paused issue was claimable: %+v, %v", paused, err)
				}
				if err := s2.Act(ctx, p.Action{Project: pr.Name, Issue: issue, Action: "resume"}); err != nil {
					t.Fatal(err)
				}
			}
			if job := waitClaim(t, s2); job.Issue.ID != issue {
				t.Fatalf("reclaimed the wrong issue: %+v", job)
			}
		})
	}
}
