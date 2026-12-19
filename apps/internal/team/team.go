// Package team implements the standalone execution team: a Lead model that
// assigns workers in isolated git worktrees, integrates their commits and
// submits the candidate to an independent reviewer, publishing an approved
// candidate to the job's stable branch via a compare-and-swap update-ref.
//
// A model speaks freely on stdout. Only its scoped tools request operations.
package team

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	textBound   = 8 << 10 // sink payload bound per event (except model logs)
	histCap     = 24      // per-member context bound (lines)
	defTimeout  = 10 * time.Minute
	commentPoll = 10 * time.Second
)

// modelLogChunk splits oversized model_in/model_out log events; the sink
// transport limit is 16 MiB per event.
var modelLogChunk = 8 << 20

type msg struct {
	From string `json:"from"`
	Text string `json:"text"`
}

type assignment struct {
	ID         string `json:"id"`
	Task       string `json:"task"`
	Specialist string `json:"specialist,omitempty"` // definition ID a NEW member runs with
}

type operation struct {
	Action      string       `json:"-"`
	Assignments []assignment `json:"assignments"`
	Spec        string       `json:"spec"`
	Summary     string       `json:"summary"`
	Message     string       `json:"message"`
	To          string       `json:"to"`
	Integrate   []string     `json:"integrate"`
	// ProposedTitle/ProposedBody extend cv_needs_input with a concrete Issue
	// body correction. The Team records the proposal with the Server, bound
	// to the claimed issue version, before asking the human.
	ProposedTitle string `json:"proposed_title"`
	ProposedBody  string `json:"proposed_body"`
	// Carry repeats the reviewer's standing approval after pure progress
	// inquiries instead of starting a new review. The program honours it
	// only while the approved round is completely unchanged.
	Carry bool `json:"carry"`
	// The structured review contract: what this review actually covered,
	// the acceptance situation, the verification basis, the architecture
	// judgment, the reviewed object when no Git diff names it, and the
	// tracked findings this round judges. Everything except the findings'
	// own contract is optional, so a minimal decision stays natural.
	Scope        string             `json:"scope"`
	Acceptance   string             `json:"acceptance"`
	Evidence     string             `json:"evidence"`
	Architecture string             `json:"architecture"`
	Object       string             `json:"object"`
	ObjectDigest string             `json:"object_digest"`
	Findings     []protocol.Finding `json:"findings"`
	// lockedDigest is the object digest the program resolved when the tool
	// accepted this handoff. It is never model input: the record must bind
	// exactly the archived content the judgment was stated over, so an
	// object republished under the same name before the record is built is
	// refused instead of silently rebound.
	lockedDigest string `json:"-"`
}

type member struct {
	id, role string
	task     string
	progress []string
	archived map[string]string // last published digest by shared filename
	argv     []string
	prof     *specialist // professional definition snapshot bound at creation
	stopped  bool        // withdrawn by the Lead; its inbox is closed
	running  bool        // inside a formal model session, past the capacity wait
	wt       string
	start    string // real base of the member's worktree
	hist     []string
	stop     context.CancelFunc
}

type workResult struct {
	id      string
	base    string // worktree base the worker worked on
	summary string
	commits []string
	adopted bool // selected by the Lead and copied into t.adopted
	err     error
}

type team struct {
	job        protocol.Job
	models     protocol.Models
	binds      map[string]*roleBinding // per-role frozen definition snapshot and resolved command
	skills     map[string][]skill      // shared skill cache: one read per definition per run
	specs      map[string]boundWorker  // Lead-chosen definitions resolved so far (Lead goroutine only)
	dir        string
	sink       protocol.Sink
	repo       string
	base       string // current assignment/integration base (advances after rework)
	branch     string
	checksDesc string
	oldRef     string // expected task branch tip before publication

	approval    *roundBinding    // the reviewer's standing approve of one exact round
	approvalMsg string           // the approval message that approval carries
	approvalRec *protocol.Review // the approving round's full record
	passed      *roundBinding    // the round the configured checks last passed on

	mu         sync.Mutex
	members    map[string]*member
	inbox      map[string][]msg
	busy       map[string]bool // member currently inside a model session
	spec       string          // applicable plan, bound to the current issue version
	priorSpec  string          // plan recorded for an older issue version: context only
	wts        []string
	res        map[string]*workResult
	order      []string
	seen       map[string]string // digested user comment ID -> text (Lead goroutine only)
	adopted    []workResult      // integrated worker contributions, provenance kept
	lastReview string            // most recent reviewer decision, shown on rework reviews
	rounds     []protocol.Review // the issue's recorded review history, oldest first
	unrecorded bool              // a conclusion this claim made failed to reach the Server
	evSeq      int
	logErr     error

	wctx   context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	sem    chan struct{} // global MaxWorkers cap across all spawns
	wake   chan struct{}
	active int
}

// Run executes one job with a fresh team. dir is private scratch space; the
// parent retains the process across hot upgrades, so Run leaves no state
// behind beyond the published branch and the sink log.
func Run(ctx context.Context, job protocol.Job, models protocol.Models, dir string, sink protocol.Sink) (res protocol.Result, err error) {
	if sink == nil {
		return protocol.Result{}, fmt.Errorf("team: nil sink")
	}
	if _, err := os.Stat(filepath.Join(job.Project.Path, ".git")); err != nil {
		return protocol.Result{}, fmt.Errorf("team: project %s: %v", job.Project.Path, err)
	}
	if job.Base == "" && job.Head == "" {
		return protocol.Result{}, fmt.Errorf("team: job has no base or head")
	}
	branch := job.Branch
	if branch == "" {
		branch = "clickvibe/" + hexID(6)
	}
	if !strings.HasPrefix(branch, "clickvibe/") {
		return protocol.Result{}, fmt.Errorf("team: branch %q is not a clickvibe/ branch", branch)
	}
	if branch == job.Project.Base || slices.Contains(job.Project.ProtectedBranches, branch) {
		return protocol.Result{}, fmt.Errorf("team: refusing protected branch %s", branch)
	}
	t := &team{
		job: job, models: models, dir: dir, sink: sink, repo: job.Project.Path,
		base: job.Head, branch: branch,
		members: map[string]*member{}, inbox: map[string][]msg{},
		busy: map[string]bool{}, res: map[string]*workResult{},
		skills: map[string][]skill{}, specs: map[string]boundWorker{},
		wake: make(chan struct{}, 1),
	}
	// Freeze, once for this run, what each role runs with: the professional
	// definition snapshot and the resolved command. Conflicts, missing skill
	// files and over-broad allowlists fail here with a diagnosis, before any
	// member, worktree or log event exists.
	binds, err := bindRoles(models, t.skills)
	if err != nil {
		return protocol.Result{}, err
	}
	t.binds = binds
	t.wctx, t.cancel = context.WithCancel(ctx)
	if models.MaxWorkers > 0 {
		t.sem = make(chan struct{}, models.MaxWorkers)
	}
	// A new process taking over keeps the plan recorded for this exact issue
	// version applicable: only an exact digest match counts. A plan with a
	// missing or mismatched digest — recorded for another version, or by an
	// older server — is context only: it never satisfies require_spec, and a
	// fresh plan must be recorded before review.
	if job.Spec != "" {
		if job.SpecDigest == job.Digest {
			t.spec = job.Spec
		} else {
			t.priorSpec = job.Spec
		}
	}
	if t.base == "" {
		t.base = job.Base
	}
	// Restore the issue's review history: exactly the conclusions the
	// Server holds for this issue. A handoff from an older Server that kept
	// no history stays context in the prompts — it is never fabricated into
	// a round, so the recorded numbering stays consecutive and the next
	// record continues it. It informs independent judgment; it never
	// authorizes anything.
	t.rounds = append([]protocol.Review(nil), job.Rounds...)
	// Capture the expected local branch state up front: a branch that exists
	// without a matching job.Head is stale and must never be overwritten.
	old, err := revParse(ctx, t.repo, "refs/heads/"+branch)
	if err != nil {
		return protocol.Result{}, fmt.Errorf("team: inspect branch %s: %v", branch, err)
	}
	t.oldRef = old
	if old != "" && old != job.Head {
		return protocol.Result{}, fmt.Errorf("team: stale branch %s at %s, expected %q; refusing to run", branch, short(old), job.Head)
	}
	defer func() {
		t.cancel()
		t.wg.Wait() // join running workers before cleanup
		t.flushInboxes(context.Background())
		t.cleanup(context.Background())
		// Drop only the unchanged starting point that we created. A prior
		// candidate or a branch moved by another process must survive.
		if res.Status != "ready" && job.Head == "" && t.oldRef != "" {
			runCmd(context.Background(), []string{"git", "-C", t.repo, "update-ref", "-d", "refs/heads/" + branch, t.oldRef}, dir, "")
		}
		// Only a Lead turn that formally digested new feedback confirms it.
		// Workers are joined above, so t.job.Feedback is settled to read.
		if err == nil {
			err = t.firstLogErr()
		}
		if err == nil && t.job.Feedback != job.Feedback {
			res.FeedbackDigest = protocol.FeedbackDigest(t.job.Feedback)
		}
	}()
	// A resumed candidate may predate this claim's target branch.
	if job.Head != "" && job.Base != "" && job.Head != job.Base {
		head, err := integrate(ctx, t.repo, t.dir, job.Head, []string{job.Base})
		switch {
		case errors.Is(err, errConflict):
			t.note("lead", err.Error())
		case err != nil:
			return protocol.Result{}, t.failf(ctx, "team", "%v", err)
		case head != job.Head:
			t.base = head
			if err := t.logf(ctx, "team", "system", "candidate", "", head); err != nil {
				return protocol.Result{}, err
			}
		}
	}
	if len(t.binds["lead"].argv) == 0 {
		return protocol.Result{}, t.failf(ctx, "lead", "no lead model configured")
	}
	lead := bindMember("lead", "lead", t.job.Issue.Title, t.binds)
	leadWt, err := t.worktree(ctx, t.base, "lead")
	if err != nil {
		return protocol.Result{}, t.failf(ctx, "lead", "worktree: %v", err)
	}
	lead.wt = leadWt
	t.mu.Lock()
	t.members["lead"] = lead
	t.mu.Unlock()
	// The run only exists once the Lead workspace does; a worktree failure
	// above must leave no start event behind.
	if err := t.logf(ctx, "team", "system", "start", "", branch+" "+t.base); err != nil {
		return protocol.Result{}, err
	}
	_ = t.logIdentity(ctx, lead) // a failed write is kept in t.logErr and ends the run
	for {
		// Pull the latest comments before each formal turn; t.call carries the
		// full transcript in the prompt. A failed read stops the run before any
		// model call so unseen human input is never silently ignored.
		if err := t.absorbComments(ctx); err != nil {
			return protocol.Result{}, t.failf(ctx, "lead", "read comments: %s", protocol.Diagnostic(err.Error()))
		}
		// Observe the platform before each Lead turn: a confirmed correction
		// or a direct platform edit must reach the Lead as the current body,
		// so work is never dispatched against a replaced version. A failed
		// read is noted (sanitized) and the turn proceeds on the adopted
		// version; the review and report gates still refuse stale actions.
		if _, err := t.observeIssue(ctx); err != nil {
			t.note("lead", "current issue read failed, retrying: "+protocol.Diagnostic(err.Error()))
		}
		in := t.drain("lead")
		out, err := t.call(ctx, lead, in, "", "", false)
		if err != nil {
			return protocol.Result{}, t.failf(ctx, "lead", "lead turn: %v", err)
		}
		if spec := strings.TrimSpace(out.Spec); spec != "" {
			// Persist the plan for the exact version the Lead actually saw
			// before further work: a new process taking over must find the
			// same applicable spec for that version. The Server verifies the
			// version against the platform's current one; a moved version
			// fails the run with a bounded cause instead of misbinding the
			// plan. A failed write stops the run instead of losing the plan.
			if err := t.sink.Spec(ctx, t.job.Digest, spec); err != nil {
				return protocol.Result{}, t.failf(ctx, "lead", "record spec: %s", protocol.Diagnostic(err.Error()))
			}
			t.mu.Lock()
			t.spec, t.priorSpec = spec, ""
			// A changed plan voids the standing approval at this moment, so
			// re-recording the earlier plan text cannot revive it.
			t.invalidateApproval()
			t.mu.Unlock()
			if err := t.logf(ctx, "lead", "lead", "decision", "", "spec recorded"); err != nil {
				return protocol.Result{}, err
			}
		}
		if out.Action == "review" && t.job.Project.RequireSpec && t.spec == "" {
			t.note("lead", "Supply the required implementation plan in the spec argument of cv_review.")
			continue
		}
		switch out.Action {
		case "assign":
			if err := t.assign(ctx, out); err != nil {
				return protocol.Result{}, err
			}
		case "stop":
			t.mu.Lock()
			member := t.members[out.To]
			if member != nil && member.role == "worker" {
				if t.busy[out.To] && member.stop != nil {
					member.stop()
					member.stop = nil
				}
				member.stopped = true
				// Withdraw any pending result, with or without commits.
				delete(t.res, out.To)
				// Drop undelivered messages too: the inbox is closed from here
				// on, so a revival under the same ID starts clean instead of
				// replaying instructions meant for the withdrawn round.
				delete(t.inbox, out.To)
			}
			t.mu.Unlock()
			t.logf(ctx, "lead", "lead", "stop", out.To, out.Summary)
		case "wait":
			t.waitWorkers(ctx, false)
		case "integrate", "review":
			if out.Action == "review" && out.Integrate == nil && t.waitWorkers(ctx, true) {
				// Fresh human input arrived while waiting: the Lead reads it
				// in the next turn; the review is not started over it.
				continue
			}
			if out.Action == "review" {
				// Never bind a review to a stale version: reconcile with the
				// platform first. A read failure skips this attempt with a
				// bounded cause; a semantic change sends the note back to
				// the Lead instead of starting a review over old materials.
				if err := t.reviewGate(ctx); err != nil {
					t.note("lead", err.Error())
					continue
				}
			}
			res, done, err := t.integrateResults(ctx, out)
			if err != nil {
				return protocol.Result{}, err
			}
			if done {
				return res, nil
			}
		case "needs_input":
			// Ask the human on the comment channel and keep the whole team and
			// workspace alive until a user comment arrives. A transient
			// read failure while waiting does not end the claim.
			prop := protocol.Proposal{Digest: t.job.Digest, Title: out.ProposedTitle, Body: out.ProposedBody, Reason: out.Summary}
			text := out.Summary
			if out.ProposedBody != "" || out.ProposedTitle != "" {
				// Record the proposal before asking: a question that promises a
				// body change without a verifiable proposal behind it would
				// invite a confirmation the Server cannot honour.
				if err := t.sink.Propose(ctx, prop); err != nil {
					return protocol.Result{}, t.failf(ctx, "lead", "propose body: %s", protocol.Diagnostic(err.Error()))
				}
				text += "\n\n" + proposalText(prop)
			}
			q := protocol.Comment{RequestID: rand.Text(), Role: "lead", Text: text, NeedsInput: true}
			if err := t.sink.Comment(ctx, q); err != nil {
				return protocol.Result{}, t.failf(ctx, "lead", "post comment: %s", protocol.Diagnostic(err.Error()))
			}
			if err := t.logf(ctx, "lead", "lead", "decision", "", "needs_input: "+out.Summary); err != nil {
				return protocol.Result{}, err
			}
			woken, err := t.awaitReply(ctx)
			if err != nil {
				// The wait only ends early on cancellation, not a model failure.
				return protocol.Result{}, err
			}
			// A reply can also be a native Issue comment or a direct platform
			// edit, outside the connectors.
			answered := "Human reply received"
			if woken != "reply" {
				answered = "The Issue changed on the platform; ending the wait"
			}
			if err := t.logf(ctx, "lead", "lead", "answered", q.RequestID, answered); err != nil {
				return protocol.Result{}, err
			}
		case "no_changes":
			previous := lead.wt
			if err := t.syncLead(ctx, lead, t.base); err != nil {
				return protocol.Result{}, t.failf(ctx, "lead", "restore original checkout: %v", err)
			}
			if lead.wt != previous {
				t.note("lead", "Verify the original revision before declaring no changes. Delegate any durable edits to a Worker.")
				continue
			}
			if t.base != t.job.Base && t.ensureNetChange(ctx, t.base) == nil {
				t.note("lead", "Your integrated changes have not been reviewed or delivered. Request review when ready, or report what still needs human input.")
				continue
			}
			// Do not exit over unseen or edited human input: let the Lead
			// digest it first (the check itself never marks anything read).
			if fresh, err := t.humanUpdated(ctx); err != nil {
				return protocol.Result{}, t.failf(ctx, "lead", "read comments: %s", protocol.Diagnostic(err.Error()))
			} else if fresh {
				t.note("lead", "New human comments arrived; handle them before reporting no changes.")
				continue
			}
			// The report must answer the current requirements, not the ones
			// this run claimed: a platform change suspends it until the Lead
			// has judged the change note in the next turn.
			if changed, err := t.observeIssue(ctx); err != nil {
				return protocol.Result{}, t.failf(ctx, "lead", "read current issue: %s", protocol.Diagnostic(err.Error()))
			} else if changed {
				continue
			}
			return protocol.Result{Status: "no_changes", Summary: out.Summary, Spec: t.spec}, t.logf(ctx, "lead", "lead", "decision", "", "no_changes: "+out.Summary)

		}
	}
}

// discussionNotice opens a reply-only round: no formal decisions or edits,
// answering through cv_talk.
const discussionNotice = "You are participating in a private discussion. You can use cv_talk to reply. No formal decisions or edits."

// freshUser reports whether any user comment in cs is new or was edited
// relative to the Lead's digested map. The Lead's own questions and other
// assistant comments never count.
func freshUser(cs []protocol.Comment, seen map[string]string) bool {
	for _, c := range cs {
		if c.Role != "user" {
			continue
		}
		if old, ok := seen[c.ID]; !ok || old != c.Text {
			return true
		}
	}
	return false
}

// absorbComments reads the comment channel at the start of each Lead turn
// and digests it: every current user comment (ID -> text) is recorded, and
// new or edited ones are announced to the Lead as system notes in the same
// critical section that refreshes the shared transcript. The user text is
// never duplicated into the inbox — the transcript already carries it.
func (t *team) absorbComments(ctx context.Context) error {
	cs, err := t.sink.Comments(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]string, len(t.seen))
	var unread []msg
	for i, c := range cs {
		if c.Role != "user" {
			continue
		}
		if old, ok := t.seen[c.ID]; t.seen != nil && (!ok || old != c.Text) {
			unread = append(unread, msg{From: "system", Text: fmt.Sprintf("Feedback entry %d is a new or edited user message.", i+1)})
		}
		seen[c.ID] = c.Text
	}
	t.mu.Lock()
	t.seen = seen
	t.job.Feedback = protocol.Transcript(cs)
	if len(unread) > 0 {
		t.inbox["lead"] = append(t.inbox["lead"], unread...)
	}
	t.mu.Unlock()
	return nil
}

// humanUpdated checks the comment channel without digesting it. If a user
// comment is new or was edited since the Lead last read, it reports fresh
// and leaves t.seen untouched. Otherwise it refreshes the shared transcript
// once (under t.mu) so a Lead question followed by a review still sees the
// current summary at delivery time.
func (t *team) humanUpdated(ctx context.Context) (bool, error) {
	cs, err := t.sink.Comments(ctx)
	if err != nil {
		return false, err
	}
	if freshUser(cs, t.seen) {
		return true, nil
	}
	t.mu.Lock()
	t.job.Feedback = protocol.Transcript(cs)
	t.mu.Unlock()
	return false, nil
}

// awaitReply blocks after cv_needs_input until the wait can end: a new or
// edited user comment, or a platform edit of the issue itself (a human
// working directly on the tracker instead of the thread). The first read is
// immediate, so a reply posted right after the question never incurs a wait.
// It returns "reply" or "issue" for what ended the wait. Transient read
// failures are tolerated indefinitely; only the first consecutive failure
// is noted (sanitized) per channel. A successful read resets the note.
// Context cancellation or a canceled channel returns immediately.
func (t *team) awaitReply(ctx context.Context) (string, error) {
	noted := false
	issueNoted := false
	for {
		cs, err := t.sink.Comments(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return "", err
			}
			if !noted {
				noted = true
				t.note("lead", "comment channel read failed, retrying: "+protocol.Diagnostic(err.Error()))
			}
		} else {
			noted = false
			if freshUser(cs, t.seen) {
				return "reply", nil
			}
		}
		if kind, err := t.observeIssue(ctx); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return "", err
			}
			if !issueNoted {
				issueNoted = true
				t.note("lead", "current issue read failed, retrying: "+protocol.Diagnostic(err.Error()))
			}
		} else {
			issueNoted = false
			if kind {
				return "issue", nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(commentPoll):
		}
	}
}

var errStoppedQueued = errors.New("stopped before start")

func validWorkerID(id string) bool {
	return protocol.ValidID(id)
}

// rejectSpecialist notes and reports a definition the Lead named that cannot
// run a new worker member: unknown ID, unreadable skill file or an allowlist
// the worker role can never satisfy. The resolution goes through the run's
// cache, so validation and the roster build parse each definition once and a
// repeated attempt reproduces the same diagnosis without re-reading files.
func (t *team) rejectSpecialist(workerID, specID string) bool {
	_, _, err := t.bindWorkerSpecialist(specID)
	if err == nil {
		return false
	}
	t.note("lead", fmt.Sprintf("rejected worker id %q: %v", workerID, err))
	return true
}

// specialtyChanged reports whether the assignment explicitly changes an
// existing member's professional identity. A member ID stays with one
// specialty for the whole run, so history and current work never mix under
// one identity: changing specialty means stopping the member and assigning a
// new ID. Re-assignment without a specialist reuses the frozen identity —
// the Lead never repeats the definition just to continue a member.
func (t *team) specialtyChanged(id, spec string) bool {
	if spec == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.members[id]
	if m == nil {
		return false
	}
	cur := ""
	if m.prof != nil {
		cur = m.prof.def.ID
	}
	return cur != spec
}

// assign validates the batch (rejecting duplicate IDs entirely, before any
// spawn), registers members with detached worktrees at a snapshot of the
// current base, then starts every worker session as an event-driven
// goroutine capped by the shared MaxWorkers semaphore. It returns as soon as
// the first worker completion or message reaches the Lead.
func (t *team) assign(ctx context.Context, out operation) error {
	if len(out.Assignments) == 0 {
		t.note("lead", "no assignments given")
		return nil
	}
	// Validate the whole batch first: an ID appearing more than once, an
	// unsafe ID, an unresolvable definition or an explicit specialty change
	// on an existing member rejects that occurrence, before any worker is
	// launched.
	count := map[string]int{}
	for _, a := range out.Assignments {
		count[a.ID]++
	}
	var valid []assignment
	for _, a := range out.Assignments {
		switch {
		case count[a.ID] > 1:
			t.note("lead", fmt.Sprintf("rejected worker id %q: duplicate within batch", a.ID))
		case !validWorkerID(a.ID):
			t.note("lead", fmt.Sprintf("rejected worker id %q: reserved or unsafe", a.ID))
		case a.Specialist != "" && t.rejectSpecialist(a.ID, a.Specialist):
		case t.specialtyChanged(a.ID, a.Specialist):
			t.note("lead", fmt.Sprintf("rejected worker id %q: specialty change on an existing member; stop it and assign a new member ID", a.ID))
		default:
			valid = append(valid, a)
		}
	}
	t.mu.Lock()
	baseSnap := t.base // baseline snapshot before any spawn
	t.mu.Unlock()
	// Build the roster serially: register each member and create its detached
	// worktree at the snapshot base before any model session starts.
	type spawn struct {
		a assignment
		m *member
	}
	roster := make([]spawn, 0, len(valid))
	for _, a := range valid {
		// Resolve the member's professional identity before registering it: a
		// Lead-chosen definition snapshots here, once, and a definition that
		// cannot run rejects the assignment with a diagnosis while the run
		// continues.
		var prof *specialist
		var profArgv []string
		if a.Specialist != "" {
			sp, argv, err := t.bindWorkerSpecialist(a.Specialist)
			if err != nil {
				t.note("lead", fmt.Sprintf("rejected worker id %q: %v", a.ID, err))
				continue
			}
			prof, profArgv = &sp, argv
		}
		m := bindMember(a.ID, "worker", a.Task, t.binds)
		if prof != nil {
			m.prof, m.argv = prof, profArgv
		}
		t.mu.Lock()
		if t.busy[a.ID] {
			t.mu.Unlock()
			t.note("lead", fmt.Sprintf("%s is still active; use talk to clarify or stop to withdraw", a.ID))
			continue
		}
		prior := t.members[a.ID]
		isNew := prior == nil
		if isNew {
			if len(m.argv) == 0 {
				t.mu.Unlock()
				t.note("lead", fmt.Sprintf("no worker model configured for %q", a.ID))
				continue
			}
			t.members[a.ID] = m
			t.order = append(t.order, a.ID)
		} else {
			// An existing member keeps its identity; its snapshot, command and
			// specialty stay frozen from the first assignment — the Lead never
			// repeats the definition to continue a member.
			prior.hist = nil
			prior.stopped = false // the Lead may revive a stopped member under the same identity
			m = prior
		}
		t.busy[a.ID] = true
		t.active++
		pending := t.res[a.ID] // unintegrated result of this member's last round
		m.task, m.progress = a.Task, nil
		t.mu.Unlock()
		if isNew {
			_ = t.logIdentity(ctx, m) // failures are kept in t.logErr and end the run
		}
		// Keep pending work private to this worker until the Lead integrates it.
		// Capture against baseSnap so the result includes both rounds of edits.
		start := baseSnap
		if pending != nil && len(pending.commits) > 0 {
			var err error
			start, err = integrate(ctx, t.repo, t.dir, baseSnap, pending.commits)
			if err != nil {
				t.finishWorker(ctx, &workResult{id: a.ID, base: baseSnap, err: fmt.Errorf("resume earlier edits: %w", err)})
				continue
			}
		}
		wt, err := t.worktree(ctx, start, a.ID)
		if err != nil {
			r := &workResult{id: a.ID, base: baseSnap, err: fmt.Errorf("worktree: %v", err)}
			t.finishWorker(ctx, r)
			continue
		}
		m.wt = wt
		m.start = start
		roster = append(roster, spawn{a, m})
	}
	// Start every worker; results reach the Lead as per-completion notes. A
	// member queued behind the capacity cap is withdrawn the moment the Lead
	// stops it: its context cancels the wait for a slot, so stopping never
	// waits for capacity to free.
	for _, s := range roster {
		t.wg.Add(1)
		t.mu.Lock()
		work, stop := context.WithCancel(t.wctx)
		s.m.stop = stop
		t.mu.Unlock()
		go func(s spawn) {
			defer t.wg.Done()
			defer stop()
			if t.sem != nil {
				select {
				case t.sem <- struct{}{}:
					defer func() { <-t.sem }()
				case <-work.Done():
					t.finishWorker(ctx, &workResult{id: s.a.ID, base: baseSnap, err: errStoppedQueued})
					return
				}
			}
			// The slot is ours (or capacity is uncapped), but the stop may have
			// landed while we waited for it: like the reply round, only claim
			// running under the lock after confirming the member is neither
			// withdrawn nor cancelled. A cancelled start never runs a stale
			// model session against a withdrawn identity.
			t.mu.Lock()
			gone := s.m.stopped || work.Err() != nil
			if !gone {
				s.m.running = true // visible to roster and member queries from here on
			}
			t.mu.Unlock()
			if gone {
				t.finishWorker(ctx, &workResult{id: s.a.ID, base: baseSnap, err: errStoppedQueued})
				return
			}
			t.runWorker(work, s.a, s.m, baseSnap)
		}(s)
	}
	t.waitWorkers(ctx, false)
	return nil
}

// finishWorker reports one worker outcome to the Lead and emits a wakeup.
func (t *team) finishWorker(ctx context.Context, r *workResult) {
	t.mu.Lock()
	// Stop can race a completed model call while the worker records its commit.
	if m := t.members[r.id]; m != nil && m.stop == nil && r.err == nil {
		r.err, r.commits = context.Canceled, nil
	}
	// A failed retry must not erase the last completed work or verification.
	if prior := t.res[r.id]; r.err == nil || prior == nil || prior.err != nil {
		copyResult := *r
		t.res[r.id] = &copyResult
	}
	delete(t.busy, r.id)
	if m := t.members[r.id]; m != nil {
		m.running = false
	}
	t.mu.Unlock()
	if r.err != nil {
		t.note("lead", fmt.Sprintf("worker %s failed: %v", r.id, r.err))
	} else {
		t.note("lead", fmt.Sprintf("worker %s done: %s (commits: %s)", r.id, r.summary, strings.Join(r.commits, " ")))
	}
	t.mu.Lock()
	t.active--
	t.mu.Unlock()
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// waitWorkers blocks until the Lead may proceed: a worker completion or an
// inbox message ends it (all=false); no active worker session ends it. While
// waiting it polls the comment channel every commentPoll; only a new or
// edited user comment ends the wait early with true (left undigested). A
// transient read failure is logged (sanitized) and the wait continues. Stale
// wakeups are tolerated: the predicate is rechecked under the mutex.
func (t *team) waitWorkers(ctx context.Context, all bool) bool {
	ticker := time.NewTicker(commentPoll)
	defer ticker.Stop()
	for {
		t.mu.Lock()
		in := len(t.inbox["lead"]) > 0
		act := t.active
		t.mu.Unlock()
		if act == 0 || (!all && in) {
			return false
		}
		select {
		case <-t.wake:
		case <-ctx.Done():
			return true
		case <-ticker.C:
			cs, err := t.sink.Comments(ctx)
			if err != nil {
				t.logf(ctx, "team", "system", "note", "lead", "comment read failed, retrying: "+protocol.Diagnostic(err.Error()))
				continue
			}
			if freshUser(cs, t.seen) {
				return true
			}
		}
	}
}

// integrateResults merges the selected completed worker commits onto the
// latest project target and, when asked to review, runs the checks and the
// independent reviewer. It returns (result, true) when the job is finished.
// Consume results only after the integration and Lead checkout succeed.
func (t *team) integrateResults(ctx context.Context, out operation) (protocol.Result, bool, error) {
	t.mu.Lock()
	var ids []string
	if out.Integrate != nil {
		ids = out.Integrate
	} else {
		for _, id := range t.order {
			if r := t.res[id]; !t.busy[id] && r != nil && !r.adopted && r.err == nil {
				ids = append(ids, id)
			}
		}
	}
	head, lead := t.base, t.members["lead"]
	t.mu.Unlock()

	var all []string
	for _, id := range ids {
		r := t.result(id)
		if r == nil || r.err != nil {
			t.note("lead", fmt.Sprintf("cannot integrate %s: no completed result", id))
			return protocol.Result{}, false, nil
		}
		all = append(all, r.commits...)
	}

	// A previous integration can need a refresh even with no new results.
	target, err := t.sink.Base(ctx)
	if err != nil {
		t.note("lead", fmt.Sprintf("read project target failed: %s", redactSecrets(err.Error())))
		return protocol.Result{}, false, nil
	}
	if target == "" {
		t.note("lead", "read project target failed: empty revision")
		return protocol.Result{}, false, nil
	}
	// A Worker may already have resolved a conflict against the target.
	// Include that resolution before trying the target again.
	cand, err := integrate(ctx, t.repo, t.dir, head, append(all, target))
	if err != nil {
		t.note("lead", fmt.Sprintf("integrate failed: %v", err))
		return protocol.Result{}, false, nil
	}
	if err := t.syncLead(ctx, lead, cand); err != nil {
		t.note("lead", fmt.Sprintf("lead checkout update failed: %v", err))
		return protocol.Result{}, false, nil
	}

	t.mu.Lock()
	t.base, t.job.Base = cand, target
	type adoption struct {
		id, line string
	}
	var notes []adoption
	for _, id := range ids {
		r := t.res[id]
		if r == nil || r.err != nil || r.adopted {
			continue
		}
		// Adopt a value copy so a later re-assignment or withdrawal of the
		// same worker id cannot erase the provenance of merged work. Code and
		// commit-free results alike record their source, version base and
		// adoption once, queryable after the member exits.
		t.adopted = append(t.adopted, *r)
		r.adopted = true
		// Render the adoption line before the copy in t.res forgets its
		// commits, so the log keeps the exact merged versions.
		line := adoptedLine(*r)
		r.commits = nil
		notes = append(notes, adoption{id, line})
	}
	// A new candidate, target or adopted set voids the standing approval at
	// this moment, so later restores of the old values cannot revive it.
	t.invalidateApproval()
	t.mu.Unlock()
	for _, n := range notes {
		if err := t.logf(ctx, "team", "system", "adopt", n.id, n.line); err != nil {
			return protocol.Result{}, false, err
		}
	}

	if err := t.logf(ctx, "team", "system", "candidate", "", cand); err != nil {
		return protocol.Result{}, false, err
	}
	if out.Action == "review" {
		if err := t.ensureNetChange(ctx, cand); err != nil {
			t.note("lead", err.Error())
			return protocol.Result{}, false, nil
		}
		return t.reviewCandidate(ctx, cand, out.Summary, out.Carry)
	}
	t.note("lead", fmt.Sprintf("synced target %s, local candidate %s. Request review when ready to deliver.", short(target), short(cand)))
	return protocol.Result{}, false, nil
}

func (t *team) result(id string) *workResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.res[id]; !t.busy[id] && r != nil {
		v := *r
		return &v
	}
	return nil
}

func (t *team) runWorker(ctx context.Context, a assignment, m *member, base string) {
	res := &workResult{id: a.ID, base: base}
	defer func() {
		if res.err != nil {
			t.logf(ctx, m.id, "worker", "failure", "", oneLine(m.id+": "+res.err.Error()))
		}
		t.finishWorker(ctx, res)
	}()
	for {
		out, err := t.call(ctx, m, t.drain(m.id), a.Task, "", false)
		if err != nil {
			res.err = fmt.Errorf("model: %v", err)
			return
		}
		if out.Action == "done" {
			commits, err := captureCommits(ctx, t.repo, m.wt, base, m.id)
			if err != nil {
				res.err = err
				return
			}
			res.summary, res.commits = out.Summary, commits
			t.logf(ctx, m.id, "worker", "done", "", out.Summary)
			return
		}
	}
}

// A partial approval covers only the integrated candidate.
func (t *team) outstanding() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active > 0 {
		return true
	}
	for _, r := range t.res {
		if len(r.commits) > 0 {
			return true
		}
	}
	return false
}

// roundBinding identifies the exact delivery round a formal approval or a
// passed check run belongs to: the candidate, the target it was integrated
// on, the issue version it judged, the recorded plan, the project check set
// and the count of integrated contributions. A binding may only be reused
// while every element still matches; anything else means the round changed
// and the old result no longer applies.
type roundBinding struct {
	cand, base, digest, spec, checks string
	adopted                          int
}

// sameWork reports whether the bound work is still the exact tree and
// requirements a check run was taken on: the candidate, its target, the
// issue version and the check list. The recorded plan and later unpromoted
// results do not change what the checks exercised, so they never force a
// mechanical re-run.
func (a *roundBinding) sameWork(b roundBinding) bool {
	return a.cand == b.cand && a.base == b.base && a.digest == b.digest && a.checks == b.checks
}

// checkSet fingerprints the configured project checks, so a reused check
// result always matches the exact check list that produced it. The list is
// JSON-encoded whole, so groupings like [["a","b"]] and [["a"],["b"]] can
// never collide into the same byte stream; a nil list and an empty one are
// the same no-checks set.
func checkSet(checks [][]string) string {
	if checks == nil {
		checks = [][]string{}
	}
	enc, err := json.Marshal(checks)
	if err != nil {
		// Commands are plain strings; marshalling cannot fail. Reach here
		// only for a hostile replace of the slice contents.
		return ""
	}
	h := sha256.Sum256(enc)
	return hex.EncodeToString(h[:])
}

// invalidateApproval drops the standing approval the moment the round it
// judged moves on: a different target, issue version, plan, check set, or a
// larger set of adopted work. Clearing happens at the moment of divergence,
// so restoring the earlier values afterwards cannot resurrect the approval.
// The caller must hold t.mu.
func (t *team) invalidateApproval() {
	if t.approval == nil {
		return
	}
	cur := roundBinding{cand: t.approval.cand, base: t.job.Base, digest: t.job.Digest,
		spec: t.spec, checks: checkSet(t.job.Project.Checks), adopted: len(t.adopted)}
	if *t.approval != cur {
		t.approval, t.approvalMsg, t.approvalRec = nil, "", nil
	}
}

// binding captures the identity of the current round around one candidate.
func (t *team) binding(cand string) roundBinding {
	t.mu.Lock()
	defer t.mu.Unlock()
	return roundBinding{cand: cand, base: t.job.Base, digest: t.job.Digest, spec: t.spec,
		checks: checkSet(t.job.Project.Checks), adopted: len(t.adopted)}
}

// reviewCandidate runs the project checks on the candidate and asks the
// independent reviewer to decide. It returns (result, true) when the job is
// finished. On failed checks or a changes decision the candidate stays as the
// next assignment base, so already-integrated work is never replayed.
func (t *team) reviewCandidate(ctx context.Context, cand, brief string, carry bool) (protocol.Result, bool, error) {
	if len(t.binds["reviewer"].argv) == 0 {
		t.note("lead", "no reviewer model configured")
		return protocol.Result{}, false, nil
	}
	wt, err := t.worktree(ctx, cand, "checks")
	if err != nil {
		return protocol.Result{}, false, t.failf(ctx, "review", "worktree: %v", err)
	}
	// A pure progress inquiry must not cost a second full review: when the
	// Lead confirms the new comments need no rework, the standing approval
	// of the unchanged round is repeated as-is — same candidate, baseline,
	// issue version, plan, check set and integrated work. Any mismatch, a
	// later changes or wait decision, or new work falls through to the full
	// review below; the carried approval never covers a changed round.
	b := t.binding(cand)
	if carry && t.approval != nil && *t.approval == b {
		// Consume the approval before using it: only the fresh comment gate
		// below may keep it again, and only when the carry itself is
		// interrupted by new human input. The carried publish repeats the
		// original approving round's record — the carry adds no new round.
		msg, rec := t.approvalMsg, *t.approvalRec
		t.mu.Lock()
		t.approval, t.approvalMsg, t.approvalRec = nil, "", nil
		t.mu.Unlock()
		t.note("lead", fmt.Sprintf("Carried the standing approval of %s: %s.", short(cand), msg))
		t.passed = &b // the round's check results stay exactly as valid as before
		return t.finishApproval(ctx, wt, cand, rec, false)
	}
	if carry {
		t.note("lead", fmt.Sprintf("Nothing to carry for %s: no standing approval matches this candidate, baseline, issue version, plan, check set and integrated work. Running checks and independent review.", short(cand)))
	}
	// A formal review starts: the reviewer's earlier approval is destroyed
	// here and can never revive — not when this round's checks fail, not
	// when the reviewer turn errors, and not over a later changes or wait.
	t.mu.Lock()
	t.approval, t.approvalMsg, t.approvalRec = nil, "", nil
	t.mu.Unlock()
	rev := bindMember("review", "reviewer", brief, t.binds)
	// Checks and final verification use the pinned tree. The reviewer can
	// keep experiments in a separate copy without changing that tree.
	rev.wt, err = t.worktree(ctx, cand, "review")
	if err != nil {
		return protocol.Result{}, false, t.failf(ctx, "review", "experiment worktree: %v", err)
	}
	t.mu.Lock()
	t.members["review"] = rev
	t.busy["review"] = true
	rev.running = true // member queries show the reviewer as working, not queued
	t.mu.Unlock()
	_ = t.logIdentity(ctx, rev) // failures are kept in t.logErr and end the run
	defer func() {
		t.mu.Lock()
		delete(t.busy, "review")
		if cur := t.members["review"]; cur == rev {
			cur.running = false
		}
		t.mu.Unlock()
	}()
	// The same candidate on the same baseline and issue version already
	// passed these exact checks; repeating them proves nothing new. Any
	// change to the candidate, the target, the requirements or the check
	// list makes the stamp mismatch and the checks run again.
	if t.passed != nil && t.passed.sameWork(b) {
		t.note("lead", fmt.Sprintf("Checks already passed on candidate %s for the same baseline and issue version; reusing their results.", short(cand)))
	} else if err := t.checks(ctx, wt); err != nil {
		t.note("lead", fmt.Sprintf("checks failed on candidate %s: %v", short(cand), err))
		return protocol.Result{}, false, nil
	} else {
		stamp := t.binding(cand)
		t.passed = &stamp
	}
	for {
		o, err := t.call(ctx, rev, t.drain(rev.id), brief, cand, false)
		if err != nil {
			return protocol.Result{}, false, t.failf(ctx, "review", "reviewer turn: %v", err)
		}
		if o.Action != "approve" && o.Action != "changes" && o.Action != "wait" {
			continue
		}
		// One gate for every formal decision: a conclusion this claim made
		// earlier that never reached the Server stays a gap. A later
		// conclusion over it could overwrite the unwritten round or collide
		// with the round that did land — neither may the run continue past.
		// It ends with the diagnosis instead: the next claim reads the
		// Server's records back and reviews afresh.
		t.mu.Lock()
		gap := t.unrecorded
		t.mu.Unlock()
		if gap {
			return protocol.Result{}, false, t.failf(ctx, "review", "an earlier conclusion of this claim could not be recorded; a later conclusion must not skip an unwritten round — ending the run so the next claim reads the Server's records and reviews afresh")
		}
		// The contract was validated at the tool boundary; the record is
		// assembled and persisted here, where the program binds the round,
		// identity and exact candidate. One persist path serves all three
		// decisions: a write that did not reach the Server is a visible gap
		// for each of them — the gap stays set for the rest of this claim, no
		// retry happens because the write may have landed, and the round's
		// number is not consumed locally. Nothing publishes over an unwritten
		// round: the recorded round is exactly what the Server's delivery
		// gate checks against.
		rec, err := t.buildReviewRecord(rev, o, cand, o.Action)
		if err != nil {
			return protocol.Result{}, false, t.failf(ctx, "review", "record %s: %v", o.Action, err)
		}
		if err := t.persistRound(ctx, rec); err != nil {
			t.mu.Lock()
			t.unrecorded = true
			t.mu.Unlock()
			switch {
			case o.Action == "approve" && o.Object == "":
				t.note("lead", fmt.Sprintf("Approval of %s (round %d) could not be recorded: %s. It is not published and cannot be carried; the next claim reads the Server's review records and a fresh review decides.", short(cand), rec.Round, protocol.Diagnostic(err.Error())))
			case o.Action == "approve":
				t.note("lead", fmt.Sprintf("Partial approval of %s (round %d) could not be recorded for the next claim: %s", o.Object, rec.Round, protocol.Diagnostic(err.Error())))
			default:
				t.note("lead", fmt.Sprintf("Review round %d (%s) could not be recorded for the next claim: %s", rec.Round, o.Action, protocol.Diagnostic(err.Error())))
			}
			return protocol.Result{}, false, nil
		}
		t.trackRound(rec)
		if o.Action == "approve" && o.Object == "" {
			// The gates in finishApproval decide whether this approval stays
			// standing; an approval of a partial round never does.
			return t.finishApproval(ctx, wt, cand, rec, true)
		}
		if o.Action == "approve" {
			// A partial pass: the reviewer approved one named non-code
			// object, not the candidate. Tell the Lead, and leave publication
			// to a later full review of the candidate; the approval binding
			// stays nil, so nothing can carry it.
			t.logf(ctx, rev.id, "reviewer", "decision", "", "approve (object "+o.Object+"): "+o.Summary)
			t.mu.Lock()
			t.lastReview = fmt.Sprintf("approve (object %s): %s (candidate %s)", o.Object, o.Summary, short(cand))
			t.mu.Unlock()
			t.note("lead", fmt.Sprintf("Reviewer approved object %s (round %d): a partial pass of the named object only. The candidate %s still needs a formal approval before delivery.", o.Object, rec.Round, short(cand)))
			return protocol.Result{}, false, nil
		}
		// The review start already destroyed any earlier approval, and a
		// changes or wait establishes none: a later carry cannot lean on
		// this round.
		// Keep the finding, its reason and the candidate for the next
		// review and the re-assigned workers' context.
		t.logf(ctx, rev.id, "reviewer", "decision", "", o.Action+": "+o.Summary)
		t.mu.Lock()
		t.lastReview = fmt.Sprintf("%s: %s (candidate %s)", o.Action, o.Summary, short(cand))
		t.mu.Unlock()
		t.note("lead", fmt.Sprintf("reviewer %s: %s", o.Action, o.Summary))
		return protocol.Result{}, false, nil
	}
}

// finishApproval holds the gates every approval passes right before
// publication, fresh or carried: the pinned tree still holds the candidate,
// nothing else is active or unintegrated, and no human comment went unread.
// The approval travels with its full round record, so the published result
// carries the approving round's contract. An approval stays standing only
// when publication was stopped by the very last human input; an approval of
// a partial round — other work still active or unintegrated — never does,
// and a carried approval stays consumed unless the same interruption
// happens.
func (t *team) finishApproval(ctx context.Context, wt, cand string, rec protocol.Review, freshReview bool) (protocol.Result, bool, error) {
	summary := rec.Message
	if err := t.verifyCandidate(wt, cand); err != nil {
		return protocol.Result{}, false, t.failf(ctx, "review", "candidate changed during review: %v", err)
	}
	if t.outstanding() {
		t.note("lead", fmt.Sprintf("Reviewer approved %s: %s. Other work is active or not integrated. Include it or withdraw it with cv_stop before final review.", short(cand), summary))
		return protocol.Result{}, false, nil
	}
	// Never publish over unseen or edited human input: return control
	// to the Lead first so the comments are digested before the final
	// compare-and-swap, avoiding a stale ref after publication. The
	// gate never marks the comments as read; the next Lead turn does.
	fresh, err := t.humanUpdated(ctx)
	if err != nil {
		return protocol.Result{}, false, t.failf(ctx, "lead", "read comments: %s", protocol.Diagnostic(err.Error()))
	}
	if fresh {
		// Publication stopped on the last input alone: this exact round's
		// approval may be carried once the Lead has judged the comment. A
		// carried approval that is interrupted the same way stays standing.
		ab := t.binding(cand)
		t.mu.Lock()
		t.approval, t.approvalMsg, t.approvalRec = &ab, summary, &rec
		t.mu.Unlock()
		t.note("lead", "New human comments arrived during review; the candidate was not published. Read them and run cv_review again when ready — carry the standing approval only when they merely asked about progress.")
		return protocol.Result{}, false, nil
	}
	res, err := t.publish(ctx, t.job.Base, cand, rec)
	if err != nil {
		return protocol.Result{}, false, err
	}
	return res, true, nil
}

// ensureNetChange refuses to publish a candidate whose tree is identical to
// the latest integrated target: never publish a net empty change.
func (t *team) ensureNetChange(ctx context.Context, cand string) error {
	if t.job.Base == "" || cand == t.job.Base {
		return fmt.Errorf("candidate %s has no changes relative to job base; refusing to publish", short(cand))
	}
	diff, err := runCmd(ctx, []string{"git", "-C", t.repo, "diff", "--name-only", t.job.Base + ".." + cand}, t.dir, "")
	if err != nil {
		return fmt.Errorf("candidate diff vs job base: %v", err)
	}
	if strings.TrimSpace(diff) == "" {
		return fmt.Errorf("candidate %s has no changes relative to job base; refusing to publish", short(cand))
	}
	return nil
}

// deliver routes a direct message to a member's inbox. `reviewer` is an
// alias for the reviewer member id `review`, so a message can be queued even
// before the reviewer session exists. An idle worker with a completed result
// or an idle reviewer is woken to answer read-only immediately; the busy flag
// prevents waking a member that is inside a model session. A worker's answer
// round is a model process too: while a slot is free it takes one, and at
// full capacity it queues for the next free slot instead of exceeding the
// cap. Lead and reviewer answers never take a worker slot. The answer stays
// discussion-only: the reply-round toolset cannot deliver or decide.
func (t *team) deliver(ctx context.Context, from, to, text string) error {
	if text == "" {
		return nil
	}
	if to == "reviewer" {
		to = "review"
	}
	if err := t.queueMessage(ctx, from, to, text); err != nil {
		return err
	}
	t.mu.Lock()
	m := t.members[to]
	canWake, slot := false, false
	if m != nil && !t.busy[to] && !m.stopped {
		switch m.role {
		case "lead":
			// The normal Lead turn is suspended during a review only.
			canWake = from == "review"
		case "worker":
			if r := t.res[m.id]; r != nil && r.err == nil {
				canWake, slot = true, true
			}
		case "reviewer":
			canWake = true // previously active reviewer, now idle
		}
	}
	if !canWake {
		t.mu.Unlock()
		return nil
	}
	t.busy[to] = true
	if slot {
		// The answer is in-flight work: the Lead's wait for all workers and
		// the reviewer's approval hold until it finished, so a completed
		// result never silently misses its answer window or integration.
		t.active++
	}
	// One current reply is managed by one cancel handle stored as the
	// member's stop: cv_stop aborts both the wait for a slot and a reply
	// that is already running, and the handle rides the team context so the
	// sender's own turn can end first without losing the answer. assign
	// replaces the handle only once the member is idle again.
	work, cancel := context.WithCancel(t.wctx)
	m.stop = cancel
	t.mu.Unlock()

	release := func() {
		// Drop the handle first: once released, neither a later stop nor a
		// revival's assign can reach this dead reply context again.
		cancel()
		t.mu.Lock()
		// The stop handler and assign only touch the handle while busy;
		// busy stays set until here, so nil it unconditionally.
		delete(t.busy, to)
		m.stop = nil
		m.running = false
		if slot {
			t.active--
		}
		t.mu.Unlock()
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
	answered := func() {
		defer release()
		t.mu.Lock()
		// Withdrawn while queued, or cancelled before the model started:
		// neither starts a dead reply, both still free the busy state.
		gone := m.stopped || work.Err() != nil
		if !gone {
			m.running = true // the reply is actually running from here on
		}
		t.mu.Unlock()
		if gone {
			return
		}
		_, err := t.call(work, m, t.drain(m.id), "Answer "+from+" using cv_talk if you have something to add. This turn is for discussion only.", "", true)
		if err != nil {
			t.logf(work, m.id, m.role, "failure", "", oneLine("answer turn: "+err.Error()))
		}
	}
	if !slot || t.sem == nil {
		answered()
		return nil
	}
	// A free slot answers synchronously, so the answer still lands before
	// the sender's next turn. Without one, any sender — worker, Lead or
	// reviewer — queues: holding the sender's turn for a slot while the
	// working member waits for that sender would deadlock a full team.
	select {
	case t.sem <- struct{}{}:
		defer func() { <-t.sem }()
		answered()
		return nil
	default:
	}
	// Run joins this goroutine before cleanup, and a stop of the target
	// aborts the queued answer.
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		select {
		case t.sem <- struct{}{}:
			defer func() { <-t.sem }()
		case <-work.Done():
		}
		answered()
	}()
	return nil
}

// stoppedMemberMsg is the sender-facing refusal for a withdrawn member: the
// message did not land, so no delivery confirmation may be reported.
func stoppedMemberMsg(id string) error {
	return fmt.Errorf("member %s was stopped and no longer reads messages; coordinate through lead or assign a new member", id)
}

func (t *team) queueMessage(ctx context.Context, from, to, text string) error {
	t.mu.Lock()
	// A stopped member no longer reads messages: its inbox stays closed, so
	// nothing is silently parked for a member the Lead withdrew. The check
	// here is authoritative and shares the critical section with the append —
	// the member can be stopped between the sender's own validity check and
	// this queueing, and a stop landing after the append drops the inbox.
	if m := t.members[to]; m != nil && m.stopped {
		t.mu.Unlock()
		return stoppedMemberMsg(to)
	}
	t.inbox[to] = append(t.inbox[to], msg{From: from, Text: text})
	t.mu.Unlock()
	// The event is logged only after the message actually queued: a refused
	// send must not read back as a delivered message. logf takes the mutex
	// itself, so it never runs under this lock.
	t.logf(ctx, from, t.roleOf(from), "message", to, text)
	if to == "lead" {
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// ---- model invocation ----

func (t *team) call(ctx context.Context, m *member, inbox []msg, task, cand string, reply bool) (operation, error) {
	t.mu.Lock()
	base, target, spec, superseded, fb := t.base, t.job.Base, t.spec, t.priorSpec, t.job.Feedback
	iss := t.job.Issue
	hand := t.job.Handoff
	lastReview := t.lastReview
	var ownPrior *workResult
	if m.role == "worker" {
		if r := t.res[m.id]; r != nil && r.summary != "" {
			cp := *r
			ownPrior = &cp
		}
	}
	roster := append([]string(nil), t.order...)
	roles := map[string]string{}
	for id, mm := range t.members {
		r := mm.role
		if mm.prof != nil {
			r += " (specialist " + mm.prof.def.ID + ")"
		}
		roles[id] = r
	}
	t.mu.Unlock()

	role := memberInstructions(t, m)
	if reply {
		// A reply round is discussion-only: the notice replaces the role text
		// but the professional section stays, so the round still carries the
		// same guidance identity and version as the formal rounds.
		role = discussionNotice + professionalSection(m)
	}
	owned := toolNames(memberTools(t, m, reply))

	var b strings.Builder
	fmt.Fprintf(&b, "Agent: %s\n\n", m.id)
	fmt.Fprintf(&b, "# Role\n\nYou are the %s.\n\n%s\n", m.role, role)
	if task != "" {
		fmt.Fprintf(&b, "\n# Task\n\n%s\n", task)
	}
	p := t.job.Project
	fmt.Fprintf(&b, "\n# Project\n\nName: %s\nKind: %s\nCheckout: %s\nBranch: %s\n", p.Name, p.Kind, m.wt, t.branch)
	fmt.Fprintf(&b, "Target branch: %s\nRepo: %s\n", p.Base, p.Repo)
	if p.RequiredLabel != "" {
		fmt.Fprintf(&b, "Label: %s\n", p.RequiredLabel)
	}
	if p.RequireSpec {
		fmt.Fprintf(&b, "Spec required\n")
	}
	if p.Manual {
		fmt.Fprintf(&b, "Manual review required\n")
	}
	if len(p.ProtectedBranches) > 0 {
		fmt.Fprintf(&b, "Protected branches: %s\n", strings.Join(p.ProtectedBranches, ", "))
	}
	if len(p.ProtectedPaths) > 0 {
		fmt.Fprintf(&b, "Protected paths: %s\n", strings.Join(p.ProtectedPaths, ", "))
	}
	if len(p.RequiredCI) > 0 {
		fmt.Fprintf(&b, "Required CI: %s\n", strings.Join(p.RequiredCI, ", "))
	}
	for _, c := range p.Checks {
		fmt.Fprintf(&b, "Check: %s\n", checkCommand(c))
	}
	if iss.Closed {
		fmt.Fprintf(&b, "Issue closed\n")
	}
	if hand != nil && (m.role == "lead" || m.role == "reviewer") {
		fmt.Fprintf(&b, "\n# Previous round\n\nA prior delivery round returned to the Lead. Judge for yourself what has since been invalidated and what still applies; this record never restores an expired approval.\nReason: %s\nIssue version then (%s): %s\n%s\nCandidate: %s (merged: %v)\nBaseline: %s\nReview: %s: %s\nVerified facts: %s\nRound summary: %s\n",
			hand.Reason, hand.Digest, hand.Title, hand.Body, hand.Head, hand.Merged, hand.Base, hand.Decision, hand.Message, hand.Evidence, hand.Summary)
	}
	if hist := t.reviewHistory(); hist != "" && (m.role == "lead" || m.role == "reviewer") {
		fmt.Fprintf(&b, "\n%s\n", hist)
	}
	fmt.Fprintf(&b, "\n# Issue\n\nIssue: %s\nTitle: %s\n%s\n", iss.ID, iss.Title, iss.Body)
	if iss.URL != "" {
		fmt.Fprintf(&b, "URL: %s\n", iss.URL)
	}
	if len(iss.Labels) > 0 {
		fmt.Fprintf(&b, "Labels: %s\n", strings.Join(iss.Labels, ", "))
	}
	if len(iss.Dependencies) > 0 {
		fmt.Fprintf(&b, "Dependencies: %s\n", strings.Join(iss.Dependencies, ", "))
	}
	if len(p.WorkerProfiles) > 0 {
		ids := make([]string, 0, len(p.WorkerProfiles))
		for id := range p.WorkerProfiles {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Fprintf(&b, "\n# Profiles\n")
		for _, id := range ids {
			pr := p.WorkerProfiles[id]
			fmt.Fprintf(&b, "\n%s: %s (%s) — %s\n", id, pr.Name, pr.ID, pr.Description)
		}
	}
	fmt.Fprintf(&b, "\n# Shared context\n\nSpec: %s\n", spec)
	if superseded != "" && m.role != "worker" {
		fmt.Fprintf(&b, "Superseded spec (not confirmed for the current issue version; judge it against the current Issue body and record a fresh plan before review): %s\n", superseded)
	}
	if (spec != "" || superseded != "") && (m.role == "lead" || m.role == "reviewer") {
		fmt.Fprintf(&b, "The Issue body above decides acceptance. Where a recorded spec disagrees with it, the body wins: the Lead records a fresh plan before review, and the Reviewer may return the work.\n")
	}
	fmt.Fprintf(&b, "Original base: %s\nCurrent base: %s\n", target, base)
	switch {
	case len(t.job.Project.Checks) == 0:
		fmt.Fprintf(&b, "Checks: none\n")
	case m.role == "reviewer" && cand != "":
		fmt.Fprintf(&b, "Checks: passed\n%s\n", t.checksDesc)
	default:
		fmt.Fprintf(&b, "Checks: pending\n")
	}
	fmt.Fprintf(&b, "\n# Team\n\nlead:lead\n")
	for _, id := range roster {
		fmt.Fprintf(&b, "%s:%s\n", id, roles[id])
	}
	fmt.Fprintf(&b, "review:reviewer\n")
	if m.role == "lead" && len(t.models.Specialists) > 0 {
		fmt.Fprintf(&b, "\n# Specialists\n\n新成员可以用下面任一专业定义组建：在 cv_assign 的 specialist 字段填其 ID，同一专业可有多个实例，用不同成员 ID 区分。已存在的成员不换专业，需要换时停止它再用新成员 ID 另派。\n\n")
		for _, line := range specialistList(t.models) {
			fmt.Fprintf(&b, "- %s\n", line)
		}
	}
	fmt.Fprintf(&b, "\nWorker capacity: %d\n", t.models.MaxWorkers)
	if t.job.Board {
		fmt.Fprintf(&b, "%s\n", boardStatus(owned["cv_board_read"], owned["cv_board_post"]))
	} else {
		fmt.Fprintf(&b, "Board: disabled\n")
	}
	if fb != "" && (m.role == "lead" || m.role == "reviewer") {
		// The comment transcript is decision material: the Lead and the
		// independent Reviewer read it in full, Workers only receive their
		// own assignment materials and rework findings.
		fmt.Fprintf(&b, "Feedback: %s\n", fb)
	}
	if m.role == "worker" {
		fmt.Fprintf(&b, "\nWorkspace base: %s\n", m.start)
		if ownPrior != nil {
			fmt.Fprintf(&b, "Your previous round (self-reported): %s\n", ownPrior.summary)
			if len(ownPrior.commits) > 0 {
				fmt.Fprintf(&b, "Those edits are not integrated yet; your worktree already starts from them.\n")
			}
		}
		if lastReview != "" {
			fmt.Fprintf(&b, "Latest review finding: %s\n", lastReview)
		}
		if open := t.workerFindings(); open != "" {
			fmt.Fprintf(&b, "%s\n", open)
		}
	}
	if hist := t.hist(m); len(hist) > 0 {
		fmt.Fprintf(&b, "\n# History\n\n")
		for _, h := range hist {
			fmt.Fprintf(&b, "- %s\n", h)
		}
	}
	if len(inbox) > 0 {
		fmt.Fprintf(&b, "\n# Inbox\n\n")
		for _, msg := range inbox {
			fmt.Fprintf(&b, "- From %s: %s\n", msg.From, msg.Text)
		}
	}
	if cand != "" {
		fmt.Fprintf(&b, "\nCandidate: %s\n", cand)
		changed, err := privateGit(ctx, m.wt, "", "diff", "--name-status", target, cand, "--")
		if err != nil {
			return operation{}, fmt.Errorf("review changes: %w", err)
		}
		fmt.Fprintf(&b, "\n# Changed files\n\n%s\n", strings.TrimSpace(changed))
		if m.role == "reviewer" {
			if lines := t.workerEvidence(cand); len(lines) > 0 {
				fmt.Fprintf(&b, "\n# Integrated work\n\n")
				for _, l := range lines {
					fmt.Fprintf(&b, "- %s\n", l)
				}
			}
			if lastReview != "" {
				fmt.Fprintf(&b, "\n# Previous review\n\n%s\n", lastReview)
			}
			if prev := t.previousFindings(); prev != "" {
				fmt.Fprintf(&b, "\n%s\n", prev)
			}
		}
	}
	in := b.String()
	// model_in is logged before the call, full contents, never truncated.
	for _, v := range inbox {
		if v.From != "system" {
			if err := t.logf(ctx, m.id, m.role, "received", v.From, v.Text); err != nil {
				return operation{}, err
			}
		}
	}
	if err := t.logModel(ctx, m.id, m.role, "model_in", in); err != nil {
		return operation{}, err
	}
	timeout := defTimeout
	if t.models.TimeoutSeconds > 0 {
		timeout = time.Duration(t.models.TimeoutSeconds) * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	session := newSession(cctx, t, m, reply)
	out, stdout, err := session.run(m.wt, in)
	if !reply {
		if archiveErr := t.archiveOutputs(ctx, m); archiveErr != nil {
			t.note("lead", "Cannot retain "+m.id+" outputs: "+protocol.Diagnostic(archiveErr.Error()))
		}
	}
	cancel()
	// model_out is logged even when the call failed; full contents.
	if logErr := t.logModel(ctx, m.id, m.role, "model_out", stdout); logErr != nil {
		return operation{}, logErr
	}
	if err != nil {
		return operation{}, fmt.Errorf("phase model-call: %v", err)
	}
	t.remember(m, fmt.Sprintf("%s: %s", m.role, oneLine(stdout)))
	// A comment or rejected tool may be retried, but never in a hot loop.
	if !reply && !session.used {
		select {
		case <-ctx.Done():
			return operation{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return out, nil
}
