package team

// The recovery-fixture counterfactual: the hosted log of run 51996833619
// shows the round-2 reviewer brief judged against the un-reworked v1
// candidate, but the original Worker/tool result for the handback turn is
// absent, so the trigger is not on record. This test forces the one
// member failure whose downstream shape matches the hosted log — the
// worker's second (rework) handback failing before delivery — and
// asserts three facts at once:
//
//  1. the original fixture assertions still fail as intended: the
//     round-2 branch refuses the stale candidate (exit 48, "round 2 must
//     see the reworked v2 deliverable") and the Run fails — the injected
//     cause is never masked into a passing run;
//  2. the run's own launch records name the injected cause: the worker's
//     failed launch carries a non-ok outcome with the actual bounded
//     cause, so the same diagnostic path surfaces a real hosted member
//     failure instead of only the downstream reviewer refusal;
//  3. the worktree facts match the hosted shape: every reviewer
//     invocation (including the round-2 one) runs on the v1 tree.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boundedLaunchCauses renders one bounded line per recorded launch that
// did not end ok: member role, sequence, outcome, bounded redacted cause
// and a bounded stderr tail. Successes are omitted so the failure output
// stays small; a run that failed has at least one non-ok record on the
// member whose turn actually died.
func boundedLaunchCauses(j *launchRecorder) string {
	var b strings.Builder
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, rec := range j.records {
		if rec.Outcome == LaunchOK {
			continue
		}
		stderr := rec.RawStderr
		if len(stderr) > 400 {
			stderr = stderr[len(stderr)-400:]
		}
		fmt.Fprintf(&b, "member=%s launch=%d outcome=%s cause=%s stderr_tail=%q\n",
			rec.Role, rec.Ident.Launch, rec.Outcome, rec.Cause, strings.TrimSpace(stderr))
	}
	if b.Len() == 0 {
		return "(no non-ok launch records)\n"
	}
	return b.String()
}

func TestReviewRecoveryHandbackLossNamesTheInjectedCause(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := launchFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/review-recovery-handback-loss"
	release := filepath.Join(bin, "reply-attempted")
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
	// Identical worker to the recovery fixture, except the second turn
	// fails deterministically after the rework is written and before the
	// cv_done handback is delivered — the forced class the hosted log's
	// shape matches.
	worker := fakeModelIn(t, bin, "worker", fmt.Sprintf(`{ echo "n=$n head=$(git rev-parse HEAD 2>&1) feature=$(cat feature.txt 2>&1)" >> %q; } 2>/dev/null
if [ "$n" = 1 ]; then
  echo v1 > feature.txt
else
  echo v2 > feature.txt
  echo guide > guide.txt
  echo "injected handback delivery failure" >&2
  exit 23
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
	if err == nil {
		t.Fatalf("the lost handback must not be masked into a passing run: result=%+v", r)
	}
	// 1. The original round-2 refusal still fires against the stale v1
	// candidate — same signature the hosted log shows.
	if !strings.Contains(err.Error(), "exit status 48") || !strings.Contains(err.Error(), "round 2 must see the reworked v2 deliverable") {
		t.Fatalf("the round-2 stale-candidate refusal must stay the failure signature: err=%v", err)
	}
	whist, _ := os.ReadFile(workerDiag)
	rhist, _ := os.ReadFile(diag)
	// 3. Worktree facts match the hosted shape: the round-2 reviewer saw v1.
	if !strings.Contains(string(rhist), "feature=v1") {
		t.Fatalf("the round-2 reviewer must run on the un-reworked v1 tree:\n%s", rhist)
	}
	if !strings.Contains(string(whist), "n=2") {
		t.Fatalf("the worker must have attempted its rework turn:\n%s", whist)
	}
	// 2. The run's own launch records name the injected cause on the
	// worker's failed launch.
	causes := boundedLaunchCauses(journal)
	t.Logf("worker launch record naming the injected cause:\n%s", causes)
	if !strings.Contains(causes, "member=worker") || !strings.Contains(causes, "injected handback delivery failure") {
		t.Fatalf("the worker launch record must name the injected cause:\n%s", causes)
	}
}
