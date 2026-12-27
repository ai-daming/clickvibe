package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fakeStatefulModel is fakeModelIn with the scripted action chosen by the
// body from the turn's own durable state (its saved stdin and the member's
// workspace) instead of the invocation counter: the reviewer session is
// designed to re-call the model until a formal decision lands, so a model
// invoked once more within the same round must repeat that round's behavior
// — never consume the next round's scripted turn. The body sets params (or
// exits with its assertion code) after the stdin is saved to "$d.in-$n.md".
func fakeStatefulModel(t *testing.T, bin, name, body string) []string {
	t.Helper()
	os.MkdirAll(bin, 0o755)
	script := filepath.Join(bin, name)
	data := filepath.Join(bin, name+".lines")
	sh := fmt.Sprintf(`#!/bin/sh
d=%q
n=0
if [ -f "$d.n" ]; then read -r n < "$d.n" || n=0; fi
n=$((n+1))
echo "$n" > "$d.n" || { echo "fake model: cannot write $d.n" >&2; exit 21; }
cat > "$d.in-$n.md" || { echo "fake model: cannot save stdin $d.in-$n.md" >&2; exit 21; }
params=""
%s
if [ -n "$params" ]; then
  out=$(curl -sS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":'"$params"'}' "$CLICKVIBE_MCP" 2>&1) || { echo "tool call failed: $out" >&2; exit 23; }
  echo "$out" | grep -q '"isError":true' && { echo "tool call error: $out" >&2; exit 23; }
fi
echo "Completed the tool request"
`, data, body)
	if err := os.WriteFile(script, []byte(sh), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{script}
}

type reviewConversationSink struct {
	recSink
	release     string
	failWrites  int
	storeSecond bool
	firstWrites []p.Comment
	readBack    int
}

const firstReviewReply = "评审仍在进行，已收到空间恢复的消息。"

// withCommentPollForTest shortens only this Run's comment polling period so
// the real review conversation loop runs promptly; production cadence is
// untouched for every run that does not opt in.
func withCommentPollForTest(d time.Duration) RunOption {
	return func(t *team) { t.commentPoll = d }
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

func (s *reviewConversationSink) Comments(ctx context.Context) ([]p.Comment, error) {
	s.mu.Lock()
	s.readBack = len(s.firstWrites)
	s.mu.Unlock()
	return s.recSink.Comments(ctx)
}

func (s *reviewConversationSink) Comment(_ context.Context, c p.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch c.Text {
	case firstReviewReply:
		n := len(s.firstWrites)
		s.firstWrites = append(s.firstWrites, c)
		if s.readBack != n || c.RequestID == "" || !reflect.DeepEqual(c, s.firstWrites[0]) {
			return errors.New("reply replayed without reading back or changed the original request")
		}
		if s.storeSecond && n == 1 {
			s.comments = append(s.comments, c)
		}
		if n == s.failWrites-1 {
			s.comments = append(s.comments, p.Comment{ID: "user-2", Role: "user", Text: "评审完成后还需要我做什么？"})
		}
		if s.storeSecond && n == 1 {
			return errors.New("second acknowledgment dropped")
		}
		if n < s.failWrites {
			return errors.New("tracker write unavailable")
		}
		if !s.storeSecond {
			s.comments = append(s.comments, c)
		}
		if s.failWrites == 0 {
			s.comments = append(s.comments, p.Comment{ID: "user-2", Role: "user", Text: "评审完成后还需要我做什么？"})
		}
	case "请留意交付结果，当前无需操作。":
		s.comments = append(s.comments, c)
		return os.WriteFile(s.release, nil, 0600)
	default:
		return errors.New("unexpected reply")
	}
	return nil
}

func TestLeadAnswersTwoMessagesWhileReviewerIsStillRunning(t *testing.T) {
	parallelUnlessStandin(t)
	testReviewConversation(t, 0, false)
}

func TestReviewConversationResumesAfterTwoUnconfirmedWrites(t *testing.T) {
	parallelUnlessStandin(t)
	t.Run("both writes failed", func(t *testing.T) {
		testReviewConversation(t, 2, false)
	})
	t.Run("second write stored without acknowledgment", func(t *testing.T) {
		testReviewConversation(t, 2, true)
	})
}

func testReviewConversation(t *testing.T, failWrites int, storeSecond bool) {
	t.Helper()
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
while [ ! -f %q ] && [ "$i" -lt %d ]; do
  sleep 0.05
  i=$((i+1))
done
test -f %q || { echo "review ended without two replies" >&2; exit 38; }`, release, 560+200*failWrites, release), []string{
		`{"name":"cv_approve","arguments":{"summary":"feature verified"}}`,
	})
	sink := &reviewConversationSink{
		recSink: recSink{memSink: memSink{repo: repo}}, release: release, failWrites: failWrites, storeSecond: storeSecond,
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(40+10*failWrites)*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, ShellFallback: lead, TimeoutSeconds: 35 + 10*failWrites}, dir, sink, withCommentPollForTest(25*time.Millisecond))
	if err != nil || r.Status != "ready" {
		t.Fatalf("both replies must arrive before the reviewer can conclude: result=%+v err=%v writes=%+v", r, err, sink.firstWrites)
	}
	if len(sink.firstWrites) != failWrites+1 || countEvents(&sink.memSink, "comment", firstReviewReply) != 1 ||
		countEvents(&sink.memSink, "tool_call", firstReviewReply) != 1 {
		t.Fatalf("the original request must be recovered and recorded exactly once: writes=%+v events=%v", sink.firstWrites, sink.kinds())
	}
	if failWrites > 0 && countEvents(&sink.memSink, "note", "review conversation post comment:") != 1 {
		t.Fatalf("the pending reply must report the outage once: %v", sink.kinds())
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
	readBack  int
	finished  bool
	concluded chan struct{}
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
	s.readBack = len(s.attempts)
	s.mu.Unlock()
	return s.recSink.Comments(ctx)
}

func (s *reviewRecoverySink) Comment(ctx context.Context, c p.Comment) error {
	s.mu.Lock()
	n := len(s.attempts)
	s.attempts = append(s.attempts, c)
	if s.readBack != n || c.RequestID == "" || !reflect.DeepEqual(c, s.attempts[0]) {
		s.mu.Unlock()
		return errors.New("reply replayed without checking the exact original request")
	}
	switch n {
	case 0:
		s.mu.Unlock()
		return errors.New("tracker write unavailable")
	case 1:
		// The comment reached the tracker, but the Server may not have
		// confirmed it or enqueued a channel notification. Hold this
		// ambiguous attempt until the reviewer concludes so recovery
		// ordering does not depend on reviewer poll latency.
		s.comments = append(s.comments, c)
		if err := os.WriteFile(s.release, nil, 0600); err != nil {
			s.mu.Unlock()
			return err
		}
		concluded := s.concluded
		s.mu.Unlock()
		select {
		case <-concluded:
		case <-ctx.Done():
			return ctx.Err()
		}
		return errors.New("comment acknowledgment dropped")
	case 2:
		defer s.mu.Unlock()
		if !s.finished {
			return errors.New("expected recovery after the reviewer concluded")
		}
		for _, e := range s.events {
			if e.Kind == "comment" && e.Text == c.Text {
				return errors.New("the unconfirmed attempt was logged as posted")
			}
		}
		// Deliver the late requirement only after the closing reconciliation:
		// the review dialogue has stopped, so the next formal Lead turn owns it.
		s.comments = append(s.comments, p.Comment{ID: "end", Role: "user", Text: "发布前请补一个说明文件"})
		return nil
	default:
		s.mu.Unlock()
		return errors.New("duplicate comment")
	}
}

func (s *reviewRecoverySink) RecordReview(ctx context.Context, r p.Review) error {
	if err := s.recSink.RecordReview(ctx, r); err != nil {
		return err
	}
	if r.Round == 1 {
		s.mu.Lock()
		s.finished = true
		if s.concluded != nil {
			select {
			case <-s.concluded:
			default:
				close(s.concluded)
			}
		}
		s.mu.Unlock()
	}
	return nil
}

func TestReviewConversationRecoversAndChecksReworkAndLateFeedback(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := launchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/review-recovery"
	release := filepath.Join(bin, "reply-attempted")
	// Round marker: each formal round's cv_review carries a distinct
	// summary, and reviewerSession passes that summary as the brief of
	// every model call in the round (review_batch.go), re-calling the
	// model until a formal decision lands. The brief is therefore a round
	// marker that is stable across same-round re-calls and independent of
	// the worktree content and the invocation count — unlike the
	// count-keyed reviewer script that turned one legitimate
	// re-invocation into the next round's content assertion, failing as
	// "bwrap: exit status 48" against a round-1 worktree (hosted runs
	// 51977724128 and 51959956469). Hosted run 51996833619 later showed the
	// same exit 48 with the round-2 brief judged against a v1 workspace:
	// the hosted log shows the third reviewer invocation on the un-reworked
	// candidate. That matches the path where the worker's rework handback
	// never lands — integration selects no new result, the round-2 review
	// starts on the stale candidate, and the round-2 branch correctly
	// refuses it. This fixture reproduces that path deterministically by
	// forcing the worker's second handback to fail
	// (TestReviewRecoveryHandbackLossNamesTheInjectedCause); the hosted
	// trigger itself is not on record — the original Worker/tool result
	// for that invocation is absent from the hosted log — so the cause
	// stays named by class and is never asserted as hosted fact. To keep
	// the next failure diagnosable, the failure output below keeps one
	// bounded line per member invocation AND the per-member launch
	// records (outcome plus bounded actual cause) the run already
	// journals, so a member whose turn died names its own real cause
	// instead of leaving only the downstream reviewer refusal. Round 1's first
	// turn ends without a formal conclusion, so the same-round re-call is
	// exercised deterministically:
	// the next turn of the same round must meet the same assertions again
	// and only then approve. Round 2 is matched before round 1: the round-1
	// summary also survives in the recorded history a round-2 turn may see.
	// Assertion codes 41–48 keep their meaning and every Run-level
	// assertion below stays.
	leadDiag := filepath.Join(bin, "lead.hist")
	workerDiag := filepath.Join(bin, "worker.hist")
	lead := fakeModelIn(t, bin, "lead", fmt.Sprintf(`{ echo "n=$n head=$(git rev-parse HEAD 2>&1) feature=$(cat feature.txt 2>&1) guide=$(cat guide.txt 2>&1)" >> %q; } 2>/dev/null
case "$n" in
3) grep -q '请将交付内容调整为 v2' "$d.in-$n.md" || exit 41 ;;
4) grep -q '请将交付内容调整为 v2' "$d.in-$n.md" || exit 42
   grep -q '发布前请补一个说明文件' "$d.in-$n.md" || exit 43
   grep -q 'Feedback entry 1 received a discussion reply during review' "$d.in-$n.md" || exit 44
   grep -q 'Feedback entry 3 is a new or edited user message' "$d.in-$n.md" || exit 45 ;;
esac`, leadDiag), []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add v1"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first formal review round: judge the v1 baseline deliverable"}}`,
		`{"name":"cv_comment","arguments":{"message":"已收到 v2 修改要求，评审结束后会检查并处理。"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"update to v2 and add a guide"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"second formal review round: judge the reworked v2 deliverable and its new guide"}}`,
	})
	worker := fakeModelIn(t, bin, "worker", fmt.Sprintf(`{ echo "n=$n head=$(git rev-parse HEAD 2>&1) feature=$(cat feature.txt 2>&1)" >> %q; } 2>/dev/null
if [ "$n" = 1 ]; then
  echo v1 > feature.txt
else
  echo v2 > feature.txt
  echo guide > guide.txt
fi`, workerDiag), []string{
		`{"name":"cv_done","arguments":{"summary":"v1 ready"}}`,
		`{"name":"cv_done","arguments":{"summary":"v2 and guide ready"}}`,
	})
	diag := filepath.Join(bin, "reviewer.hist")
	approveUpdated := `{"name":"cv_approve","arguments":{"summary":"updated v2 and guide verified"}}`
	approveBaseline := `{"name":"cv_approve","arguments":{"summary":"baseline feature verified"}}`
	reviewer := fakeStatefulModel(t, bin, "reviewer", fmt.Sprintf(`{ echo "n=$n head=$(git rev-parse HEAD 2>&1) feature=$(cat feature.txt 2>&1) guide=$(cat guide.txt 2>&1) pwd=$(pwd)" >> %q; } 2>/dev/null
if grep -q 'second formal review round' "$d.in-$n.md"; then
  grep -qx v2 feature.txt 2>/dev/null || { echo "round 2 must see the reworked v2 deliverable" >&2; exit 48; }
  test -f guide.txt || { echo "round 2 must see the new guide" >&2; exit 48; }
  params='%s'
elif grep -q 'first formal review round' "$d.in-$n.md"; then
  grep -qx v1 feature.txt 2>/dev/null || { echo "round 1 must see the v1 baseline deliverable" >&2; exit 46; }
  test ! -e guide.txt || { echo "round 1 must not see a guide yet" >&2; exit 46; }
  i=0
  while [ ! -f %q ] && [ "$i" -lt 950 ]; do
    sleep 0.05
    i=$((i+1))
  done
  test -f %q || { echo "review ended without a reply attempt" >&2; exit 47; }
  if [ -f "$d.r1.answered" ]; then
    params='%s'
  else
    : > "$d.r1.answered"
  fi
else
  echo "unknown review round: no round marker in the brief" >&2
  exit 46
fi`, diag, approveUpdated, release, release, approveBaseline))
	sink := &reviewRecoverySink{recSink: recSink{memSink: memSink{repo: repo}}, release: release, concluded: make(chan struct{})}
	journal := &launchRecorder{}
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	r, err := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 55}, dir, sink, withCommentPollForTest(50*time.Millisecond), withLaunchJournalForTest(journal))
	if err != nil || r.Status != "ready" {
		hist, _ := os.ReadFile(diag)
		lhist, _ := os.ReadFile(leadDiag)
		whist, _ := os.ReadFile(workerDiag)
		t.Fatalf("the recovered reply and both changes must be handled: result=%+v err=%v\nreviewer invocations:\n%s\nlead invocations:\n%s\nworker invocations:\n%s\nmember launch records (outcome and bounded actual cause):\n%s",
			r, err, hist, lhist, whist, boundedLaunchCauses(journal))
	}
	if len(sink.comments) != 3 || len(sink.attempts) != 3 || !reflect.DeepEqual(sink.attempts[0], sink.attempts[1]) ||
		!reflect.DeepEqual(sink.attempts[1], sink.attempts[2]) || sink.readBack != 3 {
		t.Fatalf("comment recovery must check first and use the same request: comments=%+v attempts=%+v", sink.comments, sink.attempts)
	}
	for _, want := range []string{"review conversation read comments: tracker read unavailable", "review conversation post comment: tracker write unavailable", "New human comments arrived during review"} {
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
