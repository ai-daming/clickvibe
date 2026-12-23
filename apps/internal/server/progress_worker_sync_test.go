package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// saveIncrementalProgress stages one v2 Worker snapshot from clone and uploads
// it over the existing Git bundle endpoint. It mirrors the Runner's pack/CAS
// shape without involving the Team package.
func saveIncrementalProgress(t *testing.T, h http.Handler, j p.Job, clone string, meta p.ProgressCommitMeta, expect string) (string, *httptest.ResponseRecorder) {
	t.Helper()
	version := parallelProgressCommit(t, clone, meta, meta.Parents())
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/bundle", version, meta.Base)
	upload := progressUploadFor(t, j, meta, version, expect)
	upload.Progress.Start = meta.Start
	w := httptest.NewRecorder()
	h.ServeHTTP(w, progressRequest(t, j.Claim, upload, bundle))
	return version, w
}

func logProgressWorkerEvent(t *testing.T, s *Server, j p.Job, e p.Event) {
	t.Helper()
	e.Session = p.RunSession(j.Claim)
	if err := s.Log(t.Context(), j.Claim, e); err != nil {
		t.Fatal(err)
	}
}

// An ordinary v2 claim with no prior progress can save an incremental Worker
// snapshot on the first commit. Withdrawing the last pending Worker through a
// confirmed stop event clears that item with an empty Worker list, a later
// claim no longer recovers it, and the replaced old claim cannot write late.
func TestIncrementalWorkerProgressFirstSaveAndWithdrawalClearsLastWorker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if claim.ProgressFormat != p.ProgressFormatV2 || claim.Progress != nil || claim.Queue != nil {
		t.Fatalf("ordinary first claim: %+v", claim)
	}
	session := p.RunSession(claim.Claim)
	clone := progressClone(t, pr, claim.Base)
	w1 := progressCommitFile(t, clone, "w1.txt", "first\n")
	w2 := progressCommitFile(t, clone, "w2.txt", "second\n")
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w", Kind: "assign", Agent: "lead", Role: "lead", To: "w", Delegation: 1, Text: "implement"})

	meta := p.ProgressCommitMeta{
		Start: claim.Base, Base: claim.Base, Digest: claim.Digest,
		Workers: []p.ProgressWorker{{Session: session, Member: "w", Delegation: 1, Start: claim.Base, Head: w2}},
	}
	h := acc639Handler(t, s)
	first, w := saveIncrementalProgress(t, h, claim, clone, meta, "")
	if w.Code != http.StatusOK {
		t.Fatalf("first incremental save: HTTP %d %q", w.Code, w.Body)
	}
	if got := progressRefVersion(t, ctx, pr, claim.Issue.ID); got != first {
		t.Fatalf("progress ref = %s, want %s", got, first)
	}
	if got := gitTest(t, pr.Path, "rev-parse", w2+"^"); got != w1 {
		t.Fatalf("latest reachable head lost its consecutive parent: %s != %s", got, w1)
	}
	if s.owner(pr.Name, claim.Issue.ID) != claim.Claim {
		t.Fatal("progress save released or replaced the claim lease")
	}

	cleared := meta
	cleared.Workers = nil
	noStop, w := saveIncrementalProgress(t, h, claim, clone, cleared, first)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "pending Worker head") {
		t.Fatalf("drop without stop: HTTP %d %q", w.Code, w.Body)
	}
	if got := progressRefVersion(t, ctx, pr, claim.Issue.ID); got != first {
		t.Fatalf("rejected drop changed ref to %s (rejected %s)", got, noStop)
	}
	// A stop naming another delegation is not withdrawal evidence for w/1.
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "stop-other", Kind: "stop", Agent: "lead", Role: "lead", To: "w", Delegation: 2, Text: "not this round"})
	if _, w := saveIncrementalProgress(t, h, claim, clone, cleared, first); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong-delegation stop authorized drop: HTTP %d %q", w.Code, w.Body)
	}
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "stop-w", Kind: "stop", Agent: "lead", Role: "lead", To: "w", Delegation: 1, Text: "withdrawn"})
	second, w := saveIncrementalProgress(t, h, claim, clone, cleared, first)
	if w.Code != http.StatusOK {
		t.Fatalf("withdrawal clear: HTTP %d %q", w.Code, w.Body)
	}
	if second == first || progressRefVersion(t, ctx, pr, claim.Issue.ID) != second {
		t.Fatalf("withdrawal did not advance the snapshot: first %s second %s ref %s", first, second, progressRefVersion(t, ctx, pr, claim.Issue.ID))
	}
	stored, err := parseProgressCommit(ctx, pr.Path, second)
	if err != nil || len(stored.Workers) != 0 || stored.Start != claim.Base || stored.Candidate != "" {
		t.Fatalf("cleared snapshot = %+v, %v", stored, err)
	}

	s.leases.Lock()
	s.active[claim.Claim].Until = s.now().Add(-1)
	s.leases.Unlock()
	next := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if next.Claim == claim.Claim || next.Progress != nil || len(next.WorkerProgress) != 0 {
		t.Fatalf("next claim revived withdrawn work: %+v", next)
	}
	// The cleared baseline-only snapshot is obsolete at the next claim.
	if got := progressRefVersion(t, ctx, pr, claim.Issue.ID); got != "" {
		t.Fatalf("obsolete cleared snapshot survived the next claim: %s", got)
	}
	// A late upload from the replaced claim never resurrects the cleared
	// snapshot, even with a previously confirmed payload.
	if _, w := saveIncrementalProgress(t, h, claim, clone, meta, second); w.Code != http.StatusConflict || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
		t.Fatalf("old claim late write: HTTP %d %v %q", w.Code, w.Header(), w.Body)
	}
	if got := progressRefVersion(t, ctx, pr, claim.Issue.ID); got != "" {
		t.Fatalf("old claim rewrote progress ref: %s, want absent", got)
	}
}

// A Worker head may advance within its live delegation before handback; the
// confirmed handback then freezes that exact head and cannot be reversed.
func TestIncrementalWorkerProgressAdvancesHeadHandsBackAndFreezesSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	session := p.RunSession(claim.Claim)
	clone := progressClone(t, pr, claim.Base)
	a1 := progressCommitFile(t, clone, "a1.txt", "a1\n")
	a2 := progressCommitFile(t, clone, "a2.txt", "a2\n")
	gitTest(t, clone, "checkout", "--detach", claim.Base)
	b1 := progressCommitFile(t, clone, "b1.txt", "b1\n")
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-a", Kind: "assign", Agent: "lead", Role: "lead", To: "a", Delegation: 1, Text: "a"})
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-b", Kind: "assign", Agent: "lead", Role: "lead", To: "b", Delegation: 1, Text: "b"})
	meta := p.ProgressCommitMeta{
		Start: claim.Base, Base: claim.Base, Digest: claim.Digest,
		Workers: []p.ProgressWorker{
			{Session: session, Member: "a", Delegation: 1, Start: claim.Base, Head: a1},
			{Session: session, Member: "b", Delegation: 1, Start: claim.Base, Head: b1},
		},
	}
	h := acc639Handler(t, s)
	first, w := saveIncrementalProgress(t, h, claim, clone, meta, "")
	if w.Code != http.StatusOK {
		t.Fatalf("initial snapshot: HTTP %d %q", w.Code, w.Body)
	}
	meta.Workers[0].Head = a2
	second, w := saveIncrementalProgress(t, h, claim, clone, meta, first)
	if w.Code != http.StatusOK {
		t.Fatalf("head advance before handback: HTTP %d %q", w.Code, w.Body)
	}
	stored, err := parseProgressCommit(ctx, pr.Path, second)
	if err != nil || len(stored.Workers) != 2 || stored.Workers[0].Head != a2 || stored.Workers[1].Head != b1 || stored.Workers[0].HandedBack {
		t.Fatalf("advanced snapshot = %+v, %v", stored, err)
	}
	meta.Workers[0].HandedBack = true
	if _, w := saveIncrementalProgress(t, h, claim, clone, meta, second); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "handoff") {
		t.Fatalf("handback without done evidence: HTTP %d %q", w.Code, w.Body)
	}
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "done-a", Kind: "done", Agent: "a", Role: "worker", Delegation: 1, Commits: []string{a2}, WorkerDigest: claim.Digest})
	third, w := saveIncrementalProgress(t, h, claim, clone, meta, second)
	if w.Code != http.StatusOK {
		t.Fatalf("handback snapshot: HTTP %d %q", w.Code, w.Body)
	}
	stored, err = parseProgressCommit(ctx, pr.Path, third)
	if err != nil || !stored.Workers[0].HandedBack || stored.Workers[0].Head != a2 || stored.Workers[1].Head != b1 {
		t.Fatalf("confirmed handback = %+v, %v", stored, err)
	}
	gitTest(t, clone, "checkout", "--detach", a2)
	a3 := progressCommitFile(t, clone, "a3.txt", "a3\n")
	meta.Workers[0].Head = a3
	if _, w := saveIncrementalProgress(t, h, claim, clone, meta, third); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "confirmed Worker source") {
		t.Fatalf("post-handback head change: HTTP %d %q", w.Code, w.Body)
	}
	meta.Workers[0] = stored.Workers[0]
	meta.Workers[0].HandedBack = false
	if _, w := saveIncrementalProgress(t, h, claim, clone, meta, third); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "reverses") {
		t.Fatalf("handback reversal: HTTP %d %q", w.Code, w.Body)
	}
	if got := progressRefVersion(t, ctx, pr, claim.Issue.ID); got != third {
		t.Fatalf("rejected updates changed ref: %s, want %s", got, third)
	}
}

// A formal ready receipt retires Worker progress already contained in the
// delivered head while retaining pending independent work.
func TestIncrementalWorkerProgressReadyDeliveryRetiresCoveredWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	session := p.RunSession(claim.Claim)
	clone := progressClone(t, pr, claim.Base)
	wa := progressCommitFile(t, clone, "wa.txt", "a\n")
	gitTest(t, clone, "checkout", "--detach", claim.Base)
	wb := progressCommitFile(t, clone, "wb.txt", "b\n")
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-a", Kind: "assign", Agent: "lead", Role: "lead", To: "a", Delegation: 1, Text: "a"})
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-b", Kind: "assign", Agent: "lead", Role: "lead", To: "b", Delegation: 1, Text: "b"})
	meta := p.ProgressCommitMeta{
		Start: claim.Base, Base: claim.Base, Digest: claim.Digest,
		Workers: []p.ProgressWorker{
			{Session: session, Member: "a", Delegation: 1, Start: claim.Base, Head: wa},
			{Session: session, Member: "b", Delegation: 1, Start: claim.Base, Head: wb},
		},
	}
	saved, w := saveIncrementalProgress(t, acc639Handler(t, s), claim, clone, meta, "")
	if w.Code != http.StatusOK {
		t.Fatalf("incremental snapshot: HTTP %d %q", w.Code, w.Body)
	}
	gitTest(t, clone, "checkout", "--detach", claim.Base)
	gitTest(t, clone, "merge", "--no-ff", "--no-edit", wa)
	delivered := gitTest(t, clone, "rev-parse", "HEAD")
	gitTest(t, pr.Path, "fetch", "--no-tags", clone, "HEAD")
	gitTest(t, pr.Path, "update-ref", "refs/heads/"+claim.Branch, delivered)
	r := p.Result{Status: "ready", Summary: "done", Head: delivered,
		Review: p.Review{Decision: "approve", Message: "ok", Head: delivered, Base: claim.Base, Digest: claim.Digest}}
	if err := s.Finish(ctx, claim.Claim, r); err != nil {
		t.Fatalf("ready delivery: %v", err)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("delivery did not finish: merges=%d closes=%d", f.merges, f.closes)
	}
	pending := progressRefVersion(t, ctx, pr, claim.Issue.ID)
	if pending == "" || pending == saved {
		t.Fatalf("delivery progress ref = %q, want rewritten from %s", pending, saved)
	}
	stored, err := parseProgressCommit(ctx, pr.Path, pending)
	if err != nil || stored.Start != delivered || stored.Candidate != "" || len(stored.Workers) != 1 || stored.Workers[0].Head != wb {
		t.Fatalf("delivery retained wrong progress: %+v, %v", stored, err)
	}
	if got := gitTest(t, pr.Path, "show", "-s", "--format=%P", pending); got != delivered+" "+wb {
		t.Fatalf("pending parents = %q, want %s %s", got, delivered, wb)
	}
}

// Queue re-verification never saves progress, including an incremental v2
// Worker snapshot.
func TestIncrementalWorkerProgressQueueVerificationRejectsSave(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	session := p.RunSession(claim.Claim)
	clone := progressClone(t, pr, claim.Base)
	head := progressCommitFile(t, clone, "w.txt", "w\n")
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w", Kind: "assign", Agent: "lead", Role: "lead", To: "w", Delegation: 1, Text: "w"})
	s.leases.Lock()
	s.active[claim.Claim].Job.Queue = &p.QueueVerify{}
	s.leases.Unlock()
	meta := p.ProgressCommitMeta{
		Start: claim.Base, Base: claim.Base, Digest: claim.Digest,
		Workers: []p.ProgressWorker{{Session: session, Member: "w", Delegation: 1, Start: claim.Base, Head: head}},
	}
	if _, w := saveIncrementalProgress(t, acc639Handler(t, s), claim, clone, meta, ""); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "queue verification") {
		t.Fatalf("queue progress save: HTTP %d %q", w.Code, w.Body)
	}
	if got := progressRefVersion(t, ctx, pr, claim.Issue.ID); got != "" {
		t.Fatalf("queue verification wrote progress ref %s", got)
	}
}

// A stop event from an earlier session naming an exact recovered source is
// durable withdrawal evidence for clearing that source later.
func TestIncrementalWorkerProgressHistoricalWithdrawalEvidenceClearsSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	oldSource := p.WorkerSource{Session: strings.Repeat("a", 32), Member: "old", Delegation: 1}
	clone := progressClone(t, pr, seed.base)
	oldHead := progressCommitFile(t, clone, "old.txt", "old\n")
	gitTest(t, pr.Path, "fetch", "--no-tags", clone, "HEAD")
	meta := p.ProgressCommitMeta{
		Start: seed.base, Base: seed.base, Digest: digest(p.Issue{ID: "opaque", Title: "work", Body: "goal"}),
		Workers: []p.ProgressWorker{{Session: oldSource.Session, Member: oldSource.Member, Delegation: oldSource.Delegation, Start: seed.base, Head: oldHead}},
	}
	oldVersion := parallelProgressCommit(t, pr.Path, meta, meta.Parents())
	ref, err := p.ProgressRef("opaque")
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, pr.Path, "update-ref", ref, oldVersion)
	claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	if claim.Progress == nil || claim.Progress.Version != oldVersion {
		t.Fatalf("claim did not recover old snapshot: %+v", claim)
	}
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "stop-old", Kind: "stop", Agent: "lead", Role: "lead", To: oldSource.Member, WorkerSource: &oldSource, Text: "withdraw recovered"})
	cleared := meta
	cleared.Workers = nil
	next, w := saveIncrementalProgress(t, acc639Handler(t, s), claim, clone, cleared, oldVersion)
	if w.Code != http.StatusOK {
		t.Fatalf("clear recovered source: HTTP %d %q", w.Code, w.Body)
	}
	stored, err := parseProgressCommit(ctx, pr.Path, next)
	if err != nil || len(stored.Workers) != 0 || !slices.Equal(stored.Parents(), []string{seed.base}) {
		t.Fatalf("cleared recovered snapshot = %+v, %v", stored, err)
	}
	if got := progressRefVersion(t, ctx, pr, "opaque"); got != next {
		t.Fatalf("progress ref = %s, want %s", got, next)
	}
}

// An ordinary same-session continuation round that contains an earlier
// round's head covers that earlier round, so a reclaim does not expose the
// same work as a second independent pending result.
func TestIncrementalWorkerProgressSameSessionContinuationCoversEarlierRound(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _, pr, _ := setup(t, false)
	claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	session := p.RunSession(claim.Claim)
	clone := progressClone(t, pr, claim.Base)
	h1 := progressCommitFile(t, clone, "d1.txt", "first\n")
	h2 := progressCommitFile(t, clone, "d2.txt", "second\n")
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w-1", Kind: "assign", Agent: "lead", Role: "lead", To: "w", Delegation: 1, Text: "first"})
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "done-w-1", Kind: "done", Agent: "w", Role: "worker", Delegation: 1, Commits: []string{h1}, WorkerDigest: claim.Digest})
	w1 := p.ProgressWorker{Session: session, Member: "w", Delegation: 1, Start: claim.Base, Head: h1, HandedBack: true}
	meta := p.ProgressCommitMeta{Start: claim.Base, Base: claim.Base, Digest: claim.Digest, Workers: []p.ProgressWorker{w1}}
	h := acc639Handler(t, s)
	first, w := saveIncrementalProgress(t, h, claim, clone, meta, "")
	if w.Code != http.StatusOK {
		t.Fatalf("first save: HTTP %d %q", w.Code, w.Body)
	}
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w-2", Kind: "assign", Agent: "lead", Role: "lead", To: "w", Delegation: 2, Text: "second"})
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "done-w-2", Kind: "done", Agent: "w", Role: "worker", Delegation: 2, Commits: []string{h2}, WorkerDigest: claim.Digest})
	w2 := p.ProgressWorker{Session: session, Member: "w", Delegation: 2, Start: h1, Head: h2, HandedBack: true}
	meta.Workers = append(meta.Workers, w2)
	second, w := saveIncrementalProgress(t, h, claim, clone, meta, first)
	if w.Code != http.StatusOK {
		t.Fatalf("continuation save: HTTP %d %q", w.Code, w.Body)
	}
	s.leases.Lock()
	s.active[claim.Claim].Until = s.now().Add(-time.Second)
	s.leases.Unlock()
	next := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	got1, ok := next.WorkerProgressFor(second, w1.Source())
	if !ok || got1.Task != "first" || got1.ApplicableDigest != "" || got1.CoveredBy != w2.Source() {
		t.Fatalf("earlier round summary = %+v (%t), want task first covered by %+v", got1, ok, w2.Source())
	}
	got2, ok := next.WorkerProgressFor(second, w2.Source())
	if !ok || got2.Task != "second" || got2.ApplicableDigest != next.Digest || got2.CoveredBy.Valid() {
		t.Fatalf("continuation summary = %+v (%t), want applicable %s", got2, ok, next.Digest)
	}
	if got := progressRefVersion(t, ctx, pr, claim.Issue.ID); got != second {
		t.Fatalf("progress ref = %s, want %s", got, second)
	}
}

// An adopted same-session successor covers an earlier round whose head is
// retained in the adopted candidate history even when the successor head is
// a divergent branch.
func TestIncrementalWorkerProgressSameSessionAdoptionCoversEarlierRound(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	session := p.RunSession(claim.Claim)
	clone := progressClone(t, pr, claim.Base)
	h1 := progressCommitFile(t, clone, "d1.txt", "first\n")
	gitTest(t, clone, "checkout", "--detach", claim.Base)
	h2 := progressCommitFile(t, clone, "d2.txt", "second\n")
	gitTest(t, clone, "checkout", "--detach", h1)
	gitTest(t, clone, "merge", "--no-ff", "--no-edit", h2)
	candidate := gitTest(t, clone, "rev-parse", "HEAD")
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w-1", Kind: "assign", Agent: "lead", Role: "lead", To: "w", Delegation: 1, Text: "first"})
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "done-w-1", Kind: "done", Agent: "w", Role: "worker", Delegation: 1, Commits: []string{h1}, WorkerDigest: claim.Digest})
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w-2", Kind: "assign", Agent: "lead", Role: "lead", To: "w", Delegation: 2, Text: "second"})
	logProgressWorkerEvent(t, s, claim, p.Event{ID: "done-w-2", Kind: "done", Agent: "w", Role: "worker", Delegation: 2, Commits: []string{h2}, WorkerDigest: claim.Digest})
	w1 := p.ProgressWorker{Session: session, Member: "w", Delegation: 1, Start: claim.Base, Head: h1, HandedBack: true}
	w2 := p.ProgressWorker{Session: session, Member: "w", Delegation: 2, Start: claim.Base, Head: h2, HandedBack: true, AdoptedBy: candidate}
	meta := p.ProgressCommitMeta{Start: claim.Base, Base: claim.Base, Candidate: candidate, Digest: claim.Digest, Workers: []p.ProgressWorker{w1, w2}}
	version, w := saveIncrementalProgress(t, acc639Handler(t, s), claim, clone, meta, "")
	if w.Code != http.StatusOK {
		t.Fatalf("adopted continuation save: HTTP %d %q", w.Code, w.Body)
	}
	s.leases.Lock()
	s.active[claim.Claim].Until = s.now().Add(-time.Second)
	s.leases.Unlock()
	next := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
	got1, ok := next.WorkerProgressFor(version, w1.Source())
	if !ok || got1.ApplicableDigest != "" || got1.CoveredBy != w2.Source() {
		t.Fatalf("earlier round summary = %+v (%t), want covered by %+v", got1, ok, w2.Source())
	}
	got2, ok := next.WorkerProgressFor(version, w2.Source())
	if !ok || got2.ApplicableDigest != next.Digest || got2.CoveredBy.Valid() {
		t.Fatalf("adopted continuation summary = %+v (%t), want applicable %s", got2, ok, next.Digest)
	}
}

// A successful answer-only round has a structured worker_answer event, so
// it never invalidates the earlier handback. An assign without done and
// without worker_answer is an interrupted continuation and does invalidate it.
func TestIncrementalWorkerProgressAnswerOnlyRoundKeepsEarlierHandback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		answered       bool
		recovered      bool
		wantApplicable bool
	}{
		{name: "same session answer", answered: true, wantApplicable: true},
		{name: "same session interrupted continuation", wantApplicable: false},
		{name: "recovered continuation answer", answered: true, recovered: true, wantApplicable: true},
		{name: "recovered interrupted continuation", recovered: true, wantApplicable: false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, pr, _ := setup(t, false)
			claim := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
			session := p.RunSession(claim.Claim)
			clone := progressClone(t, pr, claim.Base)
			h1 := progressCommitFile(t, clone, "d1.txt", "first\n")
			logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w-1", Kind: "assign", Agent: "lead", Role: "lead", To: "w", Delegation: 1, Text: "first"})
			logProgressWorkerEvent(t, s, claim, p.Event{ID: "done-w-1", Kind: "done", Agent: "w", Role: "worker", Delegation: 1, Commits: []string{h1}, WorkerDigest: claim.Digest})
			w1 := p.ProgressWorker{Session: session, Member: "w", Delegation: 1, Start: claim.Base, Head: h1, HandedBack: true}
			meta := p.ProgressCommitMeta{Start: claim.Base, Base: claim.Base, Digest: claim.Digest, Workers: []p.ProgressWorker{w1}}
			version, w := saveIncrementalProgress(t, acc639Handler(t, s), claim, clone, meta, "")
			if w.Code != http.StatusOK {
				t.Fatalf("first save: HTTP %d %q", w.Code, w.Body)
			}
			roundClaim := claim
			deleg := 2
			if tc.recovered {
				s.leases.Lock()
				s.active[claim.Claim].Until = s.now().Add(-time.Second)
				s.leases.Unlock()
				roundClaim = progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
				deleg = 1
				source := w1.Source()
				logProgressWorkerEvent(t, s, roundClaim, p.Event{ID: "assign-cont", Kind: "assign", Agent: "lead", Role: "lead",
					To: "w", Delegation: deleg, Text: "continue", WorkerSource: &source})
			} else {
				logProgressWorkerEvent(t, s, claim, p.Event{ID: "assign-w-2", Kind: "assign", Agent: "lead", Role: "lead",
					To: "w", Delegation: deleg, Text: "continue"})
			}
			if tc.answered {
				logProgressWorkerEvent(t, s, roundClaim, p.Event{ID: "answer-round", Kind: "worker_answer", Agent: "w", Role: "worker",
					To: "lead", Delegation: deleg, Text: "answer only: no work handback"})
			}
			s.leases.Lock()
			s.active[roundClaim.Claim].Until = s.now().Add(-time.Second)
			s.leases.Unlock()
			next := progressClaimHTTP(t, s, p.ClaimWork, p.ProgressFormatV2, http.StatusOK)
			want := ""
			if tc.wantApplicable {
				want = next.Digest
			}
			got, ok := next.WorkerProgressFor(version, w1.Source())
			if !ok || got.Task != "first" || got.ApplicableDigest != want || got.CoveredBy.Valid() {
				t.Fatalf("earlier round summary = %+v (%t), want applicable %q", got, ok, want)
			}
		})
	}
}
