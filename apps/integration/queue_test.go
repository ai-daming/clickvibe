package integration

// End-to-end merge-queue re-verification on a real Local project: a real
// Server and a real Runner child entry (team.Dispatch) run the no-model
// queue job, real Git synthesizes the candidate onto the moved baseline,
// the configured checks run on the exact synthesized commit, and the
// Server publishes and merges it after proving the synthesis. The model
// CLIs point at nonexistent binaries: any model wake fails the job loudly.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func queueRepo(t *testing.T, checks [][]string, manual bool) p.Project {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "ClickVibe Fixture")
	git(t, dir, "config", "user.email", "fixture@example.org")
	git(t, dir, "config", "commit.gpgsign", "false")
	git(t, dir, "commit", "--allow-empty", "-m", "base")
	return p.Project{Name: "example", Path: dir, Base: "main", Kind: "local", Checks: checks, Manual: manual}
}

// queueCandidate builds one real candidate commit on its task branch.
func queueCandidate(t *testing.T, pr p.Project, j p.Job, name, content string) string {
	t.Helper()
	wt := t.TempDir()
	git(t, pr.Path, "worktree", "add", "-b", j.Branch, wt, j.Base)
	if e := os.WriteFile(filepath.Join(wt, name), []byte(content), 0o600); e != nil {
		t.Fatal(e)
	}
	git(t, wt, "add", name)
	git(t, wt, "commit", "-m", "candidate "+j.Issue.ID)
	head := git(t, wt, "rev-parse", "HEAD")
	git(t, pr.Path, "worktree", "remove", wt)
	return head
}

// queueAdvance moves the target branch forward with one real commit, as an
// external writer would, and re-syncs the shared checkout.
func queueAdvance(t *testing.T, pr p.Project, name, content string) string {
	t.Helper()
	if content != "" {
		if e := os.WriteFile(filepath.Join(pr.Path, name), []byte(content), 0o600); e != nil {
			t.Fatal(e)
		}
		git(t, pr.Path, "add", name)
	} else {
		git(t, pr.Path, "add", "-A")
	}
	tree := git(t, pr.Path, "write-tree")
	parent := git(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base)
	tip := git(t, pr.Path, "commit-tree", tree, "-p", parent, "-m", "advance "+name)
	git(t, pr.Path, "update-ref", "refs/heads/"+pr.Base, tip)
	resetWorktree(t, pr.Path)
	return tip
}

func resetWorktree(t *testing.T, dir string) {
	t.Helper()
	c := exec.Command("git", "-C", dir, "reset", "--hard", "-q", "refs/heads/main")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
}

// runOneQueueJob runs the real Runner entry over exactly one claimed job.
// The model CLIs do not exist: a queue job must never wake one. A failed
// check still reports its result before Serve returns the failure.
func runOneQueueJob(t *testing.T, url string, wantFail bool) {
	t.Helper()
	cfg := node.Config{
		Server: url, Runtime: t.TempDir(), Capacity: 1,
		Models: p.Models{Lead: []string{"/nonexistent/lead-cli"}, Worker: []string{"/nonexistent/worker-cli"}, Reviewer: []string{"/nonexistent/reviewer-cli"}, TimeoutSeconds: 20},
	}
	// Keep the only work slot occupied through synthesis and delivery.
	held, err := node.Lock(filepath.Join(cfg.Runtime, strings.Repeat("a", 64)+".team"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	err = node.Serve(ctx, cfg, "secret", "", true, team.Dispatch)
	if wantFail {
		if err == nil || !strings.Contains(err.Error(), "check 0") {
			t.Fatalf("the failing check must fail the queue job: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("the queue job must complete without any model wake: %v", err)
	}
}

// gitE runs one git command, returning the error instead of failing.
func gitE(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// queueDecisionView mirrors the decision record fields the test asserts on.
type queueDecisionView struct {
	Hold     string `json:"hold"`
	Detail   string `json:"detail"`
	Delivery *struct {
		Review     p.Review
		PR         p.PR
		Authorized bool
		Approval   *struct {
			Head      string
			RequestID string
		} `json:",omitempty"`
		Queue *struct {
			Origin       string
			OriginBase   string
			Synth        string
			ApprovalHead string `json:",omitempty"`
		} `json:",omitempty"`
	} `json:",omitempty"`
}

// queueDecision reads the decision record carrying the given origin
// candidate straight from its git ref.
func queueDecision(t *testing.T, pr p.Project, origin string) (queueDecisionView, bool) {
	t.Helper()
	refs, e := gitE(t, pr.Path, "for-each-ref", "--format=%(objectname)", "refs/clickvibe/decisions/")
	if e != nil {
		t.Fatal(e)
	}
	for _, ref := range strings.Split(refs, "\n") {
		if strings.TrimSpace(ref) == "" {
			continue
		}
		blob, e := gitE(t, pr.Path, "cat-file", "blob", strings.TrimSpace(ref))
		if e != nil {
			t.Fatal(e)
		}
		var view queueDecisionView
		if json.Unmarshal([]byte(blob), &view) != nil {
			continue
		}
		if view.Delivery != nil && view.Delivery.Queue != nil && view.Delivery.Queue.Origin == origin {
			return view, true
		}
	}
	return queueDecisionView{}, false
}

func TestQueueE2ELocalMechanicalReverify(t *testing.T) {
	ctx := t.Context()
	pr := queueRepo(t, [][]string{{"sh", "-c", "test -f feature.txt && test -f docs.txt && test -f parallel.txt"}}, false)
	archive := t.TempDir()
	h, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	desk, e := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if e != nil {
		t.Fatal(e)
	}
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	// The first candidate merges on the unchanged baseline.
	a, e := desk.Create(ctx, pr.Name, "feature", "add feature.txt", "req-a")
	if e != nil {
		t.Fatal(e)
	}
	ja, e := desk.Claim(ctx)
	if e != nil || ja.Issue.ID != a.ID {
		t.Fatal(ja, e)
	}
	headA := queueCandidate(t, pr, ja, "feature.txt", "feature\n")
	if e := desk.Finish(ctx, ja.Claim, p.Result{Status: "ready", Head: headA, Summary: "feature", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok", Head: headA, Base: ja.Base, Digest: ja.Digest}}); e != nil {
		t.Fatal(e)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "feature" {
		t.Fatalf("the first candidate must merge on its own baseline: %q", got)
	}

	// The second candidate is reviewed on the tip the first merged; the
	// target then moves again before its delivery, so it parks in the lane.
	b, e := desk.Create(ctx, pr.Name, "docs", "add docs.txt", "req-b")
	if e != nil {
		t.Fatal(e)
	}
	jb, e := desk.Claim(ctx)
	if e != nil || jb.Issue.ID != b.ID {
		t.Fatal(jb, e)
	}
	headB := queueCandidate(t, pr, jb, "docs.txt", "docs\n")
	queueAdvance(t, pr, "parallel.txt", "parallel\n")
	if e := desk.Finish(ctx, jb.Claim, p.Result{Status: "ready", Head: headB, Summary: "docs", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok docs", Head: headB, Base: jb.Base, Digest: jb.Digest}}); e != nil {
		t.Fatal(e)
	}
	it, e := desk.Item(ctx, pr.Name, b.ID)
	if e != nil || it.Status != "queue" {
		t.Fatalf("the drifted candidate must park in the lane: %+v %v", it, e)
	}
	if tip := git(t, pr.Path, "rev-parse", "refs/heads/"+jb.Branch); tip != headB {
		t.Fatalf("the reviewed candidate must stay on the branch while parked: %s", tip)
	}

	// The real Runner entry executes the mechanical re-verification: real
	// Git synthesis on the moved baseline, real checks on the synthesized
	// commit, no model wake.
	runOneQueueJob(t, httpd.URL, false)

	// A queue synthesis never auto-merges on its own: even the verified,
	// unprotected synthesis fails closed to a fresh human approval (#667),
	// and only the exact synthesized head merges under it.
	it, e = desk.Item(ctx, pr.Name, b.ID)
	if e != nil || it.Status != "approval" || it.PR.Head == headB || it.PR.Merged {
		t.Fatalf("the verified synthesis must wait for a fresh approval: %+v %v", it, e)
	}
	synth := it.PR.Head
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: b.ID, Head: synth,
		Source: "web", Actor: "web:basic:alice", RequestID: "human-synth"}); e != nil {
		t.Fatal(e)
	}

	// The issue closes after the approved synthesis merges in order; the
	// recorded review keeps its original binding and the derivation is
	// documented.
	if !hHas(t, h, b.ID) {
		t.Fatal("the issue must close after the approved synthesis merges")
	}
	if got := git(t, pr.Path, "show", "main:docs.txt"); got != "docs" {
		t.Fatalf("the synthesized candidate must merge on the moved baseline: %q", got)
	}
	if got := git(t, pr.Path, "show", "main:parallel.txt"); got != "parallel" {
		t.Fatalf("the moved baseline's content must be present: %q", got)
	}
	main := git(t, pr.Path, "rev-parse", "main")
	parents := git(t, pr.Path, "log", "--format=%P", "-1", main)
	if !strings.Contains(parents, headB) {
		t.Fatalf("the merge must carry the exact reviewed candidate: %q", parents)
	}
	merged, e := h.Lookup(ctx, b.ID, jb.Branch)
	if e != nil || !merged.Merged || merged.Head != main {
		t.Fatalf("the merged PR must record the synthesized head: %+v %v", merged, e)
	}
	d, ok := queueDecision(t, pr, headB)
	if !ok || d.Delivery == nil || d.Delivery.Queue == nil {
		t.Fatalf("the decision must document the derivation: %+v", d)
	}
	if d.Delivery.Queue.Origin != headB || d.Delivery.Queue.Synth != synth || d.Delivery.Queue.OriginBase != jb.Base {
		t.Fatalf("the queue trace must name the exact origin and synthesis: %+v", d.Delivery.Queue)
	}
	// The recorded review stays the original round, bound to the original
	// candidate and baseline — never rewritten onto the synthesis.
	if d.Delivery.Review.Head != headB || d.Delivery.Review.Base != jb.Base || d.Delivery.Review.Message != "ok docs" {
		t.Fatalf("the recorded review must keep its original binding: %+v", d.Delivery.Review)
	}
	if d.Delivery.PR.Head != synth {
		t.Fatalf("the delivery must bind the exact synthesized head: %+v", d.Delivery.PR)
	}
	if tip := git(t, pr.Path, "rev-parse", "refs/heads/"+jb.Branch); tip != synth {
		t.Fatalf("the Server's publish must leave the synthesized head on the branch: %s", tip)
	}
	if closed, e := desk.Item(ctx, pr.Name, a.ID); e != nil || closed.Status != "closed" {
		t.Fatalf("the first issue stays closed: %+v %v", closed, e)
	}
}

func hHas(t *testing.T, h p.Host, id string) bool {
	t.Helper()
	i, e := h.Get(t.Context(), id)
	return e == nil && i.Closed
}

// A check failure on the synthesized commit returns the round to the Lead
// with its facts kept, merges nothing, and leaves the reviewed candidate
// exactly where it was.
func TestQueueE2ECheckFailureReturnsToLead(t *testing.T) {
	ctx := t.Context()
	pr := queueRepo(t, [][]string{{"sh", "-c", "test ! -f blocker.txt"}}, false)
	h, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	desk, e := server.New(t.TempDir(), []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if e != nil {
		t.Fatal(e)
	}
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	a, e := desk.Create(ctx, pr.Name, "feature", "add feature.txt", "req-a")
	if e != nil {
		t.Fatal(e)
	}
	ja, e := desk.Claim(ctx)
	if e != nil {
		t.Fatal(e)
	}
	headA := queueCandidate(t, pr, ja, "feature.txt", "feature\n")
	if e := desk.Finish(ctx, ja.Claim, p.Result{Status: "ready", Head: headA, Summary: "feature", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok", Head: headA, Base: ja.Base, Digest: ja.Digest}}); e != nil {
		t.Fatal(e)
	}

	_, e = desk.Create(ctx, pr.Name, "docs", "add docs.txt", "req-b")
	if e != nil {
		t.Fatal(e)
	}
	jb, e := desk.Claim(ctx)
	if e != nil {
		t.Fatal(e)
	}
	headB := queueCandidate(t, pr, jb, "docs.txt", "docs\n")
	queueAdvance(t, pr, "blocker.txt", "blocks the checks\n")
	if e := desk.Finish(ctx, jb.Claim, p.Result{Status: "ready", Head: headB, Summary: "docs", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok docs", Head: headB, Base: jb.Base, Digest: jb.Digest}}); e != nil {
		t.Fatal(e)
	}

	// The check fails on the synthesized commit: the queue job reports the
	// failure and nothing merges.
	runOneQueueJob(t, httpd.URL, true)
	if got := git(t, pr.Path, "rev-parse", "refs/heads/"+pr.Base); got == headB {
		t.Fatal("nothing may merge past a failed check")
	}
	if _, e := gitE(t, pr.Path, "show", "main:docs.txt"); e == nil {
		t.Fatal("the synthesized candidate must not merge")
	}
	if tip := git(t, pr.Path, "rev-parse", "refs/heads/"+jb.Branch); tip != headB {
		t.Fatalf("the reviewed candidate stays on its branch: %s", tip)
	}
	// The next claim is a real team round carrying the handoff — never a
	// revived approval or a retry of the queue job.
	next, e := desk.Claim(ctx)
	if e != nil || next.Queue != nil || next.Handoff == nil {
		t.Fatalf("the failed re-verification must return to a team round: %+v %v", next, e)
	}
	if !strings.Contains(next.Handoff.Reason, "blocker.txt") {
		t.Fatalf("the handoff must carry the redacted cause: %+v", next.Handoff.Reason)
	}
	if next.Head != headB {
		t.Fatalf("the team round continues on the reviewed candidate: %+v", next)
	}
	_ = a
}

// A manual project re-judges the approval for the synthesized head: the
// old candidate's approval is refused, and only the exact synthesized head
// merges after its fresh approval.
func TestQueueE2EManualApprovalBindsSynth(t *testing.T) {
	ctx := t.Context()
	pr := queueRepo(t, [][]string{{"sh", "-c", "test -f feature.txt && test -f docs.txt"}}, true)
	h, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	desk, e := server.New(t.TempDir(), []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if e != nil {
		t.Fatal(e)
	}
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	a, e := desk.Create(ctx, pr.Name, "feature", "add feature.txt", "req-a")
	if e != nil {
		t.Fatal(e)
	}
	ja, e := desk.Claim(ctx)
	if e != nil {
		t.Fatal(e)
	}
	headA := queueCandidate(t, pr, ja, "feature.txt", "feature\n")
	if e := desk.Finish(ctx, ja.Claim, p.Result{Status: "ready", Head: headA, Summary: "feature", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok", Head: headA, Base: ja.Base, Digest: ja.Digest}}); e != nil {
		t.Fatal(e)
	}
	// The first candidate also waits for its human under the manual rule.
	it, e := desk.Item(ctx, pr.Name, a.ID)
	if e != nil || it.Status != "approval" {
		t.Fatalf("a manual project waits for approval: %+v %v", it, e)
	}
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: a.ID, Head: headA, RequestID: "human-1"}); e != nil {
		t.Fatal(e)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "feature" {
		t.Fatalf("the exact approval merges the first candidate: %q", got)
	}

	b, e := desk.Create(ctx, pr.Name, "docs", "add docs.txt", "req-b")
	if e != nil {
		t.Fatal(e)
	}
	jb, e := desk.Claim(ctx)
	if e != nil {
		t.Fatal(e)
	}
	headB := queueCandidate(t, pr, jb, "docs.txt", "docs\n")
	queueAdvance(t, pr, "parallel.txt", "parallel\n")
	if e := desk.Finish(ctx, jb.Claim, p.Result{Status: "ready", Head: headB, Summary: "docs", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok docs", Head: headB, Base: jb.Base, Digest: jb.Digest}}); e != nil {
		t.Fatal(e)
	}
	runOneQueueJob(t, httpd.URL, false)

	// The synthesized head waits for a fresh approval; the old candidate's
	// approval is refused.
	it, e = desk.Item(ctx, pr.Name, b.ID)
	if e != nil || it.Status != "approval" || it.PR.Head == headB || it.PR.Merged {
		t.Fatalf("the synthesized head must wait for a fresh approval: %+v %v", it, e)
	}
	synth := it.PR.Head
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: b.ID, Head: headB, RequestID: "stale"}); e == nil {
		t.Fatal("the old candidate's approval must be refused")
	}
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: b.ID, Head: synth, RequestID: "human-2"}); e != nil {
		t.Fatal(e)
	}
	if got := git(t, pr.Path, "show", "main:docs.txt"); got != "docs" {
		t.Fatalf("the exact approval merges the synthesized head: %q", got)
	}
	main := git(t, pr.Path, "rev-parse", "main")
	if main != synth {
		t.Fatalf("main must sit on the synthesized commit: %s != %s", main, synth)
	}
}

// A composite re-synthesis end to end with the real Runner: a synthesized
// candidate waits for its human approval, the target moves again before the
// approval, and the approval parks the carried synthesis for one more
// mechanical re-verification — the carried baseline is the first
// synthesis's baseline, the recorded review keeps the original binding, and
// only a fresh approval of the exact second synthesis merges it.
func TestQueueE2ECompositeResynthesisAfterApproval(t *testing.T) {
	ctx := t.Context()
	pr := queueRepo(t, [][]string{{"sh", "-c", "test -f docs.txt && test -f parallel.txt"}}, true)
	h, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	desk, e := server.New(t.TempDir(), []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if e != nil {
		t.Fatal(e)
	}
	httpd := httptest.NewServer(desk.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd.Close()

	// The first candidate merges after its exact approval.
	a, e := desk.Create(ctx, pr.Name, "feature", "add feature.txt", "req-a")
	if e != nil {
		t.Fatal(e)
	}
	ja, e := desk.Claim(ctx)
	if e != nil || ja.Issue.ID != a.ID {
		t.Fatal(ja, e)
	}
	headA := queueCandidate(t, pr, ja, "feature.txt", "feature\n")
	if e := desk.Finish(ctx, ja.Claim, p.Result{Status: "ready", Head: headA, Summary: "feature", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok", Head: headA, Base: ja.Base, Digest: ja.Digest}}); e != nil {
		t.Fatal(e)
	}
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: a.ID, Head: headA, RequestID: "human-a"}); e != nil {
		t.Fatal(e)
	}

	// The second candidate parks when the target moves before delivery; the
	// real Runner synthesizes it onto the moved baseline.
	b, e := desk.Create(ctx, pr.Name, "docs", "add docs.txt", "req-b")
	if e != nil {
		t.Fatal(e)
	}
	jb, e := desk.Claim(ctx)
	if e != nil || jb.Issue.ID != b.ID {
		t.Fatal(jb, e)
	}
	headB := queueCandidate(t, pr, jb, "docs.txt", "docs\n")
	queueAdvance(t, pr, "parallel.txt", "parallel\n")
	if e := desk.Finish(ctx, jb.Claim, p.Result{Status: "ready", Head: headB, Summary: "docs", Evidence: "verified",
		Review: p.Review{Decision: "approve", Message: "ok docs", Head: headB, Base: jb.Base, Digest: jb.Digest}}); e != nil {
		t.Fatal(e)
	}
	runOneQueueJob(t, httpd.URL, false)

	// The first synthesis waits for a fresh approval of its exact head.
	it, e := desk.Item(ctx, pr.Name, b.ID)
	if e != nil || it.Status != "approval" || it.PR.Head == headB {
		t.Fatalf("the first synthesis must wait for its own approval: %+v %v", it, e)
	}
	syn1 := it.PR.Head
	// The target moves again before the human decides: the approval parks
	// the carried synthesis for a composite re-verification. Since #664 the
	// queue entry is a normal accepted outcome, not an error.
	queueAdvance(t, pr, "extra.txt", "extra\n")
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: b.ID, Head: syn1, RequestID: "human-b1"}); e != nil {
		t.Fatalf("approving a candidate whose baseline moved must park it in the merge queue: %v", e)
	}
	it, e = desk.Item(ctx, pr.Name, b.ID)
	if e != nil || it.Status != "queue" {
		t.Fatalf("the moved approval must re-park the carried synthesis: %+v %v", it, e)
	}

	// The real Runner runs the composite re-verification: carried
	// synthesis onto the newer tip, full checks again.
	runOneQueueJob(t, httpd.URL, false)

	// The second synthesis waits for a fresh approval of its exact head and
	// merges only under it.
	it, e = desk.Item(ctx, pr.Name, b.ID)
	if e != nil || it.Status != "approval" || it.PR.Head == syn1 {
		t.Fatalf("the composite synthesis must wait for its own approval: %+v %v", it, e)
	}
	syn2 := it.PR.Head
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: b.ID, Head: syn1, RequestID: "stale"}); e == nil {
		t.Fatal("the first synthesis's approval must not merge the second")
	}
	if e := desk.Act(ctx, p.Action{Action: "approve", Project: pr.Name, Issue: b.ID, Head: syn2, RequestID: "human-b2"}); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"docs.txt", "parallel.txt", "extra.txt", "feature.txt"} {
		if _, e := gitE(t, pr.Path, "show", "main:"+name); e != nil {
			t.Fatalf("main must carry %s after the composite merge: %v", name, e)
		}
	}
	main := git(t, pr.Path, "rev-parse", "main")
	if main != syn2 {
		t.Fatalf("main must sit on the exact approved synthesis: %s != %s", main, syn2)
	}
	d, ok := queueDecision(t, pr, headB)
	if !ok || d.Delivery == nil || d.Delivery.Queue == nil {
		t.Fatalf("the decision must document the composite derivation: %+v", d)
	}
	if d.Delivery.Queue.Origin != headB || d.Delivery.Queue.Synth != syn2 {
		t.Fatalf("the derivation names the reviewed origin and the final synthesis: %+v", d.Delivery.Queue)
	}
	if d.Delivery.Review.Head != headB || d.Delivery.Review.Base != jb.Base {
		t.Fatalf("the recorded review keeps its original binding: %+v", d.Delivery.Review)
	}
}
