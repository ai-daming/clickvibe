package server

// #1083 B1: legacy Project.WorkerProfiles → unified TeamIdentity mapping.
//
// WorkerProfiles is a per-project map from the member ALIAS the Team uses
// when it posts logs/board posts (map key, e.g. "api") to a stable optional
// Profile (ID, Name, Description) that is the person behind that alias.
// A profile's ID is the stable identity: logs, archives and board `mine`
// attribution are keyed by Profile.ID, so the same person keeps the same ID
// across tasks and projects while aliases may differ (board_test.go:
// "api"→backend/小明 in demo, "api"→backend/Beta明 in beta).
//
// The mapping is read-only over the legacy data:
//   - Project.WorkerProfiles stays byte-for-byte as stored; nothing here
//     rewrites it, and the legacy readers (profile() in archive.go and its
//     callers in board.go, boardread.go and admit() in server.go) keep
//     reading it unchanged, so claim/origin/archive/board attribution for
//     B1 is exactly the legacy behaviour.
//   - Output is one TeamIdentity per stable Profile.ID, produced by
//     protocol.LegacyProfileIdentity: same ID, name and description, the
//     成果产出权 (worker) permission scope, enabled, and no prompt, snippet,
//     model preference or tool narrowing (legacy profiles never carried
//     them). The legacy alias is NOT an identity.
//
// Validation facts under current protocol validation (protocol/types.go,
// protocol/identity.go):
//   - legacy aliases were never validated against the profile ID; the two
//     are independent, and several aliases may point at one Profile.ID
//     (duplicate data that is valid today). Those collapse into one
//     identity: the lowest alias lexicographically supplies the display
//     fields, so the result never depends on map iteration order.
//   - ValidIdentityID allows the three base IDs (lead, worker, reviewer)
//     and rejects "", ".", "..", >64 chars, characters outside
//     [A-Za-z0-9._-], and the reserved participant names review, team,
//     system, all. Legacy ValidID allowed "worker" and "reviewer" (it
//     reserved "lead"), so a legacy profile may legitimately carry an ID
//     that collides with a base identity. Such an entry is returned here
//     with worker semantics; the caller (identity storage) maps a
//     colliding profile by leaving it out of the catalog: the global base
//     identity stays canonical (never rewritten by one project's legacy
//     data) and no duplicate local record is created; legacy claims, log
//     archives and board `mine` attribution keep reading
//     Project.WorkerProfiles directly, unchanged.
//   - An entry whose ID fails ValidIdentityID is skipped: old data on disk
//     is not refused at startup, and one poisoned alias never blocks the
//     mapping of the rest.
//
// One-time semantics belong to the caller (identity storage): it applies
// this mapping once per project when the project's identities are first
// materialised and records a durable per-project marker under the server
// root, so an identity later deleted by the user stays deleted across
// restarts and WorkerProfiles is never re-consulted as a second source of
// truth.

import (
	"sort"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// legacyTeamIdentities maps a legacy WorkerProfiles map to the unified
// TeamIdentity list it continues after upgrade. See the file comment for
// the full contract: sorted by stable Profile.ID, deduplicated by
// Profile.ID (lowest alias wins), invalid IDs skipped, base-ID collisions
// kept with worker semantics for the caller to reconcile. It never mutates
// or returns any part of the input map.
func legacyTeamIdentities(profiles map[string]p.Profile) []p.TeamIdentity {
	if len(profiles) == 0 {
		return nil
	}
	aliases := make([]string, 0, len(profiles))
	for alias := range profiles {
		aliases = append(aliases, alias)
	}
	// Sorting the aliases first makes dedupe deterministic and lets the
	// first alias seen for an ID be the lexicographically lowest one.
	sort.Strings(aliases)
	byID := make(map[string]p.Profile, len(aliases))
	for _, alias := range aliases {
		pr := profiles[alias]
		if _, seen := byID[pr.ID]; seen {
			continue
		}
		byID[pr.ID] = pr
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]p.TeamIdentity, 0, len(ids))
	for _, id := range ids {
		ti, err := p.LegacyProfileIdentity(byID[id])
		if err != nil {
			continue // invalid legacy ID: skip, never block the rest
		}
		out = append(out, ti)
	}
	return out
}
