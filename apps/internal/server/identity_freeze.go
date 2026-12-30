package server

// #1086: the Server-side producer of the frozen identity snapshot. At claim
// time (the ordinary team round in prepare and the queue re-verification
// dispatch) the Server resolves the project's effective identities against
// the live catalog and snippet library — the same records /api/identities
// and /api/snippets serve — and freezes the whole set into the Job with a
// content digest (§3 运行期冻结快照 of
// docs/design/team-identities-and-capabilities.zh-CN.md). Everything in the
// snapshot is already resolved: the layer-2 prompt is fully expanded
// (description, global prompt, project append/override, every mounted
// snippet body inline, in order, then the closing system declaration), the
// model preference is the project-effective one, and the tool whitelist is
// the narrowed one with nil vs explicit empty preserved. Layer 1 stays
// program-owned and never travels; layer 3 is assembled by the Team per
// turn. Later background edits — prompts, snippets, identities, overlays —
// only affect claims handed out after the edit; an in-flight Team holds its
// own copy of the snapshot value and its digest never drifts.
//
// A project whose catalog cannot yield a valid snapshot (a disabled base
// identity, a missing snippet a mount references, a frozen model that is
// not concrete) fails the claim loudly with a bounded diagnosable cause —
// never a silent fallback or a partial team.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// freezeIdentitySnapshot resolves the project's effective identity set at
// claim time and returns it frozen (Version set to the content digest). The
// returned snapshot has passed p.IdentitySnapshot.Validate, so a consumer
// can rely on the trio coverage, the concrete models and the role-ceiling
// tool whitelists without re-deriving any rule.
//
// The frozen model of every identity is the #1082 four-tier fold resolved
// for the authenticated requesting Runner (#1085 §4.3.2): admission and
// execution must run the same resolved models, so the snapshot never leaves
// a configured tier (project default, Runner default, global default)
// silently unfilled for the Team to replace with a Runner-local fallback.
// The same fold drives the runtime capability gate, so the models the gate
// judged are exactly the models the frozen members will execute.
func (s *Server) freezeIdentitySnapshot(ctx context.Context, project string) (p.IdentitySnapshot, error) {
	runner := claimRunnerOf(ctx)
	s.identitiesLock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		s.identitiesUnlock()
		return p.IdentitySnapshot{}, fmt.Errorf("freeze identity snapshot: %s", Safe(err))
	}
	pj := cat.Projects[project]
	// The exact fold the runtime capability gate judged, resolved for this
	// requesting Runner's own default tier.
	resolved := map[string]*p.IdentityModel{}
	for _, r := range projectRequirements(cat, project, cat.RunnerDefaults[runner.id]) {
		resolved[r.ID] = r.Model
	}
	s.identitiesUnlock()
	// The snippet library has its own lock; the catalog lock never spans
	// it, matching how the CRUD handlers take the two locks.
	s.snippets.mu.Lock()
	sc, err := s.loadSnippetsLocked()
	s.snippets.mu.Unlock()
	if err != nil {
		return p.IdentitySnapshot{}, fmt.Errorf("freeze identity snapshot: %s", Safe(err))
	}
	snippets := map[string]p.PromptSnippet{}
	for _, sn := range liveSnippets(sc) {
		snippets[sn.ID] = sn
	}

	var out []p.FrozenIdentity
	// The base trio first, in canonical order; then global customs and
	// project-local identities, each group in stable ID order.
	for _, id := range p.BaseIdentityIDs {
		g := cat.Global[id]
		f, skip, err := freezeOneIdentity(g, overlayOrNil(pj.Overlays, id), false, snippets)
		if err != nil {
			return p.IdentitySnapshot{}, err
		}
		if skip {
			return p.IdentitySnapshot{}, fmt.Errorf("freeze identity snapshot: %w: base identity %q is disabled; a project never starts a team without its canonical %s member", p.ErrSnapshotInvalid, id, id)
		}
		f.Model = cloneIdentityModel(resolved[id])
		out = append(out, f)
	}
	globals := sortedIdentities(cat.Global)
	for _, g := range globals {
		if p.IsBaseIdentityID(g.ID) {
			continue
		}
		f, skip, err := freezeOneIdentity(g, overlayOrNil(pj.Overlays, g.ID), false, snippets)
		if err != nil {
			return p.IdentitySnapshot{}, err
		}
		if !skip {
			f.Model = cloneIdentityModel(resolved[g.ID])
			out = append(out, f)
		}
	}
	locals := make([]p.TeamIdentity, 0, len(pj.Local))
	for _, l := range pj.Local {
		locals = append(locals, cloneIdentity(l))
	}
	sort.SliceStable(locals, func(i, j int) bool { return locals[i].ID < locals[j].ID })
	for _, l := range locals {
		f, skip, err := freezeOneIdentity(l, nil, true, snippets)
		if err != nil {
			return p.IdentitySnapshot{}, err
		}
		if !skip {
			f.Model = cloneIdentityModel(resolved[l.ID])
			out = append(out, f)
		}
	}

	snap := p.IdentitySnapshot{Identities: out}.Freeze()
	if err := snap.Validate(); err != nil {
		return p.IdentitySnapshot{}, fmt.Errorf("freeze identity snapshot: %s", Safe(err))
	}
	return snap, nil
}

// overlayOrNil clones the project's overlay for one global identity, or
// returns nil when the project has none, so the assembler never aliases the
// stored catalog.
func overlayOrNil(in map[string]p.IdentityOverlay, id string) *p.IdentityOverlay {
	o, ok := in[id]
	if !ok {
		return nil
	}
	cp := cloneOverlay(o)
	return &cp
}

// freezeOneIdentity resolves one identity through the shared preview
// assembler — the exact segmentation logic the admin preview API uses — and
// flattens its layer-2 segments into the frozen prompt. skip reports an
// identity the project has disabled: it simply never enters the snapshot.
func freezeOneIdentity(identity p.TeamIdentity, overlay *p.IdentityOverlay, projectLocal bool, snippets map[string]p.PromptSnippet) (p.FrozenIdentity, bool, error) {
	// The freeze resolves the same effective model/tools the admin preview
	// renders (shared effectiveOverlay): without it, assembleIdentityPreview
	// would replace the global model wholesale with the raw overlay, so an
	// effort-only overlay would drop the concrete global CLI and model.
	if !projectLocal {
		overlay = effectiveOverlay(identity, overlay)
	}
	resp, err := assembleIdentityPreview(identity, overlay, projectLocal, "", snippets)
	if err != nil {
		return p.FrozenIdentity{}, false, fmt.Errorf("freeze identity snapshot: %s", Safe(err))
	}
	if !resp.Enabled {
		return p.FrozenIdentity{}, true, nil
	}
	var parts []string
	for _, seg := range resp.Segments {
		if seg.Kind == p.PreviewSegmentBase {
			continue // layer 1 is program-owned and never travels.
		}
		parts = append(parts, seg.Body)
	}
	return p.FrozenIdentity{
		ID:          identity.ID,
		Name:        identity.Name,
		Description: identity.Description,
		Role:        identity.Role,
		Prompt:      strings.Join(parts, "\n\n"),
		Model:       cloneIdentityModel(resp.Model),
		Tools:       cloneStringSlice(resp.Tools),
	}, false, nil
}

// withIdentitySnapshot freezes the project's identity snapshot onto a
// prepared job. A freeze failure fails the dispatch loudly — the claim
// machinery turns it into a wait or a blocked diagnostic, never a silently
// degraded team start.
func (s *Server) withIdentitySnapshot(ctx context.Context, job p.Job, project string) (p.Job, error) {
	snap, err := s.freezeIdentitySnapshot(ctx, project)
	if err != nil {
		return p.Job{}, err
	}
	job.IdentitySnapshot = &snap
	return job, nil
}
