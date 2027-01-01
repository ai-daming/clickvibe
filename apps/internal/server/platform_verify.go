package server

// Server side of the cross-platform verification protocol (#828): the four
// /api/v1/exec/platform-verify/{request,query,claim,receipt} operations over
// the existing authenticated execution channel, a bounded wait, short-lived
// verification leases, durable records restored on restart, and idempotent
// request and receipt handling. The Server never calls a model, never
// touches delivery, review or merge authority, and never changes which
// claim owns the issue: a verification lease is not an issue claim.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyDirName is the managed directory holding one JSON record per
// platform-verify request, keyed by project. The name doubles as the
// restored-on-restart source of truth.
const verifyDirName = "verify"

// verifyRecord is the authoritative server state for one request. Lease is
// the live verification lease credential; it never leaves the Server except
// inside a PlatformVerifyClaim answer, and a terminal record clears it so a
// late fetch or receipt can never authenticate again.
type verifyRecord struct {
	Request  p.PlatformVerifyRequest `json:"request"`
	State    string                  `json:"state"`
	Deadline time.Time               `json:"deadline"`
	Attempt  int                     `json:"attempt,omitempty"`
	Lease    string                  `json:"lease,omitempty"`
	// LeaseUntil is bounded by both the lease TTL and the request deadline,
	// so a lease never outlives the wait it serves.
	LeaseUntil time.Time `json:"lease_until,omitzero"`
	RunnerID   string    `json:"runner_id,omitempty"`
	// OriginRunner is the runner identity hosting the original Team's
	// claim. It never supplements its own request: a matching poll from
	// the same Runner process skips the record, so the missing-platform
	// verification is always executed by an independent environment.
	OriginRunner string                   `json:"origin_runner,omitempty"`
	Receipt      *p.PlatformVerifyReceipt `json:"receipt,omitempty"`
	// Reason explains an untested record that carries no receipt: the
	// deadline passed without a matching Runner, or a matching Runner never
	// delivered an accepted result.
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	// Generation counts the record's waiting instances: 1 for the original
	// request, +1 on every reopen (verifyReopenLocked). It travels to the
	// page only as the opaque EnvReverifyOffer.ExpectedWaitID, so a click
	// rendered for one waiting instance can never settle a later one.
	Generation int `json:"generation,omitempty"`
}

// platformVerifyNeverLaunched reports whether an accepted receipt verifiably
// launched none of the requested commands, so an explicit exact replay may
// open a fresh attempt without replaying any command that already ran or
// wrote as a side effect. Every command must be untested, and no command may
// carry the preparation-ran marker: a failed dependency restore started a
// process that could have had effects even though the requested command
// itself did not start. Restore evidence has the same force without the
// marker: a recorded restore outcome means the restore process really ran
// in the candidate checkout, so a replay may silently re-run it only when
// it is requested again explicitly, never as an automatic absence.
func platformVerifyNeverLaunched(r *p.PlatformVerifyReceipt) bool {
	if r == nil || r.Outcome != p.PlatformVerifyUntested || len(r.Commands) == 0 {
		return false
	}
	for _, c := range r.Commands {
		if c.Outcome != p.PlatformVerifyUntested {
			return false
		}
		if c.Restore != nil || strings.HasPrefix(c.Cause, p.PlatformVerifyPreparationCause) {
			return false
		}
	}
	return true
}

// verifyNormalizedReceipt rewrites an already structurally validated
// receipt into the form the Server persists and compares (#1190): every
// requested command carries exactly one fact per required Go case — the
// facts the receipt actually reported are kept as-is, and the required
// cases it never reported (an older Runner can only produce this shape)
// become explicit untested facts with the bounded incomplete-evidence
// cause — while the receipt's own declared outcome, execution windows and
// known causes stay untouched. ok is false when the receipt's command list
// does not account for the request, so it can neither be compared with an
// accepted result nor persisted.
func verifyNormalizedReceipt(req p.PlatformVerifyRequest, r p.PlatformVerifyReceipt) (p.PlatformVerifyReceipt, bool) {
	results := p.PlatformVerifyNormalizeResults(req, r.Commands)
	if results == nil {
		return r, false
	}
	r.Commands = results
	return r, true
}

func (s *Server) verifyPath(project, requestID string) string {
	return filepath.Join(s.root, verifyDirName, project, requestID+".json")
}

// verifyTable serializes the in-memory records and their disk writes. The
// record count is small and the operations are short; one mutex keeps the
// state machine's read-modify-write cycles atomic across the four endpoints
type verifyTable struct {
	mu      sync.Mutex
	records map[string]map[string]*verifyRecord // project -> request id -> record
}

// restoreVerifyRecords loads the durable records written by an earlier
// process. A record that no longer matches its on-disk identity or whose
// request does not validate is skipped, mirroring the lease restore's
// handling of interrupted or foreign residue.
func (s *Server) restoreVerifyRecords() error {
	s.verify.records = map[string]map[string]*verifyRecord{}
	base := filepath.Join(s.root, verifyDirName)
	projects, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, pd := range projects {
		if !pd.IsDir() {
			continue
		}
		if _, ok := s.projects[pd.Name()]; !ok {
			continue
		}
		files, err := os.ReadDir(filepath.Join(base, pd.Name()))
		if err != nil {
			return err
		}
		for _, f := range files {
			name := f.Name()
			if !strings.HasSuffix(name, ".json") || !f.Type().IsRegular() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(base, pd.Name(), name))
			if err != nil {
				return err
			}
			var rec verifyRecord
			if err := json.Unmarshal(data, &rec); err != nil {
				continue
			}
			id := strings.TrimSuffix(name, ".json")
			if rec.Request.RequestID != id || rec.Request.Binding.Project != pd.Name() ||
				rec.Request.Validate() != nil || rec.Deadline.IsZero() || rec.State == "" {
				continue
			}
			// The persisted terminal state is the effective acceptance of the
			// required cases (#1190), not the receipt's command execution
			// outcome. A record written before this reconciliation (or by an
			// older Server) reloads at its effective acceptance, so a required
			// case without a passed fact can never reload as passed. The
			// in-memory state is authoritative from here; the next save of the
			// record persists the reconciled conclusion.
			if rec.Receipt != nil {
				switch rec.State {
				case p.PlatformVerifyPassed, p.PlatformVerifyFailed, p.PlatformVerifyUntested:
					if eff := p.PlatformVerifyEffectiveOutcome(rec.Request, rec.Receipt.Commands); eff != "" && eff != rec.State {
						rec.State = eff
					}
				}
			}
			if s.verify.records[pd.Name()] == nil {
				s.verify.records[pd.Name()] = map[string]*verifyRecord{}
			}
			s.verify.records[pd.Name()][id] = &rec
		}
	}
	return nil
}

// verifyLookup returns the project's record table; nil when unknown.
func (s *Server) verifyLookup(project, requestID string) *verifyRecord {
	if m := s.verify.records[project]; m != nil {
		return m[requestID]
	}
	return nil
}

// verifySnapshot returns a durable copy of one record: the same JSON
// representation restart restores. A mutation whose persistence fails must
// roll the in-memory state back to this copy, so an exact retry answers
// from the disk-bound state instead of an advanced state that exists only
// in memory (the receipt replay must never report duplicate/passed while
// the disk still holds the old record).
func verifySnapshot(rec *verifyRecord) verifyRecord {
	data, err := json.Marshal(rec)
	if err != nil {
		// A record that cannot be encoded can never be persisted either.
		// Returning the shallow header keeps the rollback path total: the
		// caller restores a value that no longer carries the advanced state.
		return verifyRecord{Request: rec.Request, Deadline: rec.Deadline}
	}
	var cp verifyRecord
	if err := json.Unmarshal(data, &cp); err != nil {
		return verifyRecord{Request: rec.Request, Deadline: rec.Deadline}
	}
	return cp
}

// verifySave persists one record atomically.
func (s *Server) verifySave(rec *verifyRecord) error {
	path := s.verifyPath(rec.Request.Binding.Project, rec.Request.RequestID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return s.atomicWrite(path, rec)
}

// verifyNormalize advances one record's wait state to the current instant.
// An unreturned expired lease returns the request to pending until its
// deadline, and a deadline reached without an accepted receipt becomes an
// explicit untested conclusion naming every requested command — never a
// false pass and never an open wait. It reports whether the record changed
// and therefore needs persisting.
func verifyNormalize(rec *verifyRecord, now time.Time) bool {
	changed := false
	if rec.State == p.PlatformVerifyClaimed && !now.Before(rec.LeaseUntil) {
		rec.State = p.PlatformVerifyPending
		rec.Lease, rec.LeaseUntil, rec.RunnerID = "", time.Time{}, ""
		changed = true
	}
	if rec.State == p.PlatformVerifyPending && !now.Before(rec.Deadline) {
		rec.State = p.PlatformVerifyUntested
		// The two ways a bounded wait ends without a result stay
		// distinguishable: no Runner ever matched the target, or a matching
		// Runner never delivered an accepted receipt.
		if rec.Attempt > 0 {
			rec.Reason = p.PlatformVerifyReasonNoResult
		} else {
			rec.Reason = p.PlatformVerifyReasonNoMatchingRunner
		}
		rec.UpdatedAt = now.UTC()
		changed = true
	}
	return changed
}

// verifyStatus projects a record into the wire status. stale is the
// binding's staleness against the original Team's current job and progress:
// empty means applicable, anything else marks the result historical only.
func verifyStatus(rec *verifyRecord, stale string) p.PlatformVerifyStatus {
	st := p.PlatformVerifyStatus{
		Request:     rec.Request,
		State:       rec.State,
		Deadline:    rec.Deadline,
		Applicable:  stale == "",
		StaleReason: stale,
		UpdatedAt:   rec.UpdatedAt,
	}
	switch rec.State {
	case p.PlatformVerifyClaimed:
		st.Attempt = rec.Attempt
		until := rec.LeaseUntil
		st.LeaseUntil = &until
	case p.PlatformVerifyPassed, p.PlatformVerifyFailed, p.PlatformVerifyUntested:
		st.Attempt = rec.Attempt
		if rec.Receipt != nil {
			st.Receipt = rec.Receipt
			st.Untested = untestedNames(rec.Receipt.Commands)
		} else {
			st.Reason = rec.Reason
			for _, c := range rec.Request.Commands {
				st.Untested = append(st.Untested, c.Name)
			}
		}
	}
	return st
}

func untestedNames(commands []p.PlatformVerifyCommandResult) []string {
	var names []string
	for _, c := range commands {
		if c.Outcome == p.PlatformVerifyUntested {
			names = append(names, c.Name)
		}
	}
	return names
}

// verifyBindingStale reads the issue's current progress and reports whether
// the binding still describes the original Team's claim, candidate,
// baseline and requirement version.
func (s *Server) verifyBindingStale(ctx context.Context, j p.Job, binding p.PlatformVerifyBinding) (string, error) {
	pr, ok := s.projects[j.Project.Name]
	if !ok || pr.Name != binding.Project || j.Issue.ID != binding.Issue || p.RunSession(j.Claim) != binding.OriginSession {
		return p.PlatformVerifyStaleOrigin, nil
	}
	current, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil {
		return "", err
	}
	return binding.StaleReason(j, current), nil
}

// verifyIndependentRunnerOnline reads the Server's local online-Runner
// facts — the same heartbeat registry behind GET /api/status and dispatch
// preference — and reports whether some Runner other than the request's
// origin Runner is online and matches the target's GOOS/optional GOARCH.
// Only online matters: a busy online Runner keeps the bounded wait, while
// an offline Runner or one with an unknown platform never matches (#1163).
func (s *Server) verifyIndependentRunnerOnline(target p.PlatformTarget, originRunner string) bool {
	for _, e := range s.onlineCapabilityEntries() {
		if e.ID == originRunner || e.Platform == "" {
			continue
		}
		plat, ok := p.ParseRunnerPlatform(e.Platform)
		if !ok {
			continue
		}
		if target.Matches(plat.GOOS, plat.GOARCH) {
			return true
		}
	}
	return false
}

// verifyReopenLocked reopens one untested proven-absence record for a
// fresh bounded attempt with the same wait bound as its original request.
// The caller holds the verify table lock; on a persist failure the record
// rolls back to its disk-bound state, so an exact retry re-derives the
// same reopen from what the answer actually promised.
func (s *Server) verifyReopenLocked(rec *verifyRecord, prior string) error {
	before := verifySnapshot(rec)
	now := s.now()
	verifyReopenNote(rec, prior)
	rec.Generation++
	rec.State = p.PlatformVerifyPending
	rec.Attempt = 0
	rec.Reason = ""
	rec.Receipt = nil
	rec.Lease, rec.LeaseUntil, rec.RunnerID = "", time.Time{}, ""
	rec.Deadline = rec.Request.Deadline(now).UTC()
	rec.UpdatedAt = now.UTC()
	if err := s.verifySave(rec); err != nil {
		*rec = before
		return err
	}
	return nil
}

// platformVerifyRequest records the original Team's bounded-wait request on
// its own uploaded candidate. The claim must be live and the binding must
// exactly describe the claim's issue and currently installed progress;
// anything else is rejected before any record is written. A replay of the
// identical request is idempotent and returns the current status; the same
// request id with different content is a conflict.
func (s *Server) platformVerifyRequest(ctx context.Context, key string, req p.PlatformVerifyRequest) (p.PlatformVerifyStatus, error) {
	if err := req.Validate(); err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	l, err := s.currentLease(key, false)
	if err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	j := l.Job
	if _, ok := s.projects[req.Binding.Project]; !ok || req.Binding.Project != j.Project.Name || req.Binding.Issue != j.Issue.ID {
		return p.PlatformVerifyStatus{}, errors.New("platform verify: request does not match the claimed issue")
	}
	stale, err := s.verifyBindingStale(ctx, j, req.Binding)
	if err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	if stale != "" {
		return p.PlatformVerifyStatus{}, fmt.Errorf("platform verify: binding no longer matches the current work: %s", stale)
	}

	// The accept-time availability fact (#1163): whether the Server can
	// already see an online independent Runner matching the target. The
	// origin Runner is excluded with the same scheduling semantics the
	// claim path applies, so a single-Runner setup fails fast instead of
	// holding a wait no poll can ever answer.
	independentMatch := s.verifyIndependentRunnerOnline(req.Target, l.RunnerID)

	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	if existing := s.verifyLookup(req.Binding.Project, req.RequestID); existing != nil {
		if !existing.Request.Equal(req) {
			return p.PlatformVerifyStatus{}, errors.New("platform verify: request id already used by a different request")
		}
		if err := s.verifyStep(existing); err != nil {
			return p.PlatformVerifyStatus{}, err
		}
		// An untested conclusion with no receipt from no matching Runner is
		// a proven absence: nothing ever matched, so nothing could have run.
		// An accepted receipt may also reopen only when every requested
		// command verifiably never launched and no preparation step ran:
		// a partial receipt keeps its passed command evidence for the
		// supplementary missing-argv request, a preparation that ran may
		// have had effects, and a passed or failed receipt keeps its real
		// execution evidence. A claimed attempt whose Runner never delivered
		// a receipt (no-result) is an unknown outcome, not a proven absence:
		// the command may have started and had side effects, so an identical
		// status requery never releases it for another automatic attempt —
		// recovery is an explicit new request for the same candidate, which
		// another Runner may claim, and any late receipt for the old lease
		// stays stale as before. An explicit replay of the exact same request
		// (same unchanged candidate, baseline, requirement, target, scope
		// and commands) may reopen only the proven-absent cases so a fixed
		// environment or another suitable machine can complete it; late,
		// duplicate or conflicting receipts still cannot replace the
		// current attempt's conclusion. A proven absence from no matching
		// Runner reopens only when an independent target-matching Runner is
		// online right now: without one, replaying the same request would
		// just re-pend the record for another guaranteed timeout (#1163).
		untestedWaitMiss := existing.State == p.PlatformVerifyUntested && existing.Receipt == nil &&
			existing.Reason == p.PlatformVerifyReasonNoMatchingRunner && independentMatch
		untestedReceipt := existing.State == p.PlatformVerifyUntested &&
			platformVerifyNeverLaunched(existing.Receipt)
		if existing.State == p.PlatformVerifyUntested && existing.Receipt == nil &&
			existing.Reason == p.PlatformVerifyReasonNoResult && !untestedWaitMiss && !untestedReceipt {
			// An unknown claimed run stays an explicit unknown: note the
			// declined automatic reopen so the recovery trail names the
			// reason and the preserved binding, once per requery.
			verifyUnknownNote(existing)
		}
		if untestedWaitMiss || untestedReceipt {
			// Preserve the prior absence cause in the audit trail before the
			// fresh attempt replaces it; the accepted receipt itself stays
			// archived wherever the non-passing result was recorded.
			prior := existing.Reason
			if existing.Receipt != nil {
				prior = existing.Receipt.Cause
			}
			if err := s.verifyReopenLocked(existing, prior); err != nil {
				return p.PlatformVerifyStatus{}, err
			}
		}
		return verifyStatus(existing, ""), nil
	}
	rec := &verifyRecord{
		Request:      req,
		State:        p.PlatformVerifyPending,
		Deadline:     req.Deadline(s.now()).UTC(),
		OriginRunner: l.RunnerID,
		UpdatedAt:    s.now().UTC(),
		Generation:   1,
	}
	// Fail fast (#1163): without an online independent target-matching
	// Runner the bounded wait can never be claimed — the origin Runner is
	// excluded from its own request — so the request concludes immediately
	// as an explicit untested proven absence naming every untested command,
	// exactly like a wait that expired without any matching Runner.
	if !independentMatch {
		rec.State = p.PlatformVerifyUntested
		rec.Reason = p.PlatformVerifyReasonNoMatchingRunner
	}
	if err := s.verifySave(rec); err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	if s.verify.records[req.Binding.Project] == nil {
		s.verify.records[req.Binding.Project] = map[string]*verifyRecord{}
	}
	s.verify.records[req.Binding.Project][req.RequestID] = rec
	return verifyStatus(rec, ""), nil
}

// platformVerifyQuery answers the original Team's status read. The result
// stays readable once the binding has gone stale, but is then explicitly
// marked non-applicable with the stale reason so a historical receipt can
// never pass as current evidence.
func (s *Server) platformVerifyQuery(ctx context.Context, key string, q p.PlatformVerifyQuery) (p.PlatformVerifyStatus, error) {
	if err := q.Validate(); err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	j, err := s.current(key, false)
	if err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	s.verify.mu.Lock()
	rec := s.verifyLookup(j.Project.Name, q.RequestID)
	if rec == nil {
		s.verify.mu.Unlock()
		return p.PlatformVerifyStatus{}, errors.New("platform verify: no such request")
	}
	if err := s.verifyStep(rec); err != nil {
		s.verify.mu.Unlock()
		return p.PlatformVerifyStatus{}, err
	}
	frozen := *rec
	s.verify.mu.Unlock()
	stale, err := s.verifyBindingStale(ctx, j, frozen.Request.Binding)
	if err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	return verifyStatus(&frozen, stale), nil
}

// verifyOriginJob resolves the origin Team's live claim job behind a
// record's binding, or nil when no live lease matches the binding's origin
// runner, issue and session.
func (s *Server) verifyOriginJob(rec *verifyRecord) *p.Job {
	b := rec.Request.Binding
	s.leases.Lock()
	defer s.leases.Unlock()
	now := s.now()
	for _, l := range s.active {
		if l.Released || !now.Before(l.Until) {
			continue
		}
		j := l.Job
		if l.RunnerID == rec.OriginRunner && j.Project.Name == b.Project &&
			j.Issue.ID == b.Issue && p.RunSession(j.Claim) == b.OriginSession {
			return &j
		}
	}
	return nil
}

// verifyClaimStale revalidates a record's binding at dispatch time against
// the origin Team's live claim and currently installed progress — the same
// staleness the request and query paths check, so a candidate, baseline or
// requirement that changed after the request was posted stops dispatching
// instead of handing an idle Runner a lease for a stale head. An origin
// claim that no longer matches the binding, or progress that cannot be
// read, likewise keeps the request undispatched; the origin's own query
// surfaces the exact reason or read error.
func (s *Server) verifyClaimStale(ctx context.Context, rec *verifyRecord) (string, error) {
	j := s.verifyOriginJob(rec)
	if j == nil {
		return p.PlatformVerifyStaleClaim, nil
	}
	return s.verifyBindingStale(ctx, *j, rec.Request.Binding)
}

// platformVerifyClaim hands one pending, target-matching request to an idle
// Runner presenting a valid runner identity. The lease is bounded by both
// the TTL and the request's own deadline. An empty lease result means no
// request matched; the caller answers 204.
func (s *Server) platformVerifyClaim(ctx context.Context, poll p.PlatformVerifyClaimPoll, runner runnerIdentity) (p.PlatformVerifyClaim, error) {
	if err := poll.Validate(); err != nil {
		return p.PlatformVerifyClaim{}, err
	}
	if runner.id == "" {
		return p.PlatformVerifyClaim{}, errors.New("platform verify: runner identity required")
	}
	now := s.now()
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	for _, project := range s.Projects() {
		ids := make([]string, 0, len(s.verify.records[project]))
		for id := range s.verify.records[project] {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			rec := s.verify.records[project][id]
			if err := s.verifyStep(rec); err != nil {
				return p.PlatformVerifyClaim{}, err
			}
			if rec.State != p.PlatformVerifyPending || !now.Before(rec.Deadline) {
				continue
			}
			if !rec.Request.Target.Matches(poll.HostOS, poll.HostArch) {
				continue
			}
			// The Runner hosting the original Team never supplements its own
			// request; a second, independent Runner on the same platform can.
			if rec.OriginRunner != "" && rec.OriginRunner == runner.id {
				continue
			}
			// Dispatch-time revalidation: the binding was checked when the
			// request was posted, but the origin's candidate, baseline or
			// requirement may have changed since. A stale or unreadable
			// binding stays undispatched — this poll neither grants nor
			// fails, and the record keeps its own deadline expiry path.
			stale, err := s.verifyClaimStale(ctx, rec)
			if err != nil {
				continue
			}
			if stale != "" {
				continue
			}
			until := now.Add(p.PlatformVerifyLeaseTTL)
			if rec.Deadline.Before(until) {
				until = rec.Deadline
			}
			before := verifySnapshot(rec)
			rec.State = p.PlatformVerifyClaimed
			rec.Attempt++
			rec.Lease = token()
			rec.LeaseUntil = until.UTC()
			rec.RunnerID = runner.id
			rec.UpdatedAt = now.UTC()
			if err := s.verifySave(rec); err != nil {
				*rec = before
				return p.PlatformVerifyClaim{}, err
			}
			return p.PlatformVerifyClaim{
				Request:    rec.Request,
				Attempt:    rec.Attempt,
				Lease:      rec.Lease,
				LeaseUntil: rec.LeaseUntil,
			}, nil
		}
	}
	return p.PlatformVerifyClaim{}, nil
}

// platformVerifyReceipt applies a claiming Runner's receipt. The lease
// header authenticates the exact live attempt; a receipt for an expired or
// superseded attempt is stale, a well-formed receipt that disagrees with
// its request is a conflict, and neither ever changes the current status.
// An exact replay of the accepted receipt stays idempotent.
func (s *Server) platformVerifyReceipt(ctx context.Context, lease string, r p.PlatformVerifyReceipt) (p.PlatformVerifyReceiptAck, error) {
	if err := r.Validate(); err != nil {
		return p.PlatformVerifyReceiptAck{}, err
	}
	if lease == "" {
		return p.PlatformVerifyReceiptAck{}, errors.New("platform verify: verification lease header required")
	}
	_ = ctx // reserved: no model call and no issue write happens on this path

	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	rec := s.verifyLookup(r.Binding.Project, r.RequestID)
	if rec == nil {
		return p.PlatformVerifyReceiptAck{}, errors.New("platform verify: no such request")
	}
	now := s.now()
	if err := s.verifyStep(rec); err != nil {
		return p.PlatformVerifyReceiptAck{}, err
	}
	current := verifyStatus(rec, "")
	// A terminal conclusion is final: only an exact replay is a duplicate,
	// any other receipt is a conflict that leaves the status untouched.
	if rec.State == p.PlatformVerifyPassed || rec.State == p.PlatformVerifyFailed ||
		(rec.State == p.PlatformVerifyUntested && rec.Receipt != nil) {
		if rec.Receipt != nil {
			// An exact replay is a duplicate whether the stored receipt is the
			// raw wire form or the normalized persisted form (#1190): the
			// normalization is deterministic, so replaying the same raw receipt
			// normalizes to the stored record and changes nothing.
			norm, comparable := verifyNormalizedReceipt(rec.Request, r)
			if r.Equal(*rec.Receipt) || (comparable && norm.Equal(*rec.Receipt)) {
				return p.PlatformVerifyReceiptAck{Outcome: p.PlatformVerifyReceiptDuplicate, Status: current}, nil
			}
		}
		verifyNote("platform verify receipt conflicts with the accepted result", r, "")
		return p.PlatformVerifyReceiptAck{
			Outcome: p.PlatformVerifyReceiptConflict,
			Reason:  "platform verify: the request already carries a different accepted result",
			Status:  current,
		}, nil
	}
	// Past this point the record is pending (its lease expired or was
	// reverted) or claimed. Only the exact live lease answers its attempt.
	if rec.State != p.PlatformVerifyClaimed || rec.Lease != lease || !now.Before(rec.LeaseUntil) {
		verifyNote("platform verify stale receipt", r, "")
		return p.PlatformVerifyReceiptAck{
			Outcome: p.PlatformVerifyReceiptStale,
			Reason:  "platform verify: the verification lease is no longer active",
			Status:  current,
		}, nil
	}
	if err := r.ValidateFor(rec.Request, rec.Attempt); err != nil {
		reason := clipRunes(Safe(err), p.PlatformVerifyMaxCauseRunes)
		verifyNote("platform verify receipt rejected", r, reason)
		return p.PlatformVerifyReceiptAck{
			Outcome: p.PlatformVerifyReceiptConflict,
			Reason:  reason,
			Status:  current,
		}, nil
	}
	// Persist the normalized receipt under its effective acceptance (#1190):
	// the declared command outcome stays a visible fact inside the receipt,
	// while the record's terminal state is derived with failure dominance —
	// a zero-exit command whose required cases lack passed facts lands as
	// untested, a failed case as failed — so the conclusion survives restart
	// and replay independently of the command execution outcome.
	normed, comparable := verifyNormalizedReceipt(rec.Request, r)
	effective := p.PlatformVerifyEffectiveOutcome(rec.Request, normed.Commands)
	if !comparable || effective == "" {
		// ValidateFor already accounted every command, so this is a defensive
		// fail-closed branch: the receipt conflicts and nothing is applied.
		verifyNote("platform verify receipt cannot be normalized to the request", r, "")
		return p.PlatformVerifyReceiptAck{
			Outcome: p.PlatformVerifyReceiptConflict,
			Reason:  "platform verify: the receipt does not account for the requested commands",
			Status:  current,
		}, nil
	}
	before := verifySnapshot(rec)
	receipt := normed
	rec.Receipt = &receipt
	rec.State = effective
	rec.Lease, rec.LeaseUntil, rec.RunnerID = "", time.Time{}, ""
	rec.UpdatedAt = now.UTC()
	if err := s.verifySave(rec); err != nil {
		// The conclusion exists only in memory until the rename commits;
		// on failure the record goes back to its claimed state so the same
		// lease can retry the exact receipt and the disk never lags the
		// answer the Server gives.
		*rec = before
		return p.PlatformVerifyReceiptAck{}, err
	}
	if rec.State != p.PlatformVerifyPassed {
		verifyNote("platform verify non-passing result recorded", *rec.Receipt, rec.Receipt.Cause)
	}
	return p.PlatformVerifyReceiptAck{Outcome: p.PlatformVerifyReceiptAccepted, Status: verifyStatus(rec, "")}, nil
}

// verifyByLease finds the record an active verification lease belongs to,
// for the read-only candidate fetch. A lease that has expired or whose
// record already carries a result authorizes nothing.
func (s *Server) verifyByLease(lease string) *verifyRecord {
	if lease == "" {
		return nil
	}
	now := s.now()
	s.verify.mu.Lock()
	defer s.verify.mu.Unlock()
	for _, m := range s.verify.records {
		for _, rec := range m {
			if rec.Lease == lease && rec.State == p.PlatformVerifyClaimed && now.Before(rec.LeaseUntil) {
				return rec
			}
		}
	}
	return nil
}
