package node_test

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
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// TestE2EReviewRecoveryMissingOriginalBlocksDelivery covers #820's
// missing-original path: the network blocks one required original (the
// reviewer transcript) so its archive stays unconfirmed while the formal
// approval persists. A replacement machine that holds no copy of the
// original must fail explicitly — the approval stays valid, no re-review,
// no delivery over missing evidence — and the old machine completes the
// archive from its durable spool and resumes the delivery on the original
// round: the confirmed material is never re-sent, the original review round
// and its check survive, and the Server accepts the recovered delivery.
// The recovery reuse itself (the Recovery block and its team-side honouring)
// is pending joint verification with the reclaim/contract workers; on the
// current baseline the reclaiming run takes the ordinary flow and the test
// documents the divergence at the first unmet contract.
func TestE2EReviewRecoveryMissingOriginalBlocksDelivery(t *testing.T) {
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

	// PUT accounting for streamed originals plus the one blocked digest.
	var putMu sync.Mutex
	putAttempts, putOK := map[string]int{}, map[string]int{}
	var blocked atomic.Value // string: the digest whose archive stays unconfirmed
	var blocking atomic.Bool
	blocking.Store(true)
	countOriginalPUT := func(digest string, ok bool) {
		putMu.Lock()
		defer putMu.Unlock()
		putAttempts[digest]++
		if ok {
			putOK[digest]++
		}
	}
	artifactGate := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut || r.URL.Query().Get("kind") != p.OriginalKind {
			return true
		}
		digest := r.URL.Query().Get("digest")
		if !blocking.Load() {
			countOriginalPUT(digest, true)
			return true
		}
		first, _ := blocked.Load().(string)
		if first == "" {
			blocked.Store(digest)
			first = digest
		}
		if first != digest {
			countOriginalPUT(digest, true)
			return true
		}
		countOriginalPUT(digest, false)
		http.Error(w, "original archive unavailable", http.StatusServiceUnavailable)
		return false
	}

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
		if r.URL.Path == "/api/v1/exec/artifact" && !artifactGate(w, r) {
			return
		}
		baseHandler.ServeHTTP(w, r)
	})
	httpd := httptest.NewServer(proxy)

	// ---- First Runner: the reviewer transcript original is produced and its
	// upload is blocked; the approval persists, the original does not. ----
	oldRuntime := t.TempDir()
	oldModels := rrModels(t, t.TempDir(), true)
	oldCap := &rrCapture{}
	oldCtx, cancelOld := context.WithCancel(ctx)
	defer cancelOld()
	oldCfg := node.Config{
		Name: "review-recovery-original-old", Server: httpd.URL, Runtime: oldRuntime,
		Capacity: 1, PollSeconds: 1, Models: oldModels,
	}
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- node.Serve(oldCtx, oldCfg, "secret", "", true, oldCap.run)
	}()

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

	// The original upload attempt happens when the reviewer launch closes;
	// wait for it so the unconfirmed gap is real before the takeover.
	deadline = time.Now().Add(30 * time.Second)
	for {
		if d, _ := blocked.Load().(string); d != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the reviewer transcript original was never offered for archive")
		}
		time.Sleep(50 * time.Millisecond)
	}
	missingDigest, _ := blocked.Load().(string)

	history := rrReviewHistory(t, httpd.URL, pr.Name, issue.ID)
	if len(history) != 1 {
		t.Fatalf("review history before interruption = %d rounds, want 1: %+v", len(history), history)
	}
	approval := history[0]
	if approval.Round != 1 || approval.Decision != "approve" || approval.Head != requested.Head || approval.Member != "review" {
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
	// The approval persisted, the required original did not: the Server's
	// archive holds no copy, while the old machine's durable spool still
	// holds the unconfirmed material under its original event IDs. A stalled
	// original upload holds the spool queue, so the material produced after
	// it stays unconfirmed beside it — the honest picture a takeover reads.
	if named := rrArchivedOriginal(t, archive, missingDigest); named != "" {
		t.Fatalf("unconfirmed original %s must not sit in the Server archive: %s", shortDigestText(missingDigest), named)
	}
	pend := rrPendingEntries(t, oldRuntime)
	if len(pend) == 0 {
		t.Fatal("old machine spool lost the unconfirmed material")
	}
	unconfirmed := map[string]bool{}
	for _, e := range pend {
		if e.Kind != p.OriginalKind {
			t.Fatalf("spool entry %s is not an original: %+v", e.Path, e)
		}
		unconfirmed[e.Digest] = true
	}
	if !unconfirmed[missingDigest] {
		t.Fatalf("old machine spool lost the blocked original %s: %+v", shortDigestText(missingDigest), pend)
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

	missingJob := oldJob
	{
		// ---- Replacement machine: no copy of the original. The recovery must
		// name the gap and fail explicitly instead of re-reviewing or delivering. ----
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
		if err := node.Serve(ctx, newCfg, "secret", "", true, newCap.run); err != nil {
			t.Fatalf("reclaiming runner failed: %v", err)
		}

		jobs, results := newCap.snapshot()
		if len(jobs) != 1 || jobs[0].Claim == "" || jobs[0].Claim == oldJob.Claim {
			t.Fatalf("reclaiming claims = %+v, want one fresh claim", jobs)
		}
		missingJob = jobs[0]
		missingResult := p.Result{Status: ""}
		if len(results) == 1 {
			missingResult = results[0]
		}
		// The takeover keeps the approval alive and names the gap. On the current
		// baseline the Server cannot offer a recovery (the recorded approval
		// carries no review basis) and the team re-reviews and delivers — the
		// checks below are the contract the reclaim/contract integration must
		// meet, and this test pins them.
		if missingJob.Recovery == nil || missingJob.Recovery.Head != approval.Head {
			t.Fatalf("pending joint verification: reclaimed job carries no recovery for the recorded approval %s: %+v", shortDigestText(approval.Head), missingJob.Recovery)
		}
		if len(missingJob.Recovery.Missing) != 1 || missingJob.Recovery.Missing[0].Kind != p.OriginalKind || missingJob.Recovery.Missing[0].Digest != missingDigest {
			t.Fatalf("recovery must name exactly the unconfirmed original %s: %+v", shortDigestText(missingDigest), missingJob.Recovery.Missing)
		}
		if missingResult.Status != "failed" {
			t.Fatalf("pending joint verification: reclaiming without the original must fail explicitly, got %+v", missingResult)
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
		if pend := rrPendingEntries(t, oldRuntime); len(pend) == 0 || !unconfirmed[missingDigest] {
			t.Fatalf("failed takeover must not touch the old machine's spool: %+v", pend)
		}
	}
	// ---- Old machine: complete the archive from its durable spool and
	// resume the delivery on the original round. ----
	rrExpireLease(t, archive, missingJob.Claim)
	desk3, host3 := rrOpen(t, pr, archive)
	var httpd3 *httptest.Server
	serveResume := func() *httptest.Server {
		if httpd3 != nil {
			httpd3.Close()
		}
		desk3, host3 = rrOpen(t, pr, archive)
		httpd3 = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/exec/artifact" && !artifactGate(w, r) {
				return
			}
			desk3.Handler("secret", "admin", "test", http.NotFoundHandler()).ServeHTTP(w, r)
		}))
		return httpd3
	}
	httpd3 = serveResume()
	defer func() { httpd3.Close() }()
	blocking.Store(false)
	resumeCap := &rrCapture{}
	resumeCtx, cancelResume := context.WithTimeout(ctx, 120*time.Second)
	defer cancelResume()
	resumeCfg := node.Config{
		Name: "review-recovery-original-resume", Server: httpd3.URL, Runtime: oldRuntime,
		Capacity: 1, PollSeconds: 1, Models: rrModels(t, t.TempDir(), true),
	}
	// The first pass completes the archive: the startup drain re-sends the
	// surviving spool entries under their original event IDs, which briefly
	// re-activates the old lease on the live Server. The reclaim pass then
	// runs against a fresh Server read, where the expired lease is reclaimable.
	if err := node.Serve(resumeCtx, resumeCfg, "secret", "", true, resumeCap.run); err != nil {
		t.Fatalf("resuming runner failed: %v", err)
	}
	jobs, results := resumeCap.snapshot()
	if len(jobs) == 0 {
		rrExpireLease(t, archive, oldJob.Claim)
		rrExpireLease(t, archive, missingJob.Claim)
		resumeCfg.Server = serveResume().URL
		for pass := 0; len(jobs) == 0 && pass < 3 && resumeCtx.Err() == nil; pass++ {
			if err := node.Serve(resumeCtx, resumeCfg, "secret", "", true, resumeCap.run); err != nil {
				t.Fatalf("resuming runner failed: %v", err)
			}
			jobs, results = resumeCap.snapshot()
		}
	}
	if len(jobs) != 1 || jobs[0].Claim == "" || jobs[0].Claim == oldJob.Claim || jobs[0].Claim == missingJob.Claim {
		t.Fatalf("resuming claims = %+v, want one fresh claim", jobs)
	}
	resumeJob := jobs[0]
	if len(results) != 1 {
		t.Fatalf("resuming Team results = %d, want 1", len(results))
	}
	result := results[0]
	if result.Status != "ready" || result.Head != approval.Head {
		t.Fatalf("resumed delivery did not deliver the recorded candidate: %+v", result)
	}
	// The original round and its check survive: no re-review, no repeated
	// check, no new review round, no second archive of the original.
	if result.Review.Round != 1 || result.Review.Head != approval.Head || result.Review.Decision != "approve" {
		t.Fatalf("resumed result did not reuse the original approval round: %+v", result.Review)
	}
	if resumeJob.Recovery == nil || resumeJob.Recovery.Head != approval.Head || len(resumeJob.Recovery.Missing) != 0 {
		t.Fatalf("pending joint verification: resuming job must carry the recovery with nothing missing: %+v", resumeJob.Recovery)
	}
	if n := rrMarkerLines(t, oldRuntime, "reviewer-calls"); n != 1 {
		t.Fatalf("Reviewer invoked %d times across interruption and resume, want 1 (no duplicate review)", n)
	}
	if n := rrMarkerLines(t, oldRuntime, "check-runs"); n != 1 {
		t.Fatalf("project check ran %d times across interruption and resume, want 1 (reuse verified checks)", n)
	}
	if got := rrReviewHistory(t, httpd3.URL, pr.Name, issue.ID); len(got) != 1 || !reflect.DeepEqual(got[0], approval) {
		t.Fatalf("review history after resumed delivery = %+v, want unchanged original approval %+v", got, approval)
	}
	putMu.Lock()
	var unconfirmedOK, missingOK, missingAttempts int
	for d := range unconfirmed {
		if putOK[d] == 0 {
			t.Logf("original %s still unconfirmed after resume", shortDigestText(d))
		} else {
			unconfirmedOK++
		}
	}
	missingOK, missingAttempts = putOK[missingDigest], putAttempts[missingDigest]
	putMu.Unlock()
	if unconfirmedOK != len(unconfirmed) {
		t.Fatalf("resumed delivery confirmed %d of %d unconfirmed originals", unconfirmedOK, len(unconfirmed))
	}
	if missingOK < 1 || missingAttempts < 1 {
		t.Fatalf("original %s archive attempts=%d successes=%d, want at least one confirmed archive (retries re-verify, never duplicate)", shortDigestText(missingDigest), missingAttempts, missingOK)
	}
	if pend := rrPendingEntries(t, oldRuntime); len(pend) != 0 {
		t.Fatalf("resumed delivery left unconfirmed material in the old machine's spool: %+v", pend)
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

	oldRuntime := t.TempDir()
	oldModels := rrModels(t, t.TempDir(), false)
	oldCap := &rrCapture{}
	oldCtx, cancelOld := context.WithCancel(ctx)
	defer cancelOld()
	oldCfg := node.Config{
		Name: "review-recovery-old", Server: httpd.URL, Runtime: oldRuntime,
		Capacity: 1, PollSeconds: 1, Models: oldModels,
	}
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- node.Serve(oldCtx, oldCfg, "secret", "", true, oldCap.run)
	}()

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
		Checks: [][]string{{"sh", "-c", `echo ran >> "$TMPDIR/check-runs"; test -f feature.txt`}},
	}
}

func rrOpen(t *testing.T, pr p.Project, archive string) (*server.Server, p.Host) {
	t.Helper()
	h, err := host.Open(pr, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: h}, true)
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
	if bigReviewer {
		t.Setenv("CV_BIG_TRANSCRIPT", "1")
	}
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
	reviewer := rrFake(t, bin, "reviewer", `
cat >/dev/null
if [ "${CV_BIG_TRANSCRIPT:-}" = 1 ]; then head -c 13000000 /dev/zero | tr '\0' x; fi
echo call >> "$TMPDIR/reviewer-calls"
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"verified feature.txt","evidence":"feature.txt content is complete"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
`)
	return p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 2, TimeoutSeconds: 30}
}

// rrPendingEntry describes one unconfirmed spool entry: the material family
// and content digest its durable event record carries.
type rrPendingEntry struct {
	Path   string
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
		out = append(out, rrPendingEntry{Path: path, Kind: ev.Kind, Digest: ev.To})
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
