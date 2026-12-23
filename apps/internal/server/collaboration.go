package server

// The collaboration display: one issue's team, work and review facts,
// read-only for the authenticated console. It projects the two
// authoritative sources the Server already holds — the archived team
// events and the issue's decision record — into a whitelisted, structured
// response. The projection invents nothing: it reads only the structured
// collaboration facts the Team records (session marker, delegation round,
// member instance, commits, candidate), never parses log wording, never
// merges members by name, and never touches the platform or the business
// state. Original task, result, command and message texts stay in the
// archive; the response carries the delegation's own task and summary,
// display-redacted, while command output, message bodies and model input
// stay in the archive. Every reviewer-stated display text passes through the
// same redaction as diagnostics, so a credential pasted into a conclusion, a
// scope or a PR URL never leaves the Server — and the redaction works on
// copies, so the recorded decision is never edited.

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// collaborationReport is the read-only display DTO of one issue's team
// collaboration. All fields are whitelisted projection facts: no claim key,
// model command, private configuration, raw log line or model input.
type collaborationReport struct {
	Project string `json:"project"`
	Issue   string `json:"issue"`
	// Members are the team's actual member instances — one entry per
	// (session, member id) the recorded events identify, each with the
	// frozen professional identity it registered and the delegation rounds
	// it actually ran. Same-named members of different runs stay separate.
	Members []collabMember `json:"members"`
	// Unattributed counts team events that predate the session marker: the
	// run they belonged to cannot be told apart, so they are counted here
	// instead of being merged into a same-named member. This is history
	// being insufficient, not work being lost.
	Unattributed int `json:"unattributed,omitempty"`
	// ArchiveIncomplete marks a read trail that includes a legacy compacted
	// archive cycle: old compaction removed some events and stripped some
	// bodies, so an absent action or message there is incomplete history,
	// never proof that no work happened. Surviving records stay usable.
	ArchiveIncomplete bool `json:"archive_incomplete,omitempty"`
	// ActiveSession is the session marker derived from the claim of the
	// lease that currently holds the issue — the authoritative current-team
	// fact, never guessed from recent events. Empty when nothing runs.
	ActiveSession string `json:"active_session,omitempty"`
	// Review holds the formal review and reset facts read from the
	// decision record.
	Review collabReview `json:"review"`
	// Delivery holds the recorded delivery facts, kept separate from the
	// review-derived facts above. Nil before a first delivery.
	Delivery *collabDelivery `json:"delivery,omitempty"`
	// Wait is the persisted automatic backoff currently armed on the
	// decision record, if any: its observed start, scheduled retry and
	// bounded cause. It is the recorded schedule, not a derived elapsed
	// time; historical waits have no stored end and are bounded only by
	// later recorded events. Nil when no wait is recorded.
	Wait *collabWait `json:"wait,omitempty"`
	// Lane is the recorded merge-queue position when the candidate parked
	// there: its stage/note, exact candidate head/base, judged review and
	// the human approval trace the carried chain holds (including pure
	// whole-change approvals that live only on the lane slot). Nil when no
	// queue position is recorded.
	Lane *collabLane `json:"lane,omitempty"`
	// Snapshot is the live execution observation the in-flight team last
	// attached to its lease tick, display-sanitized. Memory-only on the
	// Server side: absent until the team's next tick after a restart, and
	// gone the moment the lease expires or is released.
	Snapshot *p.TeamSnapshot    `json:"snapshot,omitempty"`
	Progress *p.ProgressSummary `json:"progress,omitempty"`
	// Runtime is the issue's shared runtime and usage skeleton (#832): the
	// first real Team execution start or its missing reason, the run rounds,
	// the actual members' cumulative time, reported usage and latest model,
	// and the issue usage read. Its members join the collaboration members
	// above by (session, member id). Nil until the downstream assembly fills
	// it from the existing records; absent on responses produced before the
	// field existed.
	Runtime *p.RuntimeReport `json:"runtime,omitempty"`
	// LatestEvent carries only the newest archived event's safe metadata —
	// time, agent and kind. The body stays in the archive; whoever needs
	// it reads the log.
	LatestEvent *collabLatestEvent `json:"latest_event,omitempty"`
	Recap       recapReport        `json:"recap"`
}

// collabLatestEvent is the newest archived event's display metadata: three
// bounded, redacted strings and nothing else. Time is the recorded archive
// instant; an event whose recorded time is not RFC3339 is bad data and is
// stepped over, never surfaced.
type collabLatestEvent struct {
	Time  string `json:"time"`
	Agent string `json:"agent"`
	Kind  string `json:"kind"`
}

// collabMember is one member instance: a member id inside one run, with
// the professional guidance it registered. Specialist is the bound
// definition's ID, or "builtin"; both empty means the identity event was
// never recorded — displayed as unknown, never guessed from the name.
type collabMember struct {
	ID         string `json:"id"` // member id within its run
	Session    string `json:"session"`
	Role       string `json:"role,omitempty"` // lead, worker or reviewer as registered
	Specialist string `json:"specialist,omitempty"`
	Name       string `json:"name,omitempty"`
	Version    string `json:"version,omitempty"`
	// Active marks the member of the run the active lease holds.
	Active bool `json:"active,omitempty"`
	// Rounds are this member's delegation rounds within the run, by their
	// recorded number. Round 0 gathers this member's events that carry no
	// delegation (identity-only participants such as reviewers). A round
	// carries its own task and result summary, display-redacted; command
	// output and reply text stay in the archive.
	Rounds []collabDelegation `json:"rounds,omitempty"`
	// Adoptions are this member's results the Lead selected into a
	// candidate, with the exact commits and the candidate each entered —
	// the adopted work, distinct from what was delivered but not adopted.
	Adoptions []collabAdoption `json:"adoptions,omitempty"`
	// Artifacts are the shared files this member published: filename and
	// archive digest, downloadable through /api/logs/artifact.
	Artifacts []collabArtifact `json:"artifacts,omitempty"`
	// Messages are this member's counterparties with direction counts —
	// both parties only, never a body.
	Messages []collabLink `json:"messages,omitempty"`
	// Actions are this member's own recent meaningful actions, newest
	// first, at most three: assignment issued, question asked, message
	// sent, command run, result delivered, review concluded and the like —
	// each attributed by its recorded initiator, never by name. Received
	// messages, system actions, executor failures, model input and output
	// and archived duplicate copies never occupy a slot; fewer valid
	// actions show as fewer entries, never padded from other rounds.
	Actions []collabAction `json:"actions,omitempty"`
	// Conversation is the viewable messages this member took part in,
	// newest first, both directions: sender, receiver, recorded time and
	// the event locator through which the console reads the readable body.
	// The body itself stays in the archive, as before; Missing marks a
	// record that cannot be located or whose recorded body is empty.
	Conversation []collabMessage `json:"conversation,omitempty"`
	// Reviews are the formal review rounds this reviewer concluded, as its
	// recorded decision events link them; empty when the linkage is missing
	// (older records). The rounds' bodies stay in the review section, read
	// from the decision record.
	Reviews []int `json:"reviews,omitempty"`

	links map[string]*collabLink
}

// collabDelegation is one delegation round's progression: whether the Lead
// assigned it, what the member delivered (with the exact commits), whether
// the Lead withdrew it, and how much command progress was observed. Texts
// stay in the archive.
type collabDelegation struct {
	Round    int  `json:"round"` // delegation round within the run; 0 = outside any delegation
	Assigned bool `json:"assigned,omitempty"`
	Done     bool `json:"done,omitempty"`
	// Task and Summary are this delegation's own texts, display-redacted:
	// the assignment the member took on and the result summary it delivered,
	// each read from its own event only. Command output, message bodies and
	// model input stay in the archive.
	Task     string   `json:"task,omitempty"`
	Summary  string   `json:"summary,omitempty"`
	Commits  []string `json:"commits,omitempty"` // full SHAs the result delivered
	Failures int      `json:"failures,omitempty"`
	Stopped  bool     `json:"stopped,omitempty"`
	Commands int      `json:"commands,omitempty"` // observed command progress entries, count only
}

// collabAdoption binds one adopted result to the exact candidate it entered.
type collabAdoption struct {
	Round     int      `json:"round,omitempty"` // delegation round that produced it
	Candidate string   `json:"candidate,omitempty"`
	Commits   []string `json:"commits,omitempty"`
}

// collabArtifact is one shared file's display fact: its shared filename
// (redacted), the archive digest it is served under, its retention state
// (artifact_status: online, archived, expired, corrupt or missing) and
// its explicit long-term keep marker (artifact_pinned) the console shows.
type collabArtifact struct {
	File           string `json:"file,omitempty"`
	Digest         string `json:"digest,omitempty"`
	Round          int    `json:"round,omitempty"`
	Status         string `json:"status,omitempty"`
	ArtifactStatus string `json:"artifact_status,omitempty"`
	ArtifactPinned bool   `json:"artifact_pinned,omitempty"`
}

// collabLink counts one member's messages with one counterparty, by
// direction. No body, no title, no quote.
type collabLink struct {
	With     string `json:"with"`
	Sent     int    `json:"sent,omitempty"`
	Received int    `json:"received,omitempty"`
}

// collabReview holds the formal review and reset facts, read from the
// decision record and recomputed with the shared protocol rules — the same
// basis /api/logs/review?decision=1 serves. It distinguishes conclusions
// by their recorded kind (delivery, specialist, consult), invitation
// records and the Lead's reset records, and repeats no live platform read:
// the console's existing status/question view stays the authority for the
// current state.
type collabReview struct {
	// Rounds is the formal history, oldest first, display-redacted:
	// conclusions with their round, reviewer, guidance version, kind, scope,
	// judged object and version, tracked findings and evidence — plus
	// invitation records (which organize a batch and judge nothing) and the
	// Lead's reset records (which state the trigger, scope and progress and
	// settle nothing). A replaced reviewer never erases an earlier
	// reviewer's record.
	Rounds []p.Review `json:"rounds"`
	// Findings is the replayed tracker state over the gating history: each
	// tracked finding's latest judgment — open, resolved or overturned,
	// with the basis of the judgment that stands. Consult conclusions never
	// enter it; a same-unit disagreement keeps a finding open. Sorted by ID.
	Findings []p.Finding `json:"findings,omitempty"`
	// Ready and Reasons recompute the shared delivery rule over the
	// history, including a review unit's internal conflict and an approval
	// that binds another candidate or issue version.
	Ready   bool     `json:"ready"`
	Reasons []string `json:"reasons,omitempty"`
	// Approval is the recorded round that would publish, when the history
	// supports a delivery; 0 when none does. It is a recorded conclusion —
	// the display never infers an approval or a merge from anything else.
	Approval int `json:"approval,omitempty"`
	// StaleResets are the design resets whose settlement does not apply to
	// the candidate and issue version the latest delivery conclusion binds.
	StaleResets []p.Finding `json:"stale_resets,omitempty"`
	// LegacyDelivery marks an old single-reviewer delivery whose record
	// predates the round protocol: the decision holds a delivery with a
	// review but no recorded rounds. The delivered review is served in the
	// delivery section; no round history exists for it.
	LegacyDelivery bool `json:"legacy_delivery,omitempty"`
}

// collabDelivery is the recorded delivery fact, separate from the
// review-derived facts: the hold state, a partial-delivery note, the step
// the Server still owes, the pull request as recorded, and the delivered
// round's review — the final delivery basis. Approval and merge are never
// inferred: PR.Merged is the platform fact the Server recorded.
type collabDelivery struct {
	Hold    string `json:"hold,omitempty"`
	Partial string `json:"partial,omitempty"`
	// Pending names only the step the Server still owes: a platform write
	// awaiting reconciliation (publish, review, merge, close) or an internal
	// wait (gate, checks, lane). It is never by itself a platform-receipt
	// unknown.
	Pending string `json:"pending,omitempty"`
	PR      *p.PR  `json:"pr,omitempty"`
	// Review is the delivered round's recorded review, display-redacted.
	Review *p.Review `json:"review,omitempty"`
	// Approval is the exact recorded human approval the delivery chain
	// carries, when one exists. Its Head/Base bind the candidate the human
	// approved, which after a queue re-verification may be an earlier head
	// inherited by the current delivery — never assumed equal to PR.Head.
	// Nil means no recorded/verified approval trace — never inferred from a
	// review conclusion.
	Approval *collabApproval `json:"approval,omitempty"`
	// Approvals are the issue's retained human approval records (for
	// example protected-path approvals surviving candidate replacement),
	// each with its exact bound head/base and channel credentials. They are
	// history, never proof that the current delivery is approved. The
	// protected delta bytes are never displayed.
	Approvals []collabApproval `json:"approvals,omitempty"`
}

// collabApproval is the display projection of one recorded human approval
// trace: the exact candidate and baseline the approver saw and the bounded,
// redacted channel credentials. Identifiers keep their recorded values; a
// missing field stays empty (unknown), never guessed.
type collabApproval struct {
	Head      string `json:"head,omitempty"`
	Base      string `json:"base,omitempty"`
	Source    string `json:"source,omitempty"`
	Actor     string `json:"actor,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
}

// collabLane is the recorded merge-queue position's display facts. It
// repeats facts already recorded on the decision's lane slot; no platform
// state is inferred from it.
type collabLane struct {
	Stage    string          `json:"stage,omitempty"`
	Note     string          `json:"note,omitempty"`
	Head     string          `json:"head,omitempty"`
	Base     string          `json:"base,omitempty"`
	Branch   string          `json:"branch,omitempty"`
	Review   *p.Review       `json:"review,omitempty"`
	Approval *collabApproval `json:"approval,omitempty"`
}

// collabWait is one persisted automatic wait's structured display facts.
// First is the observed start, Next the scheduled retry instant (not an
// end), ExplicitUntil an optional provider-scheduled bound; a recorded end
// for a historical wait exists only in later archived events. Count is the
// recorded attempt number, and the booleans keep the record's proven
// classes. All optional text is display-redacted.
type collabWait struct {
	Kind          string `json:"kind"`
	Reason        string `json:"reason,omitempty"`
	Count         int    `json:"count"`
	First         string `json:"first,omitempty"`
	Next          string `json:"next,omitempty"`
	ExplicitUntil string `json:"explicit_until,omitempty"`
	Fault         bool   `json:"fault,omitempty"`
	Approval      bool   `json:"approval,omitempty"`
	Progress      bool   `json:"progress,omitempty"`
	Rewrite       bool   `json:"rewrite,omitempty"`
}

// Logs already sorts by timestamp. Skip invalid clocks and expose only
// the newest event's metadata, even for model and private-message events.
func latestEvent(es []p.Event, token, password string) *collabLatestEvent {
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		at, err := time.Parse(time.RFC3339Nano, e.Time)
		if err == nil {
			return &collabLatestEvent{
				Time:  at.UTC().Format(time.RFC3339Nano),
				Agent: snapshotText(e.Agent, token, password),
				Kind:  snapshotText(e.Kind, token, password),
			}
		}
	}
	return nil
}

// collaborationLog serves GET /api/logs/collaboration?project=&issue=.
// Both parameters are mandatory and exact — the endpoint never answers a
// whole project or everything. Every source is read before anything is
// written back, so a failed read answers one bounded error and never a
// partial success, and the read performs no write anywhere: no lease
// cleanup or announcement, no decision change, no platform call.
func (s *Server) collaborationLog(w http.ResponseWriter, r *http.Request, token, password string) {
	q := r.URL.Query()
	project, issue := q.Get("project"), q.Get("issue")
	pr, ok := s.projects[project]
	if !ok || issue == "" {
		http.NotFound(w, r)
		return
	}
	es, err := s.Logs(r.Context(), project, issue)
	if err != nil {
		http.Error(w, obs.HTTPError(w, err.Error()), http.StatusUnprocessableEntity)
		return
	}
	d, err := readDecision(r.Context(), pr, issue)
	if err != nil {
		http.Error(w, obs.HTTPError(w, err.Error()), http.StatusUnprocessableEntity)
		return
	}
	l, running := s.activeLease(project, issue)
	report := collaborationReport{Project: project, Issue: issue}
	if running {
		if l.Job.Claim != "" {
			report.ActiveSession = p.RunSession(l.Job.Claim)
		}
		report.Snapshot = l.snapshot
		report.Progress = s.displayItem(project, l.Job.Issue, d, l).Progress
		if report.Progress != nil {
			report.Progress.Milestones = milestoneProgress(es, time.Now())
		}
	}
	report.Members, report.Unattributed = projectMembers(es, report.ActiveSession, s.artifactProjectionOf, token, password)
	report.ArchiveIncomplete = archiveIncomplete(es)
	// The shared runtime skeleton (#832): the provable start and run
	// rounds, the actual members' cumulative archived facts and the issue's
	// usage read — read-only, from the same records the projection above
	// uses. The live snapshot (only when a lease holds the issue) is the
	// only current-model source; nothing running leaves last-reported only.
	var lp *lease
	if running {
		lp = &l
	}
	report.Runtime = s.collaborationRuntime(r.Context(), es, project, issue, &d, lp, report.Snapshot, report.Members, s.now())
	report.Review = projectReview(d)
	report.Delivery = projectDelivery(d)
	report.Wait = projectWait(d)
	report.Lane = projectLane(d)
	report.LatestEvent = latestEvent(es, token, password)
	report.Recap = projectRecap(es, d.Drifts)
	b, err := json.Marshal(report)
	if err != nil {
		http.Error(w, obs.HTTPError(w, err.Error()), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// collaborationKinds are the team event kinds the projection reads. Every
// other kind — board posts, checks, system notes — is not part of the
// member projection. A decision event projects only as a reviewer's linked
// formal round, never as a participant invented from wording.
var collaborationKinds = map[string]bool{
	"profile": true, "assign": true, "asked": true, "done": true, "failure": true,
	"stop": true, "command": true, "artifact": true, "adopt": true, "message": true,
	"decision": true,
}

// projectMembers projects the archived team events into member instances
// and their delegation rounds. Instances are keyed by (session, member id)
// — never by name — so parallel runs and re-formed teams keep their own
// members, and a member whose identity event was lost still shows its own
// progression as unknown-identity instead of merging into a same-named
// member.
func projectMembers(es []p.Event, active string, projection func(project, issue, digest string) (string, bool), secrets ...string) ([]collabMember, int) {
	members := map[[2]string]*collabMember{}
	var order [][2]string
	ensure := func(session, id, role string) *collabMember {
		if id == "" {
			return nil
		}
		k := [2]string{session, id}
		m, ok := members[k]
		if !ok {
			m = &collabMember{ID: id, Session: session, Role: role, links: map[string]*collabLink{}}
			members[k] = m
			order = append(order, k)
		}
		if role != "" && m.Role == "" {
			m.Role = role
		}
		return m
	}
	unattributed := 0
	// First pass: identity and delegation facts. Messages come after, so a
	// link only ever binds instances the run itself registered.
	for _, e := range es {
		if !collaborationKinds[e.Kind] || e.Kind == "message" {
			continue
		}
		// A decision event is team history only when a reviewer recorded it:
		// the Runner's own finish record (node.finish: role runner, kind
		// decision) and any other role's decision are neither a
		// member nor missing history — counting them would report every
		// node-executed issue as insufficient. Human audit records never
		// carry a team kind and are filtered above; they are no members.
		if e.Kind == "decision" && e.Role != "reviewer" {
			continue
		}
		if e.Session == "" {
			unattributed++ // old run: history insufficient, never merged
			continue
		}
		switch e.Kind {
		case "profile":
			m := ensure(e.Session, e.Agent, e.Role)
			if m != nil && e.Member != nil && m.Specialist == "" {
				m.Specialist = e.Member.Specialist
				m.Name = p.Diagnostic(e.Member.Name)
				m.Version = e.Member.Version
			}
		case "assign":
			// The initiating Lead is a real participant even when the old
			// record carries no profile for it; the assigned target stays
			// recorded as before.
			if memberActionInitiator(e) {
				ensure(e.Session, e.Agent, e.Role)
			}
			if m := ensure(e.Session, e.To, ""); m != nil {
				rd := m.round(e.Delegation)
				rd.Assigned = true
				rd.Task = collaborationSummary(e.Text, secrets)
			}
		case "asked":
			if memberActionInitiator(e) {
				ensure(e.Session, e.Agent, e.Role)
			}
		case "done":
			if m := ensure(e.Session, e.Agent, e.Role); m != nil {
				rd := m.round(e.Delegation)
				rd.Done = true
				rd.Summary = collaborationSummary(e.Text, secrets)
				rd.Commits = append(rd.Commits, e.Commits...)
			}
		case "failure":
			if m := ensure(e.Session, e.Agent, e.Role); m != nil {
				m.round(e.Delegation).Failures++
			}
		case "command":
			if m := ensure(e.Session, e.Agent, e.Role); m != nil {
				m.round(e.Delegation).Commands++
			}
		case "artifact":
			if m := ensure(e.Session, e.Agent, e.Role); m != nil {
				st, pinned := "", false
				if projection != nil {
					st, pinned = projection(e.Project, e.Issue, e.To)
				}
				m.Artifacts = append(m.Artifacts, collabArtifact{
					File: p.Diagnostic(e.Text), Digest: e.To, Round: e.Delegation,
					Status: st, ArtifactStatus: st,
					ArtifactPinned: pinned,
				})
			}
		case "stop", "adopt":
			if e.Kind == "stop" && memberActionInitiator(e) {
				ensure(e.Session, e.Agent, e.Role)
			}
			target := workerEventSource(e, e.To)
			source := e.WorkerSource
			// Direct operations on recovered work have no acting delegation.
			// A positive round identifies the current delegation even when it resumed earlier work.
			if e.Delegation == 0 && source != nil {
				target = *source
			}
			if m := ensure(target.Session, target.Member, ""); m != nil {
				if e.Kind == "stop" {
					m.round(target.Delegation).Stopped = true
					// Stopping a continuation also withdraws the recovered work it resumed.
					if e.Delegation > 0 && source != nil {
						if original := ensure(source.Session, source.Member, ""); original != nil {
							original.round(source.Delegation).Stopped = true
						}
					}
				} else {
					m.Adoptions = append(m.Adoptions, collabAdoption{
						Round: target.Delegation, Candidate: e.Candidate, Commits: e.Commits,
					})
				}
			}
		case "decision":
			// Only a reviewer's own conclusion projects, and only when the
			// event links its formal round; the round's body stays in the
			// decision record. Older records without the linkage, and any
			// event from a member of another role, stay honestly absent — a
			// worker is never turned into a reviewer here.
			if e.Role == "reviewer" && e.ReviewRound > 0 {
				if m := ensure(e.Session, e.Agent, e.Role); m != nil && !slices.Contains(m.Reviews, e.ReviewRound) {
					m.Reviews = append(m.Reviews, e.ReviewRound)
				}
			}
		}
	}
	// Second pass: message links, in two steps. First every valid sender
	// is registered, then the links are counted. Registering before
	// counting lets the first message of a profile-less exchange reach its
	// recipient: when A→B is the first record mentioning B, B's first
	// Received is counted because A already exists when the link pass runs.
	// Only senders are registered — the recipient may be an unstarted
	// reviewer, and inventing an instance for it would fabricate a
	// participant — so a link binds only member instances the run itself
	// registered, on both sides. Direction stays visible to whoever is
	// actually there.
	for _, e := range es {
		if e.Kind != "message" {
			continue
		}
		if e.Session == "" {
			unattributed++ // old run: history insufficient, never merged
			continue
		}
		if memberActionInitiator(e) {
			ensure(e.Session, e.Agent, e.Role)
		}
	}
	for _, e := range es {
		if e.Kind != "message" || e.Session == "" {
			continue
		}
		// The sender is the member that actually spoke; system, runner-role
		// and human records are nobody's link, and a message to a reserved
		// team/system target is not a team link — the same boundary the
		// activity projection keeps. Only an already-registered counterparty
		// is linked and never invented.
		if !memberActionInitiator(e) || e.To == "team" || e.To == "system" {
			continue
		}
		if m := members[[2]string{e.Session, e.Agent}]; m != nil {
			m.link(e.To).Sent++
		}
		if m := members[[2]string{e.Session, e.To}]; m != nil {
			m.link(e.Agent).Received++
		}
	}
	// Third pass, newest first: each member's own recent actions and the
	// viewable messages it took part in. Same attribution and same
	// no-invented-participant rule as the link pass above.
	projectMemberActivity(es, members, secrets...)
	out := make([]collabMember, 0, len(order))
	for _, k := range order {
		m := members[k]
		m.Active = m.Session != "" && m.Session == active
		m.finish()
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Session != out[j].Session {
			return out[i].Session < out[j].Session
		}
		return out[i].ID < out[j].ID
	})
	return out, unattributed
}

// round returns the member's delegation-round entry with the recorded
// number, creating it on first sight.
func (m *collabMember) round(d int) *collabDelegation {
	for i := range m.Rounds {
		if m.Rounds[i].Round == d {
			return &m.Rounds[i]
		}
	}
	m.Rounds = append(m.Rounds, collabDelegation{Round: d})
	return &m.Rounds[len(m.Rounds)-1]
}

// link returns the member's counterparty entry, creating it on first sight.
func (m *collabMember) link(with string) *collabLink {
	if l, ok := m.links[with]; ok {
		return l
	}
	l := &collabLink{With: with}
	m.links[with] = l
	return l
}

// finish freezes the member's aggregation: rounds sorted by their recorded
// number, message links sorted by counterparty.
func (m *collabMember) finish() {
	sort.Slice(m.Rounds, func(i, j int) bool { return m.Rounds[i].Round < m.Rounds[j].Round })
	sort.Ints(m.Reviews)
	m.Messages = make([]collabLink, 0, len(m.links))
	for with := range m.links {
		m.Messages = append(m.Messages, *m.links[with])
	}
	sort.Slice(m.Messages, func(i, j int) bool { return m.Messages[i].With < m.Messages[j].With })
	m.links = nil
}

// projectReview reads the formal review and reset facts from the decision
// record: the recorded history, display-redacted; the tracker replay and
// the shared readiness rule recomputed over it. The tracker is the same
// replay everywhere; the readiness basis is the display's own (the latest
// formal review or design reset, see displayBasis) — deliberately wider
// than the delivery-conclusion basis /api/logs/review?decision=1 serves,
// whose recorded semantics stay untouched there.
func projectReview(d decision) collabReview {
	rounds := d.Rounds
	out := collabReview{
		Rounds:         make([]p.Review, len(rounds)),
		Findings:       trackerState(rounds),
		LegacyDelivery: d.Delivery != nil && len(d.Rounds) == 0,
	}
	for i := range rounds {
		out.Rounds[i] = displayReview(rounds[i])
	}
	// The display recomputes the shared rules against the version the
	// latest formal review or design reset binds — not the narrower
	// delivery-rule basis /api/logs/review serves: a specialist recheck that
	// releases a reset on a reworked candidate must show released where it
	// was judged, while the readiness rule still demands a full approval
	// before anything reads as supported delivery. The delivery-rule scan
	// and its recorded semantics stay untouched there.
	head, base, digest := displayBasis(rounds)
	rec, reasons := p.DeliveryReadiness(rounds, head, base, digest)
	out.Ready = len(reasons) == 0
	if out.Ready {
		out.Approval = rec.Round
	}
	for _, reason := range reasons {
		out.Reasons = append(out.Reasons, p.Diagnostic(reason))
	}
	if head != "" {
		out.StaleResets = displayFindings(p.UnsettledResets(rounds, head, base, digest))
	}
	return out
}

// displayBasis scans the recorded history for the latest formal review or
// design reset and returns the candidate / baseline / issue version that
// record binds. Consult conclusions inform without judging a version and
// partial object passes cover only a named object, so neither binds it; an
// invitation organizes a batch and states no judgment. The latest formal
// judgment of any kind moves the basis — not only the latest delivery
// conclusion the delivery rule follows — and an empty history binds
// nothing.
func displayBasis(rounds []p.Review) (head, base, digest string) {
	for i := range rounds {
		r := rounds[i]
		if r.Head == "" || r.Decision == p.DecisionInvite {
			continue
		}
		if r.Kind == p.KindConsult || r.Object != "" {
			continue
		}
		head, base, digest = r.Head, r.Base, r.Digest
	}
	return head, base, digest
}

// trackerState replays the gating history into each tracked finding's
// latest judgment. Consult conclusions never gate and invitation records
// organize without judging, so neither enters the tracker; an unsettled
// design reset stays open here exactly as it gates a delivery.
func trackerState(rounds []p.Review) []p.Finding {
	state := p.ReplayFindings(p.Gating(rounds))
	ids := make([]string, 0, len(state))
	for id := range state {
		ids = append(ids, id)
	}
	p.SortFindingIDs(ids)
	out := make([]p.Finding, 0, len(ids))
	for _, id := range ids {
		out = append(out, displayFinding(state[id]))
	}
	return out
}

// projectDelivery reads the recorded delivery facts, separated from the
// review-derived facts above. Approval and merge are never inferred: PR is
// the platform fact the Server recorded, and Pending names only the step
// the Server still owes — internal steps (gate, checks, lane) are that
// to-do, never a platform-receipt unknown. A re-verification may retain an
// earlier candidate's approval trace, so an approval is served bound to its
// recorded head/base, never equated to the current delivery being approved.
func projectDelivery(d decision) *collabDelivery {
	x := d.Delivery
	if x == nil {
		return nil
	}
	out := &collabDelivery{
		Hold:    d.Hold,
		Partial: p.Diagnostic(d.Partial),
		Pending: x.Pending,
	}
	if x.PR.ID != "" {
		pr := x.PR
		pr.URL = p.Diagnostic(pr.URL) // the PR URL is display text: any credential embedded in it never leaves the Server
		out.PR = &pr
	}
	if x.Review.Decision != "" {
		rv := displayReview(x.Review)
		out.Review = &rv
	}
	out.Approval = displayApprovalTrace(x.Approval)
	for i := range d.HumanApprovals {
		if a := displayApprovalTrace(&d.HumanApprovals[i].Trace); a != nil {
			out.Approvals = append(out.Approvals, *a)
		}
	}
	return out
}

// projectLane projects the recorded queue slot when one exists.
func projectLane(d decision) *collabLane {
	l := d.Lane
	if l == nil {
		return nil
	}
	out := &collabLane{
		Stage: p.Diagnostic(l.Stage), Note: p.Diagnostic(l.Note),
		Head: p.Diagnostic(l.Head), Base: p.Diagnostic(l.Base),
		Branch:   p.Diagnostic(l.Branch),
		Approval: displayApprovalTrace(l.Approval),
	}
	if l.Review.Decision != "" {
		rv := displayReview(l.Review)
		out.Review = &rv
	}
	return out
}

// displayApprovalTrace projects one recorded approval trace with the same
// redaction as every other displayed identity text. An all-empty trace is
// absent, never presented as a recorded approval.
func displayApprovalTrace(t *approvalTrace) *collabApproval {
	if t == nil {
		return nil
	}
	out := &collabApproval{
		Head:      p.Diagnostic(t.Head),
		Base:      p.Diagnostic(t.Base),
		Source:    p.Diagnostic(t.Source),
		Actor:     p.Diagnostic(t.Actor),
		RequestID: p.Diagnostic(t.RequestID),
		MessageID: p.Diagnostic(t.MessageID),
	}
	if out.Head == "" && out.Base == "" && out.Source == "" &&
		out.Actor == "" && out.RequestID == "" && out.MessageID == "" {
		return nil
	}
	return out
}

// projectWait projects the persisted wait as recorded. It never derives an
// end instant from elapsed or accumulated durations.
func projectWait(d decision) *collabWait {
	w := d.Wait
	if w == nil {
		return nil
	}
	return &collabWait{
		Kind: p.Diagnostic(w.Kind), Reason: p.Diagnostic(w.Reason),
		Count: displayCount(w.Count),
		First: collaborationTime(w.First), Next: collaborationTime(w.Next),
		ExplicitUntil: collaborationTime(w.ExplicitUntil),
		Fault:         w.Fault, Approval: w.Approval, Progress: w.Progress, Rewrite: w.Rewrite,
	}
}

func collaborationTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// displayReview copies one formal record for display: the shared protocol
// shape with every reviewer-stated text passed through the same redaction
// as diagnostics. Program-bound facts — rounds, identities, versions,
// digests — are copied as they are. Findings and assignments are copied
// before redaction: the display never edits the recorded decision it read.
func displayReview(r p.Review) p.Review {
	r.Message = p.Diagnostic(r.Message)
	r.Scope = p.Diagnostic(r.Scope)
	r.Assigned = p.Diagnostic(r.Assigned)
	r.Acceptance = p.Diagnostic(r.Acceptance)
	r.Object = p.Diagnostic(r.Object)
	r.Evidence = p.Diagnostic(r.Evidence)
	r.Architecture = p.Diagnostic(r.Architecture)
	if len(r.Findings) > 0 {
		fs := make([]p.Finding, len(r.Findings))
		for i, f := range r.Findings {
			fs[i] = displayFinding(f)
		}
		r.Findings = fs
	}
	if len(r.Assignments) > 0 {
		as := make([]p.ReviewAssignment, len(r.Assignments))
		for i, a := range r.Assignments {
			a.Scope = p.Diagnostic(a.Scope)
			as[i] = a
		}
		r.Assignments = as
	}
	return r
}

// displayFinding redacts one finding's reviewer-stated texts.
func displayFinding(f p.Finding) p.Finding {
	f.Title = p.Diagnostic(f.Title)
	f.Detail = p.Diagnostic(f.Detail)
	f.Basis = p.Diagnostic(f.Basis)
	return f
}

// displayFindings redacts a list of findings.
func displayFindings(fs []p.Finding) []p.Finding {
	if fs == nil {
		return nil
	}
	out := make([]p.Finding, len(fs))
	for i := range fs {
		out[i] = displayFinding(fs[i])
	}
	return out
}
