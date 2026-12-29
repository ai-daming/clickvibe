package server

// Issue #958 evidence read and version anchoring for the per-start
// delivery summary. The connector owns the StartGroup facts and the DTO;
// this file is the Server-side projection that turns each item's actual
// issue into the checkable evidence anchors the shared renderer cites:
// the issue/PR references, the delivered Head/Base recorded by this
// round's own delivery record, the confirmable delivery description, the
// recorded test basis, the actual model observations (#952's projection
// rules, attributed only to a delivered run) and the explicit unknowns.
// Everything here reads records this Server already persists (decisions,
// the hosted issue read, the issue's own journal); nothing is inferred,
// nothing is fetched beyond the existing per-issue reads, and deployment
// is deliberately absent — the Server has no deployment records, so a
// merged PR never passes as deployed.

import (
	"context"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// intakeEvidenceClip bounds the echoed test-evidence line per item; the
// redaction itself is p.Diagnostic, this only keeps the summary short.
const intakeEvidenceClip = 500

// deliveredModel identities cap: an item summary names at most this many
// distinct observed models before collapsing the rest into 等.
const intakeEvidenceMaxModels958 = 4

// deliveredModelsUnknown caps one item's echoed uncertainty lines.
const intakeEvidenceMaxUnknowns958 = 6

// DeliveryItemEvidence projects the checkable evidence of one start
// group's items (#958) for the shared renderer. The order follows the
// caller's issue IDs; an unknown project or issue yields an entry with
// only the issue ID and no invented facts. Version binding: every
// description, test and model line belongs to the delivered round's own
// PR head/base read from that same record — never the issue's current
// PR, which a later rework may have moved — and a per-issue read failure
// leaves that entry bare without touching the sibling entries.
func (s *Server) DeliveryItemEvidence(ctx context.Context, name string, issueIDs []string) []p.DeliveryItemEvidence {
	out := make([]p.DeliveryItemEvidence, 0, len(issueIDs))
	for _, id := range issueIDs {
		out = append(out, s.oneDeliveryItemEvidence(ctx, name, id))
	}
	return out
}

func (s *Server) oneDeliveryItemEvidence(ctx context.Context, name, id string) p.DeliveryItemEvidence {
	ev := p.DeliveryItemEvidence{Project: name, IssueID: id}
	if name == "" || id == "" {
		return ev
	}
	if s.hosts[name] == nil {
		return ev
	}
	// The hosted read gives the issue's own record URL; failures keep
	// the anchor empty instead of guessing.
	if it, err := s.hosts[name].Get(ctx, id); err == nil {
		ev.IssueURL = it.URL
	}
	d, err := readDecision(ctx, s.projects[name], id)
	if err != nil {
		ev.Unknowns = append(ev.Unknowns, "交付记录读取失败，本次交付的版本、描述与测试依据未知。")
		return clipEvidenceUnknowns(ev)
	}
	if d.Delivery == nil {
		ev.Unknowns = append(ev.Unknowns, "没有本地交付记录，无法证明合并、测试或实际模型。")
		return clipEvidenceUnknowns(ev)
	}
	x := d.Delivery
	// Version anchor: the delivered round's own PR head/base — not the
	// issue's current PR, which may have moved on (a later rework opens
	// a new candidate; the summary must keep pointing at what was
	// actually delivered).
	ev.PRURL = x.PR.URL
	ev.PRHead = x.PR.Head
	ev.PRBase = x.PR.Base
	ev.Merged = x.PR.Merged
	// Description: the delivered round's own recorded summary; absent
	// means the renderer keeps the bare done line.
	if desc := p.Diagnostic(x.Summary); desc != "" {
		ev.Description = clipIntakeEvidence(desc)
	}
	// Test basis: the delivery record's verified evidence; the review
	// record may carry the round's stated verification basis instead —
	// but only a review that judged this exact delivered candidate (or
	// a queue derivation of it). A later or earlier round's review
	// evidence never stands in for this round's tests.
	if t := p.Diagnostic(x.Evidence); t != "" {
		ev.Tests = clipIntakeEvidence(t)
	} else if t, ok := deliveredReviewEvidence958(x); ok {
		ev.Tests = clipIntakeEvidence(t)
	}
	if ev.Tests == "" {
		ev.Unknowns = append(ev.Unknowns, "交付记录没有可核对的测试依据，本轮测试依据未知。")
	}
	// Actual models: reuse the #952 observation projection. Attribution
	// requires more than a delivery record: the journal must verifiably
	// bind a run to this delivered candidate (a done/adopt event naming
	// the delivered head in its own session). One issue can hold several
	// runs' records — an earlier round and this delivery — so unbound
	// observations stay the issue's history and never join this round's
	// evidence.
	es, logsErr := s.Logs(ctx, name, id)
	sessions := deliveredSessions958(es, x.PR.Head)
	models, modelGap := s.deliveredModelFacts958(ctx, name, id, es, sessions, logsErr)
	if models != "" {
		ev.Models = models
	} else {
		ev.Unknowns = append(ev.Unknowns, modelGap)
	}
	return clipEvidenceUnknowns(ev)
}

// deliveredSessions958 returns the distinct non-secret session markers of
// the runs the journal verifiably binds to the delivered candidate: a done
// or adopt event whose candidate or commits name the delivered head. Only
// these runs' reported model facts can belong to this delivery round. A
// normal run, a queue re-verification and a recovery run attribute alike —
// each binds the same delivered candidate inside its own session marker;
// an unbound run stays the issue's history.
func deliveredSessions958(es []p.Event, head string) []string {
	var seen []string
	for _, e := range es {
		if e.Kind != "done" && e.Kind != "adopt" || !eventBindsHead958(e, head) {
			continue
		}
		dup := false
		for _, s := range seen {
			if s == e.Session {
				dup = true
				break
			}
		}
		if !dup {
			seen = append(seen, e.Session)
		}
	}
	return seen
}

// eventBindsHead958 reports whether one journal event names the delivered
// head — as its candidate or among its commits. Exact match or a shared
// prefix of at least seven characters (an abbreviated SHA) counts; an
// event without its own session marker can never attribute a run.
func eventBindsHead958(e p.Event, head string) bool {
	if e.Session == "" {
		return false
	}
	match := func(a, b string) bool {
		if a == "" || b == "" {
			return false
		}
		if a == b {
			return true
		}
		n := len(a)
		if len(b) < n {
			n = len(b)
		}
		return n >= 7 && a[:n] == b[:n]
	}
	if match(e.Candidate, head) {
		return true
	}
	for _, c := range e.Commits {
		if match(c, head) {
			return true
		}
	}
	return false
}

// deliveredReviewEvidence958 accepts the delivery record's review evidence
// as this round's test basis only when the review judged this exact
// candidate — same head and base — or a queue derivation of it (the
// reviewed origin synthesized into the delivered head). Anything else is
// another round's judgment and stays uncited.
func deliveredReviewEvidence958(x *delivery) (string, bool) {
	r := x.Review
	if r.Evidence == "" {
		return "", false
	}
	if r.Head == x.PR.Head && r.Base == x.PR.Base {
		return p.Diagnostic(r.Evidence), true
	}
	if q := x.Queue; q != nil && q.Origin == r.Head && q.Synth == x.PR.Head {
		return p.Diagnostic(r.Evidence), true
	}
	return "", false
}

// deliveredModelFacts958 projects the delivered round's actual executed
// models per the #952 rules (reported usage facts; a configured launch
// label is never an executed model), restricted to the sessions the
// journal verifiably binds to the delivered candidate. It returns a
// bounded one-line fact, or an explicit unknown reason: a distinct one
// for an unreadable journal, a distinct one for no bound run, a distinct
// one for a bound run without reported models.
func (s *Server) deliveredModelFacts958(ctx context.Context, name, id string, es []p.Event, sessions []string, logsErr error) (fact, gap string) {
	if logsErr != nil {
		return "", "执行记录暂时无法读取，实际模型未知。"
	}
	if len(sessions) == 0 {
		return "", "没有绑定交付候选的执行记录，实际模型未知；工单历史观测不归属本轮交付。"
	}
	bound := func(session string) bool {
		for _, s2 := range sessions {
			if s2 == session {
				return true
			}
		}
		return false
	}
	entries, launches, _ := s.teamUsageFromEvents(ctx, es, name, id)
	var boundEntries []usageEntry
	var boundLaunches []launchRef
	for _, e := range entries {
		if bound(e.RecordKey) {
			boundEntries = append(boundEntries, e)
		}
	}
	for _, l := range launches {
		if bound(l.sum.Session) {
			boundLaunches = append(boundLaunches, l)
		}
	}
	obs, _ := intakeModelObservations(boundEntries, boundLaunches, nil, "")
	var seen []string
	for _, o := range obs {
		identity := o.Model
		if o.Provider != "" {
			identity += "（" + o.Provider + "）"
		}
		dup := false
		for _, s2 := range seen {
			if s2 == identity {
				dup = true
				break
			}
		}
		if !dup {
			seen = append(seen, identity)
		}
	}
	if len(seen) == 0 {
		return "", "没有可证明实际执行模型的上报记录，实际模型未知。"
	}
	truncated := len(obs) > len(seen) && len(seen) >= intakeEvidenceMaxModels958
	if len(seen) > intakeEvidenceMaxModels958 {
		seen = seen[:intakeEvidenceMaxModels958]
		truncated = true
	}
	fact = "该工单执行记录观测到的实际模型：" + strings.Join(seen, "、")
	if truncated {
		fact += " 等"
	}
	return fact, ""
}

// clipEvidenceUnknowns bounds one item's echoed uncertainty lines; the
// redaction itself already happened inside the helpers above.
func clipEvidenceUnknowns(ev p.DeliveryItemEvidence) p.DeliveryItemEvidence {
	if len(ev.Unknowns) > intakeEvidenceMaxUnknowns958 {
		ev.Unknowns = ev.Unknowns[:intakeEvidenceMaxUnknowns958]
	}
	for i, u := range ev.Unknowns {
		ev.Unknowns[i] = clipIntakeEvidence(u)
	}
	return ev
}

func clipIntakeEvidence(t string) string {
	r := []rune(t)
	if len(r) <= intakeEvidenceClip {
		return t
	}
	return string(r[:intakeEvidenceClip]) + "…"
}
