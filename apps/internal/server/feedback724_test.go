package server

import (
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func failed724(t *testing.T, s *Server) (p.Job, p.Result) {
	t.Helper()
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	return j, p.Result{Status: "failed", Summary: "构建失败"}
}

func hold724(t *testing.T, s *Server, pr p.Project, j p.Job, r p.Result) {
	t.Helper()
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Hold != "needs_input" || !strings.Contains(d.Detail, r.Summary) {
		t.Fatalf("hold %+v", d)
	}
	if next, err := s.Claim(t.Context()); err != nil || next.Claim != "" {
		t.Fatalf("re-claimed: %+v %v", next, err)
	}
}

func release724(t *testing.T, s *Server, pr p.Project, j p.Job, r p.Result) p.Job {
	t.Helper()
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Hold != "" {
		t.Fatalf("hold %+v", d)
	}
	next, err := s.Claim(t.Context())
	if err != nil || next.Claim == "" {
		t.Fatalf("no re-claim: %+v %v", next, err)
	}
	return next
}

// A failed round interrupted only by the Team's own progress comments must
// not look like late user feedback: the result ends in the normal failed
// hold, the failure reason stays identical, and the issue is not
// immediately re-claimed.
func TestFailedRoundIgnoresTeamProgressComments(t *testing.T) {
	t.Parallel()
	for _, c := range []p.Comment{
		{ID: "p1", Role: "lead", RequestID: "r1", Text: "第一轮进展：已完成调研"},
		{ID: "p2", Role: "system", Text: "✅ Issue #opaque 已由 Team 领取"},
		{ID: "p3", Role: "assistant", Text: "worker 输出"},
		{ID: "p4", Role: "server", RequestID: "x", Text: "通知"},
	} {
		s, f, pr, _ := setup(t, false)
		j, r := failed724(t, s)
		if err := f.Comment(t.Context(), j.Issue.ID, c); err != nil {
			t.Fatal(err)
		}
		hold724(t, s, pr, j, r)
	}
}

// Unchanged feedback — none at all, or an existing user reply plus only
// Lead progress — keeps the same failure reason and holds instead of
// re-claiming.
func TestFailedRoundUnchangedFeedbackHolds(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := failed724(t, s)
	hold724(t, s, pr, j, r)

	s, f, pr, _ = setup(t, false)
	if err := f.Comment(t.Context(), "opaque", p.Comment{ID: "e1", Role: "user", Text: "claim 前的用户反馈", RequestID: "h0"}); err != nil {
		t.Fatal(err)
	}
	j, r = failed724(t, s)
	if err := f.Comment(t.Context(), j.Issue.ID, p.Comment{ID: "p1", Role: "lead", RequestID: "r1", Text: "进展"}); err != nil {
		t.Fatal(err)
	}
	hold724(t, s, pr, j, r)
}

// Late genuine user feedback — a new reply, a native GitHub comment or a
// multi-line reply — still releases the failed round for the next claim,
// which reads the unread comment.
func TestFailedRoundPreservesLateUserFeedback(t *testing.T) {
	t.Parallel()
	late := []p.Comment{
		{ID: "u1", Role: "user", Text: "改用蓝色主题", RequestID: "h1"},
		{ID: "u2", Role: "user", Author: "octocat", Text: "原生 GitHub 留言：补一个测试"},
		{ID: "u3", Role: "user", Text: "多行反馈\n第二行是新的硬性要求"},
		{ID: "u4", Role: "reviewer", Text: "未知角色保守按人工反馈处理"},
	}
	for _, c := range late {
		s, f, pr, _ := setup(t, false)
		j, r := failed724(t, s)
		if err := f.Comment(t.Context(), j.Issue.ID, c); err != nil {
			t.Fatal(err)
		}
		next := release724(t, s, pr, j, r)
		if !strings.Contains(next.Feedback, c.Text) {
			t.Fatalf("unread feedback lost: %q", next.Feedback)
		}
	}
}

// An edit of a user comment that existed before the claim changes the
// human feedback, so the failed round still releases for the next claim.
func TestFailedRoundDetectsEditedUserFeedback(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	if err := f.Comment(t.Context(), "opaque", p.Comment{ID: "e1", Role: "user", Text: "保持原样", RequestID: "h0"}); err != nil {
		t.Fatal(err)
	}
	j, r := failed724(t, s)
	if err := s.leadComment(t.Context(), j.Claim, p.Comment{RequestID: "progress1", Text: "进展"}); err != nil {
		t.Fatal(err)
	}
	f.comments[j.Issue.ID][0].Text = "编辑后的新需求：换布局"
	// Reading the revision does not prove that the failing model consumed it.
	if _, err := s.comments(t.Context(), j.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.leadComment(t.Context(), j.Claim, p.Comment{RequestID: "progress2", Text: "继续检查"}); err != nil {
		t.Fatal(err)
	}
	next := release724(t, s, pr, j, r)
	if !strings.Contains(next.Feedback, "换布局") {
		t.Fatalf("re-claim lost the edit: %q", next.Feedback)
	}
}

// A user may rewrite the issue body or title directly during a failed
// round: even with only Lead progress comments, the changed issue-version
// digest releases the round so the next claim reads the new requirements.
func TestFailedRoundDetectsIssueEdit(t *testing.T) {
	t.Parallel()
	for _, title := range []bool{false, true} {
		s, f, pr, _ := setup(t, false)
		j, r := failed724(t, s)
		if title {
			f.issues[0].Title = "新标题需求"
		} else {
			f.issues[0].Body = "直接改正文的新需求"
		}
		if err := f.Comment(t.Context(), j.Issue.ID, p.Comment{ID: "p1", Role: "lead", RequestID: "r1", Text: "进展"}); err != nil {
			t.Fatal(err)
		}
		next := release724(t, s, pr, j, r)
		if title && next.Issue.Title != "新标题需求" {
			t.Fatalf("next claim missed the title edit: %+v", next.Issue)
		}
		if !title && !strings.Contains(next.Issue.Body, "直接改正文的新需求") {
			t.Fatalf("next claim missed the body edit: %+v", next.Issue)
		}
	}
}

// Failure path: a failed round's issue read failure is never misread as an
// unchanged basis — the claim is kept, no write repeats, and the retried
// delivery still sees the changed requirements.
func TestFailedRoundIssueReadFailure(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := failed724(t, s)
	f.failGet = 1
	if err := s.Finish(t.Context(), j.Claim, r); err == nil {
		t.Fatal("read failure swallowed")
	}
	if s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal("read failure released the claim")
	}
	f.issues[0].Body = "读取失败后才出现的新需求"
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	next, err := s.Claim(t.Context())
	if err != nil || next.Claim == "" || !strings.Contains(next.Issue.Body, "读取失败后才出现的新需求") {
		t.Fatalf("retry lost the edit: %+v %v", next, err)
	}
}

// The digest is structural, not transcript-joined: rewriting a user
// comment's identity (same rendered text, new ID) leaves the Transcript
// identical but still counts as changed human feedback.
func TestFailedRoundDigestIsStructural(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	if err := f.Comment(t.Context(), "opaque", p.Comment{ID: "1", Role: "user", Text: "同一句话", RequestID: "h0"}); err != nil {
		t.Fatal(err)
	}
	j, r := failed724(t, s)
	// Same text, different ID: the rendering cannot tell them apart.
	f.comments["opaque"][0].ID = "1b"
	if got := p.Transcript(f.comments["opaque"]); got != j.Feedback {
		t.Fatalf("test premise: transcripts must render identically: %q vs %q", got, j.Feedback)
	}
	release724(t, s, pr, j, r)
}

// Failure path: a comment read failure is never misread as an unchanged
// feedback set — the claim is kept and the cause is returned.
func TestFailedRoundCommentReadFailure(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	j, r := failed724(t, s)
	f.commentErr = errors.New("comments transport down")
	if err := s.Finish(t.Context(), j.Claim, r); !errors.Is(err, f.commentErr) {
		t.Fatal(err)
	}
	if s.owner(pr.Name, j.Issue.ID) != j.Claim {
		t.Fatal("read failure released the claim")
	}
}

// The human feedback digest survives a server restart through the
// persisted lease: progress comments posted before the restart still do
// not release the failed round, and a user comment deleted across the
// restart — where the empty transcript matches the claim-time Feedback
// rendering anyway — still releases.
func TestFailedRoundDigestSurvivesRestart(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	j, r := failed724(t, s)
	if err := f.Comment(t.Context(), j.Issue.ID, p.Comment{ID: "p1", Role: "lead", RequestID: "r1", Text: "进展"}); err != nil {
		t.Fatal(err)
	}
	s, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	hold724(t, s, pr, j, r)

	// Deletion across the restart: the claim saw a user reply, the restart
	// wiped the lease's transcript copy (json:"-"), so after deletion both
	// the thread and the lease's Feedback render empty — only the persisted
	// digest still proves the human feedback disappeared.
	s, f, pr, root = setup(t, false)
	if err := f.Comment(t.Context(), "opaque", p.Comment{ID: "e1", Role: "user", Text: "会被删除的反馈", RequestID: "h0"}); err != nil {
		t.Fatal(err)
	}
	j, r = failed724(t, s)
	if j.FeedbackHuman == "" || !strings.Contains(j.Feedback, "会被删除的反馈") {
		t.Fatalf("premise: %q %q", j.Feedback, j.FeedbackHuman)
	}
	s, err = New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, true)
	if err != nil {
		t.Fatal(err)
	}
	delete(f.comments, j.Issue.ID)
	if p.Transcript(f.comments[j.Issue.ID]) != "" {
		t.Fatalf("premise: %q", p.Transcript(f.comments[j.Issue.ID]))
	}
	release724(t, s, pr, j, r)
}
