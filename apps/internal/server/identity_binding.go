package server

// Unified member attribution over the frozen identity snapshot (#1086
// follow-up). A job that carries an IdentitySnapshot attributes its acting
// members through the snapshot — the same authority the Team-runtime
// staffing and the log's unified facts derive from — instead of the legacy
// Project.WorkerProfiles alias map. Every step keeps the existing claim
// authority: the member binding (l.Bound) still comes only from the
// Runner's authenticated registration, and the unified ID is recorded only
// when the Team's own profile event names a member instance that the
// lease's frozen snapshot actually contains — same ID, same role, same
// snapshot content version. A member-supplied identity is never trusted on
// its own: an unknown ID, a role mismatch or a stale version simply keeps
// the legacy fallback, never a new attribution fact.
//
// Historical behaviour is preserved: an old job without a snapshot, a
// member with no unified binding, or a released lease attributes exactly
// as before — profile(WorkerProfiles, role, agent) with the stable
// historical Profile.ID as the attribution key.

import (
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// frozenIdentityOf returns the snapshot's identity with the given ID, or
// nil when the snapshot does not contain it.
func frozenIdentityOf(snap *p.IdentitySnapshot, id string) *p.FrozenIdentity {
	if snap == nil {
		return nil
	}
	for i := range snap.Identities {
		if snap.Identities[i].ID == id {
			return &snap.Identities[i]
		}
	}
	return nil
}

// bindUnifiedMember folds one durable Team profile event's member instance
// into the lease's unified identity binding. The event must name a frozen
// identity the acting claim's snapshot actually froze: same ID, same role
// as the authenticated member binding, and the snapshot's exact content
// version. Anything else — no snapshot, no member instance, an unknown or
// role-mismatched ID, a stale version — records nothing and leaves the
// legacy attribution in place. The binding only grows, like l.Bound: the
// first validated instance for an agent stays canonical. The caller holds
// the lease lock.
func bindUnifiedMember(l *lease, e p.Event) bool {
	snap := l.Job.IdentitySnapshot
	if snap == nil || e.Member == nil || e.Member.Specialist == "" || e.Member.Version != snap.Version {
		return false
	}
	fi := frozenIdentityOf(snap, e.Member.Specialist)
	if fi == nil || string(fi.Role) != e.Role {
		return false
	}
	if l.BoundID == nil {
		l.BoundID = make(map[string]string)
	}
	if _, seen := l.BoundID[e.Agent]; seen {
		return false
	}
	l.BoundID[e.Agent] = fi.ID
	return true
}

// unifiedProfile resolves one acting member's attribution profile from the
// claim's unified binding: the live lease's frozen snapshot must still
// contain the bound identity under the member's bound role. The returned
// profile keeps the historical attribution shape — the stable identity ID,
// the display name and the description — so board `mine` matching and log
// views read it exactly like a legacy profile. nil means no unified fact:
// the caller falls back to the legacy WorkerProfiles lookup.
func (s *Server) unifiedProfile(key, role, agent string) *p.Profile {
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil || l.Released || l.BoundID == nil {
		return nil
	}
	if bound, ok := l.Bound[agent]; !ok || bound != role {
		return nil
	}
	id, ok := l.BoundID[agent]
	if !ok {
		return nil
	}
	fi := frozenIdentityOf(l.Job.IdentitySnapshot, id)
	if fi == nil || string(fi.Role) != role {
		return nil
	}
	return &p.Profile{ID: fi.ID, Name: fi.Name, Description: fi.Description}
}

// memberProfile attributes one acting member: through the claim's unified
// binding when the acting job carries a validated frozen snapshot, else the
// legacy alias map — the historical path, byte-for-byte.
func (s *Server) memberProfile(key string, legacy map[string]p.Profile, role, agent string) *p.Profile {
	if pr := s.unifiedProfile(key, role, agent); pr != nil {
		return pr
	}
	return profile(legacy, role, agent)
}
