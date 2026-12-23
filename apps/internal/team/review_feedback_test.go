package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type reviewConversationSink struct {
	recSink
	release string
}

func (s *reviewConversationSink) Log(ctx context.Context, e p.Event) error {
	if e.Kind == "review_invite" {
		s.mu.Lock()
		if len(s.comments) == 0 {
			s.comments = append(s.comments, p.Comment{ID: "user-1", Role: "user", Text: "有空间了，评审还在跑吗？"})
		}
		s.mu.Unlock()
	}
	return s.recSink.Log(ctx, e)
}

func (s *reviewConversationSink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments = append(s.comments, c)
	switch c.Text {
	case "评审仍在进行，已收到空间恢复的消息。":
		s.comments = append(s.comments, p.Comment{ID: "user-2", Role: "user", Text: "评审完成后还需要我做什么？"})
	case "请留意交付结果，当前无需操作。":
		return os.WriteFile(s.release, nil, 0600)
	}
	return nil
}

func TestLeadAnswersTwoMessagesWhileReviewerIsStillRunning(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := launchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/review-conversation"
	release := filepath.Join(bin, "replies-confirmed")
	lead := fakeModelIn(t, bin, "lead", `case "$n" in
3) grep -q '有空间了，评审还在跑吗？' "$d.in-$n.md" || exit 31 ;;
4) grep -q '评审完成后还需要我做什么？' "$d.in-$n.md" || exit 32
   grep -q '评审仍在进行，已收到空间恢复的消息。' "$d.in-$n.md" || exit 33 ;;
esac
case "$n" in
3|4)
  grep -q 'Checks: passed' "$d.in-$n.md" || exit 49
  tools=$(curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "$CLICKVIBE_MCP") || exit 34
  echo "$tools" | grep -q '"name":"cv_comment"' || exit 35
  if echo "$tools" | grep -Eq '"name":"cv_(assign|done|review|approve|needs_input|integrate|exec|board_post|talk)"'; then exit 36; fi
  denied=$(curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"carry":true}}}' "$CLICKVIBE_MCP") || exit 39
  echo "$denied" | grep -q '"isError":true' || exit 40 ;;
esac`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_comment","arguments":{"message":"评审仍在进行，已收到空间恢复的消息。"}}`,
		`{"name":"cv_comment","arguments":{"message":"请留意交付结果，当前无需操作。"}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `echo changed > feature.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"feature"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", fmt.Sprintf(`test -f feature.txt || exit 37
i=0
while [ ! -f %q ] && [ "$i" -lt 600 ]; do
  sleep 0.05
  i=$((i+1))
done
test -f %q || { echo "review ended without two replies" >&2; exit 38; }`, release, release), []string{
		`{"name":"cv_approve","arguments":{"summary":"feature verified"}}`,
	})
	sink := &reviewConversationSink{recSink: recSink{memSink: memSink{repo: repo}}, release: release}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, ShellFallback: lead, TimeoutSeconds: 35}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("both replies must arrive before the reviewer can conclude: result=%+v err=%v", r, err)
	}
	if modelTurns(&sink.memSink, "review") != 1 || countEvents(&sink.memSink, "check", "passed") != 1 || len(publishes(&sink.memSink)) != 1 {
		t.Fatalf("ordinary conversation should keep one check, review, and publish: %v", sink.kinds())
	}
	if len(sink.comments) != 4 || len(rounds(&sink.recSink)) != 1 || r.FeedbackDigest != p.FeedbackDigest(p.Transcript(sink.comments)) {
		t.Fatalf("wrong round or transcript: result=%+v comments=%+v", r, sink.comments)
	}
	if !sink.hasEvent("note", "Carried the standing approval") || !sink.hasEvent("model_in", "评审完成后还需要我做什么？") {
		t.Fatalf("the last message must also reach the formal Lead gate: %v", sink.kinds())
	}
	if r.Review.Message != "feature verified" {
		t.Fatalf("published result did not use independent approval: %+v", r.Review)
	}
}

type reviewRecoverySink struct {
	recSink
	release   string
	readFails bool
	attempts  []p.Comment
	readBack  bool
}

func (s *reviewRecoverySink) Log(ctx context.Context, e p.Event) error {
	if e.Kind == "review_invite" {
		s.mu.Lock()
		if len(s.comments) == 0 {
			s.comments = append(s.comments, p.Comment{ID: "change", Role: "user", Text: "请将交付内容调整为 v2"})
			s.readFails = true
		}
		s.mu.Unlock()
	}
	return s.recSink.Log(ctx, e)
}

func (s *reviewRecoverySink) Comments(ctx context.Context) ([]p.Comment, error) {
	s.mu.Lock()
	if s.readFails {
		s.readFails = false
		s.mu.Unlock()
		return nil, errors.New("tracker read unavailable")
	}
	if len(s.attempts) == 1 {
		s.readBack = true
	}
	s.mu.Unlock()
	return s.recSink.Comments(ctx)
}

func (s *reviewRecoverySink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts = append(s.attempts, c)
	switch len(s.attempts) {
	case 1:
		// The comment reached the tracker, but the Server may not have
		// confirmed it or enqueued a channel notification. The reviewer
		// is free to conclude while this write is still unconfirmed.
		s.comments = append(s.comments, c)
		if err := os.WriteFile(s.release, nil, 0600); err != nil {
			return err
		}
		return errors.New("comment acknowledgment dropped")
	case 2:
		if !s.readBack || c != s.attempts[0] {
			return errors.New("reply replayed without checking the exact stored request")
		}
		for _, e := range s.events {
			if e.Kind == "comment" && e.Text == c.Text {
				return errors.New("the unconfirmed attempt was logged as posted")
			}
		}
		return nil
	default:
		return errors.New("duplicate comment")
	}
}

func (s *reviewRecoverySink) RecordReview(ctx context.Context, r p.Review) error {
	if err := s.recSink.RecordReview(ctx, r); err != nil {
		return err
	}
	if r.Round == 1 {
		s.mu.Lock()
		s.comments = append(s.comments, p.Comment{ID: "end", Role: "user", Text: "发布前请补一个说明文件"})
		s.mu.Unlock()
	}
	return nil
}

func TestReviewConversationRecoversAndChecksReworkAndLateFeedback(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	repo, bin, dir := launchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/review-recovery"
	release := filepath.Join(bin, "reply-attempted")
	lead := fakeModelIn(t, bin, "lead", `case "$n" in
3) grep -q '请将交付内容调整为 v2' "$d.in-$n.md" || exit 41 ;;
4) grep -q '请将交付内容调整为 v2' "$d.in-$n.md" || exit 42
   grep -q '发布前请补一个说明文件' "$d.in-$n.md" || exit 43
   grep -q 'Feedback entry 1 received a discussion reply during review' "$d.in-$n.md" || exit 44
   grep -q 'Feedback entry 3 is a new or edited user message' "$d.in-$n.md" || exit 45 ;;
esac`, []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add v1"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_comment","arguments":{"message":"已收到 v2 修改要求，评审结束后会检查并处理。"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"update to v2 and add a guide"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `if [ "$n" = 1 ]; then
  echo v1 > feature.txt
else
  echo v2 > feature.txt
  echo guide > guide.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"v1 ready"}}`,
		`{"name":"cv_done","arguments":{"summary":"v2 and guide ready"}}`,
	})
	reviewer := fakeModelIn(t, bin, "reviewer", fmt.Sprintf(`if [ "$n" = 1 ]; then
  grep -qx v1 feature.txt || exit 46
  i=0
  while [ ! -f %q ] && [ "$i" -lt 950 ]; do
    sleep 0.05
    i=$((i+1))
  done
  test -f %q || { echo "review ended without a reply attempt" >&2; exit 47; }
else
  grep -qx v2 feature.txt && test -f guide.txt || exit 48
fi`, release, release), []string{
		`{"name":"cv_approve","arguments":{"summary":"baseline feature verified"}}`,
		`{"name":"cv_approve","arguments":{"summary":"updated v2 and guide verified"}}`,
	})
	sink := &reviewRecoverySink{recSink: recSink{memSink: memSink{repo: repo}}, release: release}
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 55}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("the recovered reply and both changes must be handled: result=%+v err=%v", r, err)
	}
	if len(sink.comments) != 3 || len(sink.attempts) != 2 || sink.attempts[0] != sink.attempts[1] || !sink.readBack {
		t.Fatalf("comment recovery must check first and use the same request: comments=%+v attempts=%+v", sink.comments, sink.attempts)
	}
	for _, want := range []string{"review conversation read comments: tracker read unavailable", "review conversation post comment: comment acknowledgment dropped", "New human comments arrived during review"} {
		if !sink.hasEvent("note", want) {
			t.Fatalf("missing %q: %v", want, sink.kinds())
		}
	}
	formal := rounds(&sink.recSink)
	if len(formal) != 2 || formal[0].Head == formal[1].Head || r.Review.Round != 2 || r.Head != formal[1].Head ||
		countEvents(&sink.memSink, "check", "passed") != 2 || len(publishes(&sink.memSink)) != 1 ||
		r.FeedbackDigest != p.FeedbackDigest(p.Transcript(sink.comments)) {
		t.Fatalf("both changes must reach a newly checked and approved candidate: result=%+v rounds=%+v", r, formal)
	}
	if countEvents(&sink.memSink, "comment", "已收到 v2 修改要求") != 1 ||
		strings.Contains(r.Summary, "baseline feature verified") {
		t.Fatalf("record exactly one confirmed reply and use the new approval: %+v %v", r, sink.kinds())
	}
}
