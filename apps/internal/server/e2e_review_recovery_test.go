package server

// End-to-end regression for #820 / #643: a formal approval was persisted and
// the reviewed candidate was saved as development progress, but the delivery
// was interrupted before any ready receipt existed. The same Runner machine
// and a fresh replacement machine must both continue the original approval:
// no second Reviewer invocation, no new formal review round, and no repeated
// project check, yet the Server must accept the delivery and close the issue.
//
// The whole flow uses the production entry points: a real Server on a real
// local Git project, the real Node Serve loop, the real Team run path and
// deterministic model CLIs. The interruption point is the comments read after
// the formal approval was recorded: the Server already holds the approval and
// the project already holds the progress snapshot, while the target branch
// was never published and no ready receipt exists.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// rrArtifactGate is the network boundary for streamed originals in the
// missing-original scenario. Until blockNext arms it, originals reach the
// Server and are confirmed by an actual HTTP response. After the Worker's
// work is adopted — so every Worker progress event is already archived, not
// queued behind the outage — it refuses the next original and leaves that
// original and everything queued behind it pending. A successful upload is
// recorded only after the Server's actual response; a refused or rejected
// upload stays pending in the Runner's spool, while a confirmed one is
// retired there and must never be offered again.
type rrArtifactGate struct {
	mu        sync.Mutex
	armed     bool
	blocked   string
	attempts  map[string]int
	successes map[string]int
}

func newRRArtifactGate() *rrArtifactGate {
	return &rrArtifactGate{
		attempts:  map[string]int{},
		successes: map[string]int{},
	}
}

func (g *rrArtifactGate) blockNext() {
	g.mu.Lock()
	g.armed = true
	g.mu.Unlock()
}

type rrGateSnapshot struct {
	Blocked   string
	Attempts  map[string]int
	Successes map[string]int
}

func rrUploadKey(event, digest string) string { return event + "\x00" + digest }

func (g *rrArtifactGate) serve(w http.ResponseWriter, r *http.Request, next http.Handler) {
	q := r.URL.Query()
	event, digest := q.Get("event"), q.Get("digest")
	key := rrUploadKey(event, digest)
	g.mu.Lock()
	block := false
	if g.armed {
		if g.blocked == "" {
			g.blocked = digest
		}
		if g.blocked == digest {
			block = true
		}
	}
	if block {
		g.attempts[key]++
		g.mu.Unlock()
		http.Error(w, "original archive unavailable", http.StatusInternalServerError)
		return
	}
	g.mu.Unlock()
	rec := &rrResponseRecorder{ResponseWriter: w}
	next.ServeHTTP(rec, r)
	status := rec.status
	if status == 0 {
		status = http.StatusOK
	}
	g.mu.Lock()
	g.attempts[key]++
	if status >= 200 && status < 300 {
		g.successes[key]++
	}
	g.mu.Unlock()
}

func (g *rrArtifactGate) blockedDigest() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.blocked
}

func (g *rrArtifactGate) unblock() {
	g.mu.Lock()
	g.armed = false
	g.mu.Unlock()
}

func (g *rrArtifactGate) snapshot() rrGateSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := rrGateSnapshot{Blocked: g.blocked, Attempts: map[string]int{}, Successes: map[string]int{}}
	for k, v := range g.attempts {
		out.Attempts[k] = v
	}
	for k, v := range g.successes {
		out.Successes[k] = v
	}
	return out
}

type rrResponseRecorder struct {
	http.ResponseWriter
	status int
}

func (w *rrResponseRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *rrResponseRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *rrResponseRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// rrDecisionWait mirrors the persisted automatic-wait record the Server
// writes on the issue decision. The E2E test reads it to verify a failed
// recovery arms the real backoff and to control when that persisted wait
// expires relative to archive completion.
type rrDecisionWait struct {
	Kind          string    `json:"kind"`
	Reason        string    `json:"reason"`
	Count         int       `json:"count"`
	First         time.Time `json:"first"`
	Next          time.Time `json:"next"`
	ExplicitUntil time.Time `json:"explicit_until"`
}

type rrDecision struct {
	Hold   string          `json:"hold"`
	Detail string          `json:"detail"`
	Wait   *rrDecisionWait `json:"wait"`
}

func rrDecisionRef(issue string) string {
	sum := sha256.Sum256([]byte(issue))
	return "refs/clickvibe/decisions/" + hex.EncodeToString(sum[:])
}

func rrReadDecision(t *testing.T, repo, issue string) (rrDecision, string) {
	t.Helper()
	ref := rrDecisionRef(issue)
	rev, err := rrGitOut(repo, "rev-parse", ref)
	if err != nil {
		t.Fatalf("read decision ref %s: %v", ref, err)
	}
	raw, err := rrGitOut(repo, "cat-file", "blob", strings.TrimSpace(rev))
	if err != nil {
		t.Fatalf("read decision blob %s: %v", ref, err)
	}
	var d rrDecision
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("decode decision %s: %v", ref, err)
	}
	return d, strings.TrimSpace(rev)
}

func rrSetWaitDeadline(t *testing.T, repo, issue string, deadline time.Time) rrDecisionWait {
	t.Helper()
	ref := rrDecisionRef(issue)
	d, rev := rrReadDecision(t, repo, issue)
	if d.Wait == nil {
		t.Fatalf("decision %s carries no persisted wait to reschedule", ref)
	}
	raw, err := rrGitOut(repo, "cat-file", "blob", rev)
	if err != nil {
		t.Fatalf("re-read decision %s: %v", ref, err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("decode raw decision %s: %v", ref, err)
	}
	var wait map[string]json.RawMessage
	if err := json.Unmarshal(obj["wait"], &wait); err != nil {
		t.Fatalf("decode raw wait %s: %v", ref, err)
	}
	due, err := json.Marshal(deadline.UTC())
	if err != nil {
		t.Fatal(err)
	}
	wait["next"] = due
	if _, ok := wait["explicit_until"]; ok {
		wait["explicit_until"] = due
	}
	rawWait, err := json.Marshal(wait)
	if err != nil {
		t.Fatal(err)
	}
	obj["wait"] = rawWait
	out, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	newRev, err := rrGitIn(repo, out, "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatalf("write rescheduled wait %s: %v", ref, err)
	}
	if out, err := rrGitOut(repo, "update-ref", ref, newRev, rev); err != nil {
		t.Fatalf("update rescheduled wait %s: %v %s", ref, err, out)
	}
	return *d.Wait
}

func rrGitIn(dir string, stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func rrSummaryNamesItem(summary string, item p.EvidenceItem) bool {
	namesAnchor := func(anchor string) bool {
		if anchor == "" {
			return false
		}
		if strings.Contains(summary, anchor) {
			return true
		}
		// The Server redacts claim-key-shaped 48-hex runs from persisted wait
		// reasons, so a 64-hex evidence anchor keeps only its last 16 characters.
		if len(anchor) > 48 && strings.Contains(summary, "[redacted]"+anchor[len(anchor)-16:]) {
			return true
		}
		return false
	}
	if namesAnchor(item.Digest) || namesAnchor(item.Event) {
		return true
	}
	if note := strings.TrimSpace(item.Note); note != "" && strings.Contains(summary, note) {
		return true
	}
	return false
}

func rrHasOriginalDigest(items []p.EvidenceItem, digest string) bool {
	for _, it := range items {
		if it.Kind == p.OriginalKind && it.Digest == digest {
			return true
		}
	}
	return false
}

func rrHasReviewItem(items []p.EvidenceItem) bool {
	for _, it := range items {
		if it.Kind == p.EvidenceKindReview {
			return true
		}
	}
	return false
}

func rrEvidenceItemConfirmed(t *testing.T, archive, project, issue string, it p.EvidenceItem) bool {
	t.Helper()
	switch it.Kind {
	case p.OriginalKind:
		return rrArchivedOriginal(t, archive, it.Digest) != ""
	case p.EvidenceKindReview:
		logdir := filepath.Join(archive, "events", fmt.Sprintf("%x", sha256.Sum256([]byte(project+"\x00"+issue))))
		b, err := os.ReadFile(filepath.Join(logdir, it.Event+".json"))
		if err != nil {
			return false
		}
		var ev p.Event
		if json.Unmarshal(b, &ev) != nil || ev.Kind != p.JournalKind {
			return false
		}
		var summary p.JournalSummary
		if json.Unmarshal([]byte(ev.Text), &summary) != nil {
			return false
		}
		for _, f := range summary.Files {
			if rrArchivedOriginal(t, archive, f.Digest) == "" {
				return false
			}
		}
		return true
	}
	return false
}

// TestE2EReviewRecoveryMissingOriginalBlocksDelivery covers #820's
// missing-original path on the production entry points: a real Server, the
// real Node Serve loop, the real Team run path and deterministic model CLIs.
// Once the Worker's contribution is adopted, the network boundary refuses
// the next required original upload while the formal approval persists (a
// large reviewer transcript and the review summary queue behind it). The
// approval fixes its unconfirmed delivery-evidence snapshot; originals
// already confirmed by real Server responses stay archived and are never
// offered again. A replacement machine with no copy of the refused original
// must fail explicitly with the full fixed missing set, a RetryAt and the
// named reason — keeping the approval, without re-reviewing, running the
// check again or publishing. The old machine then completes the archive
// from its durable spool (only the approval-bound pending entries), then
// resumes delivery after the persisted backoff expires, on the original
// approval round: every successful upload is confirmed once and never
// re-sent, the original review round and its check survive, and the Server
// accepts the recovered delivery.
func TestE2EReviewRecoveryMissingOriginalBlocksDelivery(t *testing.T) {
	useTeamSandboxStandin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()

	pr := rrRepo(t)
	archive := t.TempDir()
	desk, _ := rrOpen(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "recover missing original", "implement feature.txt", "review-recovery-643-original")
	if err != nil {
		t.Fatal(err)
	}
	baseHandler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	gate := newRRArtifactGate()

	reviewReq := make(chan p.Review, 1)
	allowReview := make(chan struct{})
	var allowReviewOnce sync.Once
	allowReviewFn := func() { allowReviewOnce.Do(func() { close(allowReview) }) }
	defer allowReviewFn()
	interrupted := make(chan struct{})
	releaseInterrupt := make(chan struct{})
	var releaseInterruptOnce sync.Once
	releaseInterruptFn := func() { releaseInterruptOnce.Do(func() { close(releaseInterrupt) }) }
	defer releaseInterruptFn()
	var reviewOnce sync.Once
	var armed atomic.Bool
	var interruptedOnce atomic.Bool
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/review" {
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			var rv p.Review
			if err := json.Unmarshal(body, &rv); err == nil {
				reviewOnce.Do(func() { reviewReq <- rv })
			}
			select {
			case <-allowReview:
			case <-r.Context().Done():
				return
			}
			armed.Store(true)
			baseHandler.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/comments" && armed.Load() {
			if interruptedOnce.CompareAndSwap(false, true) {
				close(interrupted)
				select {
				case <-r.Context().Done():
				case <-releaseInterrupt:
				}
			}
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/event" {
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			var ev p.Event
			_ = json.Unmarshal(body, &ev)
			rec := &rrResponseRecorder{ResponseWriter: w}
			baseHandler.ServeHTTP(rec, r)
			if ev.Kind == "adopt" && ev.Agent == "team" && ev.Role == "system" && rec.status >= 200 && rec.status < 300 {
				gate.blockNext()
			}
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == "/api/v1/exec/artifact" && r.URL.Query().Get("kind") == p.OriginalKind {
			gate.serve(w, r, baseHandler)
			return
		}
		baseHandler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)
	t.Cleanup(httpd.Close)

	// ---- First Runner: originals before the Worker's adoption confirm by
	// real Server responses; the next required original is refused while the
	// formal approval persists, leaving it and everything queued behind it
	// pending in the durable spool. ----
	oldRuntime := t.TempDir()
	oldModels := rrModels(t, t.TempDir(), true)
	oldCap := &rrCapture{}
	oldCfg := node.Config{
		Name: "review-recovery-original-old", Server: httpd.URL, Runtime: oldRuntime,
		Capacity: 1, PollSeconds: 1, Models: oldModels,
	}
	oldDone, cancelOld := rrStartRunner(t, ctx, oldCfg, oldCap)

	var requested p.Review
	select {
	case requested = <-reviewReq:
	case err := <-oldDone:
		t.Fatalf("old runner ended before requesting formal review: %v", err)
	case <-time.After(90 * time.Second):
		t.Fatal("old runner never requested formal review")
	}
	if requested.Head == "" || requested.Decision != "approve" || requested.Round != 1 {
		t.Fatalf("unexpected formal review request: %+v", requested)
	}
	deadline := time.Now().Add(20 * time.Second)
	var progressTip string
	for {
		tip, cand, err := rrProgressCandidate(pr.Path, issue.ID)
		if err == nil && cand == requested.Head {
			progressTip = tip
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("saved progress never reached the reviewed candidate %s: tip=%q err=%v", requested.Head, tip, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	allowReviewFn()
	select {
	case <-interrupted:
	case err := <-oldDone:
		t.Fatalf("old runner ended before delivery interruption point: %v", err)
	case <-time.After(90 * time.Second):
		t.Fatal("old runner never reached the post-review interruption point")
	}

	// The required original after adoption is refused while approval exists.
	deadline = time.Now().Add(30 * time.Second)
	for gate.blockedDigest() == "" {
		if time.Now().After(deadline) {
			t.Fatal("the required original after adoption was never offered for archive")
		}
		time.Sleep(50 * time.Millisecond)
	}
	missingDigest := gate.blockedDigest()

	history := rrReviewHistory(t, httpd.URL, pr.Name, issue.ID)
	if len(history) != 1 {
		t.Fatalf("review history before interruption = %d rounds, want 1: %+v", len(history), history)
	}
	approval := history[0]
	if approval.Round != 1 || approval.Decision != "approve" || approval.Head != requested.Head || approval.Member != "review" {
		t.Fatalf("unexpected persisted approval: %+v", approval)
	}
	if err := approval.Validate(); err != nil {
		t.Fatalf("persisted approval is malformed: %v", err)
	}
	if approval.Basis == nil || approval.Basis.Pending == nil {
		t.Fatalf("approval did not fix its pending-evidence snapshot: %+v", approval.Basis)
	}
	if !rrHasOriginalDigest(approval.Basis.Pending, missingDigest) || !rrHasReviewItem(approval.Basis.Pending) || len(approval.Basis.Pending) < 2 {
		t.Fatalf("approval-time pending snapshot lacks the blocked original %s or the review evidence: %+v",
			shortDigestText(missingDigest), approval.Basis.Pending)
	}

	cancelOld()
	releaseInterruptFn()
	select {
	case err := <-oldDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("old runner cancellation: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("old runner did not stop after interruption")
	}
	httpd.Close()

	jobs, results := oldCap.snapshot()
	if len(jobs) != 1 || jobs[0].Claim == "" {
		t.Fatalf("old runner claims = %+v, want exactly one", jobs)
	}
	oldJob := jobs[0]

	stageA := gate.snapshot()
	confirmedDigests := map[string]bool{}
	confirmedEvents := map[string]bool{}
	for key, n := range stageA.Successes {
		if n == 0 {
			continue
		}
		event, digest, _ := strings.Cut(key, "\x00")
		if n != 1 {
			t.Fatalf("original event %s was confirmed %d times before interruption, want once", event, n)
		}
		confirmedEvents[event] = true
		confirmedDigests[digest] = true
		if got := rrArchivedOriginal(t, archive, digest); got == "" {
			t.Fatalf("confirmed original %s is absent from the Server archive", shortDigestText(digest))
		}
	}
	if len(confirmedEvents) == 0 {
		t.Fatal("no earlier original was confirmed by a real Server response before the blocked transcript; confirmed-vs-pending reuse is not exercised")
	}
	if got := rrArchivedOriginal(t, archive, missingDigest); got != "" {
		t.Fatalf("unconfirmed original %s must not sit in the Server archive: %s", shortDigestText(missingDigest), got)
	}
	stageAPending := rrPendingEntries(t, oldRuntime)
	if len(stageAPending) == 0 {
		t.Fatal("old machine spool lost the unconfirmed material")
	}
	pendingEvent := map[string]rrPendingEntry{}
	pendingDigest := map[string]bool{}
	for _, e := range stageAPending {
		if e.Kind != p.OriginalKind || e.Event == "" || e.Digest == "" {
			t.Fatalf("spool entry %s is not a bound original: %+v", e.Path, e)
		}
		if confirmedEvents[e.Event] {
			t.Fatalf("confirmed original event %s is still present in the old machine's spool", e.Event)
		}
		pendingEvent[e.Event] = e
		pendingDigest[e.Digest] = true
	}
	if !pendingDigest[missingDigest] {
		t.Fatalf("old machine spool lost the blocked original %s: %+v", shortDigestText(missingDigest), stageAPending)
	}
	for _, it := range approval.Basis.Pending {
		if it.Kind != p.OriginalKind {
			continue
		}
		found := false
		for _, e := range stageAPending {
			if p.ArchiveEventID(oldJob.Claim, e.Event) == it.Event && e.Digest == it.Digest {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("approval pending original %+v is not among the surviving unconfirmed spool entries", it)
		}
	}
	if _, err := rrGitOut(pr.Path, "show", "main:feature.txt"); err == nil {
		t.Fatal("interrupted old runner must not publish feature.txt to the target branch")
	}
	if tip, cand, err := rrProgressCandidate(pr.Path, issue.ID); err != nil || tip != progressTip || cand != approval.Head {
		t.Fatalf("saved progress lost or changed at interruption: tip=%q cand=%q err=%v", tip, cand, err)
	}
	if n := rrMarkerLines(t, oldRuntime, "reviewer-calls"); n != 1 {
		t.Fatalf("old runner Reviewer calls = %d, want 1", n)
	}
	if n := rrMarkerLines(t, oldRuntime, "check-runs"); n != 1 {
		t.Fatalf("old runner project check runs = %d, want 1", n)
	}

	// ---- Replacement machine: no copy of the transcript. The takeover must
	// fail explicitly with the full missing set and a RetryAt, keeping the
	// approval without re-reviewing, re-checking or publishing. ----
	rrExpireLease(t, archive, oldJob.Claim)
	newRuntime := t.TempDir()
	desk2, host2 := rrOpen(t, pr, archive)
	httpd2 := httptest.NewServer(desk2.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd2.Close()
	if got := rrReviewHistory(t, httpd2.URL, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("reopened Server lost the durable approval: %+v", got)
	}
	newCap := &rrCapture{}
	newCfg := node.Config{
		Name: "review-recovery-original-new", Server: httpd2.URL, Runtime: newRuntime,
		Capacity: 1, PollSeconds: 1, Models: rrModels(t, t.TempDir(), true),
	}
	serveStart := time.Now().UTC()
	serveErr := node.Serve(ctx, newCfg, "secret", "", true, newCap.run)
	serveEnd := time.Now().UTC()
	if serveErr == nil {
		t.Fatal("takeover without the required original reported success instead of a failed recovery")
	}

	jobs, results = newCap.snapshot()
	if len(jobs) != 1 || jobs[0].Claim == "" || jobs[0].Claim == oldJob.Claim {
		t.Fatalf("reclaiming claims = %+v, want one fresh claim (serve error: %v)", jobs, serveErr)
	}
	if len(results) != 1 {
		t.Fatalf("takeover Team results = %d, want 1 (serve error: %v)", len(results), serveErr)
	}
	missingJob := jobs[0]
	missingResult := results[0]
	if missingResult.Status != "failed" {
		t.Fatalf("takeover without the original must fail explicitly, got %+v", missingResult)
	}
	if missingJob.Recovery == nil || missingJob.Recovery.Head != approval.Head {
		t.Fatalf("takeover job did not carry the verified recovery for approval %s: %+v", shortDigestText(approval.Head), missingJob.Recovery)
	}
	if err := missingJob.Recovery.Valid(); err != nil {
		t.Fatalf("takeover recovery block is malformed: %v", err)
	}
	if !p.EqualEvidenceItems(missingJob.Recovery.Missing, approval.Basis.Pending) {
		t.Fatalf("takeover recovery Missing = %+v, want the full approval-time unconfirmed snapshot %+v",
			missingJob.Recovery.Missing, approval.Basis.Pending)
	}
	if !rrHasOriginalDigest(missingJob.Recovery.Missing, missingDigest) || !rrHasReviewItem(missingJob.Recovery.Missing) {
		t.Fatalf("takeover recovery Missing omits the blocked original or review evidence: %+v", missingJob.Recovery.Missing)
	}
	if missingResult.RetryAt.IsZero() || !missingResult.RetryAt.After(serveStart) || missingResult.RetryAt.After(serveEnd.Add(time.Minute)) {
		t.Fatalf("failed recovery RetryAt = %v, want a positive retry moment from this run (%v..%v)", missingResult.RetryAt, serveStart, serveEnd)
	}
	if !strings.Contains(strings.ToLower(missingResult.Summary), "missing") {
		t.Fatalf("failed recovery summary does not name missing evidence: %q", missingResult.Summary)
	}
	for _, it := range approval.Basis.Pending {
		if !rrSummaryNamesItem(missingResult.Summary, it) {
			t.Fatalf("failed recovery summary does not name missing item %+v: %q", it, missingResult.Summary)
		}
	}
	wait, _ := rrReadDecision(t, pr.Path, issue.ID)
	if wait.Wait == nil || wait.Wait.Kind != "model" || wait.Wait.Count < 1 || wait.Hold != "" {
		t.Fatalf("failed recovery did not arm the automatic model backoff: %+v", wait.Wait)
	}
	if !wait.Wait.Next.After(missingResult.RetryAt) || wait.Wait.Next.Sub(missingResult.RetryAt) > time.Minute {
		t.Fatalf("persisted wait Next=%v does not follow failed RetryAt=%v", wait.Wait.Next, missingResult.RetryAt)
	}
	reasonNamed := false
	for _, it := range approval.Basis.Pending {
		if rrSummaryNamesItem(wait.Wait.Reason, it) {
			reasonNamed = true
			break
		}
	}
	if !reasonNamed {
		t.Fatalf("persisted wait reason names none of the missing evidence: %q", wait.Wait.Reason)
	}
	if got := rrReviewHistory(t, httpd2.URL, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("takeover without the original must not re-review: history = %+v, want unchanged %+v", got, approval)
	}
	if n := rrMarkerLines(t, newRuntime, "reviewer-calls"); n != 0 {
		t.Fatalf("takeover without the original invoked the Reviewer %d times, want 0", n)
	}
	if n := rrMarkerLines(t, newRuntime, "check-runs"); n != 0 {
		t.Fatalf("takeover without the original ran the project check %d times, want 0", n)
	}
	if closed, err := host2.Get(ctx, issue.ID); err != nil || closed.Closed {
		t.Fatalf("takeover without the original must not deliver: closed=%+v err=%v", closed, err)
	}
	if _, err := rrGitOut(pr.Path, "show", "main:feature.txt"); err == nil {
		t.Fatal("takeover without the original must not publish feature.txt to the target branch")
	}
	if tip, cand, err := rrProgressCandidate(pr.Path, issue.ID); err != nil || cand != approval.Head {
		t.Fatalf("failed takeover must not change the saved progress: tip=%q cand=%q err=%v", tip, cand, err)
	}
	// Re-read the old machine's spool now: a failed takeover must leave every
	// bound entry exactly as it was, including the blocked original.
	takeoverPending := rrPendingEntries(t, oldRuntime)
	if !reflect.DeepEqual(takeoverPending, stageAPending) {
		t.Fatalf("failed takeover changed the old machine's spool:\n got %+v\nwant %+v", takeoverPending, stageAPending)
	}
	if got := rrArchivedOriginal(t, archive, missingDigest); got != "" {
		t.Fatalf("the replacement machine must not archive the missing original: %s", got)
	}

	// ---- Old machine: complete the archive from the durable spool. The real
	// persisted backoff still gates the claim during the first pass; only the
	// surviving pending events upload, and already-confirmed events stay put. ----
	// The Server-generated deadline was checked above. Move only the persisted
	// deadlines beyond the test budget so scheduler and archive latency cannot
	// make either drain pass due before the test explicitly expires the wait.
	testDeadline, _ := ctx.Deadline()
	heldUntil := testDeadline.Add(time.Minute)
	rrSetWaitDeadline(t, pr.Path, issue.ID, heldUntil)
	rrExpireLease(t, archive, missingJob.Claim)
	gate.unblock()
	var httpd3 *httptest.Server
	var desk3 *Server
	var host3 p.Host
	openResume := func() string {
		if httpd3 != nil {
			httpd3.Close()
		}
		desk3, host3 = rrOpen(t, pr, archive)
		served := desk3.Handler("secret", "admin", "test", http.NotFoundHandler())
		httpd3 = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.URL.Path == "/api/v1/exec/artifact" && r.URL.Query().Get("kind") == p.OriginalKind {
				gate.serve(w, r, served)
				return
			}
			served.ServeHTTP(w, r)
		}))
		return httpd3.URL
	}
	defer func() {
		if httpd3 != nil {
			httpd3.Close()
		}
	}()
	resumeCap := &rrCapture{}
	resumeCfg := node.Config{
		Name: "review-recovery-original-resume", Runtime: oldRuntime,
		Capacity: 1, PollSeconds: 1, Models: rrModels(t, t.TempDir(), true),
	}
	resumeCfg.Server = openResume()
	if err := node.Serve(ctx, resumeCfg, "secret", "", true, resumeCap.run); err != nil {
		t.Fatalf("archive-completion pass failed: %v", err)
	}
	// An original that reached the Server before its justifying reviewer launch
	// summary is refused in the first round; a further drain pass, while the
	// persisted backoff still gates claims, retries that now-justified item.
	resumeCfg.Server = openResume()
	if err := node.Serve(ctx, resumeCfg, "secret", "", true, resumeCap.run); err != nil {
		t.Fatalf("archive-retry pass failed: %v", err)
	}
	jobs, results = resumeCap.snapshot()
	if len(jobs) != 0 || len(results) != 0 {
		t.Fatalf("the persisted backoff did not gate the claim while archive completed: jobs=%+v results=%+v", jobs, results)
	}
	leftAfterDrain := rrPendingEntries(t, oldRuntime)
	for _, it := range approval.Basis.Pending {
		if !rrEvidenceItemConfirmed(t, archive, pr.Name, issue.ID, it) {
			t.Fatalf("archive-completion pass left approval evidence unconfirmed %+v; remaining spool=%+v", it, leftAfterDrain)
		}
		if it.Kind == p.OriginalKind {
			for _, e := range leftAfterDrain {
				if e.Digest == it.Digest {
					t.Fatalf("approval pending original %+v is still pending in the spool after archive completion", it)
				}
			}
		}
	}
	afterDrain := gate.snapshot()
	for key, n := range stageA.Successes {
		if n > 0 && afterDrain.Attempts[key] != stageA.Attempts[key] {
			t.Fatalf("confirmed original event %q was re-sent during archive completion (attempts %d -> %d)",
				key, stageA.Attempts[key], afterDrain.Attempts[key])
		}
	}
	for _, it := range approval.Basis.Pending {
		if it.Kind != p.OriginalKind {
			continue
		}
		matched := false
		for _, e := range stageAPending {
			if p.ArchiveEventID(oldJob.Claim, e.Event) == it.Event && e.Digest == it.Digest {
				matched = true
				key := rrUploadKey(e.Event, e.Digest)
				if afterDrain.Successes[key] != 1 {
					t.Fatalf("approval pending original event %s (digest %s) confirmed %d times during archive completion, want 1",
						e.Event, shortDigestText(e.Digest), afterDrain.Successes[key])
				}
			}
		}
		if !matched {
			t.Fatalf("approval pending original %+v no longer matches a surviving spool entry", it)
		}
	}
	if still, _ := rrReadDecision(t, pr.Path, issue.ID); still.Wait == nil || !still.Wait.Next.Equal(heldUntil) {
		t.Fatalf("the wait changed before it was due: %+v", still.Wait)
	}
	if got := rrReviewHistory(t, resumeCfg.Server, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("archive completion changed review history: %+v", got)
	}
	if closed, err := host3.Get(ctx, issue.ID); err != nil || closed.Closed {
		t.Fatalf("archive completion must not deliver before the backoff is due: closed=%+v err=%v", closed, err)
	}

	// The persisted wait reaches its due moment: the next claim re-verifies
	// the recovered archive and delivers the recorded approval unchanged.
	expired := rrSetWaitDeadline(t, pr.Path, issue.ID, time.Now().Add(-time.Minute))
	if expired.Kind != "model" {
		t.Fatalf("persisted wait kind = %q, want model", expired.Kind)
	}
	resumeCfg.Server = openResume()
	if err := node.Serve(ctx, resumeCfg, "secret", "", true, resumeCap.run); err != nil {
		t.Fatalf("resuming delivery failed: %v", err)
	}
	jobs, results = resumeCap.snapshot()
	if len(jobs) != 1 || jobs[0].Claim == "" || jobs[0].Claim == oldJob.Claim || jobs[0].Claim == missingJob.Claim {
		t.Fatalf("resuming claims = %+v, want one fresh claim", jobs)
	}
	if len(results) != 1 {
		t.Fatalf("resuming Team results = %d, want 1", len(results))
	}
	resumeJob := jobs[0]
	result := results[0]
	if result.Status != "ready" || result.Head != approval.Head {
		t.Fatalf("resumed delivery did not deliver the recorded candidate: %+v", result)
	}
	if resumeJob.Recovery == nil || resumeJob.Recovery.Head != approval.Head || len(resumeJob.Recovery.Missing) != 0 {
		t.Fatalf("resuming job must carry the recovery with nothing missing: %+v", resumeJob.Recovery)
	}
	if !reflect.DeepEqual(result.Review, approval) {
		t.Fatalf("resumed result did not reuse the original approval round: got %+v want %+v", result.Review, approval)
	}
	if n := rrMarkerLines(t, oldRuntime, "reviewer-calls"); n != 1 {
		t.Fatalf("Reviewer invoked %d times across interruption and resume, want 1 (no duplicate review)", n)
	}
	if n := rrMarkerLines(t, oldRuntime, "check-runs"); n != 1 {
		t.Fatalf("project check ran %d times across interruption and resume, want 1 (reuse verified checks)", n)
	}
	if got := rrReviewHistory(t, resumeCfg.Server, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("review history after resumed delivery = %+v, want unchanged original approval %+v", got, approval)
	}
	finalGate := gate.snapshot()
	for key, n := range stageA.Successes {
		if n > 0 && finalGate.Attempts[key] != stageA.Attempts[key] {
			t.Fatalf("confirmed original event %q was re-sent during recovery (attempts %d -> %d)",
				key, stageA.Attempts[key], finalGate.Attempts[key])
		}
	}
	for key, n := range finalGate.Successes {
		if n != 1 {
			t.Fatalf("original upload %q was confirmed %d times, want exactly one confirmed archive", key, n)
		}
	}
	blockedKey := ""
	for key := range finalGate.Successes {
		_, digest, _ := strings.Cut(key, "\x00")
		if digest == missingDigest {
			blockedKey = key
		}
	}
	if blockedKey == "" || finalGate.Successes[blockedKey] != 1 {
		t.Fatalf("blocked original %s was not confirmed exactly once after recovery: %+v", shortDigestText(missingDigest), finalGate.Successes)
	}
	// The approval's fixed mandatory evidence and its review launch Files are
	// confirmed; any supplementary evidence outside that ledger stays visibly
	// pending rather than being claimed archived, and never re-sends a
	// confirmed event.
	for _, it := range approval.Basis.Pending {
		if !rrEvidenceItemConfirmed(t, archive, pr.Name, issue.ID, it) {
			t.Fatalf("resumed delivery left approval evidence unconfirmed: %+v", it)
		}
	}
	finalPending := rrPendingEntries(t, oldRuntime)
	for _, e := range finalPending {
		if confirmedEvents[e.Event] {
			t.Fatalf("resumed delivery re-spooled already-confirmed original event %s", e.Event)
		}
		if finalGate.Successes[rrUploadKey(e.Event, e.Digest)] > 0 {
			t.Fatalf("resumed delivery left an already-confirmed original pending in the spool: %+v", e)
		}
	}
	for _, it := range approval.Basis.Pending {
		if it.Kind != p.OriginalKind {
			continue
		}
		for _, e := range finalPending {
			if e.Digest == it.Digest {
				t.Fatalf("resumed delivery left approval pending original %+v in the spool", it)
			}
		}
	}

	// The Server accepted the recovered delivery on the original approval:
	// the candidate is merged and the issue closed on the real project host.
	closed, err := host3.Get(ctx, issue.ID)
	if err != nil || !closed.Closed {
		t.Fatalf("issue not closed after Server accepted the recovered delivery: %+v err=%v", closed, err)
	}
	if got, err := rrGitOut(pr.Path, "show", "main:feature.txt"); err != nil || strings.TrimSpace(got) != "complete" {
		t.Fatalf("target branch does not hold the recovered candidate: %q err=%v", got, err)
	}
	items, err := desk3.Items(ctx, pr.Name)
	if err != nil || len(items) != 1 || !items[0].PR.Merged || items[0].PR.Head != approval.Head {
		t.Fatalf("project items after delivery = %+v err=%v", items, err)
	}
}

func TestE2EReviewRecoveryReusesFormalApproval(t *testing.T) {
	useTeamSandboxStandin(t)
	for _, tc := range []struct {
		name  string
		cross bool
	}{
		{name: "same-machine"},
		{name: "cross-machine", cross: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runReviewRecovery(t, tc.cross)
		})
	}
}

func runReviewRecovery(t *testing.T, cross bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	pr := rrRepo(t)
	archive := t.TempDir()
	desk, _ := rrOpen(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "recover reviewed delivery", "implement feature.txt", "review-recovery-643")
	if err != nil {
		t.Fatal(err)
	}
	baseHandler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())

	// ---- First Runner: reach formal approval + saved progress, then
	// interrupt the delivery before publish/ready receipt. ----
	reviewReq := make(chan p.Review, 1)
	allowReview := make(chan struct{})
	var allowReviewOnce sync.Once
	allowReviewFn := func() { allowReviewOnce.Do(func() { close(allowReview) }) }
	defer allowReviewFn()

	interrupted := make(chan struct{})
	releaseInterrupt := make(chan struct{})
	var releaseInterruptOnce sync.Once
	releaseInterruptFn := func() { releaseInterruptOnce.Do(func() { close(releaseInterrupt) }) }
	defer releaseInterruptFn()

	var reviewOnce sync.Once
	var armed atomic.Bool
	var interruptedOnce atomic.Bool
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/review" {
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(body))
			var rv p.Review
			if err := json.Unmarshal(body, &rv); err == nil {
				reviewOnce.Do(func() { reviewReq <- rv })
			}
			select {
			case <-allowReview:
			case <-r.Context().Done():
				return
			}
			armed.Store(true)
			baseHandler.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/comments" && armed.Load() {
			if interruptedOnce.CompareAndSwap(false, true) {
				close(interrupted)
				select {
				case <-r.Context().Done():
				case <-releaseInterrupt:
				}
			}
			return
		}
		baseHandler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)
	t.Cleanup(httpd.Close)

	oldRuntime := t.TempDir()
	oldModels := rrModels(t, t.TempDir(), false)
	oldCap := &rrCapture{}
	oldCfg := node.Config{
		Name: "review-recovery-old", Server: httpd.URL, Runtime: oldRuntime,
		Capacity: 1, PollSeconds: 1, Models: oldModels,
	}
	oldDone, cancelOld := rrStartRunner(t, ctx, oldCfg, oldCap)

	var requested p.Review
	select {
	case requested = <-reviewReq:
	case err := <-oldDone:
		t.Fatalf("old runner ended before requesting formal review: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("old runner never requested formal review")
	}
	if requested.Head == "" || requested.Decision != "approve" || requested.Round != 1 {
		t.Fatalf("unexpected formal review request: %+v", requested)
	}

	// The reviewed candidate must already be saved as development progress
	// before the formal approval is persisted.
	deadline := time.Now().Add(20 * time.Second)
	var progressTip, progressCandidate string
	for {
		tip, cand, err := rrProgressCandidate(pr.Path, issue.ID)
		if err == nil && cand == requested.Head {
			progressTip, progressCandidate = tip, cand
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("saved progress never reached the reviewed candidate %s: tip=%q candidate=%q err=%v",
				requested.Head, tip, cand, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if progressCandidate != requested.Head {
		t.Fatalf("progress candidate = %s, want %s", progressCandidate, requested.Head)
	}

	allowReviewFn()
	select {
	case <-interrupted:
	case err := <-oldDone:
		t.Fatalf("old runner ended before delivery interruption point: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("old runner never reached the post-review interruption point")
	}

	// The formal approval is durable and no ready receipt exists yet.
	history := rrReviewHistory(t, httpd.URL, pr.Name, issue.ID)
	if len(history) != 1 {
		t.Fatalf("review history before interruption = %d rounds, want 1: %+v", len(history), history)
	}
	approval := history[0]
	if approval.Round != 1 || approval.Decision != "approve" || approval.Head != requested.Head ||
		approval.Base != requested.Base || approval.Digest != requested.Digest || approval.Member != "review" ||
		approval.Message != "verified feature.txt" {
		t.Fatalf("unexpected persisted approval: %+v", approval)
	}

	cancelOld()
	releaseInterruptFn()
	select {
	case err := <-oldDone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("old runner cancellation: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("old runner did not stop after interruption")
	}
	httpd.Close()

	jobs, _ := oldCap.snapshot()
	if len(jobs) != 1 || jobs[0].Claim == "" {
		t.Fatalf("old runner claims = %+v, want exactly one", jobs)
	}
	oldJob := jobs[0]
	if _, err := rrGitOut(pr.Path, "show", "main:feature.txt"); err == nil {
		t.Fatal("interrupted old runner must not publish feature.txt to the target branch")
	}
	if out, err := rrGitOut(pr.Path, "rev-parse", "--verify", "refs/heads/"+oldJob.Branch); err == nil && strings.TrimSpace(out) == approval.Head {
		t.Fatal("reviewed candidate must exist only in saved progress, not the formal task branch")
	}
	if tip, cand, err := rrProgressCandidate(pr.Path, issue.ID); err != nil || tip != progressTip || cand != approval.Head {
		t.Fatalf("saved progress lost or changed at interruption: tip=%q cand=%q err=%v", tip, cand, err)
	}
	if n := rrMarkerLines(t, oldRuntime, "reviewer-calls"); n != 1 {
		t.Fatalf("old runner Reviewer calls = %d, want 1", n)
	}
	if n := rrMarkerLines(t, oldRuntime, "check-runs"); n != 1 {
		t.Fatalf("old runner project check runs = %d, want 1", n)
	}
	oldReviewerCalls := rrMarkerLines(t, oldRuntime, "reviewer-calls")
	oldCheckRuns := rrMarkerLines(t, oldRuntime, "check-runs")

	// ---- Reclaim: expire the dead lease and remove old local state for the
	// cross-machine path. ----
	rrExpireLease(t, archive, oldJob.Claim)
	newRuntime := oldRuntime
	if cross {
		newRuntime = t.TempDir()
		if err := os.RemoveAll(oldRuntime); err != nil {
			t.Fatal(err)
		}
	}
	desk2, host2 := rrOpen(t, pr, archive)
	httpd2 := httptest.NewServer(desk2.Handler("secret", "admin", "test", http.NotFoundHandler()))
	defer httpd2.Close()
	if got := rrReviewHistory(t, httpd2.URL, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("reopened Server lost the durable approval: %+v", got)
	}

	newCap := &rrCapture{}
	newCfg := node.Config{
		Name: "review-recovery-new", Server: httpd2.URL, Runtime: newRuntime,
		Capacity: 1, PollSeconds: 1, Models: rrModels(t, t.TempDir(), false),
	}
	if err := node.Serve(ctx, newCfg, "secret", "", true, newCap.run); err != nil {
		t.Fatalf("reclaiming runner failed: %v", err)
	}

	jobs, results := newCap.snapshot()
	if len(jobs) != 1 || jobs[0].Claim == "" || jobs[0].Claim == oldJob.Claim {
		t.Fatalf("reclaiming claims = %+v, want one fresh claim", jobs)
	}
	job := jobs[0]
	if job.Progress == nil || job.Progress.Candidate != approval.Head {
		t.Fatalf("reclaimed job did not carry the reviewed progress candidate %s: %+v", approval.Head, job.Progress)
	}
	if len(results) != 1 {
		t.Fatalf("reclaiming Team results = %d, want 1", len(results))
	}
	result := results[0]
	if result.Status != "ready" || result.Head != approval.Head || result.Review.Round != 1 ||
		result.Review.Head != approval.Head || result.Review.Decision != "approve" {
		t.Fatalf("reclaimed result did not reuse the original approval round: %+v", result)
	}

	var totalReviewerCalls, totalCheckRuns int
	if cross {
		totalReviewerCalls = oldReviewerCalls + rrMarkerLines(t, newRuntime, "reviewer-calls")
		totalCheckRuns = oldCheckRuns + rrMarkerLines(t, newRuntime, "check-runs")
	} else {
		totalReviewerCalls = rrMarkerLines(t, newRuntime, "reviewer-calls")
		totalCheckRuns = rrMarkerLines(t, newRuntime, "check-runs")
	}
	if totalReviewerCalls != 1 {
		t.Fatalf("Reviewer invoked %d times across interruption and reclaim, want 1 (no duplicate review)", totalReviewerCalls)
	}
	if totalCheckRuns != 1 {
		t.Fatalf("project check ran %d times across interruption and reclaim, want 1 (reuse verified checks)", totalCheckRuns)
	}
	if got := rrReviewHistory(t, httpd2.URL, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("review history after reclaim delivery = %+v, want unchanged original approval %+v", got, approval)
	}

	// Server accepted the original approval: the candidate is merged and the
	// issue closed on the real project host.
	closed, err := host2.Get(ctx, issue.ID)
	if err != nil || !closed.Closed {
		t.Fatalf("issue not closed after Server accepted the recovered delivery: %+v err=%v", closed, err)
	}
	if got, err := rrGitOut(pr.Path, "show", "main:feature.txt"); err != nil || strings.TrimSpace(got) != "complete" {
		t.Fatalf("target branch does not hold the recovered candidate: %q err=%v", got, err)
	}
	items, err := desk2.Items(ctx, pr.Name)
	if err != nil || len(items) != 1 || !items[0].PR.Merged || items[0].PR.Head != approval.Head {
		t.Fatalf("project items after delivery = %+v err=%v", items, err)
	}
}

func rrStartRunner(t *testing.T, ctx context.Context, cfg node.Config, capture *rrCapture) (<-chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		result <- node.Serve(ctx, cfg, "secret", "", true, capture.run)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	return result, cancel
}

// rrCapture records each claimed Job and the Team result through the public
// node.RunTeam boundary.
type rrCapture struct {
	mu      sync.Mutex
	jobs    []p.Job
	results []p.Result
}

func (c *rrCapture) run(ctx context.Context, j p.Job, m p.Models, dir string, sink p.Sink, opts ...team.RunOption) (p.Result, error) {
	c.mu.Lock()
	c.jobs = append(c.jobs, j)
	c.mu.Unlock()
	res, err := team.Run(ctx, j, m, dir, sink, opts...)
	c.mu.Lock()
	c.results = append(c.results, res)
	c.mu.Unlock()
	return res, err
}

func (c *rrCapture) snapshot() ([]p.Job, []p.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]p.Job(nil), c.jobs...), append([]p.Result(nil), c.results...)
}

func rrRepo(t *testing.T) p.Project {
	t.Helper()
	dir := t.TempDir()
	rrGit(t, dir, "init", "-b", "main")
	rrGit(t, dir, "config", "user.name", "ClickVibe Fixture")
	rrGit(t, dir, "config", "user.email", "fixture@example.org")
	rrGit(t, dir, "config", "commit.gpgsign", "false")
	rrGit(t, dir, "commit", "--allow-empty", "-m", "base")
	return p.Project{
		Name: "example", Path: dir, Base: "main", Kind: "local",
		// The persistent check counter lives in CV_ARTIFACT_DIR: the checks
		// TMPDIR is per-batch and removed with it, so a counter there would
		// lose every completed run. The append must gate the phase so a
		// failed counter write fails the check visibly.
		Checks: [][]string{{"sh", "-c", `echo ran >> "$CV_ARTIFACT_DIR/check-runs" && test -f feature.txt`}},
	}
}

func rrOpen(t *testing.T, pr p.Project, archive string) (*Server, p.Host) {
	t.Helper()
	h, err := host.Open(pr, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h
}

func rrFake(t *testing.T, dir, name, script string) []string {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte("#!/bin/sh\nset -eu\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{file}
}

func rrModels(t *testing.T, bin string, bigReviewer bool) p.Models {
	t.Helper()
	lead := rrFake(t, bin, "lead", `
in=$(mktemp "$TMPDIR/lead-in-XXXXXXXX")
cat > "$in"
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 23; }
if [ -f "$TMPDIR/assigned" ] || [ -f feature.txt ]; then
  echo review >> "$TMPDIR/lead-calls"
  call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"review the feature"}}}'
else
  echo assign >> "$TMPDIR/lead-calls"
  touch "$TMPDIR/assigned"
  call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"make the feature"}],"spec":"one feature"}}}'
fi
`)
	worker := rrFake(t, bin, "worker", `
cat >/dev/null
echo call >> "$TMPDIR/worker-calls"
echo complete > feature.txt
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"implemented feature.txt"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	transcript := ""
	if bigReviewer {
		transcript = `head -c 13000000 /dev/zero | tr '\0' x`
	}
	reviewer := rrFake(t, bin, "reviewer", `
cat >/dev/null
`+transcript+`
echo call >> "$TMPDIR/reviewer-calls"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified feature.txt","evidence":"feature.txt content is complete"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	return p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
}

// rrPendingEntry describes one unconfirmed spool entry: the event identity,
// material family and content digest its durable event record carries.
type rrPendingEntry struct {
	Path   string
	Event  string
	Kind   string
	Digest string
}

// rrPendingEntries lists the unconfirmed material entries that survive in a
// runtime's spool directories.
func rrPendingEntries(t *testing.T, root string) []rrPendingEntry {
	t.Helper()
	var out []rrPendingEntry
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !d.IsDir() || !strings.HasPrefix(d.Name(), "pending-") || !strings.HasSuffix(d.Name(), ".artifact") {
			return nil
		}
		b, err := os.ReadFile(filepath.Join(path, "event.json"))
		if err != nil {
			return err
		}
		var ev p.Event
		if err := json.Unmarshal(b, &ev); err != nil {
			return err
		}
		out = append(out, rrPendingEntry{Path: path, Event: ev.ID, Kind: ev.Kind, Digest: ev.To})
		return filepath.SkipDir
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("list pending entries under %s: %v", root, err)
	}
	return out
}

// rrArchivedOriginal reports where the Server archive holds a copy of an
// original with the given digest, or "" when it holds none.
func rrArchivedOriginal(t *testing.T, archive, digest string) string {
	t.Helper()
	found := ""
	err := filepath.WalkDir(archive, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if found == "" && d.Name() == digest {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("search archive %s for original %s: %v", archive, digest, err)
	}
	return found
}

func shortDigestText(d string) string {
	if len(d) > 10 {
		return d[:10] + "…"
	}
	return d
}

func rrGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := rrGitOut(dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(out)
}

func rrGitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func rrProgressCandidate(repo, issueID string) (tip, candidate string, err error) {
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		return "", "", err
	}
	out, err := rrGitOut(repo, "rev-parse", "--verify", ref)
	if err != nil {
		return "", "", err
	}
	tip = strings.TrimSpace(out)
	msg, err := rrGitOut(repo, "log", "-1", "--format=%B", tip)
	if err != nil {
		return tip, "", err
	}
	meta, ok := p.ParseProgressCommitMessage(strings.TrimSpace(msg))
	if !ok {
		return tip, "", fmt.Errorf("progress commit %s has no parseable metadata", tip)
	}
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		return tip, "", err
	}
	return tip, meta.Candidate, nil
}

func rrMarkerLines(t *testing.T, root, name string) int {
	t.Helper()
	total := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() || d.Name() != name {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(line) != "" {
				total++
			}
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("count %s under %s: %v", name, root, err)
	}
	return total
}

func rrReviewHistory(t *testing.T, baseURL, project, issue string) []p.Review {
	t.Helper()
	u := baseURL + "/api/logs/review?project=" + url.QueryEscape(project) + "&issue=" + url.QueryEscape(issue)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("review history read: HTTP %d %s", resp.StatusCode, b)
	}
	var out []p.Review
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func rrExpireLease(t *testing.T, archive, claim string) {
	t.Helper()
	path := filepath.Join(archive, "leases", claim+".json")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return // a released claim needs no expiry
	} else if err != nil {
		t.Fatalf("stat lease: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read lease: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	until, _ := json.Marshal(time.Now().Add(-time.Hour).UTC())
	raw["Until"] = until
	b, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
}
