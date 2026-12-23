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

	mu           sync.Mutex
	pending      *protocol.ProgressCommitMeta
	pendingKey   string
	lastSavedKey string
	started      chan struct{} // closed when the loop begins the next save attempt
	running      bool
	reporting    bool
	sealing      bool
	timedOut     bool
	wake         chan struct{}
	done         chan struct{}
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
	key := protocol.ProgressCommitMessage(meta)
	meta.Sources = slices.Clone(meta.Sources)
	meta.Workers = slices.Clone(meta.Workers)
	p.mu.Lock()
	if p.sealing || p.ctx.Err() != nil || p.lastSavedKey == key {
		p.mu.Unlock()
		return
	}
	p.pending = &meta
	p.pendingKey = key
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
		p.pending, p.pendingKey = nil, ""
		started := p.started
		p.started = nil
		skip := key == p.lastSavedKey
		if !skip {
			p.running = true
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
		if err == nil {
			p.lastSavedKey = key
		}
		timedOut := p.timedOut
		p.reporting = true
		p.mu.Unlock()
		p.report(meta, err, timedOut)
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

func (p *devProgress) report(meta protocol.ProgressCommitMeta, err error, timedOut bool) {
	if timedOut {
		return
	}
	if err != nil && p.ctx.Err() != nil &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		// The claim was revoked or the save timed out during finalization;
		// the run's own exit and the finalization diagnostic already cover it.
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err != nil {
		cause := protocol.DiagnosticTail(p.t.failureCauseText(err.Error()))
		p.t.logBestEffort(ctx, "team", "system", "note", "",
			fmt.Sprintf("development progress save failed for candidate %s: %s", short(meta.Candidate), cause))
		return
	}
	p.t.logBestEffort(ctx, "team", "system", "note", "",
		fmt.Sprintf("development progress saved for candidate %s on %s", short(meta.Candidate), short(meta.Base)))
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
	t.recordProgress(ctx, cand, target, nil)
}

// A recovered continuation's handback also needs a snapshot before the Lead
// adopts it. Serialize that request with updates from the Lead so a Worker
// finishing alongside integration cannot overwrite the newer candidate.
func (t *team) recordProgress(ctx context.Context, cand, target string, handback *workResult) {
	if t.job.Queue != nil || t.progressSaver == nil {
		return
	}
	t.progressMu.Lock()
	defer t.progressMu.Unlock()
	if t.progressClosed {
		return
	}
	t.mu.Lock()
	parallel := t.progressInitial.Start != ""
	if handback != nil {
		if !parallel {
			t.mu.Unlock()
			return
		}
		cand, target = t.base, t.job.Base
	}
	digest := t.job.Digest
	sources := t.progressSourcesLocked()
	workers, full := t.updateProgressWorkersLocked(handback)
	t.mu.Unlock()
	if full {
		t.note("lead", fmt.Sprintf("development progress holds %d Worker sources; cannot save continuation %s at %s",
			protocol.ProgressMaxSources, workerSourceSelector(handback.origin), handback.head))
	}
	if cand == "" || target == "" || (!parallel && (cand == target || len(sources) == 0)) {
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
	if parallel {
		if cand == t.progressStart && slices.Equal(workers, t.progressInitial.Workers) {
			return
		}
		meta.Start = t.progressStart
		if cand == target {
			meta.Start, meta.Candidate = cand, ""
		}
		meta.Sources = nil
		meta.Workers = workers
	}
	if protocol.ProgressCommitMetaValid(meta) != nil {
		return
	}
	if t.progress == nil {
		t.progress = newDevProgress(t.progressParent, t, t.progressSaver, t.repo, t.progressExpect)
	}
	t.progress.request(meta)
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

// loadSavedProgress reads the latest saved development progress for this
// issue through the optional saver seam. A known progress block whose real
// candidate cannot be read back is a startup failure: the run never falls
// back to an empty or formal starting point and never overwrites the
// existing saved progress.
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

// updateProgressWorkersLocked carries forward every queued v2 source. A
// resumed source keeps its original revisions and handback bit. A successor
// is appended only after its own exact handback has been logged.
func (t *team) updateProgressWorkersLocked(handback *workResult) ([]protocol.ProgressWorker, bool) {
	if t.progressInitial.Start == "" {
		return nil, false
	}
	workers := slices.Clone(t.progressWorkers)
	if workers == nil {
		workers = slices.Clone(t.progressInitial.Workers)
	}
	index := make(map[protocol.WorkerSource]int, len(workers))
	for i, w := range workers {
		index[w.Source()] = i
	}
	add := func(r *workResult) bool {
		source := protocol.WorkerSource{Session: t.session, Member: r.id, Delegation: r.deleg}
		if i, ok := index[source]; ok {
			if r.adoptedAt != "" {
				workers[i].AdoptedBy = r.adoptedAt
			}
			return true
		}
		if len(workers) == protocol.ProgressMaxSources {
			return false
		}
		index[source] = len(workers)
		workers = append(workers, protocol.ProgressWorker{
			Session: source.Session, Member: source.Member, Delegation: source.Delegation,
			Start: r.start, Head: r.head, HandedBack: true, AdoptedBy: r.adoptedAt,
		})
		return true
	}
	for _, r := range t.adopted {
		if r.adoptedAt == "" {
			continue
		}
		if i, ok := index[r.source]; ok {
			workers[i].AdoptedBy = r.adoptedAt
		} else if r.origin.Valid() && !add(&r) {
			// At capacity the actual integration still incorporates the
			// predecessor's Git head. Record that adoption only if its
			// original round had already handed back that exact head.
			if i, ok := index[r.origin]; ok && workers[i].HandedBack && workers[i].AdoptedBy == "" {
				workers[i].AdoptedBy = r.adoptedAt
			}
		}
	}
	full := handback != nil && !add(handback)
	t.progressWorkers = workers
	return workers, full
}
