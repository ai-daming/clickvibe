package team

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The review organization: what the Lead invites through cv_review, how
// every entry is validated, and the frozen identity each invited reviewer
// runs with. One explicit roster is recorded as one atomic invitation event
// — protocol.DecisionInvite with one assignment per reviewer — so the
// formal scopes, the frozen definition versions and the organizational
// kinds live in the recorded history, and renaming, replacing or removing a
// member never erases what was invited. A review without a roster keeps the
// single default reviewer and records no invitation event, so existing
// single-reviewer projects keep working unchanged.

// reviewerSlot is one validated invitation entry: the member ID the
// reviewer runs under, the program-bound kind, the scope the Lead assigned,
// the frozen specialist snapshot when one was named, and — once persisted —
// the invitation round its conclusion will answer. invited marks a real
// roster: the default single reviewer records no invitation events.
type reviewerSlot struct {
	id, kind, scope string
	sp              *specialist
	argv            []string
	invited         bool
	invite          int
}

// resolveReviewers validates the Lead's invitation batch as one unit and
// resolves every reviewer's frozen binding before any session starts. An
// empty roster keeps the single default reviewer. One invalid entry rejects
// the whole roster: a review never runs on a filtered remainder, because
// the invitation event must freeze exactly the organization the Lead asked
// for. Every diagnosis is collected and shown before the rejection, so the
// Lead can fix the whole invitation at once — a reserved or unsafe member
// ID, an ID a team member already runs under (a worker that implemented the
// result can never review it, not even a stopped one), a duplicate within
// the roster, an unknown kind, a specialist without its formal scope, an
// unresolvable specialist definition or a missing reviewer model never
// starts a session — and none of these checks is skipped when the ID names
// a reviewer being invited again. The "review" ID itself stays reserved —
// the default reviewer owns it.
func (t *team) resolveReviewers(inv []reviewInvite) []reviewerSlot {
	if len(inv) == 0 {
		// The single default reviewer keeps the reserved "review" identity
		// and the role's frozen binding: existing single-reviewer projects
		// keep working unchanged.
		if len(t.binds["reviewer"].argv) == 0 {
			t.note("lead", "no reviewer model configured")
			return nil
		}
		return []reviewerSlot{{id: "review", argv: t.binds["reviewer"].argv}}
	}
	var diags []string
	count := map[string]int{}
	for _, r := range inv {
		count[r.ID]++
	}
	slots := make([]reviewerSlot, 0, len(inv))
	for _, r := range inv {
		if d := t.reviewerDiags(r, count[r.ID]); len(d) > 0 {
			diags = append(diags, d...)
			continue
		}
		s := reviewerSlot{id: r.ID, kind: r.Kind, scope: strings.TrimSpace(r.Scope), argv: t.binds["reviewer"].argv, invited: true}
		if r.Specialist != "" {
			sp, argv, _ := t.bindReviewerSpecialist(r.Specialist) // cached; diagnosed above
			s.sp, s.argv = &sp, argv
		}
		slots = append(slots, s)
	}
	if len(diags) > 0 {
		for _, d := range diags {
			t.note("lead", d)
		}
		t.note("lead", "the whole roster is rejected: every invited reviewer must carry a valid identity, a known kind, a resolvable specialist and — for a specialist — its formal scope; fix the invitation and request review again")
		return nil
	}
	return slots
}

// reviewerDiags collects one invitation entry's rejections: every check
// runs, so the Lead sees all of a broken entry's problems at once and the
// whole roster is judged together before anything is invited. An entry that
// re-invites an existing reviewer still runs the kind, scope, specialist
// and model checks — only the frozen expertise is additionally held to the
// identity's first invitation.
func (t *team) reviewerDiags(r reviewInvite, dup int) []string {
	switch {
	case !validWorkerID(r.ID):
		return []string{fmt.Sprintf("rejected reviewer id %q: reserved or unsafe", r.ID)}
	case dup > 1:
		return []string{fmt.Sprintf("rejected reviewer id %q: duplicate within the review roster", r.ID)}
	case t.workerOccupies(r.ID):
		return []string{fmt.Sprintf("rejected reviewer id %q: a team member with this id already works here — the member that implemented a result can never review it; invite a fresh reviewer id", r.ID)}
	}
	var out []string
	if t.reviewerOccupies(r.ID) {
		if d := t.reviewerReinviteDiag(r); d != "" {
			out = append(out, d)
		}
	}
	switch {
	case r.Kind != "" && r.Kind != protocol.KindSpecialist && r.Kind != protocol.KindConsult:
		out = append(out, fmt.Sprintf("rejected reviewer id %q: kind %q is not specialist or consult", r.ID, r.Kind))
	case r.Kind == protocol.KindSpecialist && strings.TrimSpace(r.Scope) == "":
		out = append(out, fmt.Sprintf("rejected reviewer id %q: a specialist review names the formal scope the delivery must satisfy", r.ID))
	}
	if r.Specialist != "" {
		if err := t.reviewerSpecialistErr(r.Specialist); err != nil {
			out = append(out, fmt.Sprintf("rejected reviewer id %q: %v", r.ID, err))
		} else if _, argv, _ := t.bindReviewerSpecialist(r.Specialist); len(argv) == 0 {
			out = append(out, fmt.Sprintf("rejected reviewer id %q: no reviewer model configured", r.ID))
		}
		return out
	}
	if len(t.binds["reviewer"].argv) == 0 {
		out = append(out, fmt.Sprintf("rejected reviewer id %q: no reviewer model configured", r.ID))
	}
	return out
}

// workerOccupies reports whether a worker member runs or ran under this id
// in this run — including a stopped one: the member that actually
// implemented a result can never be invited to review it under its own
// identity, so no id can be reused to approve one's own work.
func (t *team) workerOccupies(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.members[id] != nil && t.members[id].role == "worker" {
		return true
	}
	for _, r := range t.res {
		if r.id == id && r.source != (protocol.WorkerSource{}) {
			return true
		}
	}
	return false
}

// reviewerOccupies reports whether an invited reviewer member runs under
// this id. The same reviewer may join a later review under the same
// identity, but the id can never be re-assigned into the worker role.
func (t *team) reviewerOccupies(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.members[id] != nil && t.members[id].role == "reviewer"
}

// reviewerReinviteDiag checks one invitation entry that names an id an
// invited reviewer already runs under. The same reviewer may join a later
// review under the same identity with whatever organizational kind the Lead
// chooses — delivery, specialist or consult: a formal scope an earlier
// invitation recorded lives in the history, not in the live kind, so
// re-organizing the reviewer never retires a requirement. What stays frozen
// is the professional expertise: the identity keeps the definition it was
// first bound to, and a different definition under the same id is a new
// reviewer that needs a new id. Crossing into the worker role is refused in
// both directions.
func (t *team) reviewerReinviteDiag(r reviewInvite) string {
	t.mu.Lock()
	m := t.members[r.ID]
	def := ""
	if m != nil && m.prof != nil {
		def = m.prof.def.ID
	}
	t.mu.Unlock()
	if r.Specialist != "" && r.Specialist != def {
		runs := "the built-in reviewer guidance"
		if def != "" {
			runs = fmt.Sprintf("specialist %q", def)
		}
		return fmt.Sprintf("rejected reviewer id %q: it already runs %s; an invited identity cannot swap its expertise — invite a fresh reviewer id", r.ID, runs)
	}
	return ""
}

// reviewerSpecialistErr resolves a definition the Lead named for a reviewer
// member: unknown ID, unreadable skill file or an allowlist the reviewer
// role can never satisfy. The resolution goes through the run's cache, so
// validation and the roster build parse each definition once and a repeated
// attempt reproduces the same diagnosis without re-reading files.
func (t *team) reviewerSpecialistErr(specID string) error {
	_, _, err := t.bindReviewerSpecialist(specID)
	return err
}

// bindReviewerSpecialist snapshots one definition the Lead picked for a
// reviewer member: the frozen definition, its resolved command — the
// definition's own model when it carries one, otherwise the reviewer role's
// frozen command — and a content version covering both. The result is cached
// per run like the worker bindings, so a reviewer and a worker bound to the
// same definition still resolve their own role's command and tool ceiling.
func (t *team) bindReviewerSpecialist(id string) (specialist, []string, error) {
	if b, ok := t.rspecs[id]; ok {
		return b.sp, b.argv, b.err
	}
	sp, err := bindSpecialist(t.models, id, t.skills)
	if err == nil {
		err = checkDeclaredRole("reviewer", &sp)
	}
	if err == nil {
		err = checkRoleTools("reviewer", &sp)
	}
	var argv []string
	if err == nil {
		if len(sp.def.Model) > 0 {
			argv = slices.Clone(sp.def.Model)
		} else {
			argv = slices.Clone(t.binds["reviewer"].argv)
		}
		sp.version = definitionVersion(sp, argv)
	}
	t.rspecs[id] = boundWorker{sp: sp, argv: argv, err: err}
	return sp, argv, err
}

// reviewerIdentity names the frozen definition and content version one
// reviewer runs with: the bound professional definition and its snapshot
// version, or the built-in reviewer guidance with its own version. The
// invitation's assignment and the conclusion both carry exactly this
// identity, so the Server can hold every conclusion to the definition its
// invitation bound — the model cannot present itself under another one.
func reviewerIdentity(m *member) (string, string) {
	if m.prof != nil {
		return m.prof.def.ID, m.prof.version
	}
	return "builtin", defaultVersion(m.role, m.argv)
}

// hasDeliveryReviewer reports whether the roster commissions at least one
// complete-candidate reviewer — an entry without an organizational kind.
// Only a roster with one can reach the delivery decision at all.
func hasDeliveryReviewer(roster []reviewerSlot) bool {
	for _, s := range roster {
		if s.kind == "" {
			return true
		}
	}
	return false
}

// inviteBrief states what the roster was invited with: the Lead's summary,
// or a short program description when the Lead sent none — an invitation
// event always carries its brief.
func inviteBrief(brief, object string) string {
	if s := strings.TrimSpace(brief); s != "" {
		return s
	}
	if object != "" {
		return "independent review of the archived object " + object
	}
	return "independent review of the current candidate"
}

// reviewerBrief renders one reviewer's task text: the Lead's summary, the
// program-bound object with its archived content digest when the review
// judges a non-code artifact — including how to read the material — or, for
// a whole-candidate review, the explicit way to limit the conclusion to one
// shared archived report, plus the organizational kind with its formal
// scope. The kind line states exactly what the conclusion will mean for the
// delivery — nothing the model can renegotiate. The caller appends the
// frozen execution-facts section (#824) so the brief the session receives
// also states where and how recent executions actually ran.
func reviewerBrief(brief string, s reviewerSlot, object, objectDigest string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(brief))
	if object != "" {
		fmt.Fprintf(&b, "\n\nReview object: %s (content digest %s). This review is bound to that archived material: the program already binds its name and content digest, so state every formal conclusion without naming an object or digest and judge only this material. Approving this object is a partial pass and never approves or publishes the full candidate. Read the material through cv_team: pass the artifact name and page through it with the returned offset.", object, objectDigest)
	} else {
		b.WriteString("\n\nReview target: the whole candidate by default. To judge only one shared archived report instead, name that report's archive name in `object`; the program resolves and records its content digest, and a partial object conclusion never approves or publishes the full candidate.")
	}
	if s.scope != "" {
		fmt.Fprintf(&b, "\n\nScope assigned by the Lead: %s", s.scope)
	}
	switch s.kind {
	case protocol.KindSpecialist:
		b.WriteString("\n\nThis is a formal specialist review: your verdict gates delivery, and every open blocker or gap you record must be resolved or independently overturned before delivery can proceed. Express your verdict using the formal review tools.")
	case protocol.KindConsult:
		b.WriteString("\n\nThis is an advisory consultation: your verdict informs the Lead and does not gate delivery; still use the formal review tools so it is recorded and queryable.")
	}
	return b.String()
}
