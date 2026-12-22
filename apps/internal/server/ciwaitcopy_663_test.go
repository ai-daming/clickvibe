package server

// The user-facing copy of a hosted-CI wait (#663): the pending gate verdict
// reaches the user as the Chinese wait cause naming the owed checks — never
// the internal English fault wording — and the release announcement of an
// issue that waits for CI reads as the wait it is, with no "本次执行结束"
// end prefix and no second copy of the wait sentence.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pendingCIError mirrors the real gate's pending verdict: it carries the
// typed pending state plus the Chinese user-facing wait cause.
type pendingCIError struct {
	job  string
	text string
}

func (e pendingCIError) Error() string {
	return "github verify merge state: required check " + e.job + " is not reported by GitHub"
}
func (e pendingCIError) CIState() string    { return "pending" }
func (e pendingCIError) CIWaitText() string { return e.text }

// pendingCIGate serves the pending verdict on the merge call.
type pendingCIGate struct {
	*gated
	err error
}

func (g *pendingCIGate) Merge(ctx context.Context, pr p.PR) error {
	if g.state != "" {
		return g.err
	}
	return g.gated.Merge(ctx, pr)
}

// The pending checks wait arms with the Chinese wait cause: the user line
// names the owed check and carries the absolute next check time, and the
// internal English verdict never reaches the Item.
func TestPendingCILineIsChineseWithoutInternalWording(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &pendingCIGate{gated: &gated{fixture: f, state: "pending"},
		err: pendingCIError{job: "apps", text: "必需检查 “apps” 尚未上报或仍在运行"}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "checks" {
		t.Fatalf("the pending checks armed the wait: %+v", d.Wait)
	}
	if strings.Contains(d.Wait.Reason, "not reported") || strings.Contains(d.Wait.Reason, "github verify") {
		t.Fatalf("the internal English verdict never becomes the user reason: %q", d.Wait.Reason)
	}
	if !strings.Contains(d.Detail, "已查询 1 次") || strings.Contains(d.Detail, "将于") || strings.Contains(d.Detail, "+08:00") {
		t.Fatalf("the persisted diagnostic stays clock-free with the query count: %q", d.Detail)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" || it.WaitKind != "checks" {
		t.Fatalf("the wait reads as a checks wait: %+v %v", it, err)
	}
	if it.WaitNext == nil || !strings.Contains(it.Detail, "已查询 1 次") || strings.Contains(it.Detail, "将于") || strings.Contains(it.Detail, "+08:00") {
		t.Fatalf("the task-detail item keeps the clock-free detail plus structured WaitNext: %+v", it)
	}
	reply := it.Reply()
	if strings.Contains(reply, "not reported") || strings.Contains(reply, "github verify") {
		t.Fatalf("the raw English internal string never reaches the user: %q", reply)
	}
	if !strings.Contains(reply, "“apps”") || !strings.Contains(reply, "（已查询 1 次，将于 ") || !strings.Contains(reply, "自动查询状态）：") {
		t.Fatalf("the user line names the owed check and the next status query: %q", reply)
	}
	// The requested notice keeps the schedule inside the heading; no second
	// sentence repeats it.
	if strings.Contains(reply, "\n将于 ") {
		t.Fatalf("the schedule renders inside the heading, not as a second sentence: %q", reply)
	}
	if strings.Contains(reply, "复检") {
		t.Fatalf("a normal CI wait no longer reads as a re-run: %q", reply)
	}
	if n := strings.Count(reply, "正在等待 CI 检查完成"); n != 1 {
		t.Fatalf("the wait sentence appears exactly once: %d in %q", n, reply)
	}
}

// The release announcement of an issue that waits for CI carries no end
// prefix: the handoff reads as the wait it is.
func TestFinishAnnounceOfWaitingItemHasNoEndPrefix(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &pendingCIGate{gated: &gated{fixture: f, state: "pending"},
		err: pendingCIError{job: "apps", text: "必需检查 “apps” 尚未上报或仍在运行"}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	ch := make(chan commentText, 4)
	s.OnIssueMessage(func(i p.Item, c p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID && c.Role == "server" {
			ch <- commentText{c.Text}
		}
	})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if strings.Contains(got.Text, "本次执行结束") {
			t.Fatalf("a CI-waiting handoff never reads as an end: %q", got.Text)
		}
		if !strings.Contains(got.Text, "等待 CI") {
			t.Fatalf("the handoff names the wait: %q", got.Text)
		}
		if !strings.Contains(got.Text, "（已查询 1 次，将于 ") || !strings.Contains(got.Text, " 自动查询状态）：必需检查 “apps” 尚未上报或仍在运行") {
			t.Fatalf("the handoff embeds the next status query in the heading: %q", got.Text)
		}
		if strings.Contains(got.Text, "复检") || strings.Contains(got.Text, "\n将于 ") {
			t.Fatalf("the handoff keeps one schedule sentence and never reads as a re-run: %q", got.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the release announcement never arrived")
	}
}

type commentText struct{ Text string }
