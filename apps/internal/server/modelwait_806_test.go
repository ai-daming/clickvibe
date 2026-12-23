package server

// #806 regression coverage for the Server-facing half of the model CLI
// failure contract: the Runner keeps reporting the existing
// Result{Status, Summary, RetryAt}; Status=="wait" with a workspace routing
// discovery timeout arms the existing automatic backoff, resumes on its due
// claim without human action, and pauses for a human once the retry budget
// is spent while the pause keeps the failing stage and real cause. A real
// permission/auth refusal still arrives as Status=="failed" and stays a
// human needs_input hold — never an automatic wait.

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const routeTimeout806 = "phase model-call: workspace routing discovery timed out"

func modelWaitSummary806(cause string) string {
	return "模型服务暂时不可用，本次执行已自动暂停；系统将按退避计划到时重新检查；若届时仍符合领取条件将自动继续，无需人工介入。\n原因：" +
		cause +
		"\n已写入执行记录的过程与结论会保留；尚未记录的进行中工作不会保留，恢复后的执行从已保存的记录继续。"
}

func TestModelRouteTimeoutAutoWaitAndContinue806(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	fixed := time.Date(2026, 12, 23, 7, 10, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "wait", Summary: modelWaitSummary806(routeTimeout806)}); err != nil {
		t.Fatal(err)
	}
	wantNext := fixed.Add(waitBackoff(1, "model"))
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "" || d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != 1 || !d.Wait.Next.Equal(wantNext) {
		t.Fatalf("the route timeout arms the existing automatic wait with its next retry: %+v", d)
	}
	if !strings.Contains(d.Wait.Reason, routeTimeout806) {
		t.Fatalf("the persisted reason keeps the failing stage and real cause: %q", d.Wait.Reason)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" || it.WaitKind != "model" || it.WaitNext == nil || !it.WaitNext.Equal(wantNext) {
		t.Fatalf("the item exposes the automatic wait and next retry: %+v err=%v", it, err)
	}
	for _, want := range []string{"正在自动退避重试", "无需人工介入", "模型调用阶段，工作区路由发现超时"} {
		if !strings.Contains(it.Detail, want) {
			t.Fatalf("the wait detail %q lacks %q", it.Detail, want)
		}
	}
	for _, absent := range []string{routeTimeout806, "网络请求超时"} {
		if strings.Contains(it.Detail, absent) {
			t.Fatalf("the wait detail %q must carry the specific stage/cause, not %q", it.Detail, absent)
		}
	}
	reply := it.Reply()
	for _, want := range []string{
		"模型调用阶段，工作区路由发现超时",
		"无需人工介入",
		wantNext.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00"),
		"+08:00",
	} {
		if !strings.Contains(reply, want) {
			t.Fatalf("the user reply %q lacks %q", reply, want)
		}
	}
	if strings.Contains(reply, "当前受阻") {
		t.Fatalf("the automatic wait never reads as a human block: %q", reply)
	}

	// Not due yet: the backoff gates the claim.
	if before, err := s.Claim(ctx); err != nil || before.Claim != "" {
		t.Fatalf("the wait must gate a claim before its next retry: %+v %v", before, err)
	}
	// Due with no human resume: the issue re-claims and a recovered calling
	// path completes delivery.
	fixed = wantNext
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" || j2.Issue.ID != j.Issue.ID {
		t.Fatalf("the due claim re-runs the issue automatically: %+v %v", j2, err)
	}
	h := seed.head
	if j2.Base != seed.base {
		h = gitTest(t, j2.Project.Path, "commit-tree", "HEAD^{tree}", "-p", j2.Base, "-m", "candidate")
	}
	gitTest(t, j2.Project.Path, "update-ref", "refs/heads/"+j2.Branch, h)
	recovered := p.Result{
		Status: "ready", Summary: "recovered after routing timeout", Head: h,
		Review: p.Review{Decision: "approve", Message: "ok", Head: h, Base: j2.Base, Digest: j2.Digest},
	}
	if err := s.Finish(ctx, j2.Claim, recovered); err != nil {
		t.Fatal(err)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.Wait != nil || f.merges != 1 || f.closes != 1 {
		t.Fatalf("the recovered run completed the delivery and cleared the wait: %+v fixture=%+v", d, f)
	}
	if it, err = s.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.Status != "closed" {
		t.Fatalf("the recovered issue is closed: %+v %v", it, err)
	}
}

func TestModelRouteTimeoutExhaustionPauseKeepsCause806(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	fixed := time.Date(2026, 12, 23, 7, 10, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	// A long failure summary with echoed prompt/issue text, reconnect logs
	// and a credential ahead of the real tail cause: what the user sees
	// must keep the failing stage and timeout cause without leaking it.
	padding := strings.Repeat("回显的提示词与工单正文（含重连日志 attempt=1..20） ", 25)
	secret := "Authorization: Bearer ghp_AAAABBBBCCCCDDDDEEEEFFFF1234"
	summary := modelWaitSummary806(padding + routeTimeout806 + " after reconnect; " + secret)
	if len([]rune(summary)) <= 600 {
		t.Fatalf("test premise: summary must exceed the bounded window: %d runes", len([]rune(summary)))
	}

	for attempt := 1; attempt <= maxWaitCount+1; attempt++ {
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatalf("attempt %d claim: %+v %v", attempt, j, err)
		}
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "wait", Summary: summary}); err != nil {
			t.Fatalf("attempt %d finish: %v", attempt, err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if attempt <= maxWaitCount {
			if d.Hold != "" || d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != attempt {
				t.Fatalf("attempt %d must stay an automatic wait: %+v", attempt, d.Wait)
			}
			it, err := s.Item(ctx, pr.Name, j.Issue.ID)
			if err != nil || it.Status != "blocked" || it.WaitKind != "model" || it.WaitNext == nil || !it.WaitNext.Equal(d.Wait.Next) {
				t.Fatalf("attempt %d item: %+v err=%v", attempt, it, err)
			}
			for _, shown := range []string{it.Detail, it.Reply()} {
				if !strings.Contains(shown, "模型调用阶段，工作区路由发现超时") ||
					!strings.Contains(shown, "无需人工介入") {
					t.Fatalf("attempt %d user-facing wait lacks the specific cause/no-action wording: %q", attempt, shown)
				}
				if strings.Contains(shown, "ghp_AAAABBBB") || strings.Contains(shown, "Bearer ghp_") {
					t.Fatalf("attempt %d wait leaked the credential: %q", attempt, shown)
				}
			}
			if strings.ContainsAny(d.Detail, "\r\n") {
				t.Fatalf("attempt %d wait detail is not single-line: %q", attempt, d.Detail)
			}
			fixed = d.Wait.Next
			continue
		}
		if d.Hold != "paused" || d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != maxWaitCount+1 {
			t.Fatalf("the exhausted budget pauses for a human: hold=%q wait=%+v", d.Hold, d.Wait)
		}
		if strings.Contains(d.Wait.Reason, "ghp_AAAABBBB") || strings.Contains(d.Wait.Reason, "Bearer ghp_") {
			t.Fatalf("the persisted exhausted reason leaked the credential: %q", d.Wait.Reason)
		}
		for _, want := range []string{
			"自动等待 7 次后仍未恢复，已暂停等待人工处理",
			routeTimeout806,
			"可通过恢复入口继续",
			"取消任务",
		} {
			if !strings.Contains(d.Detail, want) {
				t.Fatalf("the pause detail %q lacks %q", d.Detail, want)
			}
		}
		if strings.Contains(d.Detail, "ghp_AAAABBBB") || strings.Contains(d.Detail, "Bearer ghp_") {
			t.Fatalf("the pause detail leaked the credential: %q", d.Detail)
		}
		if strings.ContainsAny(d.Detail, "\r\n") || len([]rune(d.Detail)) > waitBudget+1 {
			t.Fatalf("the pause detail stays single-line and bounded: %d runes %q", len([]rune(d.Detail)), d.Detail)
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.Status != "paused" || it.WaitKind != "" || it.WaitNext != nil {
			t.Fatalf("the exhausted wait is a human pause, not an automatic wait: %+v err=%v", it, err)
		}
		reply := it.Reply()
		for _, want := range []string{"已暂停", routeTimeout806, "恢复入口"} {
			if !strings.Contains(reply, want) {
				t.Fatalf("the pause reply %q lacks %q", reply, want)
			}
		}
		for _, absent := range []string{"ghp_AAAABBBB", "Bearer ghp_", "自动重试，无需人工介入"} {
			if strings.Contains(reply, absent) {
				t.Fatalf("the pause reply %q must not carry %q", reply, absent)
			}
		}
		if still, err := s.Claim(ctx); err != nil || still.Claim != "" {
			t.Fatalf("a human pause is not auto-claimed: %+v %v", still, err)
		}
	}
}

func TestModelRouteTimeoutShortSummaryExhaustionNoStalePromise806(t *testing.T) {
	t.Parallel()
	s, host, pr, root := setup(t, false)
	ctx := t.Context()
	fixed := time.Date(2026, 12, 23, 7, 10, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	// The real short summary — no padding at all: the runner's automatic-
	// recovery promise fits whole inside the bounded window, so the
	// exhaustion pause must strip it server-side; the kept cause is only
	// the failing stage and the real timeout.
	summary := modelWaitSummary806(routeTimeout806)

	for attempt := 1; attempt <= maxWaitCount+1; attempt++ {
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatalf("attempt %d claim: %+v %v", attempt, j, err)
		}
		if err := s.Finish(ctx, j.Claim, p.Result{Status: "wait", Summary: summary}); err != nil {
			t.Fatalf("attempt %d finish: %v", attempt, err)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if attempt <= maxWaitCount {
			if d.Hold != "" || d.Wait == nil || d.Wait.Kind != "model" || d.Wait.Count != attempt {
				t.Fatalf("attempt %d must stay an automatic wait: %+v", attempt, d.Wait)
			}
			if fixed2 := d.Wait.Next; fixed2.Before(fixed) {
				t.Fatalf("attempt %d wait scheduled in the past: %+v", attempt, d.Wait)
			}
			if attempt == 1 {
				// Restart on a record that predates the optional wait facts.
				s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: host}, true)
				if err != nil {
					t.Fatal(err)
				}
				s.now = func() time.Time { return fixed }
				if before, err := s.Claim(ctx); err != nil || before.Claim != "" {
					t.Fatalf("legacy wait was claimable before its saved retry: %+v, %v", before, err)
				}
			}
			fixed = d.Wait.Next
			continue
		}
		if d.Hold != "paused" || d.Wait == nil || d.Wait.Count != maxWaitCount+1 {
			t.Fatalf("the exhausted short-summary wait pauses for a human: hold=%q wait=%+v", d.Hold, d.Wait)
		}
		for _, want := range []string{
			"自动等待 7 次后仍未恢复，已暂停等待人工处理",
			routeTimeout806,
			"可通过恢复入口继续",
			"取消任务",
		} {
			if !strings.Contains(d.Detail, want) {
				t.Fatalf("the pause detail %q lacks %q", d.Detail, want)
			}
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil || it.Status != "paused" {
			t.Fatalf("attempt %d item: %+v err=%v", attempt, it, err)
		}
		for _, shown := range []string{d.Detail, it.Reply()} {
			for _, absent := range []string{"无需人工介入", "自动继续", "重新检查"} {
				if strings.Contains(shown, absent) {
					t.Fatalf("the exhausted pause must not carry the stale automatic promise %q: %q", absent, shown)
				}
			}
		}
		if still, err := s.Claim(ctx); err != nil || still.Claim != "" {
			t.Fatalf("a human pause is not auto-claimed: %+v %v", still, err)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
			t.Fatal(err)
		}
		if job := waitClaim(t, s); job.Issue.ID != j.Issue.ID {
			t.Fatalf("legacy wait resumed a different issue: %+v", job)
		}
	}
}

func TestModelPermanentRefusalStaysNeedsInput806(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		summary string
		want    string
	}{
		{
			name:    "permission refusal after earlier reconnect timeout",
			summary: "execution: phase model-call: workspace routing discovery timed out earlier; reconnect attempt 3; codex: permission denied",
			want:    "permission denied",
		},
		{
			name:    "auth refusal after earlier timeout",
			summary: "execution: phase model-call: request timed out; HTTP 401: invalid api key",
			want:    "HTTP 401",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, pr, _ := setup(t, false)
			ctx := t.Context()
			fixed := time.Date(2026, 12, 23, 7, 10, 0, 0, time.UTC)
			s.now = func() time.Time { return fixed }
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("claim: %+v %v", j, err)
			}
			if err := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: tc.summary}); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			if d.Hold != "needs_input" || d.Wait != nil {
				t.Fatalf("a real refusal stays a human hold with no automatic wait: %+v", d)
			}
			for _, want := range []string{"failed:", "phase model-call:", tc.want} {
				if !strings.Contains(d.Detail, want) {
					t.Fatalf("the hold detail %q lacks %q", d.Detail, want)
				}
			}
			it, err := s.Item(ctx, pr.Name, j.Issue.ID)
			if err != nil || it.Status != "needs_input" || it.WaitKind != "" || it.WaitNext != nil {
				t.Fatalf("the item is a needs_input hold, not an automatic wait: %+v err=%v", it, err)
			}
			reply := it.Reply()
			for _, want := range []string{"正在等待你的答复", tc.want} {
				if !strings.Contains(reply, want) {
					t.Fatalf("the refusal reply %q lacks %q", reply, want)
				}
			}
			for _, absent := range []string{"自动重试", "无需人工介入", "+08:00"} {
				if strings.Contains(reply, absent) {
					t.Fatalf("a permanent refusal must not promise automatic recovery: %q", reply)
				}
			}
			fixed = fixed.Add(time.Hour)
			if next, err := s.Claim(ctx); err != nil || next.Claim != "" {
				t.Fatalf("a needs_input refusal is never auto-claimed later: %+v %v", next, err)
			}
		})
	}
}
