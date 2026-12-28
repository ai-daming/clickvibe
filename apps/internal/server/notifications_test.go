package server

import (
	"errors"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func startEvent(id string) p.Event {
	return p.Event{Agent: "team", Role: "system", Kind: "start", ID: id}
}

func nextNotice(t *testing.T, ch <-chan p.Comment) p.Comment {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(3 * time.Second):
		t.Fatal("no notification")
		return p.Comment{}
	}
}

func TestActualTeamAndResultNotifications(t *testing.T) {
	for _, manual := range []bool{false, true} {
		s, f, pr, root := setup(t, manual)
		ch := make(chan p.Comment, 8)
		notify := func(i p.Item, c p.Comment) {
			if i.Issue.ID == "opaque" && i.Project == pr.Name {
				ch <- c
			}
		}
		s.OnIssueMessage(notify)
		j, r := ready(t, s)
		ctx := t.Context()
		item, e := s.Item(ctx, pr.Name, j.Issue.ID)
		if e != nil || item.Status != "starting" || item.Reply() == "" {
			t.Fatal(e, item)
		}
		if err := s.Log(ctx, j.Claim, p.Event{Role: "runner", Agent: "runner", ID: "node.start", Kind: "start"}); err != nil {
			t.Fatal(err)
		}
		if len(ch) != 0 {
			t.Fatal("announced on claim")
		}
		if err := s.Log(ctx, j.Claim, startEvent("team1")); err != nil {
			t.Fatal(err)
		}
		a := nextNotice(t, ch)
		if a.Role != "server" || !strings.Contains(a.Text, "开始干活") || !strings.Contains(a.Text, "#opaque") || strings.Contains(a.Text, "Ubuntu") {
			t.Fatal(a)
		}
		restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
		if err != nil {
			t.Fatal(err)
		}
		s = restarted
		s.OnIssueMessage(notify)
		for _, id := range []string{"team1", "team2"} {
			if err = s.Log(ctx, j.Claim, startEvent(id)); err != nil {
				t.Fatal(err)
			}
		}
		item, e = s.Item(ctx, pr.Name, j.Issue.ID)
		if e != nil || item.Status != "running" || item.Reply() != "" {
			t.Fatal(item, e)
		}
		if err = s.Finish(ctx, j.Claim, r); err != nil {
			t.Fatal(err)
		}
		b := nextNotice(t, ch)
		// A manual candidate now owes the approval notice first (#783): it
		// goes out under the stable candidate-bound identifier the moment
		// the approval hold saves, before the release's own finish line.
		approvalID := ""
		if manual {
			if b.Role != "server" || !strings.Contains(b.Text, "#opaque") || !strings.Contains(b.Text, "等待批准合并") || strings.Contains(b.Text, "执行结束") || b.RequestID == "" {
				t.Fatal(b)
			}
			approvalID = b.RequestID
			b = nextNotice(t, ch)
		}
		if b.Role != "server" || !strings.Contains(b.Text, "#opaque") || !strings.Contains(b.Text, "执行结束") || a.RequestID == b.RequestID || b.RequestID == approvalID {
			t.Fatal(b)
		}
		if manual && (!strings.Contains(b.Text, "等待批准") || strings.Contains(b.Text, "#opaque 已完成")) || !manual && !strings.Contains(b.Text, "已完成") {
			t.Fatal(b)
		}
		if err = s.Finish(ctx, j.Claim, r); !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
		if err = s.Log(ctx, j.Claim, startEvent("late")); err != nil {
			t.Fatal(err)
		}
		if len(f.comments[j.Issue.ID]) != 0 || len(ch) > 0 {
			t.Fatal("duplicated or published an internal notice")
		}
	}
}
func TestFailedStartAndStaleAction(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	ch := make(chan p.Comment, 4)
	s.OnIssueMessage(func(_ p.Item, c p.Comment) { ch <- c })
	j := waitClaim(t, s)
	const cause = "workspace not ready: 需要答复，继续执行吗？"
	if e := s.Finish(ctx, j.Claim, p.Result{Status: "failed", Summary: cause}); e != nil {
		t.Fatal(e)
	}
	note := nextNotice(t, ch)
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Result == nil || it.Result.Kind != p.ResultFailed || it.Result.Detail != cause || it.Result.WaitID != "" || it.Result.HasQuestion() || it.QuestionID != "" {
		t.Fatalf("failure became a question: %+v %v", it, err)
	}
	if note.RequestID != hash(j.Claim, "finish") || !strings.HasSuffix(note.Text, it.Reply()) || !strings.Contains(note.Text, cause) || !strings.Contains(it.Progress.Pulse, cause) {
		t.Fatal(note, it.Progress)
	}
	question := it
	question.Result = &p.ResultFact{Kind: p.ResultNeedsInput, WaitID: "q", Question: cause, Detail: cause}
	if question.Reply() == it.Reply() || progress(question, nil, time.Time{}, nil).Stage == it.Progress.Stage {
		t.Fatal("same wording must not conflate a failure and a real question")
	}
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume", ExpectedStatus: "needs_input"}
	if e := s.Act(ctx, a); e != nil {
		t.Fatal(e)
	}
	j, _ = s.Claim(ctx)
	if e := s.Act(ctx, a); e == nil || s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal("old control revoked a new Team", e)
	}
	if err := s.Log(ctx, j.Claim, startEvent("started")); err != nil {
		t.Fatal(err)
	}
	nextNotice(t, ch)
	if e := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "pause"}); e != nil {
		t.Fatal(e)
	}
	if got := nextNotice(t, ch); !strings.Contains(got.Text, "暂停") || f.merges != 0 {
		t.Fatal(got)
	}
}

func TestExpiredTeamCannotAnnounceOrDeliverAgain(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	ch := make(chan p.Comment, 8)
	s.OnIssueMessage(func(_ p.Item, c p.Comment) { ch <- c })
	j, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Log(ctx, j.Claim, startEvent("live")); err != nil {
		t.Fatal(err)
	}
	nextNotice(t, ch)
	now := s.now().Add(ttl + time.Second)
	s.now = func() time.Time { return now }
	if it, err := s.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.Status != "available" {
		t.Fatal(it, err)
	}
	select {
	case got := <-ch:
		t.Fatalf("expiry alone must not announce a terminal event: %+v", got)
	default:
	}
	if err = s.Log(ctx, j.Claim, startEvent("delayed")); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, j.Claim, p.Result{Status: "failed"}); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	other, err := s.Claim(ctx)
	if err != nil || other.Claim == j.Claim {
		t.Fatal(err, other)
	}
	if got := nextNotice(t, ch); !strings.Contains(got.Text, "过期") || strings.Contains(got.Text, "已完成") {
		t.Fatal(got)
	}
	if err = s.Log(ctx, other.Claim, startEvent("again")); err != nil {
		t.Fatal(err)
	}
	if got := nextNotice(t, ch); !strings.Contains(got.Text, "开始干活") {
		t.Fatal(got)
	}
}
func TestReworkOfOldCandidateLeavesNewHeadInReview(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	j, res := ready(t, s)
	ctx := t.Context()
	if err := s.Finish(ctx, j.Claim, res); err != nil {
		t.Fatal(err)
	}
	a := p.Action{Action: "reply", ExpectedStatus: "approval", Project: pr.Name, Issue: j.Issue.ID, Text: "请继续改", Head: "old"}
	if err := s.Act(ctx, a); err == nil {
		t.Fatal("stale rework accepted")
	}
	if it, err := s.Item(ctx, pr.Name, j.Issue.ID); err != nil || it.Status != "approval" || it.PR.Head != res.Head || len(f.comments[a.Issue]) != 0 {
		t.Fatal(err, it)
	}
	a.Head = res.Head
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
}
