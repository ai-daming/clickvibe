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

	"github.com/ai-daming/clickvibe/apps/standalone/internal/node"
	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func (f *fixture) Comments(_ context.Context, id string) ([]p.Comment, error) {
	return f.comments[id], f.commentErr
}
func (f *fixture) Comment(_ context.Context, id string, c p.Comment) error {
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
	s.OnLeadComment(func(project, issue string, c p.Comment) { notified <- project + "/" + issue + "/" + c.Text })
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
