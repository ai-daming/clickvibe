package team

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type memberSessionFacts struct {
	isLead                                   bool
	base, target, checkout, checkoutRelation string
	baseChange, targetChange                 string
	digest, title, body, spec                string
	supersededSpec, pendingProposal          string
	lastReview, findings                     string
	reviewRounds                             int
	newRounds                                []string
	resetStatus                              string
	feedback                                 string
	comments                                 map[string]string
	ci                                       *protocol.CIDiagnosis
	roster                                   []string
	returned                                 []string
	recovered                                []string
	integrated                               []string
	adoption                                 string
}

func (t *team) memberSessionFacts(ctx context.Context, m *member, g *memberSession) memberSessionFacts {
	isLead := m.role == "lead"
	t.mu.Lock()
	facts := memberSessionFacts{
		isLead: isLead,
		base:   t.base, target: t.job.Base, checkout: m.start, digest: t.job.Digest,
		title: t.job.Issue.Title, body: t.job.Issue.Body, spec: t.spec,
		supersededSpec: t.priorSpec,
		lastReview:     t.lastReview, reviewRounds: len(t.rounds),
		comments: maps.Clone(t.seen), feedback: t.job.Feedback,
		ci: presentableCIDiagnosis(t.job.Handoff),
	}
	if isLead {
		for id, n := range t.replyQuestions {
			if text, ok := facts.comments[id]; ok {
				facts.comments[id] = linkedAnswer(n, text)
			}
		}
		if t.hasPendingProposal() && t.pendingProposal.ID != "" {
			facts.pendingProposal = fmt.Sprintf("Proposal %s (%s) still blocks delivery.", t.pendingProposal.ID, t.pendingProposal.Title)
		}
		for _, id := range t.order {
			mm := t.members[id]
			if mm == nil || mm.role != "worker" {
				continue
			}
			line := id + ": " + mm.role
			if mm.prof != nil {
				line += " (specialist " + mm.prof.def.ID + ")"
			}
			line += " [" + t.memberStatusLocked(id)
			if mm.item != "" {
				line += fmt.Sprintf(", item %s, round %d", mm.item, mm.deleg)
			}
			line += "]"
			facts.roster = append(facts.roster, line)
		}
		facts.returned = t.returnedWorkerLinesLocked()
		facts.recovered = t.recoveredRosterLocked(true)
		if g.established && len(t.rounds) > g.facts.reviewRounds {
			for _, rec := range t.rounds[g.facts.reviewRounds:] {
				entry := fmt.Sprintf("Round %d (%s, %s): %s", rec.Round, rec.Member, rec.Decision, oneLine(rec.Message))
				if len(rec.Findings) > 0 {
					entry += " [" + protocol.FormatFindings(rec.Findings) + "]"
				}
				facts.newRounds = append(facts.newRounds, entry)
			}
		}
	} else if r := t.res[m.id]; r != nil && r.head != "" && r.err == nil {
		facts.adoption = "Awaiting integration"
		if r.adopted {
			facts.adoption = "Integrated"
		}
		facts.adoption += " (" + r.head + ")"
	}
	t.mu.Unlock()
	if raw, err := privateGit(ctx, m.wt, "", "rev-parse", "--verify", "HEAD^{commit}"); err == nil {
		facts.checkout = strings.TrimSpace(raw)
	} else {
		facts.checkout = "unavailable"
	}
	if facts.base != "" && facts.checkout != "unavailable" {
		switch {
		case facts.checkout == facts.base:
			facts.checkoutRelation = "checkout matches the current base"
		case gitAncestor(ctx, m.wt, facts.base, facts.checkout):
			facts.checkoutRelation = "checkout contains the current base"
		case gitAncestor(ctx, m.wt, facts.checkout, facts.base):
			facts.checkoutRelation = "checkout is behind the current base"
		default:
			facts.checkoutRelation = "checkout is divergent from the current base, or ancestry could not be verified"
		}
	}
	if g.established {
		facts.baseChange = memberBaselineChange(ctx, t.repo, g.facts.base, facts.base)
		facts.targetChange = memberBaselineChange(ctx, t.repo, g.facts.target, facts.target)
	}
	facts.findings = t.workerFindings()
	if m.role == "worker" {
		facts.integrated = t.integratedRevisions(facts.base)
	} else {
		facts.integrated = t.workerEvidence(facts.base)
	}
	if isLead {
		owned := toolNames(memberTools(t, m, false))
		facts.resetStatus = t.resetStatus(facts.base, owned["cv_reset"])
	}
	return facts
}

func memberBaselineChange(ctx context.Context, repo, previous, current string) string {
	switch {
	case previous == current:
		return "unchanged"
	case previous == "" || current == "":
		return "changed (previous or current revision unavailable)"
	case gitAncestor(ctx, repo, previous, current):
		return "advanced"
	case gitAncestor(ctx, repo, current, previous):
		return "rewound"
	default:
		return "diverged or ancestry could not be verified"
	}
}

func gitAncestor(ctx context.Context, cwd, ancestor, head string) bool {
	_, err := privateGit(ctx, cwd, "", "merge-base", "--is-ancestor", ancestor, head)
	return err == nil
}

func (s *toolSession) memberSessionInput(full string, inbox []msg, clean string) string {
	g, facts := s.native, s.nativeFacts
	var b strings.Builder
	bootstrap, note := s.memberHandoffInput(g)
	if !g.established {
		if !bootstrap {
			b.WriteString(full)
			b.WriteByte('\n')
		}
		b.WriteString("# Authoritative facts\n\n")
	} else {
		fmt.Fprintf(&b, "# Authoritative facts\n\nAgent: %s\n", s.me.id)
	}
	b.WriteString("Native session memory is working memory only. Current system facts and the checkout take precedence.\n")
	fmt.Fprintf(&b, "Target branch baseline: %s\nCurrent base: %s\nCheckout HEAD: %s\n", facts.target, facts.base, facts.checkout)
	if facts.checkoutRelation != "" {
		fmt.Fprintf(&b, "Workspace: %s.\n", facts.checkoutRelation)
	}
	prev := g.facts
	if g.established {
		if prev.base != facts.base || prev.target != facts.target {
			fmt.Fprintf(&b, "Baseline changed since the last completed turn. Target baseline %s (previous %s). Current base %s (previous %s).\n",
				facts.targetChange, prev.target, facts.baseChange, prev.base)
		} else {
			b.WriteString("Baseline unchanged since the last completed turn.\n")
		}
		if prev.digest != facts.digest || prev.title != facts.title || prev.body != facts.body {
			fmt.Fprintf(&b, "Updated requirement (%s): %s\n%s\n", facts.digest, facts.title, facts.body)
		}
		if prev.spec != facts.spec {
			fmt.Fprintf(&b, "Updated spec: %s\n", facts.spec)
		}
		if facts.isLead && prev.supersededSpec != facts.supersededSpec && facts.supersededSpec != "" {
			fmt.Fprintf(&b, "Superseded spec (not confirmed for the current issue version): %s\n", facts.supersededSpec)
		}
	}
	if bootstrap {
		fmt.Fprintf(&b, "Current requirement (%s): %s\n%s\nCurrent spec: %s\n", facts.digest, facts.title, facts.body, facts.spec)
		if facts.isLead && facts.supersededSpec != "" {
			fmt.Fprintf(&b, "Superseded spec (not confirmed for the current issue version): %s\n", facts.supersededSpec)
		}
	}
	if facts.isLead && facts.pendingProposal != "" {
		fmt.Fprintf(&b, "Pending body proposal: %s\n", facts.pendingProposal)
	}
	if g.established || bootstrap {
		if facts.lastReview != "" {
			fmt.Fprintf(&b, "Latest review finding: %s\n", facts.lastReview)
		}
		if len(facts.newRounds) > 0 {
			fmt.Fprintf(&b, "New review rounds recorded:\n- %s\n", strings.Join(facts.newRounds, "\n- "))
		}
		if facts.findings != "" {
			fmt.Fprintln(&b, facts.findings)
		} else {
			b.WriteString("Open tracked findings: none.\n")
		}
		if facts.isLead && facts.resetStatus != "" {
			fmt.Fprintf(&b, "%s\n", facts.resetStatus)
		}
	}
	if facts.isLead {
		if len(facts.roster) > 0 {
			fmt.Fprintf(&b, "Live worker roster:\n- %s\n", strings.Join(facts.roster, "\n- "))
		} else {
			b.WriteString("Live worker roster: none.\n")
		}
		if len(facts.returned) > 0 {
			fmt.Fprintf(&b, "Returned work awaiting integration:\n- %s\n", strings.Join(facts.returned, "\n- "))
		}
		if len(facts.recovered) > 0 {
			fmt.Fprintf(&b, "Recovered Worker results:\n- %s\n", strings.Join(facts.recovered, "\n- "))
		}
	}
	if facts.adoption != "" {
		fmt.Fprintf(&b, "Previous Worker delivery: %s.\n", facts.adoption)
	}
	if len(facts.integrated) > 0 {
		fmt.Fprintf(&b, "Integrated work on the current base:\n- %s\n", strings.Join(facts.integrated, "\n- "))
	}
	facts.writeFeedback(&b, prev)
	if ci := facts.ci; ci != nil {
		fmt.Fprintf(&b, "Hosted CI diagnosis for candidate %s:\n", ci.Head)
		for _, job := range ci.Failed {
			fmt.Fprintf(&b, "- %s: %s\n", job.Job, job.Cause)
			if job.Log != "" {
				fmt.Fprintln(&b, job.Log)
			}
		}
		if ci.Note != "" {
			fmt.Fprintln(&b, ci.Note)
		}
	}
	if g.established {
		b.WriteString("\n# This round\n\n")
		if s.reply {
			b.WriteString("This turn is for discussion only. Use cv_talk to answer.\n")
		}
		for _, m := range inbox {
			label := "From " + m.From + groupLabel(m)
			if m.item != "" {
				label = "Assignment from " + m.From
			}
			fmt.Fprintf(&b, "- %s: %s\n", label, m.Text)
		}
	}
	if bootstrap {
		b.WriteByte('\n')
		b.WriteString(clean)
		if note != "" {
			writeHandoffInput(&b, note)
		}
	}
	return sanitizeUTF8(b.String())
}

func (facts memberSessionFacts) writeFeedback(b *strings.Builder, prev memberSessionFacts) {
	if facts.comments == nil {
		if facts.feedback != "" && facts.feedback != prev.feedback {
			// A claim can have a transcript before the Lead has fetched
			// comment IDs. Use the newly appended portion when available.
			fmt.Fprintf(b, "User feedback update:\n%s\n", strings.TrimPrefix(facts.feedback, prev.feedback))
		}
		return
	}
	var ids []string
	for id := range facts.comments {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if text := facts.comments[id]; prev.comments[id] != text {
			fmt.Fprintf(b, "User comment %s (new or edited): %s\n", id, text)
		}
	}
	removed := ids[:0]
	for id := range prev.comments {
		if _, active := facts.comments[id]; !active {
			removed = append(removed, id)
		}
	}
	sort.Strings(removed)
	if len(removed) != 0 {
		fmt.Fprintf(b, "User comments no longer active: %s.\n", strings.Join(removed, ", "))
	}
}
