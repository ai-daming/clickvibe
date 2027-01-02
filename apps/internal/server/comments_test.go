package server

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (f *fixture) Comments(_ context.Context, id string) ([]p.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]p.Comment(nil), f.comments[id]...), f.commentErr
}
func (f *fixture) Comment(ctx context.Context, id string, c p.Comment) error {
	f.mu.Lock()
	if id == f.gateIssue && f.commentGate != nil {
		entered, gate := f.commentEntered, f.commentGate
		f.mu.Unlock()
		if entered != nil {
			close(entered)
		}
		<-gate
		f.mu.Lock()
		// Only the first gated write blocks; later writes pass through.
		f.commentGate = nil
		f.gateIssue = ""
	}
	defer f.mu.Unlock()
	if f.commentErr != nil {
		return f.commentErr
	}
	if f.comments == nil {
		f.comments = make(map[string][]p.Comment)
	}
	f.comments[id] = append(f.comments[id], c)
	return nil
}

func TestIssueCommentIsTheOnlyDiscussion(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "第二个，浅一些", RequestID: "human1"}
	if err = s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got := f.comments[a.Issue]; len(got) != 1 || got[0].Text != a.Text || got[0].Role != "user" || got[0].RequestID != a.RequestID {
		t.Fatal(got)
	}
	if s.owner(pr.Name, a.Issue) != j.Claim {
		t.Fatal("reply lost the original team")
	}
	// Simulate a native edit and a native reply while the server is offline.
	f.comments[a.Issue][0].Text = "绿色"
	if err = f.Comment(ctx, a.Issue, p.Comment{ID: "2", Role: "user", Author: "alice", Text: "边框保持原样"}); err != nil {
		t.Fatal(err)
	}
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.feedback(ctx, j.Claim)
	if err != nil || strings.Contains(got, a.Text) || !strings.Contains(got, "绿色") || !strings.Contains(got, "边框保持原样") {
		t.Fatal(err, got)
	}
	s.now = func() time.Time { return time.Now().Add(2 * ttl) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" || next.Claim == j.Claim || next.Feedback != got {
		t.Fatal(err, next)
	}
}

func TestCommentFailurePreservesDecision(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	f.commentErr = errors.New("comment transport error")
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "hello"}); !errors.Is(err, f.commentErr) {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.Claim, r); !errors.Is(err, f.commentErr) || f.merges != 0 || s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal(err, f.merges)
	}
}

func TestClaimCommentsHTTP(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := s.Claim(ctx)
	web := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer web.Close()
	cli := node.NewClient(web.URL, "key", j.Claim, t.TempDir())
	notified := make(chan string, 1)
	s.OnIssueMessage(func(it p.Item, c p.Comment) { notified <- it.Project + "/" + it.Issue.ID + "/" + c.Text })
	question := p.Comment{RequestID: "ask1", Text: "方案 A 还是 B？", Role: "lead"}
	if err := cli.Comment(ctx, question); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-notified:
		if got != pr.Name+"/"+j.Issue.ID+"/"+question.Text {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no notification")
	}
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: j.Issue.ID, Text: "用第二个"}); err != nil {
		t.Fatal(err)
	}
	got, err := cli.Comments(ctx)
	if err != nil || len(got) != 2 || got[0].Role != "lead" || got[1].Text != "用第二个" || s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal(got, err)
	}
	if err = s.Act(ctx, p.Action{Action: "pause", Project: pr.Name, Issue: j.Issue.ID}); err != nil {
		t.Fatal(err)
	}
	if err = cli.Comment(ctx, question); !errors.Is(err, node.ErrRevoked) {
		t.Fatal(err)
	}
	if _, err = cli.Comments(ctx); !errors.Is(err, node.ErrRevoked) {
		t.Fatal(err)
	}
	if err = s.Comment(ctx, pr.Name, j.Issue.ID, p.Comment{Role: "user", Text: "批准是否会自动合并？"}); err != nil {
		t.Fatal(err)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" || len(f.comments[j.Issue.ID]) != 3 || f.merges != 0 {
		t.Fatal(err, job, f)
	}
}

func TestIssueHistoryIsNotCopiedIntoLease(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	const msg = "only-in-the-issue-history"
	if err := f.Comment(ctx, "opaque", p.Comment{Role: "user", Text: msg}); err != nil {
		t.Fatal(err)
	}
	j, r := ready(t, s)
	data, err := os.ReadFile(filepath.Join(root, "leases", j.Claim+".json"))
	if err != nil || strings.Contains(string(data), msg) {
		t.Fatalf("lease contains conversation or cannot be read: %v", err)
	}
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.feedback(ctx, j.Claim)
	if err != nil || !strings.Contains(got, msg) {
		t.Fatal(err, got)
	}
	r.FeedbackDigest = p.FeedbackDigest(got)
	if err = s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 {
		t.Fatal(err, f.merges)
	}
}

func TestLiveQuestionTracksOnlyCurrentTeam(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	if err = s.Log(ctx, j.Claim, startEvent("team")); err != nil {
		t.Fatal(err)
	}
	id := j.Issue.ID
	check := func(want string) {
		t.Helper()
		items, err := s.Items(ctx, pr.Name)
		if err != nil || len(items) != 1 || items[0].Status != "running" || items[0].QuestionID != want || items[0].Reply() != "" {
			t.Fatal(want, items, err)
		}
		it, _, err := s.Discussion(ctx, pr.Name, id)
		if err != nil || it.QuestionID != want || (want != "" && it.Detail != "等待你答复？") || it.Status != "running" || s.owner(pr.Name, id) != j.Claim {
			t.Fatal(want, it, err)
		}
	}
	ask := func(qid string, wait bool) error {
		return s.leadComment(ctx, j.Claim, p.Comment{RequestID: qid, Role: "lead", Text: "等待你答复？", NeedsInput: wait})
	}
	if err = ask("progress", false); err != nil {
		t.Fatal(err)
	}
	check("")
	f.commentErr = errors.New("failed to send")
	if err = ask("failed", true); err == nil {
		t.Fatal("question write must fail")
	}
	f.commentErr = nil
	check("")
	if err = ask("question1", true); err != nil {
		t.Fatal(err)
	}
	check("question1")
	data, err := os.ReadFile(filepath.Join(root, "leases", j.Claim+".json"))
	if err != nil || strings.Contains(string(data), "等待你答复") {
		t.Fatal("lease must only reference the comment", err)
	}
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	check("question1")
	f.commentErr = errors.New("failed to answer")
	reply := p.Comment{Role: "user", Text: "先检查第二个", RequestID: "r1"}
	if err = s.Comment(ctx, pr.Name, id, reply); err == nil {
		t.Fatal("reply write must fail")
	}
	f.commentErr = nil
	check("question1")
	if err = s.Comment(ctx, pr.Name, id, reply); err != nil {
		t.Fatal(err)
	}
	// A plain comment is a supplement (#950): it never implicitly answers
	// the live question; the Team's answered event clears it once read.
	check("question1")
	if err = ask("question2", true); err != nil {
		t.Fatal(err)
	}
	// A delayed receipt for the first question must not hide the second.
	answered := func(qid string) {
		t.Helper()
		if err := s.Log(ctx, j.Claim, p.Event{ID: "answer-" + qid, Agent: "lead", Role: "lead", Kind: "answered", To: qid}); err != nil {
			t.Fatal(err)
		}
	}
	answered("question1")
	check("question2")
	// A native edit is observed by the Lead in its existing comment poll.
	f.comments[id][2].Text = "改用第一个"
	answered("question2")
	check("")
	if err = ask("question3", true); err != nil {
		t.Fatal(err)
	}
	// An explicit reply must bind the actual wait (#950): without the
	// verified wait identity it stays a supplement and the question holds.
	if err = s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: id, Text: "好"}); err != nil {
		t.Fatal(err)
	}
	check("question3")
	wait := "question3"
	if err = s.Act(ctx, p.Action{Action: "reply", Project: pr.Name, Issue: id, Text: "好", RequestID: "r3", ExpectedWaitID: &wait}); err != nil {
		t.Fatal(err)
	}
	check("")
	if err = ask("question4", true); err != nil {
		t.Fatal(err)
	}
	if err = s.Act(ctx, p.Action{Action: "pause", Project: pr.Name, Issue: id}); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, id)
	if err != nil || it.Status != "paused" || it.QuestionID != "" {
		t.Fatal(it, err)
	}
}

func TestWaitingDisplayWriteFailureDoesNotRepeatComment(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	if err := s.Log(ctx, j.Claim, startEvent("start")); err != nil {
		t.Fatal(err)
	}
	// The host accepts the Issue comment while the lease write fails.
	failed := false
	s.beforePersistLease = func(l *lease) error {
		if l.QuestionID != "wait1" {
			return nil
		}
		failed = true
		return errors.New("injected lease write failure")
	}
	err = s.leadComment(ctx, j.Claim, p.Comment{Role: "lead", RequestID: "wait1", Text: "Choose one", NeedsInput: true})
	s.beforePersistLease = nil
	if err != nil || len(f.comments[j.Issue.ID]) != 1 {
		t.Fatal(err, f.comments)
	}
	if !failed {
		t.Fatal("the display write never reached the injected persist failure")
	}
	if l, ok := s.leaseSnapshot(j.Claim); !ok || l.Released || l.QuestionID != "wait1" || !l.RunAt.IsZero() || !l.RunTracked {
		t.Fatal("delivered question lost from memory after its lease write failed", l.QuestionID, l.RunAt, ok)
	}
	// Verify the first successful renewal recovers the question on restart.
	if _, err = s.current(j.Claim, true); err != nil {
		t.Fatal(err)
	}
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.QuestionID != "wait1" || len(f.comments[j.Issue.ID]) != 1 {
		t.Fatal(err, it)
	}
	s.now = func() time.Time { return time.Now().Add(2 * ttl) }
	it, err = s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.QuestionID != "" || it.Status == "running" {
		t.Fatal(err, it)
	}
}
