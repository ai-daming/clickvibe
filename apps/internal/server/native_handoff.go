package server

import (

	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Remember only ordinary work polls from live, identified runners. A poll
// never refreshes a heartbeat. No machine name or account leaves the server.
func (s *Server) observePlatform(ctx context.Context) {
	r, _ := ctx.Value(claimRunnerKey{}).(runnerIdentity)
	plat, ok := claimPlatformOf(ctx)
	if r.id == "" {
		return
	}
	s.runnersMu.Lock()
	defer s.runnersMu.Unlock()
	rec, known := s.runners[r.id]
	if !known {
		return
	}
	rec.platform = ""
	if ok {
		rec.platform = plat.String()
	}
	s.runners[r.id] = rec
}

func (s *Server) onlinePlatforms() []string {
	entries := s.onlineCapabilityEntries()
	var out []string
	for _, e := range entries {
		if e.Platform != "" {
			out = append(out, e.Platform)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Preference only for capability waits (#1064). A capability wait is
// stricter than any preference: only an online Runner whose live capability
// fact is ready (and whose platform matches when explicitly narrowed) may
// claim; unknown/offline/mismatched Runners never satisfy it, and it never
// falls back to a non-matching Runner. A plain platform handoff (#1062)
// has no per-request restriction here — its due-pass adjudication below
// keeps the issue on the target and judges every target Runner against
// the same snapshot admission uses.
func (s *Server) preferNative(ctx context.Context, w *extWait) bool {
	if w == nil || w.Stage != p.WaitStagePlatform || w.Capability == nil {
		return false
	}
	return !s.claimerMeetsCapability(ctx, *w.Capability, w.Platform)
}

// handoffFleet is one due-pass adjudication of a plain platform handoff's
// target platform (#1199): what the one heartbeat registry, the candidate's
// proved platform conditions and the project's model requirements can prove
// about each of that platform's Runners at this instant. The categories are
// per-Runner facts, never a platform-string verdict: a platform match or a
// single full Runner never proves the whole fleet's eligibility, and a fact
// only a real claim can settle (the slot gate, the environment chain, the
// issue lease) stays with admission.
type handoffFleet struct {
	offline  int // registered target Runners whose heartbeat lapsed
	full     int // eligible, self-reported slots full
	free     int // eligible with a confirmed free slot
	mismatch int // provably ineligible: declared platform facts or a model requirement exclude it
	unknown  int // eligibility not provable either way yet (undeclared platform, absent load report, unknown capability facts)
}

// adjudicatePlatformHandoff is the ordinary handoff judgment (#1199) that
// replaced the #1128 missing-target pause: a due plain platform handoff is
// judged against the same heartbeat snapshot the claim reads, and while the
// target condition is still missing the issue stays queued on its own
// persisted wait — progress kept, no slot consumed, no Team started, no
// failure counted, the original platform never reclaimed into the idle
// loop, and no missing-target cause pauses for a human. The fleet
// snapshot is display evidence only: a request whose platform matches the
// persisted target always proceeds to the ordinary claim — the actual
// claim's capability gates, slot gate and issue lease stay the only
// authority over the real handout — and only an explicit human pause or
// cancel ends the handoff early.
func (s *Server) adjudicatePlatformHandoff(ctx context.Context, pr p.Project, i p.Issue, d *decision, base string, w *extWait, open map[string]bool) (bool, error) {
	// A request whose platform matches the persisted target always proceeds
	// to the ordinary claim before any fleet read — never gated by the
	// heartbeat's full/free split, any snapshot verdict, or a display read
	// failure (#1199). A node updates its stats and claims its slots
	// synchronously while the heartbeat travels separately, so a stale,
	// lapsed or absent load report proves nothing about the slot the
	// poller holds right now: the actual claim rules — the Server's
	// capability gates and issue lease, plus the Runner's own slot gate —
	// stay the only authority over the real handout. The snapshot below is
	// display evidence only.
	if current, ok := claimPlatformOf(ctx); ok && current.String() == w.Platform {
		return true, nil
	}
	return false, s.refreshPlatformHandoffDisplay(ctx, pr, i, d, base, w, open)
}

// refreshPlatformHandoffDisplay rewrites one queued plain platform
// handoff's displayed cause from the current target facts (#1199). It is
// the display half of the due-pass adjudication, shared by the ordinary
// claim path and the project capability gate's refusal path: a request the
// #1085 gate refused before any selection can never reach the adjudication
// in dispatchCandidate, so the gate-refusal pass calls this directly — the
// page keeps naming what the target platform actually looks like right
// now, without granting the requester any claim eligibility. The displayed
// cause is the target's current facts only: no poller's own eligibility
// enters the phrase, so unrelated requesters alternating on the same
// queued issue can never rewrite it back and forth (#1199).
func (s *Server) refreshPlatformHandoffDisplay(ctx context.Context, pr p.Project, i p.Issue, d *decision, base string, w *extWait, open map[string]bool) error {
	// A proved dependency refusal the target's claim wrote (#1199) stays the
	// displayed blocker while it actually holds: the note from the last
	// claim failure still carries its live dependency references, so an
	// original-platform poll keeps the reason instead of overwriting it
	// with the fleet's load phrase. The same existing dependency check
	// re-proves recovery, so the reason disappears on the first poll after
	// the dependency clears — one note read, one dependency read, no new
	// cache or state, and the ordinary phrase resumes. The check runs
	// before the fleet snapshot below: a dependency verdict needs no fleet
	// read at all, and the snapshot is display evidence only. The open map
	// dispatchCandidate already holds from this pass's confirmed listing
	// reuses those facts — a prerequisite the same listing proved open
	// blocks without another host read — and an unconfirmed reference is
	// still judged only by the real host Get, never by the listing alone.
	if note := s.waitNote(pr.Name, i.ID); len(note.waitingFor) > 0 {
		if err := s.checkDependencies(ctx, pr, dependencies(i), open); err != nil {
			return nil
		}
		s.clearWait(pr.Name, i.ID)
	}
	fleet, err := s.adjudicateHandoffFleet(ctx, pr, i.ID, base, w.Platform)
	if err != nil {
		return err
	}
	phrase := fleetPhrase(w.Platform, fleet)
	if phrase == w.Load {
		return nil
	}
	w.Load = phrase
	d.Wait = w
	d.Detail = s.waitDetailFor(w)
	s.auditDelivery(pr, i, d, w.Kind, attemptWaiting, d.Detail)
	return d.save(ctx, pr, i.ID)
}

// refreshQueuedHandoffDisplays refreshes every queued plain platform
// handoff's displayed cause when the project capability gate (#1085)
// refused this pass's requester before any selection (#1199): the refusal
// must keep the page on the current target facts — a proved mismatch, an
// unknown condition, or a qualified vacancy that stayed unclaimed — and
// must never grant the requester claim eligibility, start a Team, consume
// the wait's failure budget or dissolve the handoff binding. Only a pass
// whose decision snapshots hold an actual due plain handoff lists the host
// at all; the scan mirrors selectClaim's filters exactly (enrollment,
// expiry tier) but dispatches nothing: each due plain handoff is
// display-refreshed under its own keyed lock, reusing the same fleet reads
// the ordinary due pass runs and the same per-page open facts, and a busy
// or unreadable issue is left for the next pass.
func (s *Server) refreshQueuedHandoffDisplays(ctx context.Context, pr p.Project, records map[string]decision, resolved map[string]bool, parked map[string]string, expiredOnly bool) error {
	// The listing only runs when the decision snapshots this pass already
	// scanned hold at least one due queued plain platform handoff (#1199):
	// a project with none — the common case — pays no listing at all, so a
	// transient list failure can never turn an ordinary #1085 refusal into
	// an HTTP failure. The snapshot shape below is the same filter the scan
	// itself applies; the listing and the reloaded record still decide, so
	// a stale or historical snapshot only costs an extra scan, never a
	// wrong write.
	if !queuedPlainHandoff(records, s.now()) {
		return nil
	}
	h := s.hosts[pr.Name]
	at := s.pl(pr.Name).enrolledAt()
	var failures error
	base := ""
	baseRead := false
	open := map[string]bool{}
	for page, err := range claimPages(ctx, h, at, records, s.now(), pr.TrialIssueID) {
		if err != nil {
			return err
		}
		for _, i := range page {
			if i.Closed {
				open[i.ID] = false
			} else {
				open[i.ID] = true
			}
		}
		for _, i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			if resolved[i.ID] {
				continue
			}
			snap := records[decisionRef(i.ID)]
			if expiredOnly && parked[i.ID] == "" {
				continue
			}
			// The confirmed trial issue alone may predate the enrollment
			// boundary (#1028); every other historical issue stays out.
			if snap.revision == "" && historical(i, at) && i.ID != pr.TrialIssueID {
				continue
			}
			if (parked[i.ID] != "") != expiredOnly {
				continue
			}
			w := snap.Wait
			if snap.Hold != "" || w == nil || w.Stage != p.WaitStagePlatform ||
				w.Capability != nil || w.Platform == "" || w.Kind == "env" ||
				waiting(&snap, s.now()) {
				continue
			}
			unlock, ok := s.tryLockIssue(ctx, pr.Name, i.ID)
			if !ok {
				continue
			}
			// The scan snapshot only chose the lock; the reloaded record
			// decides — including the wait itself: a snapshot captured
			// before the lock never rewrites the target, reason or plan
			// the reloaded record holds (#1199).
			d, err := readDecision(ctx, pr, i.ID)
			if err != nil {
				unlock()
				failures = errors.Join(failures, err)
				continue
			}
			rw := d.Wait
			if d.Hold != "" || rw == nil || rw.Stage != p.WaitStagePlatform ||
				rw.Capability != nil || rw.Platform == "" || rw.Kind == "env" ||
				waiting(&d, s.now()) {
				unlock()
				continue
			}
			if !baseRead {
				base, err = s.projectBase(ctx, pr)
				if err != nil {
					unlock()
					return errors.Join(failures, err)
				}
				baseRead = true
			}
			if err := s.refreshPlatformHandoffDisplay(ctx, pr, i, &d, base, rw, open); err != nil {
				failures = errors.Join(failures, err)
			}
			unlock()
		}
	}
	return failures
}

// queuedPlainHandoff reports whether any decision snapshot in the scan
// already holds a due queued plain platform handoff — the same shape the
// scan itself filters on. It is a cheap pre-check over facts the pass
// already read: only a true answer sends the gate-refusal pass to the
// host's listing at all (#1199).
func queuedPlainHandoff(records map[string]decision, now time.Time) bool {
	for _, d := range records {
		if d.Hold != "" || d.Wait == nil || d.Wait.Stage != p.WaitStagePlatform ||
			d.Wait.Capability != nil || d.Wait.Platform == "" || d.Wait.Kind == "env" ||
			waiting(&d, now) {
			continue
		}
		return true
	}
	return false
}

// adjudicateHandoffFleet classifies one target platform's Runners from the
// one heartbeat registry. Offline-only platforms never touch the slower
// fact reads; with online target Runners the candidate's proved platform
// conditions (#1022) and the project's model requirements (#1085) judge
// each Runner against the same snapshot admission will use. A failed
// identity read is fail-closed like every capability gate: the error
// propagates and nothing is proved from an unreadable fact.
func (s *Server) adjudicateHandoffFleet(ctx context.Context, pr p.Project, issue, base, platform string) (handoffFleet, error) {
	var fleet handoffFleet
	now := s.now()
	type targetRunner struct {
		id       string
		caps     *p.RunnerCapabilities
		platform string
		active   int
		capacity int
	}
	s.runnersMu.Lock()
	var online []targetRunner
	for id, rec := range s.runners {
		caps := cloneRunnerCapabilities(rec.snap.Capabilities)
		if effectiveRunnerPlatform(rec, caps) != platform {
			continue
		}
		if !isRunnerOnline(rec, now) {
			fleet.offline++
			continue
		}
		online = append(online, targetRunner{id: id, caps: caps, platform: platform, active: rec.snap.Active, capacity: rec.snap.Capacity})
	}
	s.runnersMu.Unlock()
	if len(online) == 0 {
		return fleet, nil
	}
	// The same bounded snapshot the claim gate reads (#1022): no checks
	// configured reads nothing at all, and a failed derivation proves
	// nothing and blocks nothing.
	snap := s.claimEnvironment(ctx, pr, issue, base, "", false)
	capFact, err := s.RuntimeCapability(pr.Name)
	if err != nil {
		return fleet, err
	}
	for _, e := range online {
		declared := e.caps != nil && e.caps.Platform != nil
		platTok, _ := p.ParseRunnerPlatform(e.platform)
		if reason := platformDispatchBlock(snap, platTok, declared); reason != "" {
			// A declared platform that misses the issue's proved conditions
			// is a proved mismatch; an undeclared machine is an unknown
			// condition, never a judged failure.
			if declared {
				fleet.mismatch++
			} else {
				fleet.unknown++
			}
			continue
		}
		if capFact.Required() {
			r, ok := capFact.Runner(e.id)
			if !ok || !r.Online || !r.Satisfied {
				if ok && r.Online && runtimeMismatchProved(r.Diagnostics) {
					fleet.mismatch++
				} else {
					fleet.unknown++
				}
				continue
			}
		}
		switch {
		case e.capacity <= 0:
			// No heartbeat load fact: neither full nor free is proved.
			fleet.unknown++
		case e.active >= e.capacity:
			fleet.full++
		default:
			fleet.free++
		}
	}
	return fleet, nil
}

// runtimeMismatchProved reports whether a capability fact's diagnostics
// carry a concluded (non-unknown) refusal: an explicit model, CLI, auth or
// sandbox unavailability, never a probe that could not conclude.
func runtimeMismatchProved(diags []RuntimeCapabilityDiagnostic) bool {
	for _, dg := range diags {
		if !strings.HasSuffix(string(dg.Reason), "unknown") &&
			dg.Reason != RuntimeCapabilityReasonRunnerOffline {
			return true
		}
	}
	return false
}

// fleetPhrase renders the adjudicated fleet state as one bounded display
// phrase: the known blockers per category, the unconfirmed count named as
// such, and the platform-level offline cause. It never suggests that a
// full group or a platform match has confirmed every potential Runner.
func fleetPhrase(platform string, f handoffFleet) string {
	if f.full+f.free+f.mismatch+f.unknown == 0 {
		if f.offline > 0 {
			return "目标平台 " + platform + " 当前离线（已注册 " + strconv.Itoa(f.offline) + " 台 Runner 心跳超时）"
		}
		// No record of the registry attributes to the target platform — the
		// registry is empty for it, holds only other platforms, or holds no
		// attributable platform evidence at all. Nothing was observed, so
		// nothing is judged: this is an unknown condition, never a proved
		// offline verdict (#1199).
		return "目标平台 " + platform + " 暂未观测到 Runner（无该平台的注册记录），排队等待目标平台出现后自动继续"
	}
	var parts []string
	if f.full > 0 {
		parts = append(parts, "合格但满载 "+strconv.Itoa(f.full)+" 台")
	}
	if f.free > 0 {
		parts = append(parts, "合格且有空位 "+strconv.Itoa(f.free)+" 台")
	}
	if f.mismatch > 0 {
		parts = append(parts, "明确能力不符 "+strconv.Itoa(f.mismatch)+" 台")
	}
	if f.unknown > 0 {
		parts = append(parts, "事实不足待确认 "+strconv.Itoa(f.unknown)+" 台")
	}
	phrase := "目标平台 " + platform + " 在线 Runner：" + strings.Join(parts, "、")
	if f.offline > 0 {
		phrase += "；另有 " + strconv.Itoa(f.offline) + " 台离线"
	}
	return phrase
}
