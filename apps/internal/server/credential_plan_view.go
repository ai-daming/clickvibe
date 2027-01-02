package server

// Issue #1196: the plan-view projection — folding the stored confirmed
// groupings and the nodes' latest reports into the GET response.
//
// Grouping facts and quota facts have different sources and never mix:
//
//   - Grouping comes from the durable store (confirmed plans) plus, for
//     every identified credential not covered by a confirmation, its own
//     single-member unconfirmed group. The Server never merges two
//     credentials on its own: tier, usage similarity, reset time and
//     account-lookalike fields are NOT affiliation evidence, so identical
//     unconfirmed credentials stay separate until an administrator
//     confirms them.
//   - Uses come from the same cross-device fold the #1193 view shows.
//   - Quota comes from the nodes' observations. One plan shows one quota:
//     the plan-level summary displays the single newest trusted snapshot
//     across the plan's members — different sampled times are never
//     summed or averaged — and states where it was sampled (node and
//     credential). The latest attempt is an independent fact with its own
//     source, so a member that attempted later than the displayed
//     snapshot's sampler never hides the snapshot's age: observed_at and
//     snapshot_stale carry it. On one credential the same independence
//     holds across nodes: a runner that succeeded at t2 keeps its
//     snapshot displayed even when another runner attempted later and
//     failed — the GET shows the t2 snapshot plus the later failure,
//     each with its own source.
//
// Conflict is projected, never stored or masked: a reliable disagreement
// is two nodes' CURRENT (non-stale) observations of the SAME credential
// naming different tiers. Two members of one plan naming different tiers
// is not a conflict by itself — independent plans differ, and a provider
// plan upgrade sampled at different times explains an old/new difference;
// numeric or timing similarity plays no role in either direction.
// A confirmation does not clear or hide a conflict, and a conflict never
// blocks editing.

import (
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialNodeObservation is one node's latest observation for one
// credential, with the node name kept for the source fields.
type credentialNodeObservation struct {
	Node        string
	Observation p.CredentialQuotaObservation
}

// ModelQuotaPlans assembles the whole plan view: confirmed plans from the
// durable store, then every other identified credential as its own
// unconfirmed group, in stable order. intakeConfigured is the Server's own
// single Intake fact, needed only by the report loading this projection
// reuses.
func (s *Server) ModelQuotaPlans() (ModelQuotaPlanView, error) {
	st, err := func() (modelQuotaPlanStoreState, error) {
		modelQuotaPlanMu.Lock()
		defer modelQuotaPlanMu.Unlock()
		return s.readModelQuotaPlanState()
	}()
	if err != nil {
		return ModelQuotaPlanView{}, err
	}
	return s.buildModelQuotaPlanView(st)
}

// buildModelQuotaPlanView projects the confirmed store plus the current
// reports into the wire view. Read-only on the store: no lock held.
func (s *Server) buildModelQuotaPlanView(st modelQuotaPlanStoreState) (ModelQuotaPlanView, error) {
	records, err := s.loadCredentialReports()
	if err != nil {
		return ModelQuotaPlanView{}, err
	}
	now := s.now()
	uses, order := credentialUseGroups(records)
	memberQuota := make(map[string]*ModelQuotaPlanQuota, len(order))
	for _, id := range order {
		memberQuota[id] = s.memberPlanQuota(id, credentialObservations(records, id, now), now)
	}
	view := ModelQuotaPlanView{Revision: st.Revision, Plans: []ModelQuotaPlan{}}
	confirmed := make(map[string]bool, len(st.Plans))
	for _, pl := range sortedStoredPlans(st.Plans) {
		members := make([]ModelQuotaPlanMember, 0, len(pl.CredentialIDs))
		for _, id := range pl.CredentialIDs {
			members = append(members, planMember(id, uses, memberQuota))
		}
		plan := ModelQuotaPlan{ID: pl.ID, Name: pl.Name, Status: ModelQuotaPlanStatusConfirmed, Members: members}
		plan.Quota = foldPlanQuota(members, now)
		for _, id := range pl.CredentialIDs {
			confirmed[id] = true
		}
		view.Plans = append(view.Plans, plan)
	}
	for _, id := range order {
		if confirmed[id] {
			continue
		}
		member := planMember(id, uses, memberQuota)
		plan := ModelQuotaPlan{
			ID:      modelQuotaPlanGroupID(id),
			Status:  ModelQuotaPlanStatusUnconfirmed,
			Members: []ModelQuotaPlanMember{member},
		}
		plan.Quota = foldPlanQuota(plan.Members, now)
		view.Plans = append(view.Plans, plan)
	}
	return view, nil
}

// planMember assembles one member. A confirmed credential that no node
// reports anymore keeps its membership with empty uses and a missing
// quota — a ceased use is distinguishable from a new key, and membership
// is never silently rewritten by the projection.
func planMember(id string, uses map[string][]CredentialAdminUse, memberQuota map[string]*ModelQuotaPlanQuota) ModelQuotaPlanMember {
	u := uses[id]
	if u == nil {
		u = []CredentialAdminUse{}
	}
	return ModelQuotaPlanMember{CredentialID: id, Uses: u, Quota: memberQuota[id]}
}

// credentialObservations collects, for one credential ID, every reporting
// node's latest observation with the Server's read-time staleness
// judgment applied (the same rule the #1193 view shows).
func credentialObservations(records map[string]credentialReportRecord, id string, now time.Time) []credentialNodeObservation {
	var out []credentialNodeObservation
	for _, node := range sortedCredentialNodes(records) {
		for _, o := range records[node].Report.QuotaObservations {
			if o.CredentialID != id {
				continue
			}
			out = append(out, credentialNodeObservation{Node: node, Observation: adminQuotaObservation(o, now)})
		}
	}
	return out
}

// memberPlanQuota folds one credential's per-node observations into the
// member's quota display: the single latest trusted snapshot and the
// latest attempt are two independent facts, each with its own source, and
// the data state names what is shown. nil when nobody ever reported
// anything — absence reads as the missing state, not as zero.
func (s *Server) memberPlanQuota(id string, obs []credentialNodeObservation, now time.Time) *ModelQuotaPlanQuota {
	if len(obs) == 0 {
		return nil
	}
	q := &ModelQuotaPlanQuota{}
	// The latest attempt is its own fact: by LastAttempt, tie broken
	// deterministically by node name. A node that attempted later than
	// another node's success never hides that success.
	latest := latestObservation(obs)
	q.Attempt = planAttempt(latest.Observation, latest.Node, "")
	// The snapshot is likewise its own fact: the newest trusted successful
	// snapshot across every real observation, whatever the latest attempt
	// says — a later failure on one node must not demote a newer success
	// sampled on another (nor promote its own older retained value over
	// it). The snapshot keeps its sampling node as the source.
	snap, node := newestSnapshot(obs)
	if snap != nil {
		q.Snapshot = snap
		q.SnapshotSourceNode = node
	}
	// The data state: current trusted data — some node's own latest
	// conclusion is fresh or stale — reads ok, and the displayed snapshot
	// (then the newest trusted one, wherever it was sampled) carries its
	// own source and age. Otherwise the latest attempt's explicit state
	// stands verbatim — unavailable, unknown or not-provided stay
	// separately recognizable; only the empty default collapses to
	// unknown.
	if hasCurrentTrustedObservation(obs) {
		q.DataState = ModelQuotaDataStateOK
	} else {
		switch latest.Observation.State {
		case p.CredentialQuotaStateUnavailable:
			q.DataState = ModelQuotaDataStateUnavailable
		case p.CredentialQuotaStateNotProvided:
			q.DataState = ModelQuotaDataStateNotProvided
		default:
			q.DataState = ModelQuotaDataStateUnknown
		}
	}
	// A reliable conflict: two nodes' current (non-stale) observations of
	// this same credential naming different tiers. The displayed snapshot
	// stays the newest trusted one — nothing is hidden.
	type currentTier struct {
		tier string
		node string
	}
	var current []currentTier
	for _, o := range obs {
		if o.Observation.State == p.CredentialQuotaStateFresh &&
			o.Observation.LastSuccess != nil && o.Observation.LastSuccess.Tier != "" {
			current = append(current, currentTier{o.Observation.LastSuccess.Tier, o.Node})
		}
	}
	for i := range current {
		for j := i + 1; j < len(current); j++ {
			if current[i].tier != current[j].tier {
				// The displayed snapshot already is the newest trusted
				// one — the conflict never hides or swaps it.
				q.DataState = ModelQuotaDataStateConflict
				q.Conflict = true
				i, j = len(current), len(current) // break both loops
			}
		}
	}
	markSnapshotStale(q, now)
	return q
}

// hasCurrentTrustedObservation reports whether any node's own latest
// conclusion for the credential is still fresh or stale — i.e. trusted
// current data exists somewhere, whatever a later attempt on another node
// concluded.
func hasCurrentTrustedObservation(obs []credentialNodeObservation) bool {
	for _, o := range obs {
		if o.Observation.State == p.CredentialQuotaStateFresh || o.Observation.State == p.CredentialQuotaStateStale {
			return true
		}
	}
	return false
}

// latestObservation picks the most recent attempt: by LastAttempt, tie
// broken deterministically by node name — never by anything that could
// read as affiliation evidence.
func latestObservation(obs []credentialNodeObservation) credentialNodeObservation {
	best := obs[0]
	for _, o := range obs[1:] {
		if o.Observation.LastAttempt.After(best.Observation.LastAttempt) ||
			(o.Observation.LastAttempt.Equal(best.Observation.LastAttempt) && o.Node < best.Node) {
			best = o
		}
	}
	return best
}

// newestSnapshot picks the newest trusted snapshot across observations:
// by ObservedAt, tie broken deterministically by node name.
func newestSnapshot(obs []credentialNodeObservation) (*p.CredentialQuotaSnapshot, string) {
	var best *p.CredentialQuotaSnapshot
	node := ""
	for _, o := range obs {
		snap := o.Observation.LastSuccess
		if snap == nil || snap.ObservedAt.IsZero() {
			continue
		}
		if best == nil || snap.ObservedAt.After(best.ObservedAt) || (snap.ObservedAt.Equal(best.ObservedAt) && o.Node < node) {
			best, node = snap, o.Node
		}
	}
	return best, node
}

// planAttempt renders one observation as the attempt DTO. The attempt
// time is formatted with sub-second precision: same-second attempts on
// different members must stay comparable, never collapse into a tie that
// the credential-ID tie-break would then decide.
func planAttempt(o p.CredentialQuotaObservation, node, sourceCredentialID string) ModelQuotaPlanAttempt {
	at := ModelQuotaPlanAttempt{State: o.State, Reason: o.Reason, SourceNode: node, SourceCredentialID: sourceCredentialID}
	if !o.LastAttempt.IsZero() {
		at.AttemptAt = o.LastAttempt.UTC().Format(time.RFC3339Nano)
	}
	return at
}

// markSnapshotStale applies the snapshot-age judgment independent of the
// latest attempt: a displayed snapshot sampled more than
// credentialQuotaStaleAfter ago is snapshot_stale, however fresh the
// attempt that came after it looks.
func markSnapshotStale(q *ModelQuotaPlanQuota, now time.Time) {
	if q.Snapshot != nil && !q.Snapshot.ObservedAt.IsZero() &&
		now.Sub(q.Snapshot.ObservedAt) > credentialQuotaStaleAfter {
		q.SnapshotStale = true
	}
}

// foldPlanQuota folds a plan's member quotas into the plan-level summary:
// one plan, one quota. The displayed snapshot is the newest trusted one
// across members (tie: smallest credential ID); the attempt is the latest
// across members (tie: smallest credential ID); the conflict flag is set
// when any member carries one. Data states follow the member states, so
// missing / unknown / not-provided / unavailable stay distinguishable at
// plan level too.
func foldPlanQuota(members []ModelQuotaPlanMember, now time.Time) *ModelQuotaPlanQuota {
	var quotas []*ModelQuotaPlanQuota
	for i := range members {
		if members[i].Quota != nil {
			quotas = append(quotas, members[i].Quota)
		}
	}
	if len(quotas) == 0 {
		return nil
	}
	q := &ModelQuotaPlanQuota{}
	// Newest snapshot across members; tie broken by the member's
	// credential ID (the members slice is the stable order the plan
	// presents, so the tie is deterministic and stable).
	var snapMember *ModelQuotaPlanMember
	for i := range members {
		m := &members[i]
		if m.Quota == nil || m.Quota.Snapshot == nil {
			continue
		}
		if snapMember == nil ||
			m.Quota.Snapshot.ObservedAt.After(snapMember.Quota.Snapshot.ObservedAt) ||
			(m.Quota.Snapshot.ObservedAt.Equal(snapMember.Quota.Snapshot.ObservedAt) && m.CredentialID < snapMember.CredentialID) {
			snapMember = m
		}
	}
	if snapMember != nil {
		q.Snapshot = snapMember.Quota.Snapshot
		q.SnapshotSourceNode = snapMember.Quota.SnapshotSourceNode
		q.SnapshotSourceCredentialID = snapMember.CredentialID
	}
	// Latest attempt across members by the attempt time (parsed back with
	// sub-second precision, so the comparison never depends on the
	// formatting's truncation); tie by credential ID.
	var attemptMember *ModelQuotaPlanMember
	var attemptTime time.Time
	for i := range members {
		m := &members[i]
		if m.Quota == nil || m.Quota.Attempt.AttemptAt == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, m.Quota.Attempt.AttemptAt)
		if err != nil {
			t = time.Time{}
		}
		if attemptMember == nil || t.After(attemptTime) ||
			(t.Equal(attemptTime) && m.CredentialID < attemptMember.CredentialID) {
			attemptMember, attemptTime = m, t
		}
	}
	if attemptMember != nil {
		at := attemptMember.Quota.Attempt
		at.SourceCredentialID = attemptMember.CredentialID
		q.Attempt = at
	}
	// Conflict is inherited, never deduced across members.
	for _, mq := range quotas {
		if mq.Conflict {
			q.Conflict = true
		}
	}
	// Data state. The displayed snapshot never upgrades the state by
	// itself: a retained older success of a failed member is shown with
	// its own time (and snapshot_stale), but the state stays the member
	// state vocabulary's honest answer — ok only when some member's own
	// latest attempt is fresh or stale.
	states := map[string]bool{}
	for _, mq := range quotas {
		states[mq.DataState] = true
	}
	switch {
	case q.Conflict:
		q.DataState = ModelQuotaDataStateConflict
	case states[ModelQuotaDataStateOK]:
		q.DataState = ModelQuotaDataStateOK
	case states[ModelQuotaDataStateUnavailable]:
		q.DataState = ModelQuotaDataStateUnavailable
	case states[ModelQuotaDataStateUnknown]:
		q.DataState = ModelQuotaDataStateUnknown
	case states[ModelQuotaDataStateNotProvided]:
		q.DataState = ModelQuotaDataStateNotProvided
	default:
		q.DataState = ModelQuotaDataStateMissing
	}
	markSnapshotStale(q, now)
	return q
}
