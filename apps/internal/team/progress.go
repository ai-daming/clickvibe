package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Development-progress saving (#689): after an integration succeeds the
// Team hands the latest consistent candidate to the Node's serial saver,
// asynchronously, before checks and Reviewer start. The save never runs
// under the Team lock, never blocks lease renewal or the Lead turn, and
// its failure never masks the original exit cause. Before the claim's
// private worktrees are cleaned up a still-valid claim finalizes the
// pending save within a fixed bound; an invalidated claim cancels it.
var (
	progressFinalizeTimeout = 5 * time.Second
	progressCancelGrace     = time.Second
	progressSaveTimeout     = protocol.GitTransferTimeout
)

// devProgress serializes async saves for one claim. Only the latest
// requested snapshot is kept pending, so concurrent integrations coalesce
// instead of replaying stale candidates, and a confirmed snapshot is never
// overwritten by an older request.
type devProgress struct {
	t      *team
	saver  protocol.ProgressSaver
	repo   string
	expect string

	ctx    context.Context
	cancel context.CancelFunc

	mu             sync.Mutex
	pending        *protocol.ProgressCommitMeta
	pendingKey     string
	pendingGuards  map[protocol.WorkerSource]workerProgressRound
	lastSavedKey   string
	lastSavedHead  string                      // the exact resume head whose save the Server confirmed
	lastSaveFailed bool                        // the latest completed save attempt never got its receipt
	lastAttempt    protocol.ProgressCommitMeta // the newest snapshot a save was attempted for
	runningKey     string
	started        chan struct{} // closed when the loop begins the next save attempt
	running        bool
	reporting      bool
	sealing        bool
	timedOut       bool
	wake           chan struct{}
	done           chan struct{}
}

func newDevProgress(parent context.Context, t *team, saver protocol.ProgressSaver, repo, expect string) *devProgress {
	ctx, cancel := context.WithCancel(parent)
	p := &devProgress{
		t: t, saver: saver, repo: repo, expect: expect,
		ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	go p.run()
	return p
}

func (p *devProgress) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// closeStartedLocked releases any request waiting for the loop to begin a
// save attempt. The caller holds p.mu.
func (p *devProgress) closeStartedLocked() {
	if p.started != nil {
		close(p.started)
		p.started = nil
	}
}

// request queues the newest consistent progress snapshot. It returns as
// soon as the save attempt has started (not completed), so a slow Git or
// network save never blocks checks or Reviewer; when an earlier save is
// still running the request is queued behind it.
func (p *devProgress) request(meta protocol.ProgressCommitMeta) {
	p.requestWithGuards(meta, nil)
}

// requestWithGuards is request with the member rounds that were live when
// the snapshot was built. The confirmation callback uses them to verify
// the clone and delegation round before advancing a member's confirmed
// boundary.
func (p *devProgress) requestWithGuards(meta protocol.ProgressCommitMeta, guards map[protocol.WorkerSource]workerProgressRound) {
	key := protocol.ProgressCommitMessage(meta)
	meta.Sources = slices.Clone(meta.Sources)
	meta.Workers = slices.Clone(meta.Workers)
	var copiedGuards map[protocol.WorkerSource]workerProgressRound
	if len(guards) > 0 {
		copiedGuards = make(map[protocol.WorkerSource]workerProgressRound, len(guards))
		for k, v := range guards {
			copiedGuards[k] = v
		}
	}
	p.mu.Lock()
	if p.sealing || p.ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	// A snapshot equal to the last confirmed version is a no-op only when
	// nothing newer is pending or running. Otherwise the newer request must
	// replace it: A confirmed -> B in flight/pending -> A again (for example
	// after a withdrawal) must never let B land after A was requested.
	if p.lastSavedKey == key && p.pending == nil && !p.running {
		p.mu.Unlock()
		return
	}
	if p.running && p.runningKey == key && p.pending == nil {
		p.mu.Unlock()
		return
	}
	if p.pending != nil && p.pendingKey == key {
		p.mu.Unlock()
		return
	}
	p.pending = &meta
	p.pendingKey = key
	p.pendingGuards = copiedGuards
	var wait <-chan struct{}
	if !p.running && !p.reporting {
		if p.started == nil {
			p.started = make(chan struct{})
		}
		wait = p.started
	}
	p.mu.Unlock()
	p.notify()
	if wait != nil {
		select {
		case <-wait:
		case <-p.ctx.Done():
		}
	}
}

func (p *devProgress) run() {
	defer close(p.done)
	for {
		p.mu.Lock()
		if p.pending == nil {
			if p.sealing || p.ctx.Err() != nil {
				p.closeStartedLocked()
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()
			select {
			case <-p.wake:
			case <-p.ctx.Done():
				p.mu.Lock()
				p.pending, p.pendingKey = nil, ""
				p.closeStartedLocked()
				p.mu.Unlock()
				return
			}
			continue
		}
		if p.ctx.Err() != nil {
			p.pending, p.pendingKey = nil, ""
			p.closeStartedLocked()
			p.mu.Unlock()
			return
		}
		meta := *p.pending
		key := p.pendingKey
		guards := p.pendingGuards
		p.pending, p.pendingKey, p.pendingGuards = nil, "", nil
		started := p.started
		p.started = nil
		skip := key == p.lastSavedKey
		if !skip {
			p.running = true
			p.runningKey = key
			p.lastAttempt = meta
		}
		p.mu.Unlock()

		if started != nil {
			close(started)
		}
		if skip {
			continue
		}
		err := p.save(meta)
		p.mu.Lock()
		p.running = false
		p.runningKey = ""
		if err == nil {
			p.lastSavedKey = key
			p.lastSavedHead = meta.ResumeHead()
			p.lastSaveFailed = false
		} else {
			p.lastSaveFailed = true
		}
		timedOut := p.timedOut
		p.reporting = true
		p.mu.Unlock()
		p.report(meta, guards, err, timedOut)
		p.mu.Lock()
		p.reporting = false
		p.mu.Unlock()
	}
}

func (p *devProgress) save(meta protocol.ProgressCommitMeta) error {
	ctx, cancel := context.WithTimeout(p.ctx, progressSaveTimeout)
	defer cancel()
	return p.saver.SaveProgress(ctx, p.repo, meta, p.expect)
}

func (p *devProgress) report(meta protocol.ProgressCommitMeta, guards map[protocol.WorkerSource]workerProgressRound, err error, timedOut bool) {
	if timedOut {
		return
	}
	if err != nil && p.ctx.Err() != nil &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// The claim was revoked or the save timed out during finalization;
		// the run's own exit and the finalization diagnostic already cover it.
		return
	}
	p.t.onProgressSaveResult(meta, guards, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	subject := fmt.Sprintf("candidate %s", short(meta.Candidate))
	if meta.Candidate == "" {
		subject = fmt.Sprintf("Worker progress at %s (%d sources)", short(meta.ResumeHead()), len(meta.Workers))
	}
	if err != nil {
		cause := workerProgressFailure("upload", errors.New(p.t.failureCauseText(err.Error())))
		p.t.logBestEffort(ctx, "team", "system", "note", "",
			fmt.Sprintf("development progress save failed for %s: %s", subject, cause))
		return
	}
	if meta.Candidate == "" {
		p.t.logBestEffort(ctx, "team", "system", "note", "",
			fmt.Sprintf("development progress saved for %s on %s", subject, short(meta.Base)))
		return
	}
	p.t.logBestEffort(ctx, "team", "system", "note", "",
		fmt.Sprintf("development progress saved for %s on %s", subject, short(meta.Base)))
}

// progressSourcesLocked merges the sources loaded with saved progress and
// the commits of every contribution adopted in this run, preserving order,
// keeping only full OIDs and bounding the list to 32. The caller holds t.mu.
func (t *team) progressSourcesLocked() []string {
	raw := append([]string(nil), t.progressInitial.Sources...)
	for _, r := range t.adopted {
		raw = append(raw, r.commits...)
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, oid := range raw {
		if !protocol.GitOID(oid) || seen[oid] {
			continue
		}
		seen[oid] = true
		out = append(out, oid)
	}
	if len(out) > 32 {
		out = out[len(out)-32:]
	}
	return out
}

// recordProgressCandidate queues the latest consistent integrated candidate
// for asynchronous serial saving. It is called on the shared success path
// of explicit integration and direct review, before checks and Reviewer.
// A candidate qualifies when it differs from its integration target and
// this run holds real adopted contribution sources; a net-empty diff is
// deliberately not consulted — a later integration can revoke an earlier
// contribution and land on the same tree as the target while still being
// the newest integrated candidate, and that candidate must replace the
// saved one so a resumed claim never revives the revoked contribution.
func (t *team) recordProgressCandidate(ctx context.Context, cand, target string) {
	if t.job.Queue != nil || t.progressSaver == nil {
		return
	}
	t.progressMu.Lock()
	defer t.progressMu.Unlock()
	if t.progressClosed {
		return
	}
	t.mu.Lock()
	parallel := t.progressV2EnabledLocked()
	if parallel {
		t.mu.Unlock()
		t.requestV2ProgressLocked(ctx)
		return
	}
	digest := t.job.Digest
	sources := t.progressSourcesLocked()
	t.mu.Unlock()
	if cand == "" || target == "" || cand == target || len(sources) == 0 {
		return
	}
	meta := protocol.ProgressCommitMeta{
		Candidate: cand,
		Base:      target,
		Digest:    digest,
		Sources:   sources,
	}
	if saved := t.progressInitial.ResumeHead(); saved != "" && saved != cand {
		contains, err := gitIsAncestor(ctx, t.repo, saved, cand)
		if err != nil {
			t.note("lead", "development progress save: "+t.failureCauseText(err.Error()))
			return
		}
		if !contains {
			// A startup conflict left the original snapshot recoverable.
			// Keep it until a later integration contains that history.
			return
		}
	}
	if protocol.ProgressCommitMetaValid(meta) != nil {
		return
	}
	p := t.ensureProgressLocked()
	p.request(meta)
	// This is the exact uploaded-candidate pair a cross-platform
	// verification request now binds (#828).
	t.pvHead, t.pvBase = cand, target
}

// resumeProgressHead restores the real code tip while keeping the formal
// task head in the ancestry of every result. A divergent snapshot that
// conflicts with the formal head remains available to resolve and save later.
func (t *team) resumeProgressHead(ctx context.Context, saved string) (string, error) {
	formal := t.job.Head
	if formal == "" || formal == saved {
		return saved, nil
	}
	contains, err := gitIsAncestor(ctx, t.repo, formal, saved)
	if err != nil {
		return "", err
	}
	if contains {
		return saved, nil
	}
	contains, err = gitIsAncestor(ctx, t.repo, saved, formal)
	if err != nil {
		return "", err
	}
	if contains {
		return formal, nil
	}
	head, err := integrate(ctx, t.repo, t.dir, formal, []string{saved})
	if errors.Is(err, errConflict) {
		t.note("lead", err.Error())
		return formal, nil
	}
	return head, err
}

// finishProgress finalizes the async saver before private cleanup: a valid
// claim waits (bounded) for the latest initiated save, an invalidated claim
// cancels it. It only writes a bounded diagnostic and never changes the
// run's original result or cause.
func (t *team) finishProgress(validClaim bool) {
	t.progressMu.Lock()
	t.progressClosed = true
	p := t.progress
	t.progressMu.Unlock()
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.sealing {
		p.mu.Unlock()
		return
	}
	p.sealing = true
	p.closeStartedLocked()
	p.mu.Unlock()
	p.notify()

	if !validClaim {
		p.cancel()
		timer := time.NewTimer(progressCancelGrace)
		defer timer.Stop()
		select {
		case <-p.done:
		case <-timer.C:
		}
		return
	}
	timer := time.NewTimer(progressFinalizeTimeout)
	defer timer.Stop()
	select {
	case <-p.done:
		p.cancel()
		return
	case <-timer.C:
	}
	p.mu.Lock()
	p.timedOut = true
	p.mu.Unlock()
	p.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.logBestEffort(ctx, "team", "system", "note", "",
		fmt.Sprintf("development progress save failed: finalization timed out after %s", progressFinalizeTimeout))
	cancel()
	grace := time.NewTimer(progressCancelGrace)
	defer grace.Stop()
	select {
	case <-p.done:
	case <-grace.C:
	}
}

// confirmedProgressHead reports the handoff head a task-scoped
// environment report may carry after the saver finalized. Only the
// Server's own confirmation counts: the exact candidate whose save the
// compare-and-swap confirmed, or — when this run never requested a new
// snapshot — the lease's own head, which the Server already holds. A
// save that was attempted but whose receipt never came back confirms
// nothing: a clean or pinned worktree can never substitute for the
// receipt, so the head stays empty and the caller preserves the actual
// local scene.
func (t *team) confirmedProgressHead() (string, bool) {
	t.progressMu.Lock()
	p := t.progress
	t.progressMu.Unlock()
	if p == nil {
		return t.job.Head, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastSaveFailed || p.timedOut || p.pending != nil || p.running {
		return "", false
	}
	if p.lastSavedHead != "" {
		return p.lastSavedHead, true
	}
	return t.job.Head, true
}

// reconcileProgressHandoff reconciles a save whose receipt never came
// back. The Server's own progress facts are queried first: LoadProgress
// reads the real ref through the Git channel, and a ref that already
// names this run's candidate is a receipt lost in transit — confirmed
// without any further write. Only when the read-back provably names
// something else does the exact snapshot get one idempotent re-send
// through the same compare-and-swap (the transport itself reconciles an
// ambiguous outcome by reading the ref back before deciding); a final
// read-back decides. A read-back that fails is unknown, never "different":
// it never triggers a write. Nothing newer may still be pending, running
// or timed out, or the scene is kept instead. Anything still unconfirmed
// keeps the head empty: the caller preserves the local scene and claims
// no automatic recovery.
func (t *team) reconcileProgressHandoff() (string, bool) {
	if head, ok := t.confirmedProgressHead(); ok {
		return head, true
	}
	t.progressMu.Lock()
	p := t.progress
	t.progressMu.Unlock()
	if p == nil {
		return "", false
	}
	p.mu.Lock()
	meta := p.lastAttempt
	saver, repo := p.saver, p.repo
	// A newer snapshot is still queued, running, or its finalization gave
	// up: this run's older attempt must never speak for — or race into —
	// the ref while a newer snapshot could still land. The conservative
	// path keeps the scene.
	busy := p.pending != nil || p.running || p.timedOut
	p.mu.Unlock()
	if saver == nil || busy || (meta.Candidate == "" && len(meta.Workers) == 0 && len(meta.Sources) == 0) {
		return "", false
	}
	state := t.progressRefState(saver, repo, meta)
	switch state {
	case progressRefAttempt:
		return t.confirmProgressAttempt(p, meta), true
	case progressRefOther:
		// The ref provably names a different snapshot: one idempotent re-send
		// through the saver, whose own exact compare-and-swap proves the old
		// value before any retry and never overwrites a newer snapshot. A
		// failed or unknown read-back — and any write that failed while the
		// ref state stayed unknown — confirms nothing; the head stays empty.
		sctx, scancel := context.WithTimeout(context.Background(), progressSaveTimeout)
		defer scancel()
		if err := saver.SaveProgress(sctx, repo, meta, ""); err != nil {
			return "", false
		}
		if t.progressRefState(saver, repo, meta) != progressRefAttempt {
			return "", false
		}
		return t.confirmProgressAttempt(p, meta), true
	default:
		// Unknown: the read itself failed and proves nothing. Never write
		// on an unknown ref state.
		return "", false
	}
}

// confirmProgressAttempt records the confirmed attempt in the saver's
// bookkeeping and reports its resume head. Called only after the Server's
// own ref provably names this exact snapshot.
func (t *team) confirmProgressAttempt(p *devProgress, meta protocol.ProgressCommitMeta) string {
	p.mu.Lock()
	p.lastSavedKey = protocol.ProgressCommitMessage(meta)
	p.lastSavedHead = meta.ResumeHead()
	p.lastSaveFailed = false
	p.mu.Unlock()
	return meta.ResumeHead()
}

// progressRefState is the read-back's three-valued verdict: the ref
// provably names exactly this run's attempted snapshot (every field —
// candidate, base, target, digest, start, sources, workers — must match;
// a partial match like candidate-plus-digest alone can never confirm a
// different full snapshot that happens to share them), provably names a
// different snapshot, or is unknown because the read itself failed — a
// timeout or transport error proves nothing about the ref and must never
// be treated as "different".
type progressRefState int

const (
	progressRefUnknown progressRefState = iota
	progressRefAttempt
	progressRefOther
)

func progressRefNamesAttempt(saved, meta protocol.ProgressCommitMeta) bool {
	return saved.Candidate == meta.Candidate && saved.Base == meta.Base &&
		saved.Target == meta.Target && saved.Digest == meta.Digest &&
		saved.Start == meta.Start && slices.Equal(saved.Sources, meta.Sources) &&
		slices.Equal(saved.Workers, meta.Workers)
}

func (t *team) progressRefState(saver protocol.ProgressSaver, repo string, meta protocol.ProgressCommitMeta) progressRefState {
	lctx, lcancel := context.WithTimeout(context.Background(), protocol.GitTransferTimeout)
	defer lcancel()
	saved, _, err := saver.LoadProgress(lctx, repo)
	if err != nil {
		return progressRefUnknown
	}
	if !progressRefNamesAttempt(saved, meta) {
		return progressRefOther
	}
	return progressRefAttempt
}
func (t *team) loadSavedProgress(ctx, parent context.Context) (protocol.ProgressCommitMeta, string, error) {
	fail := func(err error, cause string) (protocol.ProgressCommitMeta, string, error) {
		diag := protocol.DiagnosticTail(t.failureCauseText(cause))
		logCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if parent != nil && parent.Err() == nil {
			logCtx, cancel = context.WithTimeout(parent, 10*time.Second)
			defer cancel()
		}
		t.logBestEffort(logCtx, "team", "system", "failure", "",
			"development progress load failed: "+diag)
		return protocol.ProgressCommitMeta{}, "", &redactedSessionError{
			msg: "team progress load failed: " + diag, err: err,
		}
	}
	if t.progressSaver == nil {
		return fail(errors.New("sink does not support development progress"),
			"development progress loader unavailable")
	}
	lctx, cancel := context.WithTimeout(ctx, protocol.GitTransferTimeout)
	defer cancel()
	meta, version, err := t.progressSaver.LoadProgress(lctx, t.repo)
	if err != nil {
		cause := err.Error()
		return fail(err, cause)
	}
	if err := protocol.ProgressCommitMetaValid(meta); err != nil {
		return fail(err, err.Error())
	}
	head := meta.ResumeHead()
	typ, err := runCmd(lctx, []string{"git", "-C", t.repo, "cat-file", "-t", head}, t.dir, "")
	if err != nil || strings.TrimSpace(typ) != "commit" {
		if err == nil {
			err = fmt.Errorf("resume head %s is not a commit in the claim repository", short(head))
		} else {
			err = fmt.Errorf("resume head %s is not present in the claim repository: %w", short(head), err)
		}
		return fail(err, err.Error())
	}
	return meta, version, nil
}

// ensureProgressLocked creates the claim's serial progress saver once. The
// first claimed snapshot is already server-confirmed, so seeding the saver's
// lastSavedKey keeps an identical cleared/unchanged snapshot from being
// re-uploaded while still allowing a later request to supersede an in-flight
// snapshot (see requestWithGuards). The caller holds t.progressMu.
func (t *team) ensureProgressLocked() *devProgress {
	if t.progress == nil {
		t.progress = newDevProgress(t.progressParent, t, t.progressSaver, t.repo, t.progressExpect)
		if msg := t.initialProgressKeyLocked(); msg != "" {
			t.progress.mu.Lock()
			t.progress.lastSavedKey = msg
			t.progress.mu.Unlock()
		}
	}
	return t.progress
}

func (t *team) initialProgressKeyLocked() string {
	meta := t.progressInitial
	// Only v2 snapshots are deduplicated against the claimed snapshot; v1
	// keeps its historical behaviour of saving the candidate again so the
	// Server receives the current issue digest and candidate binding.
	if meta.Start == "" || protocol.ProgressCommitMetaValid(meta) != nil {
		return ""
	}
	return protocol.ProgressCommitMessage(meta)
}
