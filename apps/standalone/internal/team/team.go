// Package team implements the standalone execution team: a Lead model that
// assigns workers in isolated git worktrees, integrates their commits and
// submits the candidate to an independent reviewer, publishing an approved
// candidate to the job's stable branch via a compare-and-swap update-ref.
//
// A model speaks freely on stdout. Only its scoped tools request operations.
package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

const (
	textBound   = 8 << 10 // sink payload bound per event (except model logs)
	histCap     = 24      // per-member context bound (lines)
	workerTurns = 8       // model turns per worker session
	reviewTurns = 6       // model turns per reviewer session
	defRounds   = 12      // lead turns when MaxRounds is zero
	defTimeout  = 10 * time.Minute
)

// modelLogChunk splits oversized model_in/model_out log events; the sink
// transport limit is 16 MiB per event.
var modelLogChunk = 8 << 20

type msg struct {
	From string `json:"from"`
	Text string `json:"text"`
}

type assignment struct {
	ID   string `json:"id"`
	Task string `json:"task"`
}

type operation struct {
	Action      string       `json:"-"`
	Assignments []assignment `json:"assignments"`
	Spec        string       `json:"spec"`
	Summary     string       `json:"summary"`
	Message     string       `json:"message"`
	To          string       `json:"to"`
	Query       string       `json:"query"`
	Quotes      []string     `json:"quotes"`
	Integrate   []string     `json:"integrate"`
}

type member struct {
	id, role string
	argv     []string
	wt       string
	hist     []string
	calls    int
	stop     context.CancelFunc
}

type workResult struct {
	id      string
	base    string // worktree base the worker worked on
	summary string
	commits []string
	err     error
}

type team struct {
	job    protocol.Job
	models protocol.Models
	dir    string
	sink   protocol.Sink
	repo   string
	base   string // current assignment/integration base (advances after rework)
	branch string
	oldRef string // local branch head captured at startup ("" if absent)

	mu       sync.Mutex
	members  map[string]*member
	inbox    map[string][]msg
	busy     map[string]bool // member currently inside a model session
	spec     string
	specSet  bool
	wts      []string
	res      map[string]*workResult
	order    []string
	lastWait string // candidate SHA the reviewer already waited on
	evSeq    int
	logErr   error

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
	t := &team{
		job: job, models: models, dir: dir, sink: sink, repo: job.Project.Path,
		base: job.Head, branch: branch,
		members: map[string]*member{}, inbox: map[string][]msg{},
		busy: map[string]bool{}, res: map[string]*workResult{},
		wake: make(chan struct{}, 1),
	}
	t.wctx, t.cancel = context.WithCancel(ctx)
	if models.MaxWorkers > 0 {
		t.sem = make(chan struct{}, models.MaxWorkers)
	}
	if t.base == "" {
		t.base = job.Base
	}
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
		if err == nil {
			err = t.firstLogErr()
		}
	}()
	if err := t.logf(ctx, "team", "system", "start", "", branch+" "+t.base); err != nil {
		return protocol.Result{}, err
	}
	// Job.Base may have advanced past the saved candidate: replay the
	// candidate's own commits onto the new base in a detached checkout so the
	// resulting base is an ancestor of everything that follows. On conflict
	// this reports explicitly and never publishes the stale candidate.
	if err := t.settleBase(ctx); err != nil {
		return protocol.Result{}, t.failf(ctx, "team", "%v", err)
	}
	rounds := models.MaxRounds
	if rounds <= 0 {
		rounds = defRounds
	}
	if len(models.Lead) == 0 {
		return protocol.Result{}, t.failf(ctx, "lead", "no lead model configured")
	}
	lead := &member{id: "lead", role: "lead", argv: models.Lead}
	leadWt, err := t.worktree(ctx, t.base, "lead")
	if err != nil {
		return protocol.Result{}, t.failf(ctx, "lead", "worktree: %v", err)
	}
	lead.wt = leadWt
	t.mu.Lock()
	t.members["lead"] = lead
	t.mu.Unlock()
	for turn := 0; turn < rounds; turn++ {
		prior, e := revParse(ctx, lead.wt, "HEAD")
		if e != nil {
			return protocol.Result{}, e
		}
		in := t.drain("lead")
		out, err := t.call(ctx, lead, in, "", "", false)
		if err != nil {
			return protocol.Result{}, t.failf(ctx, "lead", "lead turn: %v", err)
		}
		switch out.Action {
		case "assign":
			if err := t.assign(ctx, out); err != nil {
				return protocol.Result{}, err
			}
		case "stop":
			t.mu.Lock()
			member := t.members[out.To]
			if member != nil && member.role == "worker" && member.stop != nil {
				member.stop()
			}
			t.mu.Unlock()
			t.logf(ctx, "lead", "lead", "stop", out.To, out.Summary)
		case "integrate":
			if err := t.integratePartial(ctx, out); err != nil {
				return protocol.Result{}, err
			}
		case "wait":
			t.waitEvent(ctx)
		case "review":
			t.waitAll(ctx)
			res, done, err := t.review(ctx, out)
			if err != nil {
				return protocol.Result{}, err
			}
			if done {
				return res, nil
			}
		case "needs_input":
			return protocol.Result{Status: "needs_input", Summary: out.Summary, Spec: t.spec}, t.logf(ctx, "lead", "lead", "decision", "", "needs_input: "+out.Summary)
		case "no_changes":
			if err := t.verifyCandidate(lead.wt, prior); err != nil {
				t.note("lead", "Your own workspace is for inspection only. Delegate any necessary changes to a Worker and request review.")
				continue
			}
			if t.base != t.job.Base && t.ensureNetChange(ctx, t.base) == nil {
				t.note("lead", "Your integrated changes have not been reviewed or delivered. Request review when ready, or report what still needs human input.")
				continue
			}
			return protocol.Result{Status: "no_changes", Summary: out.Summary, Spec: t.spec}, t.logf(ctx, "lead", "lead", "decision", "", "no_changes: "+out.Summary)

		}
	}
	return protocol.Result{}, t.failf(ctx, "lead", "lead exceeded max rounds (%d)", rounds)
}

// Keep the published candidate in the history so rework can be pushed
// without rewriting anyone's branch.
func (t *team) settleBase(ctx context.Context) error {
	if t.job.Head == "" || t.job.Base == "" || t.job.Head == t.job.Base {
		return nil
	}
	if ok, err := gitIsAncestor(ctx, t.repo, t.job.Base, t.job.Head); err != nil {
		return fmt.Errorf("phase settle-ancestor: %v", err)
	} else if ok {
		return nil // base is already an ancestor of the candidate
	}
	wt, err := t.worktree(ctx, t.job.Head, "synchronize")
	if err != nil {
		return err
	}
	if _, err = runCmd(ctx, []string{"git", "-c", "user.name=ClickVibe", "-c", "user.email=clickvibe@local", "-c", "commit.gpgsign=false", "merge", "--no-edit", t.job.Base}, wt, ""); err != nil {
		return fmt.Errorf("integrate latest target into saved candidate: %w", err)
	}
	cand, err := revParse(ctx, wt, "HEAD")
	if err != nil {
		return err
	}
	t.base = cand
	return t.logf(ctx, "team", "system", "candidate", "", cand)
}

func validWorkerID(id string) bool {
	if id == "" || len(id) > 64 || id == "." || id == ".." {
		return false
	}
	switch id {
	case "lead", "review", "reviewer", "team", "system":
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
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
	t.mu.Lock()
	if !t.specSet && strings.TrimSpace(out.Spec) != "" {
		t.spec = out.Spec
		t.specSet = true
	}
	missing := t.job.Project.RequireSpec && !t.specSet
	t.mu.Unlock()
	if missing {
		t.note("lead", "spec is required on the first assignment")
		return nil
	}
	if len(t.models.Worker) == 0 {
		t.note("lead", "no worker model configured")
		return nil
	}
	// Validate the whole batch first: an ID appearing more than once is
	// rejected in every occurrence, before any worker is launched.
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
		t.mu.Lock()
		if t.busy[a.ID] {
			t.mu.Unlock()
			t.note("lead", fmt.Sprintf("%s is still active; use talk to clarify or stop to withdraw", a.ID))
			continue
		}
		t.busy[a.ID] = true
		t.active++
		delete(t.res, a.ID)
		m, ok := t.members[a.ID]
		if ok { // rework starts from the current integrated base
			m.calls = 0
			m.hist = nil
		} else {
			m = &member{id: a.ID, role: "worker", argv: t.models.Worker}
			t.members[a.ID] = m
			t.order = append(t.order, a.ID)
		}
		t.mu.Unlock()
		wt, err := t.worktree(ctx, baseSnap, a.ID)
		if err != nil {
			r := &workResult{id: a.ID, base: baseSnap, err: fmt.Errorf("worktree: %v", err)}
			t.finishWorker(ctx, r)
			continue
		}
		m.wt = wt
		roster = append(roster, spawn{a, m})
	}
	// Start every worker; results reach the Lead as per-completion notes.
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
				t.sem <- struct{}{}
				defer func() { <-t.sem }()
			}
			t.runWorker(work, s.a, s.m, baseSnap)
		}(s)
	}
	t.waitEvent(ctx)
	return nil
}

// finishWorker reports one worker outcome to the Lead and emits a wakeup.
func (t *team) finishWorker(ctx context.Context, r *workResult) {
	t.record(r)
	t.mu.Lock()
	delete(t.busy, r.id)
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

// waitEvent blocks until the Lead has an inbox message or a worker completes.
// Stale wakeups are tolerated: the predicate is rechecked under the mutex.
func (t *team) waitEvent(ctx context.Context) {
	for {
		t.mu.Lock()
		in := len(t.inbox["lead"]) > 0
		act := t.active
		t.mu.Unlock()
		if in || act == 0 {
			return
		}
		select {
		case <-t.wake:
		case <-ctx.Done():
			return
		}
	}
}

// waitAll blocks until no worker session is active.
func (t *team) waitAll(ctx context.Context) {
	for {
		t.mu.Lock()
		act := t.active
		t.mu.Unlock()
		if act == 0 {
			return
		}
		select {
		case <-t.wake:
		case <-ctx.Done():
			return
		}
	}
}

// integratePartial integrates the chosen completed worker commits onto the
// current base now, without checks or review, and reports the updated
// baseline to the Lead. Consumed commits are never replayed; the Lead's
// detached checkout is moved to the new base as well.
func (t *team) integratePartial(ctx context.Context, out operation) error {
	var ids []string
	if len(out.Integrate) > 0 {
		ids = out.Integrate
	} else {
		t.mu.Lock()
		for _, id := range t.order {
			if r := t.res[id]; r != nil && r.err == nil && len(r.commits) > 0 {
				ids = append(ids, id)
			}
		}
		t.mu.Unlock()
	}
	var all []string
	for _, id := range ids {
		r := t.result(id)
		if r == nil || r.err != nil || len(r.commits) == 0 {
			t.note("lead", fmt.Sprintf("cannot integrate %s: no completed result", id))
			return nil
		}
		all = append(all, r.commits...)
	}
	if len(all) == 0 {
		t.note("lead", "integrate: no completed commits")
		return nil
	}
	t.mu.Lock()
	base := t.base
	lead := t.members["lead"]
	t.mu.Unlock()
	cand, err := integrate(ctx, t.repo, t.dir, base, all)
	if err != nil {
		t.note("lead", fmt.Sprintf("integrate failed: %v", err))
		return nil
	}
	t.mu.Lock()
	t.base = cand
	for _, id := range ids {
		if r := t.res[id]; r != nil {
			r.commits = nil
		}
	}
	t.mu.Unlock()
	if lead != nil && lead.wt != "" {
		if _, err := runCmd(ctx, []string{"git", "-C", lead.wt, "checkout", "--detach", cand}, lead.wt, ""); err != nil {
			t.note("lead", fmt.Sprintf("lead checkout update failed: %v", err))
		}
	}
	if err := t.logf(ctx, "team", "system", "candidate", "", cand); err != nil {
		return err
	}
	t.note("lead", fmt.Sprintf("integrated %s locally; new base %s. Request review when ready to deliver.", strings.Join(ids, ","), short(cand)))
	return nil
}

func (t *team) result(id string) *workResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.res[id]; r != nil {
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
	for turn := 0; turn < workerTurns; turn++ {
		out, err := t.call(ctx, m, t.drain(m.id), a.Task, "", false)
		if err != nil {
			res.err = fmt.Errorf("model: %v", err)
			return
		}
		switch out.Action {
		case "done":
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
	res.err = fmt.Errorf("worker exceeded %d turns", workerTurns)
}

// review integrates the selected (default: all) worker commits onto the
// current base, runs the project checks and asks the independent reviewer to
// decide. It returns (result, true) when the job is finished. On failed
// checks or a changes decision the candidate stays as the next assignment
// base, so already-integrated work is never cherry-picked twice.
func (t *team) review(ctx context.Context, out operation) (protocol.Result, bool, error) {
	var ids []string
	if len(out.Integrate) > 0 {
		ids = out.Integrate
	} else {
		for _, id := range t.order {
			if r := t.result(id); r != nil && r.err == nil && len(r.commits) > 0 {
				ids = append(ids, id)
			}
		}
	}
	var all []string
	for _, id := range ids {
		r := t.result(id)
		if r == nil || r.err != nil {
			t.note("lead", fmt.Sprintf("cannot integrate %s: no successful result", id))
			return protocol.Result{}, false, nil
		}
		all = append(all, r.commits...)
	}
	base := t.base
	if len(all) == 0 {
		if base == t.job.Base {
			t.note("lead", "review requested but no new commits to integrate")
			return protocol.Result{}, false, nil
		}
		// Nothing fresh, but the current base is a candidate from an earlier
		// round (failed checks, rework or a resumed head): review it as is.
		return t.reviewCandidate(ctx, base)
	}
	cand, err := integrate(ctx, t.repo, t.dir, base, all)
	if err != nil {
		t.note("lead", fmt.Sprintf("integrate failed: %v", err))
		return protocol.Result{}, false, nil
	}
	// The candidate is the new assignment base; the integrated work is
	// consumed and never cherry-picked again.
	t.base = cand
	t.mu.Lock()
	for _, id := range ids {
		if r := t.res[id]; r != nil {
			r.commits = nil
		}
	}
	t.mu.Unlock()
	return t.reviewCandidate(ctx, cand)
}

// reviewCandidate runs the project checks on the candidate and asks the
// independent reviewer to decide. It returns (result, true) when the job is
// finished. On failed checks or a changes decision the candidate stays as the
// next assignment base, so already-integrated work is never replayed.
func (t *team) reviewCandidate(ctx context.Context, cand string) (protocol.Result, bool, error) {
	if err := t.logf(ctx, "team", "system", "candidate", "", cand); err != nil {
		return protocol.Result{}, false, err
	}
	if len(t.models.Reviewer) == 0 {
		t.note("lead", "no reviewer model configured")
		return protocol.Result{}, false, nil
	}
	rev := &member{id: "review", role: "reviewer", argv: t.models.Reviewer}
	wt, err := t.worktree(ctx, cand, "review")
	if err != nil {
		return protocol.Result{}, false, t.failf(ctx, "review", "worktree: %v", err)
	}
	rev.wt = wt
	t.mu.Lock()
	t.members["review"] = rev
	t.busy["review"] = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.busy, "review")
		t.mu.Unlock()
	}()
	if err := t.checks(ctx, wt); err != nil {
		t.base = cand // keep candidate as next assignment base
		t.note("lead", fmt.Sprintf("checks failed on candidate %s: %v", short(cand), err))
		return protocol.Result{}, false, nil
	}
	for turn := 0; turn < reviewTurns; turn++ {
		o, err := t.call(ctx, rev, t.drain(rev.id), "", cand, false)
		if err != nil {
			return protocol.Result{}, false, t.failf(ctx, "review", "reviewer turn: %v", err)
		}
		switch o.Action {
		case "approve":
			if err := t.verifyCandidate(wt, cand); err != nil {
				return protocol.Result{}, false, t.failf(ctx, "review", "candidate changed during review: %v", err)
			}
			if err := t.ensureNetChange(ctx, cand); err != nil {
				t.note("lead", err.Error())
				return protocol.Result{}, false, nil
			}
			res, err := t.publish(ctx, t.job.Base, cand, o.Summary)
			if err != nil {
				return protocol.Result{}, false, err
			}
			return res, true, nil
		case "changes", "wait":
			t.base = cand // rework continues from the reviewed candidate
			t.logf(ctx, rev.id, "reviewer", "decision", "", o.Action+": "+o.Summary)
			if o.Action == "wait" {
				t.mu.Lock()
				same := t.lastWait == cand
				t.lastWait = cand
				t.mu.Unlock()
				if same {
					// A repeated wait on the same candidate is a dead end:
					// stop and surface the reviewer summary as needs_input.
					if err := t.logf(ctx, rev.id, "reviewer", "decision", "", "wait repeated on "+short(cand)); err != nil {
						return protocol.Result{}, false, err
					}
					return protocol.Result{Status: "needs_input", Summary: o.Summary, Spec: t.spec}, true, nil
				}
			}
			t.note("lead", fmt.Sprintf("reviewer %s: %s", o.Action, o.Summary))
			return protocol.Result{}, false, nil

		}
	}
	t.note("lead", fmt.Sprintf("reviewer exceeded %d turns", reviewTurns))
	return protocol.Result{}, false, nil
}

// ensureNetChange refuses to publish a candidate whose tree is identical to
// the original job base: review must never publish a net empty change.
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
// prevents waking a member that is inside a model session.
func (t *team) deliver(ctx context.Context, from, to, text string) {
	if text == "" {
		return
	}
	if to == "reviewer" {
		to = "review"
	}
	t.queueMessage(ctx, from, to, text)
	t.mu.Lock()
	m := t.members[to]
	canWake := false
	if m != nil && !t.busy[to] {
		switch m.role {
		case "lead":
			// The normal Lead turn is suspended during a review only.
			canWake = from == "review"
		case "worker":
			if r := t.res[m.id]; r != nil && r.err == nil {
				canWake = true
			}
		case "reviewer":
			canWake = true // previously active reviewer, now idle
		}
	}
	if canWake {
		t.busy[to] = true
	}
	t.mu.Unlock()
	if !canWake {
		return
	}
	defer func() {
		t.mu.Lock()
		delete(t.busy, to)
		t.mu.Unlock()
	}()
	_, err := t.call(ctx, m, t.drain(m.id), "Answer "+from+" using cv_talk if you have something to add. This turn is for discussion only.", "", true)
	if err != nil {
		t.logf(ctx, m.id, m.role, "failure", "", oneLine("answer turn: "+err.Error()))
	}
}

func (t *team) queueMessage(ctx context.Context, from, to, text string) {
	t.logf(ctx, from, t.roleOf(from), "message", to, text)
	t.mu.Lock()
	t.inbox[to] = append(t.inbox[to], msg{From: from, Text: text})
	t.mu.Unlock()
	if to == "lead" {
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
}

// ---- model invocation ----

func (t *team) call(ctx context.Context, m *member, inbox []msg, task, cand string, reply bool) (operation, error) {
	t.mu.Lock()
	m.calls++
	calls := m.calls
	t.mu.Unlock()
	if calls > 40 {
		return operation{}, fmt.Errorf("member %s exceeded call cap", m.id)
	}
	t.mu.Lock()
	base, spec := t.base, t.spec
	roster := append([]string(nil), t.order...)
	roles := map[string]string{}
	for id, mm := range t.members {
		roles[id] = mm.role
	}
	t.mu.Unlock()

	role := instructions(m.role, t.job.Board)
	if reply {
		role = "You are participating in a private discussion. You can use cv_talk to reply. No formal decisions or edits."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Agent: %s\n\n", m.id)
	fmt.Fprintf(&b, "# Role\n\nYou are the %s.\n\n%s\n", m.role, role)
	if task != "" {
		fmt.Fprintf(&b, "\n# Task\n\n%s\n", task)
	}
	p := t.job.Project
	fmt.Fprintf(&b, "\n# Project\n\nName: %s\nKind: %s\nCheckout: %s\nBranch: %s\n", p.Name, p.Kind, m.wt, t.branch)
	iss := t.job.Issue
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
		fmt.Fprintf(&b, "Check: %s\n", strings.Join(c, " "))
	}
	if iss.Closed {
		fmt.Fprintf(&b, "Issue closed\n")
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
	fmt.Fprintf(&b, "\n# Shared context\n\nSpec: %s\nOriginal base: %s\nCurrent base: %s\n", spec, t.job.Base, base)
	switch {
	case len(t.job.Project.Checks) == 0:
		fmt.Fprintf(&b, "Checks: none\n")
	case m.role == "reviewer" && cand != "":
		fmt.Fprintf(&b, "Checks: passed\n")
	default:
		fmt.Fprintf(&b, "Checks: pending\n")
	}
	fmt.Fprintf(&b, "\n# Team\n\nlead:lead\n")
	for _, id := range roster {
		fmt.Fprintf(&b, "%s:%s\n", id, roles[id])
	}
	fmt.Fprintf(&b, "review:reviewer\n")
	fmt.Fprintf(&b, "\nWorker capacity: %d\n", t.models.MaxWorkers)
	if t.job.Board {
		fmt.Fprintf(&b, "Board: enabled\n")
	} else {
		fmt.Fprintf(&b, "Board: disabled\n")
	}
	if t.job.Feedback != "" {
		fmt.Fprintf(&b, "Feedback: %s\n", t.job.Feedback)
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
		changed, err := runCmd(ctx, []string{"git", "diff", "--name-status", t.job.Base, cand, "--"}, m.wt, "")
		if err != nil {
			return operation{}, fmt.Errorf("review changes: %w", err)
		}
		fmt.Fprintf(&b, "\n# Changed files\n\n%s\n", strings.TrimSpace(changed))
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
	dir := t.dir
	if m.wt != "" {
		dir = m.wt // every member with a worktree runs inside it
	}
	out, stdout, err := newSession(cctx, t, m, reply).run(dir, in)
	cancel()
	// model_out is logged even when the call failed; full contents.
	if logErr := t.logModel(ctx, m.id, m.role, "model_out", stdout); logErr != nil {
		return operation{}, logErr
	}
	if err != nil {
		return operation{}, fmt.Errorf("phase model-call: %v", err)
	}
	t.remember(m, fmt.Sprintf("%s: %s", m.role, oneLine(stdout)))
	return out, nil
}
