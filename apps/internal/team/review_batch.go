package team

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// One review batch: the atomic invitation event that opens it, the
// workspace and member each invited reviewer runs under, the parallel
// sessions that record their conclusions into the one shared history, and
// the reporting back to the Lead. The invitation is persisted once, for the
// whole roster, and every reviewer's view is frozen to that common history
// before the first session runs — the reviewers of one batch judge exactly
// the same snapshot and never see a co-member's conclusion of the same
// batch.

// reviewSession is one invited reviewer's prepared run: its slot, its bound
// member and the rendered brief both the invitation and the session carry.
type reviewSession struct {
	slot  reviewerSlot
	m     *member
	brief string
	fresh bool // a new member this run has not registered before
}

// runReviewerRoster prepares every invited reviewer's member and workspace,
// records the Lead's one atomic invitation — validated and persisted before
// any session starts — and then runs the sessions in parallel, each under
// its own member ID with its own independent judgment, recording each
// conclusion as it lands. The invitation event is what makes the formal
// scopes survive a rename, a replacement or a removal: the delivery rule
// reads them from the history, never from the live roster. A failed
// workspace, a failed invitation record or a session failure ends the run
// with the diagnosis and starts no session; an invitation recorded without
// all of its conclusions stays in the history, and the Lead can re-invite
// the review.
func (t *team) runReviewerRoster(ctx context.Context, roster []reviewerSlot, brief, cand, object string) ([]protocol.Review, error) {
	var objectDigest string
	if object != "" {
		// The object is locked once, at the start of the review: the
		// invitation, the briefs and every conclusion bind this digest, and
		// a conclusion over replaced content refuses instead of rebinding.
		d, err := t.resolveArtifact(object)
		if err != nil {
			return nil, t.failf(ctx, "review", "%v", err)
		}
		objectDigest = d
	}
	// An object review has no candidate; the reviewers still get their own
	// readable workspace at the current integrated state.
	wtBase := cand
	if wtBase == "" {
		t.mu.Lock()
		wtBase = t.base
		t.mu.Unlock()
	}
	sessions := make([]reviewSession, 0, len(roster))
	// #824: the brief carries the bounded execution facts the program
	// observed, snapshot once here so every invited reviewer of the batch
	// judges the same window — frozen at invitation time like the history
	// view. An empty window leaves the brief unchanged.
	// #828: the brief also carries the bounded cross-platform re-verify
	// outcomes this Team received, re-checked against the claim's current
	// candidate so a record captured before an integration never reads as
	// current evidence for the candidate under review; untested and unknown
	// render explicitly as untested.
	observations := t.execObservations()
	base, _ := t.bindingContext()
	execNotes := projectTestHandoffNotes(t.projectCheckObservations(), cand, base) + execHandoffNotes(observations) +
		platformVerifyHandoffNotes(t.recheckPlatformVerifyEvidence(t.platformVerifyEvidenceSnapshot()))
	for _, s := range roster {
		m, fresh := t.memberFor(s, brief, object, objectDigest)
		wt, err := t.worktree(ctx, wtBase, s.id)
		if err != nil {
			return nil, t.failf(ctx, "review", "workspace for reviewer %s: %v", s.id, err)
		}
		m.wt = wt
		sessions = append(sessions, reviewSession{slot: s, m: m, brief: reviewerBrief(brief, s, object, objectDigest) + execNotes, fresh: fresh})
	}
	// One atomic invitation event opens the whole batch before any session
	// starts: it is validated against the record contract, persisted once,
	// and every invited reviewer is bound to its round.
	if roster[0].invited {
		if err := t.inviteRoster(ctx, sessions, brief, cand, object, objectDigest); err != nil {
			return nil, err
		}
	}
	// #618: the batch is now open and its sessions will start — one
	// fixed-kind milestone event records that a formal review began, so
	// the Server's progress projection can show it without parsing any
	// wording. The invitation's own facts live in the decision record;
	// this event carries none of them. A failed write stays silent, like
	// every other progress observation.
	_ = t.logf(ctx, "lead", "lead", "review_invite", "", "review batch opened")
	// Freeze the common invitation-time history into every reviewer's view
	// before any session runs: the reviewers of one batch judge exactly
	// this snapshot, so no reviewer ever sees a conclusion a co-member
	// landed after the invitation, whichever session records first. The
	// default single reviewer freezes its view when its own session starts.
	// The whole roster registers in one step, right before the sessions
	// start: a member still answering an earlier turn is never re-bound —
	// a live session could otherwise speak for the invited reviewer — so
	// the run refuses with the diagnosis instead of starting any session.
	t.mu.Lock()
	var view []protocol.Review
	if roster[0].invited {
		view = append([]protocol.Review(nil), t.rounds...)
	}
	var live string
	for i := range sessions {
		if t.busy[sessions[i].slot.id] {
			live = sessions[i].slot.id
			break
		}
	}
	if live != "" {
		t.mu.Unlock()
		return nil, t.failf(ctx, "review", "reviewer %s is still answering an earlier turn; a roster never runs over a live session — let it conclude or stop it, then request the review again", live)
	}
	for i := range sessions {
		ss := &sessions[i]
		if view != nil {
			ss.m.view = view
		}
		ss.m.invite = ss.slot.invite
		t.interruptBoardLocked(ss.slot.id)
		t.members[ss.slot.id] = ss.m
		if ss.fresh {
			t.initGroupHistoryForNewcomerLocked(ss.m)
		}
		if !slices.Contains(t.revOrder, ss.slot.id) {
			t.revOrder = append(t.revOrder, ss.slot.id)
		}
		t.busy[ss.slot.id] = true
		ss.m.running = true
	}
	t.mu.Unlock()
	// Bind the roster before any reviewer session starts: the synchronous
	// push names every reviewer in the Server's board binding, so a
	// dynamically invited reviewer's first read is already bound. A failed
	// push fails the run like a failed claim renewal — no session starts
	// unbound.
	if err := t.syncBinding(ctx); err != nil {
		return nil, t.failf(ctx, "review", "%v", err)
	}
	for _, ss := range sessions {
		if !ss.fresh {
			continue // the identity was already logged when the member started
		}
		_ = t.logIdentity(ctx, ss.m) // failures are kept in t.logErr and end the run
	}
	// Every invited reviewer launch is part of the approval's mandatory
	// review evidence. Register each session's first launch identity before
	// any session starts so an early approval from one parallel reviewer
	// already covers the launches of its co-members; actual startLaunch
	// records fallback attempts and deduplicates the first one.
	if t.launch != nil {
		inst := t.journalInstance()
		t.mu.Lock()
		for _, ss := range sessions {
			t.addReviewLaunchLocked(LaunchIdent{
				Session: t.session, Member: ss.slot.id, Deleg: ss.m.deleg,
				Launch: ss.m.launchSeq + 1, Attempt: 1, Inst: inst,
			})
		}
		t.mu.Unlock()
	}
	defer func() {
		t.mu.Lock()
		for _, ss := range sessions {
			delete(t.busy, ss.slot.id)
			if cur := t.members[ss.slot.id]; cur == ss.m {
				cur.running = false
			}
		}
		t.mu.Unlock()
	}()
	recs := make([]protocol.Review, len(sessions))
	errs := make([]error, len(sessions))
	var wg sync.WaitGroup
	for i, ss := range sessions {
		wg.Add(1)
		go func(i int, ss reviewSession) {
			defer wg.Done()
			rec, recorded, err := t.reviewerSession(ctx, ss.m, ss.brief, cand)
			if err != nil {
				errs[i] = err
				return
			}
			if recorded {
				recs[i] = rec
			}
		}(i, ss)
	}
	stopDialogue := t.watchReviewDialogue(ctx, brief, cand)
	wg.Wait()
	stopDialogue()
	for i, ss := range sessions {
		if errs[i] != nil {
			return nil, t.failf(ctx, "review", "reviewer %s: %v", ss.slot.id, errs[i])
		}
	}
	var out []protocol.Review
	for _, r := range recs {
		if r.Decision != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

// memberFor binds one invited reviewer's member. Every review runs on a
// fresh member object: a re-invited identity's earlier member can still be
// referenced by an in-flight reply turn, a member query or a logged prompt,
// so this run never mutates it mid-flight. The new member inherits only the
// frozen identity — the professional definition snapshot and its resolved
// command — and the artifact archive the member published, then takes the
// new invitation's organization: kind, formal scope, object and brief.
// Validation has already rejected any expertise swap and any crossing into
// the worker role under the same id, while the organizational kind stays the
// Lead's free choice per review — a formal scope an earlier invitation
// recorded lives in the history, not in the member's kind. Everything
// per-round — conversation, frozen view, progress — belongs to the earlier
// batch and starts empty here, and nothing is written into the shared team
// state until the roster registers under the lock right before the sessions
// start; a member still answering is refused there, so an in-flight session
// can never be made to speak for the invited reviewer. The second return
// reports whether this is a member id the run has not registered before.
func (t *team) memberFor(s reviewerSlot, brief, object, objectDigest string) (*member, bool) {
	t.mu.Lock()
	prior := t.members[s.id]
	var prof *specialist
	var argv []string
	var archived map[string]string
	var launchSeq int
	var lastLaunch launchRef
	if prior != nil {
		// The frozen identity and the published artifacts are inherited as
		// copies: the earlier member object stays untouched for whatever
		// still reads it.
		prof, argv = prior.prof, prior.argv
		// #784: the launch sequence is per actual member identity across the
		// whole run, not per member object. A reconstruction that dropped it
		// would re-derive an earlier round's archive identities and collide
		// with the already-archived evidence of the same member.
		launchSeq, lastLaunch = prior.launchSeq, prior.lastLaunch
		for k, v := range prior.archived {
			if archived == nil {
				archived = make(map[string]string, len(prior.archived))
			}
			archived[k] = v
		}
	}
	t.mu.Unlock()
	m := bindMember(s.id, "reviewer", brief, t.binds)
	if prior != nil {
		m.prof, m.argv = prof, argv
		m.archived = archived
		m.launchSeq, m.lastLaunch = launchSeq, lastLaunch
	}
	if s.sp != nil {
		m.prof, m.argv = s.sp, s.argv
	}
	m.kind, m.mustObject, m.mustObjectDigest, m.assigned = s.kind, object, objectDigest, s.scope
	return m, prior == nil
}

// inviteRoster records the Lead's one atomic invitation event for the whole
// roster — before any session starts — and binds every invited reviewer to
// it. The event states no judgment: its assignments freeze, per reviewer,
// the member id, the frozen definition and version, the organizational kind
// and the formal scope, and the event binds the exact candidate context or
// the archived object with its digest, so the Server can hold every
// conclusion of the batch to exactly this organization. A failed record
// ends the run: the review organization must live in the recorded history
// before any session starts.
func (t *team) inviteRoster(ctx context.Context, sessions []reviewSession, brief, cand, object, objectDigest string) error {
	rec := protocol.Review{
		Decision: protocol.DecisionInvite,
		Message:  inviteBrief(brief, object),
		Head:     cand, Base: t.job.Base, Digest: t.job.Digest,
		Object: object, ObjectDigest: objectDigest,
	}
	t.mu.Lock()
	rec.Round = len(t.rounds) + 1
	t.mu.Unlock()
	for _, ss := range sessions {
		defID, ver := reviewerIdentity(ss.m)
		rec.Assignments = append(rec.Assignments, protocol.ReviewAssignment{
			Member: ss.slot.id, Reviewer: defID, Guidance: ver,
			Kind: ss.slot.kind, Scope: ss.slot.scope,
		})
	}
	if err := rec.Validate(); err != nil {
		return t.failf(ctx, "review", "invitation: %v", err)
	}
	t.recMu.Lock()
	gap := t.reconcilePendingLocked(ctx)
	var recovered bool
	var err error
	if !gap {
		t.mu.Lock()
		rec.Round = len(t.rounds) + 1
		t.mu.Unlock()
		recovered, err = t.persistRoundConfirmed(ctx, rec)
		if err == nil {
			t.trackRound(rec)
			for i := range sessions {
				sessions[i].slot.invite = rec.Round
				sessions[i].m.invite = rec.Round
				// The invitation state, per invited reviewer: the round it answers,
				// its kind and scope, and the candidate or object it binds — so a
				// re-review invitation is one queryable state change per reviewer,
				// paired with the sessions and conclusions that followed it.
				t.emitLifecycle(sessions[i].m, "invited", "", map[string]string{
					"bodies/round.txt":         fmt.Sprintf("%d", rec.Round),
					"bodies/kind.txt":          sessions[i].slot.kind,
					"bodies/scope.txt":         sessions[i].slot.scope,
					"bodies/candidate.txt":     cand,
					"bodies/object_digest.txt": objectDigest,
				})
			}
		} else {
			t.markReviewGap(rec, err)
		}
	}
	t.recMu.Unlock()
	if gap {
		return t.failf(ctx, "review", "the invitation of the review roster must not skip an earlier review record of this claim that could not be confirmed; the review organization never starts over an unwritten round, and the next claim reads the Server's records back")
	}
	if err != nil {
		return t.failf(ctx, "review", "the invitation of the review roster (round %d) could not be recorded (%s); the review organization must live in the recorded history before any session starts, and the next claim reads the Server's records back", rec.Round, protocol.Diagnostic(err.Error()))
	}
	if recovered {
		t.noteRecoveredRecord(ctx, rec)
	}
	return nil
}

// conclusionOf finds one reviewer's recorded conclusion by its member ID.
func conclusionOf(recs []protocol.Review, memberID string) (protocol.Review, bool) {
	for _, r := range recs {
		if r.Member == memberID {
			return r, true
		}
	}
	return protocol.Review{}, false
}

// roundsSnapshot copies the recorded review history under the lock.
func (t *team) roundsSnapshot() []protocol.Review {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]protocol.Review(nil), t.rounds...)
}

// bindingContext copies the candidate context every readiness computation
// binds to: the baseline and issue version the run's records bind.
func (t *team) bindingContext() (string, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.job.Base, t.job.Digest
}

// reviewGapFailed reports whether a conclusion of this claim could not be
// recorded: such a gap blocks delivery — nothing publishes or carries over
// an unwritten round — and a later formal conclusion fails the run.
func (t *team) reviewGapFailed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.unrecorded
}

// noteConclusion reports one recorded conclusion to the Lead. An approval of
// a named object is a partial pass that never publishes; every other
// non-approval returns to the Lead. The default reviewer keeps the
// historical wording; an invited reviewer's own member ID prefixes the note.
func (t *team) noteConclusion(ctx context.Context, s reviewerSlot, rec protocol.Review, cand string) {
	name := ""
	if s.id != "review" {
		name = s.id + " "
	}
	kind := ""
	if s.kind != "" {
		kind = s.kind + " "
	}
	// The recorded conclusion's event links this member instance to the
	// formal round it just recorded (the record is already persisted here),
	// so the Server's projection attributes the round to the reviewer that
	// made it — by session and member id, never by name or wording.
	_ = t.logEvent(ctx, protocol.Event{Agent: s.id, Role: "reviewer", Kind: "decision",
		Text: rec.Decision + ": " + rec.Message, ReviewRound: rec.Round})
	t.mu.Lock()
	t.lastReview = fmt.Sprintf("%sreviewer %s%s: %s", name, kind, rec.Decision, rec.Message)
	if cand != "" {
		t.lastReview += fmt.Sprintf(" (candidate %s)", short(cand))
	}
	t.mu.Unlock()
	switch {
	case rec.Decision == "approve" && rec.Object != "":
		if cand != "" {
			t.note("lead", fmt.Sprintf("%sReviewer approved object %s (round %d): a partial pass of the named object only. The candidate %s still needs a formal approval before delivery.", name, rec.Object, rec.Round, short(cand)))
		} else {
			t.note("lead", fmt.Sprintf("%sReviewer approved object %s (round %d): a partial pass of the named object only.", name, rec.Object, rec.Round))
		}
	case rec.Decision == "approve":
		// The delivery decision is computed once every invited reviewer has
		// concluded; this note is informational here.
		t.note("lead", fmt.Sprintf("%sreviewer approved (round %d): %s", name, rec.Round, rec.Message))
	default:
		t.note("lead", fmt.Sprintf("%sreviewer %s: %s", name, rec.Decision, rec.Message))
	}
}

// reviewerSession runs one invited reviewer's formal session: it keeps
// calling the model until a formal decision arrives, then builds, persists
// and tracks the record inside the formal tool call (the acceptance
// boundary). The session judges the view frozen before the sessions
// started — the invitation-time snapshot — so a reviewer never sees a
// conclusion a co-member landed after the invitation. The gap check, the
// record build (round number and finding-ID allocation), the persist and
// the tracker update run in one serial section across the parallel
// sessions, so the round numbering, the Server's history and the finding
// tracker stay exactly what was persisted — two reviewers can never claim
// the same round or duplicate a finding ID, and neither their recording
// order nor anything else about it biases the unit's verdict. A session
// failure fails the run; a conclusion whose record did not land notes the
// visible gap and returns without one.
func (t *team) reviewerSession(ctx context.Context, m *member, brief, cand string) (protocol.Review, bool, error) {
	// The invited reviewers' views were frozen before the sessions started;
	// only the default single reviewer freezes its view here, when its own
	// session starts.
	t.mu.Lock()
	if m.view == nil {
		m.view = append([]protocol.Review(nil), t.rounds...)
	}
	t.mu.Unlock()
	for {
		o, err := t.call(ctx, m, t.drain(m.id), brief, cand, false)
		if err != nil {
			// t.call already fired the shared wait decision for a typed
			// transient cause; the session failure unwinds the review and
			// the run converts at its single wait exit.
			return protocol.Review{}, false, fmt.Errorf("turn: %w", err)
		}
		switch o.Action {
		case "approve", "changes", "wait":
			// The formal conclusion's acceptance boundary is the tool call:
			// build, Server-confirmed persistence and tracker update ran
			// there under the serial section. This session only hands the
			// confirmed record back, or ends without one after the gap was
			// exposed; it never re-writes or recovers from process memory.
			if o.recordGap != nil {
				return protocol.Review{}, false, o.recordGap
			}
			if o.recordErr != nil {
				return protocol.Review{}, false, nil
			}
			if o.recorded == nil {
				return protocol.Review{}, false, fmt.Errorf("record %s: formal conclusion was not recorded", o.Action)
			}
			return *o.recorded, true, nil
		default:
			continue
		}
	}
}
