package server

// Regression tests for the merge queue of issue #569, first batch.
//
// They use only the existing public entries (Claim, Finish, Act, Item,
// New) plus a real per-issue PR host, and they must fail both on the
// original HEAD baseline (no queue at all: later candidates merge ahead of
// a CI-pending head) and on the rejected first draft (only baseline drift
// queued; no FIFO gate; queue state duplicated in a JSON file; s.mu held
// across a blocked merge).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fifoOut runs one git command in a repo without a testing.T, for hosts.
func fifoOut(dir string, args ...string) (string, error) {
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=dev@example.org", "-c", "commit.gpgsign=false"}, args...)...)
	b, err := c.CombinedOutput()
	return strings.TrimSpace(string(b)), err
}

// fifoHost is a real multi-PR host: one open PR per branch, its own CI
// state per branch, and a merge log that records every merge in order with
// its exact identity (ID, Head, Branch, Base).
type fifoHost struct {
	repo       string
	baseRef    string
	base       string
	issues     []p.Issue
	prs        map[string]*p.PR  // by branch
	ci         map[string]string // branch -> "pending"/"failed"/"" (green)
	comments   map[string][]p.Comment
	mergeLog   []p.PR
	records    int
	seq        int
	blockMerge chan struct{} // when set, Merge blocks until it is closed
	// #769: publish gating and overlap detection for the parallel-delivery
	// regressions. When publishBlockBranch names a branch, Publish on that
	// branch signals publishEntered once and waits for publishRelease.
	publishBlockBranch string
	publishEntered     chan struct{}
	publishRelease     chan struct{}
	// merging counts concurrent Merge calls; mergeOverlap records every
	// observation of more than one merge in flight.
	merging      int32
	mergeOverlap int32
}

func newFifoHost(t *testing.T, dir string, issues ...string) *fifoHost {
	t.Helper()
	gitTest(t, dir, "init", "-b", "main")
	gitTest(t, dir, "commit", "--allow-empty", "-m", "base")
	h := &fifoHost{
		repo: dir, baseRef: "main", base: gitTest(t, dir, "rev-parse", "HEAD"),
		prs: map[string]*p.PR{}, ci: map[string]string{}, comments: map[string][]p.Comment{},
	}
	for _, id := range issues {
		h.issues = append(h.issues, p.Issue{ID: id, Title: "issue " + id, Body: "goal " + id})
	}
	return h
}

func (h *fifoHost) List(context.Context) ([]p.Issue, error) { return h.issues, nil }
func (h *fifoHost) Get(_ context.Context, id string) (p.Issue, error) {
	for _, i := range h.issues {
		if i.ID == id {
			return i, nil
		}
	}
	return p.Issue{}, errors.New("missing")
}
func (h *fifoHost) Create(_ context.Context, title, body, id string) (p.Issue, error) {
	i := p.Issue{ID: id, Title: title, Body: body}
	h.issues = append(h.issues, i)
	return i, nil
}

func (h *fifoHost) FindCreate(_ context.Context, requestID string) (p.Issue, bool, error) {
	for _, i := range h.issues {
		if i.ID == requestID {
			return i, true, nil
		}
	}
	return p.Issue{}, false, nil
}
func (h *fifoHost) Base(context.Context) (string, error) { return h.base, nil }
func (h *fifoHost) Comments(_ context.Context, id string) ([]p.Comment, error) {
	return h.comments[id], nil
}
func (h *fifoHost) Comment(_ context.Context, id string, c p.Comment) error {
	h.comments[id] = append(h.comments[id], c)
	return nil
}
func (h *fifoHost) Lookup(_ context.Context, _ string, branch string) (p.PR, error) {
	if pr := h.prs[branch]; pr != nil {
		return *pr, nil
	}
	return p.PR{}, nil
}
func (h *fifoHost) Publish(_ context.Context, _ p.Issue, branch, head, base, _ string) (p.PR, error) {
	if branch == h.publishBlockBranch && h.publishRelease != nil {
		if h.publishEntered != nil {
			h.publishEntered <- struct{}{}
		}
		<-h.publishRelease
	}
	pr := h.prs[branch]
	if pr == nil {
		h.seq++
		pr = &p.PR{ID: fmt.Sprintf("pr-%d", h.seq)}
		h.prs[branch] = pr
	}
	pr.Branch, pr.Head, pr.Base = branch, head, base
	return *pr, nil
}
func (h *fifoHost) RecordReview(context.Context, p.PR, p.Review) error { h.records++; return nil }
func (h *fifoHost) Merge(_ context.Context, pr p.PR) error {
	if atomic.AddInt32(&h.merging, 1) != 1 {
		atomic.AddInt32(&h.mergeOverlap, 1)
	}
	defer atomic.AddInt32(&h.merging, -1)
	if h.blockMerge != nil {
		<-h.blockMerge
	}
	stored := h.prs[pr.Branch]
	if stored == nil || stored.ID != pr.ID || stored.Head != pr.Head || stored.Branch != pr.Branch || stored.Base != pr.Base {
		return fmt.Errorf("fifo host: PR identity mismatch: stored %+v got %+v", stored, pr)
	}
	if state := h.ci[pr.Branch]; state != "" {
		return checkError(state)
	}
	if stored.Merged {
		return nil
	}
	tip, err := fifoOut(h.repo, "rev-parse", "refs/heads/"+h.baseRef)
	if err != nil {
		return err
	}
	tree, err := fifoOut(h.repo, "rev-parse", tip+"^{tree}")
	if err != nil {
		return err
	}
	merge, err := fifoOut(h.repo, "commit-tree", tree, "-p", tip, "-p", pr.Head, "-m", "merge "+pr.Branch)
	if err != nil {
		return err
	}
	if _, err := fifoOut(h.repo, "update-ref", "refs/heads/"+h.baseRef, merge); err != nil {
		return err
	}
	h.base = merge
	stored.Merged = true
	h.mergeLog = append(h.mergeLog, *stored)
	return nil
}
func (h *fifoHost) Close(_ context.Context, id string) error {
	for i := range h.issues {
		if h.issues[i].ID == id {
			h.issues[i].Closed = true
		}
	}
	return nil
}

// fifoProject builds one local project over the host's repo.
func fifoProject(name string, h *fifoHost, protect ...string) p.Project {
	return p.Project{Name: name, Kind: "local", Path: h.repo, Base: h.baseRef, ProtectedPaths: protect}
}

// fifoClaim claims one issue and commits one real file on its task branch.
func fifoClaim(t *testing.T, s *Server, id, file, content string) (p.Job, p.Result) {
	t.Helper()
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" || j.Issue.ID != id {
		t.Fatalf("claim %s: %+v %v", id, j, err)
	}
	fifoCommitFile(t, j.Project.Path, file, content)
	tree := gitTest(t, j.Project.Path, "write-tree")
	head := gitTest(t, j.Project.Path, "commit-tree", tree, "-p", j.Base, "-m", "candidate "+id)
	gitTest(t, j.Project.Path, "update-ref", "refs/heads/"+j.Branch, head)
	fifoReset(t, j.Project.Path, j.Base)
	return j, p.Result{Status: "ready", Summary: "done " + id, Head: head,
		Review: p.Review{Decision: "approve", Message: "ok " + id, Head: head, Base: j.Base, Digest: j.Digest}}
}

func fifoCommitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, dir, "add", name)
}

func fifoReset(t *testing.T, dir, ref string) {
	t.Helper()
	c := exec.Command("git", "-C", dir, "reset", "--hard", "-q", ref)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
}

// fifoSynth integrates one candidate onto a baseline exactly like the
// Runner's mechanical queue job: private clone, merge, object import. The
// branch is moved by the Server's compare-and-swap after verification.
func fifoSynth(t *testing.T, dir, base, head, branch string) string {
	t.Helper()
	clone := t.TempDir()
	gitTest(t, clone, "clone", "--shared", "--no-checkout", dir, ".")
	gitTest(t, clone, "checkout", "--detach", base)
	gitTest(t, clone, "merge", "--no-ff", "--no-edit", head)
	got := gitTest(t, clone, "rev-parse", "HEAD")
	gitTest(t, dir, "fetch", clone, "HEAD")
	return got
}

// TestQueueMergeLaneOrdersAllMergeableCandidates is the core scenario:
// the head candidate waits for hosted CI, a second fully reviewed and
// CI-green candidate arrives, must not merge ahead, survives a restart,
// merges only after the head resolved, and then re-verifies on the moved
// baseline before its own ordered merge.
func TestQueueMergeLaneOrdersAllMergeableCandidates(t *testing.T) {
	d := t.TempDir()
	h := newFifoHost(t, d, "1", "2")
	pr := fifoProject("alpha", h)
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	base0 := h.base

	// The first candidate reaches the merge and its hosted CI is pending.
	ci1 := "pending"
	h.ci[branch("1")] = ci1
	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	if len(h.mergeLog) != 0 || h.prs[branch("1")] == nil {
		t.Fatalf("the head must wait for its hosted CI: merges %+v prs %+v", h.mergeLog, h.prs)
	}

	// The second candidate is fully green while the head still waits: it
	// may publish its real PR but must not merge ahead of the head.
	h.ci[branch("2")] = ""
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	if len(h.mergeLog) != 0 {
		t.Fatalf("a later candidate merged ahead of the CI-pending head: %+v", h.mergeLog)
	}
	pr2 := h.prs[branch("2")]
	if pr2 == nil || pr2.ID == "" || pr2.Head != r2.Head || pr2.Branch != branch("2") || pr2.Base != base0 {
		t.Fatalf("the second candidate must publish its exact PR: %+v", pr2)
	}
	it, err := s.Item(ctx, "alpha", "2")
	if err != nil || it.Status != "queue" {
		t.Fatalf("the parked candidate must show the queue status: %+v %v", it, err)
	}

	// A restarted Server rebuilds the same order and the same head from the
	// decision records alone.
	s, err = New(s.root, []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	// The CI-pending wait armed its next automatic retry; the simulated
	// clock moves to it. The bumps chain off the current clock, so every
	// later arm stays inside its recovery window and its retry stays
	// reachable.
	bump := func(d time.Duration) {
		real := s.now
		s.now = func() time.Time { return real().Add(d) }
	}
	bump(2 * time.Minute)
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("nothing may be scheduled behind the unresolved head: %+v %v", j, err)
	}

	// The head's CI turns green: the head merges first, in order.
	h.ci[branch("1")] = ""
	bump(2 * time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.mergeLog) != 1 {
		t.Fatalf("the head must merge on resolution: %+v", h.mergeLog)
	}
	first := h.mergeLog[0]
	if first.ID != h.prs[branch("1")].ID || first.Head != r1.Head || first.Branch != branch("1") || first.Base != base0 {
		t.Fatalf("the first merge identity is wrong: %+v", first)
	}
	if !h.issues[0].Closed {
		t.Fatal("the merged head issue must close")
	}

	// The second candidate re-verifies mechanically on the moved baseline.
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "2" || j.Head != r2.Head {
		t.Fatalf("the second candidate must re-verify on the new baseline: %+v %v", j, err)
	}
	if j.Base != h.base || j.Base == base0 {
		t.Fatalf("re-verification must target the moved baseline %s and the exact candidate: %+v", h.base, j)
	}
	dispatchBase := j.Base
	syn := fifoSynth(t, pr.Path, j.Base, r2.Head, j.Branch)
	// Its second round enters hosted CI again: still no merge while pending.
	// The result echoes the recorded review untouched; the synthesized head
	// is bound by the Server's own provenance proof.
	h.ci[branch("2")] = "pending"
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "ready", Head: syn,
		Review:  r2.Review,
		Summary: "re-verified", Evidence: "checks passed"}); err != nil {
		t.Fatal(err)
	}
	if len(h.mergeLog) != 1 {
		t.Fatalf("the synthesized candidate must wait for its own CI: %+v", h.mergeLog)
	}
	if published := h.prs[branch("2")]; published == nil || published.Head != syn || published.Base != dispatchBase {
		t.Fatalf("the PR must bind the synthesized commit for hosted CI: %+v", published)
	}
	h.ci[branch("2")] = ""
	bump(2 * time.Minute)
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	// The synthesized candidate parked for its fresh approval (#667);
	// approving the exact synthesis issues the merge whose identity the
	// hosted gate then judges green.
	approveSynth(t, s, pr, "2", syn)
	if len(h.mergeLog) != 2 {
		t.Fatalf("the second candidate must merge after its CI: %+v", h.mergeLog)
	}
	second := h.mergeLog[1]
	if second.ID != pr2.ID || second.Head != syn || second.Branch != branch("2") {
		t.Fatalf("the second merge identity is wrong: %+v", second)
	}
	if second.Base != dispatchBase || second.Base == base0 {
		t.Fatalf("the second merge must sit on the head's result tip %s, not base0 %s: %+v", dispatchBase, base0, second)
	}
	if !h.issues[1].Closed {
		t.Fatal("the second issue must close")
	}
}

// TestQueueManualApprovalYieldsLane proves an approval-waiting candidate
// never holds the lane: a later auto candidate merges, the stale approved
// candidate re-verifies mechanically (no model handoff), and — the approved
// patch being unchanged on the protected path — the original human approval
// is inherited and the synthesized head merges without a second click.
func TestQueueManualApprovalYieldsLane(t *testing.T) {
	d := t.TempDir()
	h := newFifoHost(t, d, "1", "2")
	pr := fifoProject("alpha", h, "a.txt") // a.txt is protected: its delivery needs approval
	s, err := New(t.TempDir(), []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	base0 := h.base

	j1, r1 := fifoClaim(t, s, "1", "a.txt", "a")
	if err := s.Finish(ctx, j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	if len(h.mergeLog) != 0 {
		t.Fatalf("a protected candidate must wait for approval: %+v", h.mergeLog)
	}

	// The unrelated second candidate merges while the first still waits for
	// its human: the approval waiter must not hog the lane.
	j2, r2 := fifoClaim(t, s, "2", "b.txt", "b")
	if err := s.Finish(ctx, j2.Claim, r2); err != nil {
		t.Fatal(err)
	}
	if len(h.mergeLog) != 1 || !h.issues[1].Closed {
		t.Fatalf("the unrelated candidate must merge without waiting for the approval: %+v", h.mergeLog)
	}
	if h.mergeLog[0].Head != r2.Head || h.mergeLog[0].Base != base0 {
		t.Fatalf("the second candidate's merge identity is wrong: %+v", h.mergeLog)
	}

	// Approving the outdated first candidate is a normal queue entry (#664):
	// the target moved past its baseline, so the candidate parks for a
	// mechanical re-verification instead of surfacing an error.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: "alpha", Issue: "1", Head: r1.Head,
		Source: "web", Actor: "web:basic:alice", RequestID: "req-lane-667"}); err != nil {
		t.Fatalf("approving the outdated candidate must enter the merge queue: %v", err)
	}
	if d := readDecisionOr(t, ctx, pr, "1"); d.Hold != "queue" || d.Lane == nil || d.Lane.Head != r1.Head {
		t.Fatalf("the approved candidate must park in the lane: %+v", d)
	}
	if len(h.mergeLog) != 1 {
		t.Fatalf("the stale approval must not merge anything: %+v", h.mergeLog)
	}

	// The candidate re-verifies mechanically: the next claim is a queue
	// job, not a model round — no handoff travels with it.
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != "1" || j.Head != r1.Head {
		t.Fatalf("the approved candidate must re-verify on the moved baseline: %+v %v", j, err)
	}
	if j.Base != h.base || j.Base == base0 {
		t.Fatalf("the re-verification must target the moved baseline %s: %+v", h.base, j)
	}
	if j.Handoff != nil {
		t.Fatalf("the mechanical re-verification is not a model round: %+v", j.Handoff)
	}
	syn := fifoSynth(t, pr.Path, j.Base, r1.Head, j.Branch)
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "ready", Head: syn,
		Review:  r1.Review,
		Summary: "re-verified", Evidence: "checks passed"}); err != nil {
		t.Fatal(err)
	}
	// The approved patch survives the mechanical synthesis unchanged on the
	// protected path, so the original human approval is inherited (#667):
	// the synthesized head merges with no second approval click.
	if len(h.mergeLog) != 2 || h.mergeLog[1].Head != syn || h.mergeLog[1].Branch != branch("1") {
		t.Fatalf("the inherited approval must merge the exact synthesized head: %+v", h.mergeLog)
	}
	if !h.issues[0].Closed {
		t.Fatal("the inherited approval must close the delivery")
	}
	dd := readDecisionOr(t, ctx, pr, "1")
	if dd.Delivery == nil || !dd.Delivery.Authorized || dd.Delivery.PR.Head != syn || dd.Delivery.Approval == nil ||
		dd.Delivery.Approval.Head != r1.Head || dd.Delivery.Approval.Base != r1.Review.Base {
		t.Fatalf("the inherited delivery must keep the immutable original approval trace: %+v", dd.Delivery)
	}
	if dd.Delivery.Queue == nil || dd.Delivery.Queue.Origin != r1.Head || dd.Delivery.Queue.Synth != syn ||
		dd.Delivery.Queue.SynthBase != j.Base {
		t.Fatalf("the derivation must name the approved origin and the synthesis: %+v", dd.Delivery.Queue)
	}
	found := false
	for _, e := range deliveryAuditEvents(t, s, pr, "1") {
		if strings.Contains(e.Text, "沿用原人工批准") && strings.Contains(e.Text, r1.Head) {
			found = true
		}
	}
	if !found {
		t.Fatal("the inheritance must record the origin approval and synthesis in the audit")
	}
	// An approval of any head after the merge is refused: the candidate is
	// already delivered.
	if err := s.Act(ctx, p.Action{Action: "approve", Project: "alpha", Issue: "1", Head: syn}); err == nil {
		t.Fatal("an approval after the inherited merge must be refused")
	}
	if len(h.mergeLog) != 2 {
		t.Fatalf("nothing may merge twice on the inherited approval: %+v", h.mergeLog)
	}
}

// TestQueueBlockedProjectDoesNotStallOthers proves a project blocked inside
// its merge never blocks another project's claim, heartbeat, console read
// or delivery.
func TestQueueBlockedProjectDoesNotStallOthers(t *testing.T) {
	da := t.TempDir()
	ha := newFifoHost(t, da, "1")
	pa := fifoProject("alpha", ha)
	db := t.TempDir()
	hb := newFifoHost(t, db, "9")
	pb := fifoProject("beta", hb)
	s, err := New(t.TempDir(), []p.Project{pa, pb}, map[string]p.Host{"alpha": ha, "beta": hb}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	ja, ra := fifoClaim(t, s, "1", "a.txt", "a")
	ha.ci[branch("1")] = "" // green: the merge write itself is where it blocks
	ha.blockMerge = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.Finish(ctx, ja.Claim, ra) }()
	time.Sleep(200 * time.Millisecond) // let the merge enter the blocked write

	// Project beta claims, heartbeats, reads the console and delivers while
	// alpha is stuck inside its merge.
	var jb p.Job
	claimed := make(chan error, 1)
	go func() { var e error; jb, e = s.Claim(ctx); claimed <- e }()
	select {
	case e := <-claimed:
		if e != nil || jb.Claim == "" || jb.Issue.ID != "9" {
			t.Fatalf("beta must claim while alpha's merge blocks: %+v %v", jb, e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("beta's claim blocked behind alpha's merge for 10s")
	}
	if _, e := s.current(jb.Claim, true); e != nil {
		t.Fatalf("heartbeat must work: %v", e)
	}
	// The console read must work while alpha blocks; the started marker
	// comes from the Team's own start event.
	if e := s.Log(ctx, jb.Claim, p.Event{ID: "start", Agent: "team", Role: "system", Kind: "start", Text: "started"}); e != nil {
		t.Fatal(e)
	}
	if it, e := s.Item(ctx, "beta", "9"); e != nil || it.Status != "running" {
		t.Fatalf("console read must work: %+v %v", it, e)
	}
	head := gitTest(t, jb.Project.Path, "commit-tree", gitTest(t, jb.Project.Path, "rev-parse", "HEAD^{tree}"), "-p", jb.Base, "-m", "beta candidate")
	gitTest(t, jb.Project.Path, "update-ref", "refs/heads/"+jb.Branch, head)
	if e := s.Finish(ctx, jb.Claim, p.Result{Status: "ready", Head: head, Summary: "beta",
		Review: p.Review{Decision: "approve", Message: "ok", Head: head, Base: jb.Base, Digest: jb.Digest}}); e != nil || len(hb.mergeLog) != 1 {
		t.Fatalf("beta must deliver while alpha blocks: %v %+v", e, hb.mergeLog)
	}

	// Release alpha: its merge completes and the claim is freed.
	close(ha.blockMerge)
	select {
	case e := <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("alpha's Finish never returned after unblocking")
	}
	if len(ha.mergeLog) != 1 {
		t.Fatalf("alpha must have merged after unblocking: %+v", ha.mergeLog)
	}
}

// TestQueueLaneStateLivesInDecisionRecord pins the single source of truth:
// the lane position is persisted inside the issue's decision record (the
// atomic git-ref save) and no parallel queue JSON file exists.
func TestQueueLaneStateLivesInDecisionRecord(t *testing.T) {
	d := t.TempDir()
	h := newFifoHost(t, d, "1")
	pr := fifoProject("alpha", h)
	root := t.TempDir()
	s, err := New(root, []p.Project{pr}, map[string]p.Host{"alpha": h}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	j, r := fifoClaim(t, s, "1", "a.txt", "a")
	// The target moves after the review: the candidate parks in the lane.
	h.base = gitTest(t, d, "commit-tree", gitTest(t, d, "rev-parse", "HEAD^{tree}"), "-p", h.base, "-m", "advance")
	gitTest(t, d, "update-ref", "refs/heads/main", h.base)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	rev, err := fifoOut(d, "for-each-ref", "--format=%(objectname)", decisionRef("1"))
	if err != nil || rev == "" {
		t.Fatalf("decision record must exist: %v %v", rev, err)
	}
	blob, err := fifoOut(d, "cat-file", "blob", rev)
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Hold string `json:"hold"`
		Lane *struct {
			Stage string `json:"stage"`
		} `json:"lane"`
	}
	if err := json.Unmarshal([]byte(blob), &raw); err != nil {
		t.Fatal(err)
	}
	if raw.Hold != "queue" || raw.Lane == nil || raw.Lane.Stage == "" {
		t.Fatalf("the lane position must live in the decision record: hold=%q lane=%+v blob=%s", raw.Hold, raw.Lane, blob)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "queues")); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				t.Fatalf("no parallel queue file may exist: %s", e.Name())
			}
		}
	}
}
