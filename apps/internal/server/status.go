package server

// The read-only system overview (GET /api/status) and the Runner node
// registry behind POST /api/v1/exec/heartbeat. Both are pure observation:
// they never write, never clean up an expired lease, never renew one and
// never touch the claim, approval or merge state machines. Runner views and
// channel health live in memory alone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A runner that has not reported for runnerOfflineAfter is shown offline.
// Runners report every 10s, so three missed reports mark the node lost.
const runnerOfflineAfter = 35 * time.Second

// capabilityCarryTTL bounds how long a legacy heartbeat may keep carrying
// the last really reported capability block (#1064): the carryover is an
// observation, not a live fact, so it expires on its own independent point
// instead of being extended by beats that cannot report capabilities.
const capabilityCarryTTL = runnerOfflineAfter

// runnerRetention bounds the lost-node history by time, not by count: a
// record silent beyond it is reclaimable, and only a new arriving ID
// reclaims such history — a GET never cleans up.
const runnerRetention = 24 * time.Hour

// statusScanTimeout bounds the whole snapshot's lane traversal: one shared
// context for every project's scan keeps a stuck git read from stalling a
// console read indefinitely; the affected project degrades to queue_error.
const statusScanTimeout = 5 * time.Second

// statusProjectTasksTimeout bounds the opt-in project_tasks overview
// (/api/status?project_tasks=1), which performs remote host reads across
// projects in addition to local lane scans. It stays below the console's
// 30s request timeout so a slow host degrades per-project instead of
// aborting the whole status snapshot.
const statusProjectTasksTimeout = 20 * time.Second

// Heartbeat fields are echoed verbatim by the overview, so they accept only
// the shapes the real Runner produces: the id is the 16 lowercase hex
// characters of SHA256(hostname+NUL+runtime), the version is dev, a short
// hex VCS revision, or a v-prefixed Go module version in a safe short
// charset. Anything else — free-form text, credentials, claim keys — is
// refused instead of redacted after the fact.
var (
	runnerIDPattern      = regexp.MustCompile(`^[0-9a-f]{16}$`)
	runnerVersionPattern = regexp.MustCompile(`^(?:dev|[0-9a-f]{7,12}|v[0-9][0-9A-Za-z.~+-]{0,62})$`)
	hexRunPattern        = regexp.MustCompile(`[0-9a-f]+`)
)

// containsClaimKey reports whether s contains a standalone 48-hex claim
// key. The boundary is decided on the maximal hex run, so a 48-hex
// substring inside a longer digest (a 64-hex SHA-256) is not misread as a
// claim key, while a delimiter-separated sequence of adjacent keys flags
// each of them.
func containsClaimKey(s string) bool {
	for _, run := range hexRunPattern.FindAllString(s, -1) {
		if len(run) == 48 {
			return true
		}
	}
	return false
}

// redactClaimKeys replaces every standalone 48-hex claim key with
// [redacted], leaving longer hex runs such as SHA-256 digests intact.
func redactClaimKeys(s string) string {
	return hexRunPattern.ReplaceAllStringFunc(s, func(run string) string {
		if len(run) == 48 {
			return "[redacted]"
		}
		return run
	})
}

type runnerRecord struct {
	platform string
	snap     p.RunnerSnapshot
	lastSeen time.Time
	// capsAt is the independent expiry point of the last really reported
	// capability block (#1064): a legacy heartbeat shape cannot carry one,
	// so its same-process carryover expires here instead of being renewed
	// by every subsequent beat. Only a beat that actually reports a block
	// refreshes it.
	capsAt time.Time
}

// heartbeat records one Runner's self-reported snapshot. It is independent
// of claims and ticks: neither creates nor refreshes a runner record, and a
// heartbeat never creates or touches a lease.
func (s *Server) heartbeat(snap p.RunnerSnapshot, execToken, adminPassword string) error {
	return s.heartbeatReport(snap, execToken, adminPassword, false)
}

// heartbeatCapabilities is the capability-reporting heartbeat route (#1064):
// it writes the same registry record and liveness facts, validates the
// additive capability block strictly, and treats an omitted block on this
// route as the Runner's current unknown capability report. The plain
// heartbeat route stays byte-compatible for older Runners and preserves a
// previously reported same-process capability block when its legacy shape
// cannot carry one.
func (s *Server) heartbeatCapabilities(snap p.RunnerSnapshot, execToken, adminPassword string) error {
	return s.heartbeatReport(snap, execToken, adminPassword, true)
}

func (s *Server) heartbeatReport(snap p.RunnerSnapshot, execToken, adminPassword string, capabilityReport bool) error {
	if !runnerIDPattern.MatchString(snap.ID) {
		return errors.New("runner id must be 16 lowercase hex characters")
	}
	if !runnerVersionPattern.MatchString(snap.Version) || containsClaimKey(snap.Version) {
		return errors.New("runner version must be a build identifier")
	}
	if snap.Capacity <= 0 {
		return errors.New("runner capacity must be positive")
	}
	if snap.Active < 0 {
		return errors.New("runner active count must not be negative")
	}
	if snap.StartedAt.IsZero() {
		return errors.New("runner started_at is required")
	}
	// Go parses an RFC3339 offset it can never marshal back (e.g. +24:00);
	// storing such an instant would break the whole overview JSON, so it is
	// refused before it reaches the registry.
	if _, err := snap.StartedAt.MarshalJSON(); err != nil {
		return errors.New("runner started_at is not representable")
	}
	// The id and the fixed-shape versions are compared by equality only: a
	// short credential that merely appears as one character inside the
	// 16-hex id, a dev version or a short hex revision is no leak. A
	// v-prefixed module version is free-form enough that a credential may
	// be embedded inside it, so the substring check stays for that shape.
	for _, cred := range []string{execToken, adminPassword} {
		if cred == "" {
			continue
		}
		if snap.ID == cred || snap.Version == cred {
			return errors.New("runner fields must not carry credentials")
		}
		if strings.HasPrefix(snap.Version, "v") && strings.Contains(snap.Version, cred) {
			return errors.New("runner fields must not carry credentials")
		}
	}
	if snap.Capabilities != nil {
		if err := snap.Capabilities.Validate(); err != nil {
			return errors.New("runner capabilities are invalid: " + err.Error())
		}
		if capabilitiesCarryCredential(snap.Capabilities, execToken) || capabilitiesCarryCredential(snap.Capabilities, adminPassword) {
			return errors.New("runner capabilities must not carry credentials")
		}
	}
	// Issue #1082: the legacy heartbeat routes keep their contract of never
	// receiving a remote-path report — the dedicated "heartbeat-paths"
	// operation is the only uplink that carries one. The support marker is a
	// capability declaration, not a result, so a valid one is kept (anything
	// else is dropped); the report itself is always dropped, so the status
	// view never gains it and a report can never count as one through these
	// routes.
	if snap.PathsSupport != p.PathPushSupportV1 {
		snap.PathsSupport = ""
	}
	snap.RemotePaths = nil
	snap.StartedAt = snap.StartedAt.UTC()
	if _, err := snap.StartedAt.MarshalJSON(); err != nil {
		return errors.New("runner started_at is not representable in UTC")
	}
	s.runnersMu.Lock()
	defer s.runnersMu.Unlock()
	now := s.now()
	if _, known := s.runners[snap.ID]; !known {
		// A new ID reclaims the stale history, so no live node is ever
		// dropped to make room while lost nodes stay visible long past
		// every reasonable outage.
		for id, rec := range s.runners {
			if now.Sub(rec.lastSeen) > runnerRetention {
				delete(s.runners, id)
			}
		}
	}
	rec := s.runners[snap.ID]
	restarted := !rec.snap.StartedAt.Equal(snap.StartedAt)
	if restarted {
		rec.platform = ""
	}
	if capabilityReport {
		// The capability route always stores exactly what was reported: an
		// omitted block is the Runner's current unknown report.
		snap.Capabilities = cloneRunnerCapabilities(snap.Capabilities)
		if snap.Capabilities != nil {
			rec.capsAt = now
		} else {
			rec.capsAt = time.Time{}
		}
	} else if snap.Capabilities != nil {
		snap.Capabilities = cloneRunnerCapabilities(snap.Capabilities)
		rec.capsAt = now
	} else if !restarted && now.Sub(rec.capsAt) < capabilityCarryTTL {
		// The legacy heartbeat shape cannot carry capabilities: keep the
		// same process's last real report only until its own expiry point,
		// never renewed by the beats that cannot report it.
		snap.Capabilities = cloneRunnerCapabilities(rec.snap.Capabilities)
	} else {
		snap.Capabilities = nil
		rec.capsAt = time.Time{}
	}
	rec.snap, rec.lastSeen = snap, now
	s.runners[snap.ID] = rec
	return nil
}

type runnerView struct {
	p.RunnerSnapshot
	LastSeen time.Time `json:"last_seen"`
	Online   bool      `json:"online"`
}

type teamView struct {
	Stage      string          `json:"stage"`
	RunnerID   string          `json:"runner_id,omitempty"`
	RunnerName string          `json:"runner_name,omitempty"`
	Project    string          `json:"project"`
	Issue      string          `json:"issue"`
	Title      string          `json:"title,omitempty"`
	TTLSeconds int             `json:"ttl_seconds"`
	Waiting    bool            `json:"waiting"`
	Started    bool            `json:"started"`
	Snapshot   *p.TeamSnapshot `json:"snapshot,omitempty"`
}

type queueWaitView struct {
	Kind   string    `json:"kind"`
	Fault  bool      `json:"fault"`
	Count  int       `json:"count"`
	Next   time.Time `json:"next"`
	Reason string    `json:"reason,omitempty"`
}

type queueEntryView struct {
	Issue  string         `json:"issue"`
	Stage  string         `json:"stage"`
	Drifts int            `json:"drifts"`
	Note   string         `json:"note,omitempty"`
	Wait   *queueWaitView `json:"wait,omitempty"`
}

type projectView struct {
	Name        string           `json:"name"`
	Kind        string           `json:"kind"`
	Base        string           `json:"base"`
	Manual      bool             `json:"manual"`
	RequireSpec bool             `json:"require_spec"`
	Queue       []queueEntryView `json:"queue"`
	QueueError  bool             `json:"queue_error,omitempty"`
	Repo        *string          `json:"repo,omitempty"`
	Approval    *approvalView    `json:"approval,omitempty"`
	// Issue #1085: the project's runtime model-capability fact, computed
	// from the shared RuntimeCapability read model at snapshot time. It is
	// present only when the project actually imposes a resolved model
	// requirement (or the fact itself failed to read), so projects without
	// one keep the exact old envelope and the field is never a durable
	// duplicate of a business state.
	RuntimeCapability *runtimeCapabilityStatusView `json:"runtime_capability,omitempty"`
}

// runtimeCapabilityStatusView is the Web projection wrapper around the
// shared RuntimeCapabilityFact. Error is a bounded, redacted diagnostic for
// the rare case the identity catalog itself cannot be read; a fact-backed
// view never carries it.
type runtimeCapabilityStatusView struct {
	RuntimeCapabilityFact
	Error *string `json:"error,omitempty"`
}

type approvalView struct {
	Mode              string   `json:"mode"`
	ProtectedBranches []string `json:"protected_branches"`
	ProtectedPaths    []string `json:"protected_paths"`
	Error             *string  `json:"error,omitempty"`
}

type statusView struct {
	Runners           []runnerView              `json:"runners"`
	Teams             []teamView                `json:"teams"`
	Projects          []projectView             `json:"projects"`
	Channels          p.Channels                `json:"channels"`
	AuditPreservation p.AuditPreservationStatus `json:"audit_preservation"`
	// Issue #982: opt-in per-project task summary (GET
	// /api/status?project_tasks=1). A nil field means the caller did not
	// opt in, so plain /api/status callers keep the exact old envelope;
	// present-but-empty and explicit zeros stay representable.
	ProjectTasks *[]projectTaskSummaryView `json:"project_tasks,omitempty"`
}

// projectTaskSummaryView is one configured project's row of the Runner 与
// Team per-project task overview. Running counts active teams of the
// project; available counts queued issues waiting to be claimed. A
// failed read or a genuinely unreadable eligibility check omits available
// and adds a bounded, redacted diagnostic instead of presenting an unknown
// count as 0.
//
// Issue #1188 extends the same row with waiting_dependencies: the
// project's issues waiting only on open prerequisites (native blockers
// or declared dependencies). The same wire discipline applies — an
// explicit zero stays on the wire, an undecidable count is omitted with
// its own bounded, redacted diagnostic — and the plain /api/status
// envelope is untouched: the fields exist only on the opt-in rows.
type projectTaskSummaryView struct {
	Project        string  `json:"project"`
	Running        int     `json:"running"`
	Available      *int    `json:"available,omitempty"`
	AvailableError *string `json:"available_error,omitempty"`
	// Issue #1188: present (including an explicit 0) whenever the count is
	// determinable; omitted with waiting_dependencies_error when a failed
	// prerequisite read leaves it genuinely undecidable.
	WaitingDependencies      *int    `json:"waiting_dependencies,omitempty"`
	WaitingDependenciesError *string `json:"waiting_dependencies_error,omitempty"`
}

// runnerViews projects the registry: the copies happen inside the lock, the
// ordering outside, and freshness is judged against the snapshot's now.
func (s *Server) runnerViews(now time.Time) []runnerView {
	s.runnersMu.Lock()
	out := make([]runnerView, 0, len(s.runners))
	for _, rec := range s.runners {
		online := isRunnerOnline(rec, now)
		snap := rec.snap
		if online {
			snap.Capabilities = cloneRunnerCapabilities(snap.Capabilities)
		} else {
			// A lost Runner's last capability report is history, not a
			// current online fact; never present it as one.
			snap.Capabilities = nil
		}
		out = append(out, runnerView{
			RunnerSnapshot: snap,
			LastSeen:       rec.lastSeen.UTC(),
			Online:         online,
		})
	}
	s.runnersMu.Unlock()
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// issueRef renders an issue id for the overview: a raw 48-hex claim key is
// replaced before p.Diagnostic bounds the rest, so neither a claim key nor
// an oversized field reaches the wire. Queue entries and lease views share
// one helper so the two paths cannot drift apart.
func issueRef(id string) string {
	return p.Diagnostic(redactClaimKeys(id))
}

// issueTitle bounds the lease's issue title for the overview with the same
// single-line collapse and redaction as every other echoed field, so a
// multiline or credential-carrying title never reaches the wire.
func issueTitle(title string) string {
	return p.Diagnostic(title)
}

// visibleLeases copies the visible active leases once, taking the snapshot
// instant inside the lock: the freshness predicate and the TTL the Teams
// render from share that one instant, so a lease that naturally expires
// during the overview's slow reads is already gone when the snapshot is
// taken and a mid-read claim is not measured against a pre-read clock.
// The predicate matches the long-standing visible-Team rule exactly:
// only an expired lease is skipped, never cleaned up, announced or removed
// — a released lease inside its window stays visible until it expires, as
// before. Every visible lease is kept — the Team list shows each lease as
// before, while the running counts dedupe on the raw project+issue
// identity. The status overview captures this snapshot once after its slow
// reads and shares it with the Team list, the per-project running counts
// and the available projection (#982), so a claim, release or expiry that
// lands mid-read moves the issue into exactly one column on the same
// refresh instead of both or neither.
func (s *Server) visibleLeases() ([]lease, time.Time) {
	s.leases.Lock()
	defer s.leases.Unlock()
	now := s.now()
	snap := make([]lease, 0, len(s.active))
	for _, l := range s.active {
		if !now.Before(l.Until) {
			continue
		}
		snap = append(snap, *l)
	}
	return snap, now
}

// snapLease looks one project+issue up in a captured snapshot; with a
// duplicated claim of the same issue any copy renders the same projection.
func snapLease(snap []lease, name, id string) lease {
	for _, l := range snap {
		if l.Job.Project.Name == name && l.Job.Issue.ID == id {
			return l
		}
	}
	return lease{}
}

// teamsAndRunning projects the Team list and the distinct running
// project+issue counts from one already-captured lease snapshot, so the
// Team list and the per-project running counts (#982) can never disagree.
// The count keys on the raw project and issue identity before any wire
// redaction, so different projects' same-numbered issues count separately
// and a duplicated claim of one issue counts once.
func teamsAndRunning(now time.Time, snap []lease) ([]teamView, map[string]int) {
	out := make([]teamView, 0, len(snap))
	running := map[string]int{}
	seen := map[string]bool{}
	for _, l := range snap {
		key := l.Job.Project.Name + "\x00" + l.Job.Issue.ID
		if !seen[key] {
			seen[key] = true
			running[l.Job.Project.Name]++
		}
		out = append(out, teamView{
			Stage:      activeTeamStage(&l),
			RunnerID:   l.RunnerID,
			RunnerName: l.RunnerName,
			Project:    l.Job.Project.Name,
			Issue:      issueRef(l.Job.Issue.ID),
			Title:      issueTitle(l.Job.Issue.Title),
			TTLSeconds: int((l.Until.Sub(now) + time.Second - 1) / time.Second),
			Waiting:    l.QuestionID != "",
			Started:    l.Started,
			Snapshot:   l.snapshot,
		})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Project != out[b].Project {
			return out[a].Project < out[b].Project
		}
		return out[a].Issue < out[b].Issue
	})
	return out, running
}

// activeTeams snapshots the live leases for callers that need only the
// Team projection.
func (s *Server) activeTeams() []teamView {
	snap, now := s.visibleLeases()
	teams, _ := teamsAndRunning(now, snap)
	return teams
}

func activeTeamStage(l *lease) string {
	if l.Job.Queue != nil {
		return "队列重验"
	}
	it := p.Item{Status: "starting", QuestionID: l.QuestionID}
	if l.Started {
		it.Status = "running"
	}
	stage, _ := progressStage(it, l.snapshot, scanLive(l.snapshot), nil)
	return stage
}

// laneFixedNote returns the fixed display note of a known lane stage. The
// original persisted stage is validated before any wait projection, so an
// unknown stage still degrades the project even while a wait is armed.
func laneFixedNote(stage string) (string, bool) {
	switch stage {
	case laneWait:
		return "目标分支推进，等待按序重验", true
	case laneVerify:
		return "队列重验进行中", true
	case laneChecks:
		return "等待托管 CI 结果", true
	case lanePublish:
		return "正在按序合入", true
	default:
		return "", false
	}
}

// waitReason bounds, collapses and redacts the persisted wait reason for the
// read-only overview: the same single-line diagnostic budget as every other
// echoed field, with raw 48-hex claim keys replaced before the generic
// credential redaction runs. The stored record is never modified.
func waitReason(reason string) string {
	return p.Diagnostic(redactClaimKeys(reason))
}

// queueWait projects a decision's armed wait only while it has not come due.
// The copy carries the persisted facts (never a synthesized schedule), and the
// reason is re-redacted and bounded at the read boundary. A due wait is left
// to the delivery pass and is not exposed as an automatic wait here.
func queueWait(d *decision, now time.Time) *queueWaitView {
	if !waiting(d, now) {
		return nil
	}
	w := d.Wait
	return &queueWaitView{
		Kind:   w.Kind,
		Fault:  w.Fault,
		Count:  w.Count,
		Next:   w.Next.UTC(),
		Reason: waitReason(w.Reason),
	}
}

// normalCIWait reports the one genuine hosted-CI wait: a checks-kind wait
// armed from a pending CI verdict rather than a transient read failure.
func normalCIWait(w *queueWaitView) bool {
	return w != nil && w.Kind == "checks" && !w.Fault
}

// laneNote derives a slot's display note from the record's current facts.
// The stage is validated first, so an unknown stage is refused even when an
// external wait is armed; every known stage reports an armed wait ahead of
// its fixed line, and the wait stage follows the candidate facts. The
// slot's stored note is never echoed: it may carry older copy or
// diagnostics. The second return reports whether the stage is known at all.
func laneNote(d *decision, now time.Time) (string, bool) {
	fixed, ok := laneFixedNote(d.Lane.Stage)
	if !ok {
		return "", false
	}
	if w := queueWait(d, now); w != nil {
		if normalCIWait(w) {
			return "等待托管 CI 结果", true
		}
		return "等待外部故障自动重试", true
	}
	if d.Lane.Stage == laneWait && d.Delivery != nil {
		return "等待前序候选", true
	}
	return fixed, true
}

// projectViews summarizes each project and scans its merge lane. The scan
// is the existing read-only laneEntries Git traversal, run without the
// project lock: a status read must never hold a project lock or delay a
// claim or delivery, and every record the scan reads is an immutable blob
// reached through an atomically updated ref, so a concurrent save is
// either fully visible or not yet — the display simply shows the moment's
// snapshot. A failed scan degrades that one project to queue_error instead
// of pretending the queue is empty; an unknown stage degrades it too,
// empties the whole queue and stays off the wire — never a partial one.
func (s *Server) projectViews(ctx context.Context, now time.Time) []projectView {
	names := s.Projects()
	out := make([]projectView, 0, len(names))
	for _, n := range names {
		pr := s.projects[n]
		approval := projectApproval(pr)
		v := projectView{Name: n, Kind: pr.Kind, Base: pr.Base, Manual: pr.Manual, RequireSpec: pr.RequireSpec, Queue: []queueEntryView{}, Repo: projectRepo(pr), Approval: &approval}
		v.RuntimeCapability = s.runtimeCapabilityStatus(n)
		lane, err := laneEntries(ctx, pr)
		if err != nil {
			v.QueueError = true
		} else {
			for i := range lane {
				note, ok := laneNote(&lane[i].d, now)
				if !ok {
					// An unknown stage poisons the whole lane: the project
					// degrades and nothing partial goes on the wire.
					v.QueueError = true
					v.Queue = []queueEntryView{}
					break
				}
				stage := lane[i].d.Lane.Stage
				wait := queueWait(&lane[i].d, now)
				// A genuine hosted-CI wait is a checks wait even on a
				// slot persisted at another stage (e.g. publish): the
				// read-only projection presents it as checks while the
				// stored slot and write path stay untouched.
				if normalCIWait(wait) {
					stage = laneChecks
				}
				v.Queue = append(v.Queue, queueEntryView{
					Issue:  issueRef(lane[i].id),
					Stage:  stage,
					Drifts: lane[i].d.Drifts,
					Note:   note,
					Wait:   wait,
				})
			}
		}
		out = append(out, v)
	}
	return out
}

// prefetchAvailable performs the slow per-project availability reads (the
// host List and the decision scan) up front, before the overview captures
// its lease snapshot (#982), so a claim, release or expiry that lands
// during those reads is already settled when the one shared snapshot is
// taken and the two columns stay consistent on the same refresh. A failed
// read is carried per project, exactly as availableIssueCount scoped it
// before.
type prefetchAvailable struct {
	issues  []p.Issue
	records map[string]decision
	err     error
}

func (s *Server) prefetchAvailability(ctx context.Context, now time.Time) map[string]prefetchAvailable {
	names := s.Projects()
	results := make([]prefetchAvailable, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			records, err := scanDecisions(ctx, s.projects[name], "list issues")
			if err != nil {
				results[i] = prefetchAvailable{err: err}
				return
			}
			at := s.pl(name).enrolledAt()
			var issues []p.Issue
			for page, perr := range claimPages(ctx, s.hosts[name], at, records, now, s.projects[name].TrialIssueID) {
				if perr != nil {
					results[i] = prefetchAvailable{err: perr}
					return
				}
				issues = append(issues, page...)
			}
			results[i] = prefetchAvailable{issues: issues, records: records}
		}(i, name)
	}
	wg.Wait()
	out := make(map[string]prefetchAvailable, len(names))
	for i, name := range names {
		out[name] = results[i]
	}
	return out
}

// availableIssueCount counts the project's issues the existing item
// semantics present as available (waiting to be claimed), projected
// against the one shared lease snapshot instead of re-reading the live
// lease table per issue. List repeats of the same issue ID dedupe — one
// issue counts at most once. The same display projection as Items, so a
// claimed, held, waiting or closed issue never counts and the counting
// rules stay one concept instead of a second copy of the state machine.
func (s *Server) availableIssueCount(ctx context.Context, name string, issues []p.Issue, records map[string]decision, snap []lease) (int, error) {
	count := 0
	seen := map[string]bool{}
	// The same-project open set comes from the list facts Claim itself
	// builds its open set from: a listed open same-project dependency
	// rules the row out without any read; absence never proves closure,
	// so a cross-project dependency still gets its real read below.
	open := make(map[string]bool, len(issues))
	for _, i := range issues {
		if !i.Closed {
			open[i.ID] = true
		}
	}
	pr := s.projects[name]
	for _, i := range issues {
		if seen[i.ID] {
			continue
		}
		seen[i.ID] = true
		it := s.displayItemFor(name, i, records[decisionRef(i.ID)], snapLease(snap, name, i.ID))
		if it.Status != "available" {
			continue
		}
		// Issue #982 non-goal: an issue with a confirmed open dependency is
		// already waiting on it, before any claim has ever evaluated it, so
		// it never counts as 排队待领取. Claim's own read-only eligibility
		// checks are reused — one concept, no second resolver, no change to
		// Claim or Items semantics. A confirmed blocker (native or declared)
		// excludes just that issue; a genuinely unreadable eligibility
		// (failed blocker or dependency read) is not a zero or an exclusion:
		// it makes the whole project's available count unknown, reported by
		// the caller's bounded diagnostic. Every host read rides the same
		// bounded snapshot context as the List itself.
		if err := s.checkBlockers(ctx, pr, i); err != nil {
			if errors.Is(err, errBlocked) {
				continue
			}
			return 0, fmt.Errorf(" eligibility(%s): %w", issueRef(i.ID), err)
		}
		if err := s.checkDependencies(ctx, pr, dependencies(i), open); err != nil {
			if errors.Is(err, errBlocked) {
				continue
			}
			return 0, fmt.Errorf(" eligibility(%s): %w", issueRef(i.ID), err)
		}
		count++
	}
	return count, nil
}

// projectTaskSummaries builds one row per configured project of the Runner
// 与 Team per-project task overview (#982). Running comes from the same
// active Team snapshot the page already shows; available reuses the issue's
// existing available semantics. A zero is an explicit zero on the wire; a
// failed availability read omits the count and adds a bounded, redacted
// diagnostic instead of presenting an unknown count as 0.
func (s *Server) projectTaskSummaries(ctx context.Context, prefetched map[string]prefetchAvailable, snap []lease, running map[string]int) []projectTaskSummaryView {
	out := make([]projectTaskSummaryView, 0, len(s.projects))
	for _, name := range s.Projects() {
		v := projectTaskSummaryView{Project: name, Running: running[name]}
		if read := prefetched[name]; read.err != nil {
			reason := p.Diagnostic("待领取统计读取失败：" + read.err.Error())
			v.AvailableError = &reason
			wreason := p.Diagnostic("等待依赖统计读取失败：" + read.err.Error())
			v.WaitingDependenciesError = &wreason
		} else {
			if n, err := s.availableIssueCount(ctx, name, read.issues, read.records, snap); err != nil {
				reason := p.Diagnostic("待领取统计读取失败：" + err.Error())
				v.AvailableError = &reason
			} else {
				v.Available = &n
			}
			// Issue #1188: the waiting-dependencies count rides the same
			// prefetched list facts and lease snapshot; its eligibility reads
			// apply their own deterministic rule, so a failed source cannot
			// un-decide a wait another source confirmed.
			if w, err := s.waitingDependenciesCount(ctx, name, read.issues, read.records, snap); err != nil {
				reason := p.Diagnostic("等待依赖统计读取失败：" + err.Error())
				v.WaitingDependenciesError = &reason
			} else {
				v.WaitingDependencies = &w
			}
		}
		out = append(out, v)
	}
	return out
}

// statusSnapshot assembles the whole overview at a single instant. The
// channel health comes from the desk's optional ChannelStatus; without it
// both channels report disabled, exactly what "not enabled" means here.
func (s *Server) statusSnapshot(ctx context.Context, desk http.Handler, projectTasks bool) statusView {
	channels := p.Channels{Intake: p.ChannelStatus{State: "disabled"}, Feishu: p.ChannelStatus{State: "disabled"}}
	if c, ok := desk.(interface{ ChannelStatus() p.Channels }); ok {
		channels = c.ChannelStatus()
	}
	now := s.now()
	v := statusView{
		Runners:           s.runnerViews(now),
		Projects:          s.projectViews(ctx, now),
		Channels:          channels,
		AuditPreservation: s.AuditPreservationStatus(ctx),
	}
	// Issue #982: only the opt-in prefetches the per-project availability
	// reads; plain /api/status keeps its old shape and read volume.
	var prefetched map[string]prefetchAvailable
	if projectTasks {
		prefetched = s.prefetchAvailability(ctx, now)
	}
	// One authoritative in-memory issue identity snapshot, taken after the
	// slow project/host reads: the Team list, the running counts and the
	// available projection all render from this same capture, and the
	// capture instant is taken at the snapshot itself, so a lease that
	// naturally expired during the reads is gone and a mid-read claim is
	// not measured against the pre-read clock — a concurrent claim,
	// release or expiry cannot put an issue in both columns or drop it
	// from both on the same refresh.
	snap, snapNow := s.visibleLeases()
	teams, running := teamsAndRunning(snapNow, snap)
	v.Teams = teams
	if projectTasks {
		sums := s.projectTaskSummaries(ctx, prefetched, snap, running)
		v.ProjectTasks = &sums
	}
	return v
}

// serveStatus answers the authenticated overview. The response is a
// point-in-time snapshot: no-store keeps a console from presenting stale
// observations as current, and the shared scan timeout keeps a stuck Git
// read from holding the request open.
func (s *Server) serveStatus(w http.ResponseWriter, r *http.Request, desk http.Handler) {
	// Issue #982: only an explicit opt-in adds project_tasks; plain
	// /api/status callers keep the old envelope byte-for-byte.
	projectTasks := r.URL.Query().Get("project_tasks") == "1"
	timeout := statusScanTimeout
	if projectTasks {
		timeout = statusProjectTasksTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.statusSnapshot(ctx, desk, projectTasks))
}
