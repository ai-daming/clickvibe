package team

// The recovery-fixture counterfactual: hosted run 51996833619 shows the
// round-2 reviewer brief judged against the un-reworked v1 candidate, but
// the original Worker/tool result for the handback turn is absent from the
// hosted log, so the hosted cause stays named by class. This test forces
// the one member failure whose downstream shape matches — the worker's
// second (rework) handback failing before delivery — and asserts:
//
//  1. the original fixture behavior still fails as intended: the round-2
//     branch refuses the stale candidate (exit 48, "round 2 must see the
//     reworked v2 deliverable") and the Run fails — the injected cause is
//     never masked into a passing run;
//  2. the single worker launch-2 error record itself names the injected
//     cause through the bounded redacted LaunchRecord.Cause (raw stderr is
//     captured raw in launch.go and is never rendered into this log);
//  3. the invocation that actually took the round-2 brief branch ran on
//     the v1 tree — matching the hosted shape — not merely some earlier
//     round-1 invocation that also saw v1.
//
// It reuses the real recovery fixture (same lead, worker, reviewer
// scripts, sink and run options) with only the worker's second turn
// changed; no product code is touched.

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

// reviewRecoveryFixture is the shared setup of the recovery fixture and
// its handback-loss counterfactual: identical lead, reviewer, sink and
// journal; the caller supplies only the branch name and the worker script
// (identical except for the injected second-turn failure).
type reviewRecoveryFixture struct {
	dir                                string
	job                                p.Job
	release                            string
	leadDiag, workerDiag, reviewerDiag string
	lead, worker, reviewer             []string
	sink                               *reviewRecoverySink
	journal                            *launchRecorder
}

func newReviewRecoveryFixture(t *testing.T, branch, workerScript string) *reviewRecoveryFixture {
	t.Helper()
	repo, bin, dir := launchFixture(t)
	f := &reviewRecoveryFixture{dir: dir, journal: &launchRecorder{}}
	f.job = baseJob(repo)
	f.job.Base = headSHA(t, repo)
	f.job.Branch = branch
	f.release = filepath.Join(bin, "reply-attempted")
	f.leadDiag = filepath.Join(bin, "lead.hist")
	f.workerDiag = filepath.Join(bin, "worker.hist")
	f.reviewerDiag = filepath.Join(bin, "reviewer.hist")
	f.lead = fakeModelIn(t, bin, "lead", fmt.Sprintf(`{ echo "n=$n head=$(git rev-parse HEAD 2>&1) feature=$(cat feature.txt 2>&1) guide=$(cat guide.txt 2>&1)" >> %q; } 2>/dev/null
case "$n" in
3) grep -q '请将交付内容调整为 v2' "$d.in-$n.md" || exit 41 ;;
4) grep -q '请将交付内容调整为 v2' "$d.in-$n.md" || exit 42
   grep -q '发布前请补一个说明文件' "$d.in-$n.md" || exit 43
   grep -q 'Feedback entry 1 received a discussion reply during review' "$d.in-$n.md" || exit 44
   grep -q 'Feedback entry 3 is a new or edited user message' "$d.in-$n.md" || exit 45 ;;
esac`, f.leadDiag), []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add v1"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first formal review round: judge the v1 baseline deliverable"}}`,
		`{"name":"cv_comment","arguments":{"message":"已收到 v2 修改要求，评审结束后会检查并处理。"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"update to v2 and add a guide"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"second formal review round: judge the reworked v2 deliverable and its new guide"}}`,
	})
	f.worker = fakeModelIn(t, bin, "worker", fmt.Sprintf(workerScript, f.workerDiag), []string{
		`{"name":"cv_done","arguments":{"summary":"v1 ready"}}`,
		`{"name":"cv_done","arguments":{"summary":"v2 and guide ready"}}`,
	})
	approveUpdated := `{"name":"cv_approve","arguments":{"summary":"updated v2 and guide verified"}}`
	approveBaseline := `{"name":"cv_approve","arguments":{"summary":"baseline feature verified"}}`
	f.reviewer = fakeStatefulModel(t, bin, "reviewer", fmt.Sprintf(`brief=unknown
if grep -q 'second formal review round' "$d.in-$n.md"; then
  brief=round2
elif grep -q 'first formal review round' "$d.in-$n.md"; then
  brief=round1
fi
{ echo "n=$n brief=$brief head=$(git rev-parse HEAD 2>&1) feature=$(cat feature.txt 2>&1) guide=$(cat guide.txt 2>&1) pwd=$(pwd)" >> %q; } 2>/dev/null
if [ "$brief" = round2 ]; then
  grep -qx v2 feature.txt 2>/dev/null || { echo "round 2 must see the reworked v2 deliverable" >&2; exit 48; }
  test -f guide.txt || { echo "round 2 must see the new guide" >&2; exit 48; }
  params='%s'
elif [ "$brief" = round1 ]; then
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
fi`, f.reviewerDiag, approveUpdated, f.release, f.release, approveBaseline))
	f.sink = &reviewRecoverySink{recSink: recSink{memSink: memSink{repo: repo}}, release: f.release, concluded: make(chan struct{})}
	return f
}

func (f *reviewRecoveryFixture) run(t *testing.T) (p.Result, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	return Run(ctx, f.job, p.Models{Lead: f.lead, Worker: f.worker, Reviewer: f.reviewer, TimeoutSeconds: 55}, f.dir, f.sink, withCommentPollForTest(50*time.Millisecond), withLaunchJournalForTest(f.journal))
}

// boundedLaunchCauses renders one bounded line per recorded launch that
// did not end ok: member role, launch sequence, outcome and the bounded
// redacted Cause. RawStderr is captured raw (launch.go) and is never
// rendered here. Successes are omitted so the failure output stays small;
// a run that failed has at least one non-ok record on the member whose
// turn actually died. An empty journal is rendered as-is: a Run can
// also fail through a non-launch path (for example the sink), so the
// absence of records is reported rather than implied to be impossible.
func boundedLaunchCauses(j *launchRecorder) string {
	var b strings.Builder
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, rec := range j.records {
		if rec.Outcome == LaunchOK {
			continue
		}
		fmt.Fprintf(&b, "member=%s launch=%d outcome=%s cause=%s\n",
			rec.Role, rec.Ident.Launch, rec.Outcome, rec.Cause)
	}
	if b.Len() == 0 {
		return "(no non-ok launch records)\n"
	}
	return b.String()
}

func TestReviewRecoveryHandbackLossNamesTheInjectedCause(t *testing.T) {
	parallelUnlessStandin(t)
	// Same fixture as the recovery test, except the worker's second turn
	// fails deterministically after the rework is written and before the
	// cv_done handback is delivered — the injected class, not a hosted
	// fact.
	workerScript := `{ echo "n=$n head=$(git rev-parse HEAD 2>&1) feature=$(cat feature.txt 2>&1)" >> %q; } 2>/dev/null
if [ "$n" = 1 ]; then
  echo v1 > feature.txt
else
  echo v2 > feature.txt
  echo guide > guide.txt
  echo "injected handback delivery failure" >&2
  exit 23
fi`
	f := newReviewRecoveryFixture(t, "clickvibe/review-recovery-handback-loss", workerScript)
	r, err := f.run(t)
	if err == nil {
		t.Fatalf("the lost handback must not be masked into a passing run: result=%+v", r)
	}
	// 1. The original round-2 refusal still fires against the stale v1
	// candidate — same signature the hosted log shows.
	if !strings.Contains(err.Error(), "exit status 48") || !strings.Contains(err.Error(), "round 2 must see the reworked v2 deliverable") {
		t.Fatalf("the round-2 stale-candidate refusal must stay the failure signature: err=%v", err)
	}
	whist, _ := os.ReadFile(f.workerDiag)
	rhist, _ := os.ReadFile(f.reviewerDiag)
	if !strings.Contains(string(whist), "n=2") {
		t.Fatalf("the worker must have attempted its rework turn:\n%s", whist)
	}
	// 3. The invocation that actually recorded the round-2 brief branch
	// saw the un-reworked v1 tree — not just any earlier invocation.
	var round2 []string
	for _, line := range strings.Split(string(rhist), "\n") {
		if strings.Contains(line, "brief=round2") {
			round2 = append(round2, line)
		}
	}
	if len(round2) == 0 {
		t.Fatalf("the round-2 reviewer invocation must record its brief branch:\n%s", rhist)
	}
	for _, line := range round2 {
		if !strings.Contains(line, "feature=v1") {
			t.Fatalf("the actual round-2 reviewer invocation must run on the un-reworked v1 tree: %s", line)
		}
	}
	// 2. Exactly one worker launch record ended non-ok — launch 2 — and
	// its own bounded redacted Cause names the injected failure.
	j := f.journal
	j.mu.Lock()
	var workerErrs []LaunchRecord
	for _, rec := range j.records {
		if rec.Role == "worker" && rec.Outcome != LaunchOK {
			workerErrs = append(workerErrs, rec)
		}
	}
	j.mu.Unlock()
	causes := boundedLaunchCauses(j)
	t.Logf("non-ok launch records naming their bounded cause:\n%s", causes)
	if len(workerErrs) != 1 || workerErrs[0].Ident.Launch != 2 || !strings.Contains(workerErrs[0].Cause, "injected handback delivery failure") {
		// Render only the count and the bounded cause summary: a full
		// %+v of []LaunchRecord would leak RawStderr/RawStdout/RawStdin
		// and the raw prompt (Input).
		t.Fatalf("the single worker launch-2 error record must itself name the injected cause: %d records\n%s", len(workerErrs), causes)
	}
}
