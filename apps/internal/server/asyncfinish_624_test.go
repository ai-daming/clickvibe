package server

// The asynchronous completion notice: a delivery that merges and closes
// while no Team lease is live — a wait re-drive finishing the hosted-CI
// wait, or the merge queue — announces the completion over the ordinary
// session route with the delivered PR and the merged target branch. The
// notice's stable identifier persists with the terminal decision before
// any announcement: an announced notice clears the identifier, so restarts
// and duplicate passes replay nothing; a crash between the save and the
// emission leaves it armed and the same identifier re-announces exactly
// once, with the Web conversation deduping on the persisted request id. A
// delivery that ends under a live claim keeps its own release's finish
// line and never gets a second one.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// dueReconcile moves the simulated clock past the armed wait and re-drives
// the interrupted step with no live claim.
func dueReconcile(t *testing.T, s *Server, n int) {
	t.Helper()
	advanceClock(t, s, waitBackoff(n, "checks")+time.Minute)
	if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
}

// A hosted-CI wait that finishes during a re-drive — no live claim — merges,
// closes and announces exactly one completion notice carrying the PR and the
// target branch; re-driving the terminal state again never re-announces.
func TestAsyncMergeAnnouncesCompletionOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &waitMergeGate{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	ch := make(chan p.Comment, 8)
	s.OnIssueMessage(func(i p.Item, c p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID && c.Role == "server" {
			ch <- c
		}
	})
	// The claim's own release announced the armed wait; drain it.
	for len(ch) > 0 {
		<-ch
	}
	// CI passes during the due re-drive: no lease is live.
	gate.state = ""
	dueReconcile(t, s, 1)
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the re-drive must merge and close without a claim: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "closed" || d.FinishNotice != "" {
		t.Fatalf("the announced notice clears the persisted identifier: %+v", d)
	}
	var got []p.Comment
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	if len(got) != 1 {
		t.Fatalf("exactly one completion notice: %+v", got)
	}
	if id := got[0].RequestID; id != hash(pr.Name+"/"+j.Issue.ID, "finish") {
		t.Fatalf("the notice carries the stable terminal identifier: %q", id)
	}
	text := got[0].Text
	if !strings.Contains(text, "已合入 "+pr.Base) || !strings.Contains(text, "任务关闭") {
		t.Fatalf("the completion notice names the merged target branch: %q", text)
	}
	if f.pr.ID != "" && !strings.Contains(text, f.pr.ID) {
		t.Fatalf("the completion notice carries the delivered PR: %q pr=%q", text, f.pr.ID)
	}
	// A duplicate reconciliation pass of the terminal state never re-announces.
	dueReconcile(t, s, 2)
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	if len(got) != 1 {
		t.Fatalf("a re-driven terminal state must not re-announce: %+v", got)
	}
	// Nor does a fresh process replaying the same records.
	s2 := restart(t, s, pr)
	s2.OnIssueMessage(func(i p.Item, c p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID && c.Role == "server" {
			ch <- c
		}
	})
	dueReconcile(t, s2, 3)
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	if len(got) != 1 {
		t.Fatalf("a restart must not re-announce the completion: %+v", got)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.FinishNotice != "" {
		t.Fatalf("no identifier stays owed after the restart: %+v", d)
	}
}

// The crash window between the terminal save and the announcement: the
// armed identifier survives the restart, the restarted Server re-announces
// the same notice under the same stable identifier exactly once, and a
// further pass replays nothing. The Web conversation dedupes the replay
// by the persisted request id, so the duplicated attempt never doubles
// the line a human reads.
func TestCrashBeforeNoticeReannouncesSameIdentifierOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	ch := make(chan p.Comment, 8)
	s.OnIssueMessage(func(i p.Item, c p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID && c.Role == "server" {
			ch <- c
		}
	})
	for len(ch) > 0 {
		<-ch
	}
	gate := &waitMergeGate{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = gate
	// CI passes during the due re-drive: no lease is live, the terminal
	// arms the notice and announces it through a process that then dies
	// before the clearing save. Re-arming the persisted identifier is the
	// exact record such a crash leaves behind.
	gate.state = ""
	dueReconcile(t, s, 1)
	id := hash(pr.Name+"/"+j.Issue.ID, "finish")
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	d.FinishNotice = id
	if err := d.save(ctx, pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	s2 := restart(t, s, pr)
	s2.OnIssueMessage(func(i p.Item, c p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID && c.Role == "server" {
			ch <- c
		}
	})
	dueReconcile(t, s2, 2)
	var got []p.Comment
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	if len(got) != 1 || got[0].RequestID != id {
		t.Fatalf("the restarted server replays the owed notice once under the same id: %+v", got)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.FinishNotice != "" {
		t.Fatalf("the replayed notice clears the identifier: %+v", d)
	}
	// A further pass of the same terminal replays nothing.
	dueReconcile(t, s2, 3)
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	if len(got) != 1 {
		t.Fatalf("a settled terminal never re-announces: %+v", got)
	}
}

// A delivery that finishes under a live claim keeps its release's own
// finish line: the async completion notice never doubles it.
func TestLeasedFinishSkipsAsyncNotice(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	ch := make(chan p.Comment, 8)
	s.OnIssueMessage(func(i p.Item, c p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID && c.Role == "server" {
			ch <- c
		}
	})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the ordinary delivery completed: %+v", f)
	}
	var got []p.Comment
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for len(ch) > 0 {
			got = append(got, <-ch)
		}
		if len(got) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(got) != 1 || !strings.Contains(got[0].Text, "本次执行结束") {
		t.Fatalf("a leased finish announces through its release only: %+v", got)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.FinishNotice != "" {
		t.Fatalf("the release path must not arm the async notice: %+v", d)
	}
}

// restart rebuilds a Server over the same root and records, as a restarted
// process would.
func restart(t *testing.T, s *Server, pr p.Project) *Server {
	t.Helper()
	s2, err := New(s.root, []p.Project{pr}, map[string]p.Host{pr.Name: s.hosts[pr.Name]}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s2
}

// lookupLost fails the merge confirmation read with a typed transient
// cause once: the merge write has landed, only its receipt read is lost.
type lookupLost struct {
	*fixture
	failAt int // the one Lookup call number that fails, 1-based
	calls  int
}

func (w *lookupLost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	w.calls++
	if w.calls == w.failAt {
		return p.PR{}, waitErr("github verify merge state: gh: HTTP 503")
	}
	return w.fixture.Lookup(ctx, id, branch)
}

// The merge queue entry without a live lease: the queue verify job's merge
// write lands but its confirmation read is lost, so the due re-drive — no
// claim, no lease — reconciles the receipt, merges nothing again, closes
// the issue and announces the completion exactly once under the stable
// identifier; a replay of the terminal state re-announces nothing.
func TestQueueReceiptReplayAnnouncesCompletionOnce(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	lost := &lookupLost{fixture: f}
	s.hosts[pr.Name] = lost
	ctx := t.Context()
	candidateFile(t, pr, "one.txt", "one")
	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	ch := make(chan p.Comment, 8)
	s.OnIssueMessage(func(i p.Item, c p.Comment) {
		if i.Project == pr.Name && i.Issue.ID == j.Issue.ID && c.Role == "server" {
			ch <- c
		}
	})
	for len(ch) > 0 {
		<-ch
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("the parked candidate dispatches its verify job: %+v %v", vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, vj.Branch)
	// The merge write lands but its ack is lost, and the very next
	// confirmation read — the one right after the write — is lost too:
	// the pending merge receipt waits out the backoff.
	f.loseAck = true
	lost.failAt = lost.calls + 3 // the merge-state reads before the write pass, the post-write confirmation read is lost
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	// The synthesized candidate parks for a fresh approval first (#667);
	// the approval of the exact synthesis issues the merge write whose
	// receipt then waits out the backoff.
	approveSynth(t, s, pr, j.Issue.ID, syn)
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("the merge write lands, the receipt read is lost: %+v", f)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold == "closed" || d.Delivery.Pending != "merge" || d.Wait == nil {
		t.Fatalf("the unconfirmed merge receipt waits out the backoff: %+v", d)
	}
	for len(ch) > 0 {
		<-ch
	}
	// The due re-drive reconciles the receipt without any lease.
	advanceClock(t, s, waitBackoff(1, "merge")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the re-drive closes the delivery without a second merge: %+v", f)
	}
	id := hash(pr.Name+"/opaque", "finish")
	var got []p.Comment
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	// The approval's own receipt (the approval request id) precedes the
	// delivery; the finish notice itself must appear exactly once, under
	// the stable id.
	var notices []p.Comment
	for _, c := range got {
		if c.RequestID == id {
			notices = append(notices, c)
		}
	}
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "已合入") {
		t.Fatalf("exactly one completion notice under the stable id: %+v", got)
	}
	if d := readDecisionOr(t, ctx, pr, j.Issue.ID); d.Hold != "closed" || d.FinishNotice != "" {
		t.Fatalf("the announced notice clears the identifier: %+v", d)
	}
	// A replayed reconciliation pass of the settled terminal re-announces nothing.
	announced := len(got)
	advanceClock(t, s, waitBackoff(2, "merge")+time.Minute)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	for len(ch) > 0 {
		got = append(got, <-ch)
	}
	if len(got) != announced {
		t.Fatalf("a settled terminal never re-announces: %+v", got[announced:])
	}
}
