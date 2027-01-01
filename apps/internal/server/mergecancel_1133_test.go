package server

// #1133: a Runner poll's Claim connection cancellation must never
// interrupt the delivery chain it drove and never be misjudged as an
// unknown merge receipt needing a human. Pre-write cancellation keeps a
// durable retryable pre-write state; post-write cancellation confirms
// through one bounded live read; a matching merged PR closes normally;
// a genuine inconclusive receipt still follows the existing uncertain
// protection; and the server's own lifecycle shutdown still cancels the
// chain.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// canceledWriteErr mirrors the host boundary's own marker: the merge write
// was already issued before the confirmation read lost its context.
type canceledWriteErr struct{ error }

func (canceledWriteErr) WriteAttempted() bool { return true }

// cancelHost injects cancellation at the host boundary, exactly where the
// real gh adapter raises it.
type cancelHost struct {
	*fixture
	// cancelMerge: "" none, "pre" the merge gate fails with a canceled
	// context before any write, "post" the write lands and its
	// confirmation read loses the context. Guarded: the test flips it
	// while a gated Merge goroutine reads it.
	cancelMergeMu sync.Mutex
	cancelMerge   string
	// failLookupCanceled makes the Nth (1-based) Lookup fail with a
	// canceled context; 0 disables the fault.
	failLookupCanceled int
	lookups            atomic.Int64
	// blockMerge holds the merge until gateMerge closes; a canceled
	// context (the shutdown path) ends the wait with context.Canceled.
	blockMerge chan struct{}
	// canceledMergeCtx / canceledLookupCtx record whether the host ever
	// observed a dead context — it never may under a disconnected poll.
	canceledMergeCtx, canceledLookupCtx atomic.Bool
	mergeEntered                        chan struct{}
	// blockLookup holds the faulted confirmation Lookup in flight until the
	// test releases it or the caller's context cancels — the shutdown
	// races the read itself.
	blockLookup chan struct{}
	// confirmFault arms the one-shot confirmation-Lookup fault; Merge sets
	// it after the write landed.
	confirmFault atomic.Bool
	// confirmCanceledViaCtx records that the held confirmation read woke
	// because the caller's context canceled — the real shutdown race.
	confirmCanceledViaCtx atomic.Bool
	// confirmEntered signals the confirmation read has gone in-flight
	// (blocked on blockLookup under a live context), so the test can
	// order the shutdown after the read truly started.
	confirmEntered chan struct{}
	// mergeAfterCancel: the merge write completes even under a canceled
	// context — the write landed before the shutdown was noticed. The
	// confirmation read then sees the dead context and fails, exactly at
	// the real adapter's process boundary.
	mergeAfterCancel bool
	// gateMerge holds the landed merge write until the test releases it,
	// so the shutdown reliably precedes the confirmation read.
	gateMerge chan struct{}
}

func (h *cancelHost) getCancelMerge() string {
	h.cancelMergeMu.Lock()
	defer h.cancelMergeMu.Unlock()
	return h.cancelMerge
}

// setCancelMerge flips the merge fault under the race guard.
func (h *cancelHost) setCancelMerge(v string) {
	h.cancelMergeMu.Lock()
	defer h.cancelMergeMu.Unlock()
	h.cancelMerge = v
}

// counts reads the fixture's write counters under its lock.
func (h *cancelHost) counts() (int, int) {
	h.fixture.mu.Lock()
	defer h.fixture.mu.Unlock()
	return h.fixture.merges, h.fixture.closes
}

func (h *cancelHost) noteCtx(b *atomic.Bool, err error) {
	if err != nil {
		b.Store(true)
	}
}

func (h *cancelHost) Merge(ctx context.Context, x p.PR) error {
	if h.mergeEntered != nil {
		select {
		case h.mergeEntered <- struct{}{}:
		default:
		}
	}
	if h.mergeAfterCancel {
		// The write landed before the caller's cancellation was noticed:
		// no gate, the receipt is real even though the context died
		// mid-write. The very next Lookup is the write's confirmation.
		if h.gateMerge != nil {
			<-h.gateMerge // the test holds the landed receipt until it says so
		}
		if err := h.fixture.Merge(context.Background(), x); err != nil {
			return err
		}
		if h.blockLookup != nil {
			h.confirmFault.Store(true)
		}
		return nil
	}
	if h.blockMerge != nil {
		select {
		case <-h.blockMerge:
		case <-ctx.Done():
			h.noteCtx(&h.canceledMergeCtx, ctx.Err())
			return context.Canceled
		}
	}
	switch h.getCancelMerge() {
	case "pre":
		return context.Canceled
	case "post":
		if err := h.fixture.Merge(ctx, x); err != nil {
			return err
		}
		return canceledWriteErr{context.Canceled}
	}
	return h.fixture.Merge(ctx, x)
}

func (h *cancelHost) Lookup(ctx context.Context, id, b string) (p.PR, error) {
	h.noteCtx(&h.canceledLookupCtx, ctx.Err())
	if ctx.Err() != nil {
		// The real adapter (host/github run) surfaces the killed process as
		// a typed cancellation: mirror that boundary here.
		return p.PR{}, context.Canceled
	}
	if h.failLookupCanceled > 0 && h.lookups.Add(1) == int64(h.failLookupCanceled) {
		return p.PR{}, context.Canceled
	}
	if h.confirmFault.CompareAndSwap(true, false) {
		// The confirmation read of a landed write, held in flight until the
		// test releases it or the caller's cancellation arrives — the
		// shutdown races the read itself.
		if h.blockLookup != nil {
			// Announce the read is in-flight before it blocks: waiting for
			// this signal is what orders the shutdown after the read
			// started, instead of racing it.
			if h.confirmEntered != nil {
				h.confirmEntered <- struct{}{}
			}
			select {
			case <-h.blockLookup:
			case <-ctx.Done():
				h.confirmCanceledViaCtx.Store(true)
			}
		}
		return p.PR{}, context.Canceled
	}
	return h.fixture.Lookup(ctx, id, b)
}

func newCancelHost(f *fixture) *cancelHost {
	return &cancelHost{fixture: f, mergeEntered: make(chan struct{}, 1), confirmEntered: make(chan struct{}, 1)}
}

// dueWait marks the armed automatic wait due so the very next claim pass
// re-drives the interrupted stage.
func dueWait(t *testing.T, pr p.Project, id string) {
	t.Helper()
	d := readDecisionOr(t, t.Context(), pr, id)
	if d.Wait == nil {
		t.Fatalf("no armed wait to make due: %+v", d)
	}
	d.Wait.Next = time.Now().Add(-time.Minute).UTC()
	if err := d.save(t.Context(), pr, id); err != nil {
		t.Fatal(err)
	}
}

// mergeCanceledPreWrite drives land until the merge gate loses its
// context before any write, through the direct entry a claim uses.
func mergeCanceledPreWrite(t *testing.T) (*Server, *fixture, *cancelHost, p.Project) {
	t.Helper()
	s, f, pr, _ := setup(t, false)
	h := newCancelHost(f)
	h.setCancelMerge("pre")
	s.hosts[pr.Name] = h
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("a pre-write canceled merge must surface no delivery failure: %v", err)
	}
	// The Finish-time merge already fired the entry signal; a fresh one
	// arms the tests that wait for the recovery pass to reach the gate.
	h.mergeEntered = make(chan struct{}, 1)
	return s, f, h, pr
}

func assertRetryablePreWrite(t *testing.T, pr p.Project, id string) {
	t.Helper()
	d := readDecisionOr(t, t.Context(), pr, id)
	if d.Hold == "needs_input" || d.Delivery == nil || d.Delivery.Uncertain || d.Delivery.UncertainNotice != "" {
		t.Fatalf("a pre-write cancellation must never escalate to a manual hold: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
	if d.Hold != "queue" && d.Hold != "approval" {
		t.Fatalf("the pre-write state must stay durably retryable: hold=%q wait=%+v delivery=%+v", d.Hold, d.Wait, d.Delivery)
	}
	if d.Wait == nil || !d.Wait.Rewrite {
		t.Fatalf("the pre-write wait must carry the proof no write was issued: hold=%q wait=%+v", d.Hold, d.Wait)
	}
}

func assertNoUncertainNotice(t *testing.T, s *Server, pr p.Project, id string) {
	t.Helper()
	ch := uncertainNoticeChannel(s, pr, id)
	select {
	case c := <-ch:
		t.Fatalf("unexpected manual-verification notice: %+v", c)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestMergeCancel1133PreWriteCanceledMergeStaysRetryable(t *testing.T) {
	t.Parallel()
	s, f, h, pr := mergeCanceledPreWrite(t)
	assertRetryablePreWrite(t, pr, "opaque")
	assertNoUncertainNotice(t, s, pr, "opaque")
	if h.canceledLookupCtx.Load() {
		t.Fatal("the confirmation lookup must not run under a canceled context")
	}
	// The due pass re-drives the same pre-write breakpoint and completes
	// the merge and closure — one retryable write, never a second merge.
	h.setCancelMerge("")
	dueWait(t, pr, "opaque")
	if _, err := s.Claim(claimCtx()); err != nil {
		t.Fatal(err)
	}
	if m, c := h.counts(); m != 1 || c != 1 {
		t.Fatalf("the retry must merge and close exactly once: %+v", f)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Hold != "closed" || d.Delivery == nil || !d.Delivery.PR.Merged || d.Delivery.PreMerge {
		t.Fatalf("the retry must complete the delivery: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
}

func TestMergeCancel1133PreWriteLookupCanceledArmsWait(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h2 := newCancelHost(f)
	s.hosts[pr.Name] = h2
	j, r := ready(t, s)
	h2.failLookupCanceled = 2 // landLocked's own pre-write PR lookup
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("a canceled pre-write lookup is a lost read, not a delivery failure: %v", err)
	}
	h2.failLookupCanceled = 0
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if d.Hold == "needs_input" || d.Delivery == nil || d.Delivery.Uncertain {
		t.Fatalf("cancellation during the pre-write lookup must not reach the human: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
	if d.Wait == nil {
		t.Fatalf("the interrupted stage must arm its persisted backoff: %+v", d)
	}
	assertNoUncertainNotice(t, s, pr, "opaque")
	h2.failLookupCanceled = 0
	dueWait(t, pr, "opaque")
	if _, err := s.Claim(claimCtx()); err != nil {
		t.Fatal(err)
	}
	if m, c := h2.counts(); m != 1 || c != 1 {
		t.Fatalf("recovery must complete the delivery: %+v", f)
	}
}

func TestMergeCancel1133PostWriteCanceledConfirmsLiveAndCloses(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := newCancelHost(f)
	h.setCancelMerge("post")
	s.hosts[pr.Name] = h
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatalf("a live confirmation read must settle the issued merge: %v", err)
	}
	if h.canceledLookupCtx.Load() {
		t.Fatal("the post-write confirmation must not reuse the dead context")
	}
	if m, _ := h.counts(); m != 1 {
		t.Fatalf("the confirmed merge must never be sent twice: %+v", h.fixture)
	}
	d := readDecisionOr(t, t.Context(), pr, "opaque")
	if _, c := h.counts(); d.Hold != "closed" || d.Delivery == nil || !d.Delivery.PR.Merged || c != 1 {
		t.Fatalf("the matching merged PR must close normally: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
	assertNoUncertainNotice(t, s, pr, "opaque")
}

func TestMergeCancel1133ShutdownCancelsAndLeavesRetryablePreWrite(t *testing.T) {
	t.Parallel()
	s, f, h, pr := mergeCanceledPreWrite(t)
	h.blockMerge = make(chan struct{})
	lifecycle, stop := context.WithCancel(context.Background())
	defer stop()
	s.SetLifecycle(lifecycle)
	done := make(chan struct{})
	go func() {
		defer close(done)
		dueWait(t, pr, "opaque")
		// The claim drives deliveries under the lifecycle context, exactly
		// as the HTTP claim handler derives it (#1133). A canceled claim
		// return is the shutdown itself surfacing; the record's durable
		// pre-write state is what this test judges.
		_, _ = s.Claim(lifecycle)
	}()
	select {
	case <-h.mergeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("the claim never reached the merge gate")
	}
	stop()
	if err := waitClosed(t, done); err != nil {
		t.Fatal(err)
	}
	if !h.canceledMergeCtx.Load() {
		t.Fatal("the server lifecycle shutdown must cancel the in-flight merge")
	}
	// The write was never issued: the record keeps its durable retryable
	// pre-write state, without a manual hold and without a second merge
	// when the wait becomes due again.
	assertRetryablePreWrite(t, pr, "opaque")
	assertNoUncertainNotice(t, s, pr, "opaque")
	h.blockMerge = nil
	h.setCancelMerge("")
	dueWait(t, pr, "opaque")
	if _, err := s.Claim(claimCtx()); err != nil {
		t.Fatal(err)
	}
	if m, c := h.counts(); m != 1 || c != 1 {
		t.Fatalf("the recovered pass must merge and close exactly once: %+v", f)
	}
}

func waitClosed(t *testing.T, done chan struct{}) error {
	t.Helper()
	select {
	case <-done:
		return nil
	case <-time.After(10 * time.Second):
		return errors.New("the claim did not finish after shutdown cancellation")
	}
}

// TestMergeCancel1133PollDisconnectSurvivesMerge drives a real local HTTP
// Claim poll whose merge blocks at the host boundary, disconnects the
// client mid-poll and proves the delivery still completes — the merge ran
// on the server lifecycle context, never the request's.
func TestMergeCancel1133PollDisconnectSurvivesMerge(t *testing.T) {
	t.Parallel()
	s, f, _, pr := mergeCanceledPreWrite(t)
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	hs := httptest.NewServer(s.Handler("private", "", "", ui))
	defer hs.Close()
	h := s.hosts[pr.Name].(*cancelHost)
	gate := make(chan struct{})
	h.blockMerge = gate
	dueWait(t, pr, "opaque")
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, "POST", hs.URL+"/api/v1/exec/claim", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer private")
	type result struct {
		code int
		err  error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			res <- result{err: err}
			return
		}
		defer resp.Body.Close()
		res <- result{code: resp.StatusCode}
	}()
	select {
	case <-h.mergeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("the poll never reached the merge gate")
	}
	cancel() // the Runner poll dies mid-merge
	select {
	case r := <-res:
		if r.err == nil {
			t.Fatalf("the disconnected poll must fail client-side: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client never observed the disconnect")
	}
	// The merge chain survived the disconnect: release the gate and it
	// completes the write, its live confirmation and the closure.
	h.setCancelMerge("") // the recovered pass completes the real merge
	close(gate)
	waitTerminal := func() decision {
		for i := 0; i < 100; i++ {
			if m, c := h.counts(); m == 1 && c == 1 {
				d := readDecisionOr(t, t.Context(), pr, "opaque")
				if d.Hold == "closed" {
					return d
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("the disconnected poll must not abort the merge chain: %+v", f)
		return decision{}
	}
	waitTerminal()
	if h.canceledMergeCtx.Load() || h.canceledLookupCtx.Load() {
		t.Fatal("the host boundary must never see a canceled context from a dead poll")
	}
	assertNoUncertainNotice(t, s, pr, "opaque")
}

// TestMergeCancel1133ShutdownCancelsConfirmationReadReadsBackLater drives
// the in-flight cancellation the dead-context boundary really produces:
// the merge write landed, then the server's own shutdown canceled the
// post-write confirmation Lookup mid-flight. The record must keep a
// durable retryable unconfirmed receipt — never a forged needs_input —
// and the due reconciliation must complete the delivery by reading:
// exactly one merge, exactly one close.
func TestMergeCancel1133ShutdownCancelsConfirmationReadReadsBackLater(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	h := newCancelHost(f)
	h.mergeAfterCancel = true
	h.blockLookup = make(chan struct{})
	s.hosts[pr.Name] = h
	j, r := ready(t, s)
	// The delivery runs under the Server lifecycle context, exactly as the
	// HTTP claim handler derives it (#1133): the shutdown cancels it.
	lifecycle, stop := context.WithCancel(context.Background())
	defer stop()
	s.SetLifecycle(lifecycle)
	done := make(chan error, 1)
	go func() { done <- s.Finish(lifecycle, j.Claim, r) }()
	select {
	case <-h.mergeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery never reached the merge gate")
	}
	// The shutdown must cancel the confirmation read mid-flight: wait
	// until the read is actually blocked in flight, otherwise the
	// shutdown can win the race and the read returns at the dead-context
	// entry check without ever having been in flight.
	select {
	case <-h.confirmEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("the confirmation read never went in-flight")
	}
	stop() // the shutdown cancels the confirmation read mid-flight
	if err := <-done; err != nil {
		t.Fatalf("a canceled confirmation read must surface no delivery failure: %v", err)
	}
	if !h.confirmCanceledViaCtx.Load() {
		t.Fatal("the shutdown never canceled the in-flight confirmation read")
	}
	d := readDecisionOr(t, context.Background(), pr, "opaque")
	if d.Delivery == nil || d.Delivery.Uncertain || d.Delivery.UncertainNotice != "" {
		t.Fatalf("a canceled confirmation read must never escalate to a manual hold: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
	if d.Hold == "needs_input" && d.Wait == nil {
		t.Fatalf("the unconfirmed receipt must not rest as a bare manual hold: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
	if d.Wait == nil || d.Wait.Kind != "merge" || d.Wait.Rewrite {
		t.Fatalf("the unconfirmed receipt must arm the merge read-only retry: hold=%q wait=%+v", d.Hold, d.Wait)
	}
	if m, _ := h.counts(); m != 1 {
		t.Fatalf("the landed merge must never be sent twice: %+v", f)
	}
	// The reason and the unconfirmed write fact are recorded, and no
	// manual-verification notice is manufactured for them.
	es := deliveryAuditEvents(t, s, pr, "opaque")
	if ev := findAudit(es, "merge/unconfirmed"); ev == nil {
		t.Fatalf("the unconfirmed merge write must be audited: %+v", es)
	}
	assertNoUncertainNotice(t, s, pr, "opaque")
	// The due pass reconciles by reading: the merge confirms, the close
	// issues once, the delivery completes.
	dueWait(t, pr, "opaque")
	if _, err := s.Claim(claimCtx()); err != nil {
		t.Fatal(err)
	}
	if m, c := h.counts(); m != 1 || c != 1 {
		t.Fatalf("the read-back reconciliation must merge and close exactly once: %+v", f)
	}
	d = readDecisionOr(t, context.Background(), pr, "opaque")
	if d.Hold != "closed" || d.Delivery == nil || !d.Delivery.PR.Merged {
		t.Fatalf("the reconciliation must complete the delivery: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
	assertNoUncertainNotice(t, s, pr, "opaque")
}

// TestMergeCancel1133ShutdownBeforePostMergeStartsNoCloseWrite proves the
// invariant that a shutdown arriving between the confirmed merge and the
// post-merge chain starts no fresh remote work: the confirmed receipt is
// persisted on a bounded live context, and the close waits for a later
// read-only reconciliation — never a detached-context close write.
func TestMergeCancel1133ShutdownBeforePostMergeStartsNoCloseWrite(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	h := newCancelHost(f)
	s.hosts[pr.Name] = h
	j, r := ready(t, s)
	// The delivery runs under the Server lifecycle context, exactly as the
	// HTTP claim handler derives it (#1133): the shutdown cancels it.
	lifecycle, stop := context.WithCancel(context.Background())
	defer stop()
	s.SetLifecycle(lifecycle)
	h.mergeAfterCancel = true
	h.gateMerge = make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.Finish(lifecycle, j.Claim, r) }()
	select {
	case <-h.mergeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("the delivery never reached the merge gate")
	}
	// The shutdown lands while the confirmed receipt is the only thing in
	// flight: the confirmation Lookup runs inside landLocked under a
	// bounded live context, so the merge confirms despite the shutdown;
	// the dead lifecycle then must stop the chain before afterMerge's
	// close write.
	stop()
	close(h.gateMerge)
	if err := <-done; err != nil {
		t.Fatalf("the confirmed merge must surface no delivery failure: %v", err)
	}
	d := readDecisionOr(t, context.Background(), pr, "opaque")
	if _, c := h.counts(); c != 0 {
		t.Fatalf("a shutdown after the confirmed merge must not issue a close write: %+v", f)
	}
	if d.Delivery == nil || d.Delivery.Uncertain {
		t.Fatalf("the persisted receipt must stay retryable: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
	if !d.Delivery.PR.Merged {
		t.Fatalf("the confirmed merge fact must be persisted: %+v", d.Delivery)
	}
	assertNoUncertainNotice(t, s, pr, "opaque")
	// The later reconciliation finishes the delivery by reading and then
	// closes once — no work was lost, none was duplicated. No wait was
	// armed: the pass reconciles the pending receipt directly.
	if _, err := s.Claim(claimCtx()); err != nil {
		t.Fatal(err)
	}
	if m, c := h.counts(); m != 1 || c != 1 {
		t.Fatalf("the reconciliation must merge and close exactly once: %+v", f)
	}
	d = readDecisionOr(t, context.Background(), pr, "opaque")
	if d.Hold != "closed" {
		t.Fatalf("the reconciliation must complete the delivery: hold=%q delivery=%+v", d.Hold, d.Delivery)
	}
}
