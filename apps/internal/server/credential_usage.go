package server

// Credential-selection reads, per-request attribution and admin gates for
// #1194 (wave B1: the administrator usage query). The Server never derives
// a selection itself: it reads back the records producers archived — the
// Team launch's selection.json journal original cited by its JournalSummary
// Files entry, and the Intake call's own CredentialSelection field — and
// serves them only on the admin surface, joined to per-request usage facts
// strictly through proven request keys (usage.Fact.Key()). Everything
// unprovable stays labelled unknown, never guessed, never filled with a
// zero or a success.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialSelRef is one distinct archived credential-selection record
// with the citation the admin surface serves it under: the record's own
// ID when the producer set one, else the archived original's digest.
type credentialSelRef struct {
	sel  p.CredentialSelection
	cite string
}

// selectionCitation returns the citation for an archived selection record:
// its producer ID when present, else the digest of the exact archived
// original bytes. An intake selection without an ID cites nothing beyond
// its own record (empty), which stays honest — it just cannot be cited.
func selectionCitation(sel *p.CredentialSelection, digest string) string {
	if sel != nil && sel.ID != "" {
		return sel.ID
	}
	return digest
}

// readLaunchSelection reads back one launch's credential-selection sidecar
// by digest through the same original store every journal file uses, and
// trusts it only behind the persisted write-time admin visibility marker
// (#1194): the original's own manifest must carry the private boundary the
// producer asserted at ingress. A digest without a marked original — an
// unmarked, legacy-form or reclassified record — is never treated as a
// selection; permission is carried by the durable manifest, never by
// content probing. An unreadable, unparseable or invalid record, or one
// whose launch identity does not match the citing summary, becomes a
// bounded gap and no selection — the record is never served, and the
// launch's requests fall back to labelled unknown attribution.
//
// Beyond the launch identity, the sidecar's authoritative outer fields
// must agree with the trusted enclosing summary it was archived beside
// (#1194): the team source, and — when the record states them — the
// archive's own project, issue, record channel and session key. A record
// that names another scope never proves this launch's choice. A field the
// record left empty (a pre-locator legacy record) is joined through the
// enclosing summary itself: the summary was read from exactly this
// project/issue archive and its launch identity already pins the session,
// so filling the locator from it is proven provenance, never a guess.
func (s *Server) readLaunchSelection(ctx context.Context, l launchRef, gaps *[]p.LogGap) *p.CredentialSelection {
	if l.selectionDigest == "" {
		return nil
	}
	id := launchIdentity(l.sum)
	gap := func(reason string) {
		*gaps = append(*gaps, p.LogGap{Scope: "journal:" + id,
			Reason: reason, From: l.sum.StartedAt, To: l.sum.EndedAt})
	}
	// The persisted boundary first: the cited digest must be a streamed
	// original whose own manifest carries the admin visibility marker. A
	// missing or unreadable manifest fails closed — the state cannot be
	// proven private, so the record is never trusted.
	adir := s.artifactDir(l.project, l.issue)
	m, err := openOriginalManifest(adir, l.selectionDigest)
	if err != nil || m.Visibility != p.OriginalVisibilityAdmin {
		gap("credential selection original is not a marked private original")
		return nil
	}
	stream, err := s.OpenLogOriginal(ctx, p.LogOriginalRef{Project: l.project, Issue: l.issue, Digest: l.selectionDigest})
	if err != nil {
		gap(Safe(err))
		return nil
	}
	body, err := io.ReadAll(stream.Body)
	stream.Body.Close()
	if err != nil {
		gap(Safe(err))
		return nil
	}
	var sel p.CredentialSelection
	if err := json.Unmarshal(body, &sel); err != nil {
		gap("unparseable launch credential selection record")
		return nil
	}
	if err := sel.Validate(); err != nil {
		gap("invalid launch credential selection record")
		return nil
	}
	// The sidecar must cite exactly the launch identity its summary
	// carries (#645): a record quoting another launch never proves this
	// one's credential choice.
	if sel.Launch != (p.JournalUsageLaunch{
		Session:    l.sum.Session,
		Member:     l.sum.Member,
		Delegation: l.sum.Delegation,
		Launch:     l.sum.Launch,
		Attempt:    l.sum.Attempt,
		Instance:   l.sum.Instance,
	}) {
		gap("credential selection record cites another launch identity")
		return nil
	}
	// The authoritative outer fields against the trusted summary (#1194):
	// a stated value that disagrees is another record's claim, never this
	// launch's credential choice.
	if sel.Source != p.CredentialSourceTeam {
		gap("credential selection record is not a team record")
		return nil
	}
	if sel.Project != "" && sel.Project != l.project {
		gap("credential selection record cites another project")
		return nil
	}
	if sel.Issue != "" && sel.Issue != l.issue {
		gap("credential selection record cites another issue")
		return nil
	}
	if sel.RecordChannel != "" && sel.RecordChannel != p.CredentialSourceTeam {
		gap("credential selection record cites another record channel")
		return nil
	}
	if sel.RecordKey != "" && sel.RecordKey != l.sum.Session {
		gap("credential selection record cites another record key")
		return nil
	}
	// Legacy compatibility: a pre-locator record carries no outer fields.
	// The locator is filled from the enclosing trusted summary itself —
	// the same provenance that already validated the launch identity — so
	// an old archive stays joinable without ever trusting a stated scope.
	if sel.Project == "" {
		sel.Project = l.project
	}
	if sel.Issue == "" {
		sel.Issue = l.issue
	}
	if sel.RecordChannel == "" {
		sel.RecordChannel = p.CredentialSourceTeam
	}
	if sel.RecordKey == "" {
		sel.RecordKey = l.sum.Session
	}
	return &sel
}

// credentialNamespace is the record scope a selection's claims live in:
// the archived record locator the producer wrote (intake channel,
// conversation and record key, or the team session key). Claims and
// lookups are joined through this namespace plus the request key, so two
// different sources or records that happen to produce the same
// usage.Fact.Key() never contaminate each other's attribution, while a
// native session genuinely reused across a rotation keeps its
// session-rotated verdict (both records share the namespace).
func credentialNamespace(sel *p.CredentialSelection) string {
	if sel == nil {
		return ""
	}
	return strings.Join([]string{sel.Project, sel.Issue, sel.RecordChannel,
		sel.RecordConversation, sel.RecordKey}, "\x1f")
}

// entryNamespace is the record scope of one usage entry's own archived
// locator — the same fold credentialNamespace speaks, applied to the
// entry's proven outer context. A selection is joined to its entry only
// inside this scope, and a replay borrows proven attribution only across
// an identical one, so two independent scopes that reuse a request key
// never interact.
func entryNamespace(e usageEntry) string {
	if e.sel != nil {
		return credentialNamespace(e.sel)
	}
	return strings.Join([]string{e.Project, e.Issue, e.RecordChannel,
		e.RecordConversation, e.RecordKey}, "\x1f")
}

// mapAttributedDevice copies the archived selection record's device onto
// the request rows whose per-request credential attribution is proven
// (#1194). The device dimension is part of the admin credential
// association, so it maps on the admin surface only, before the query's
// narrowing: a positively attributed request names its selection record's
// own device; everything else — old archives, unlinked or rotated requests,
// a selection that cannot prove a device — keeps the legacy blank device,
// which is unknown, never a guess.
func mapAttributedDevice(in []usageEntry) {
	for i := range in {
		e := &in[i]
		if e.attrState == p.CredentialAttributionKnown && e.sel != nil {
			e.Device = e.sel.Device
		}
	}
}

// attributeUsage computes the per-request known/unknown verdict on every
// entry from the launch/call selection each entry carries. Attribution is
// per request, never inferred from the whole launch: a request is known
// only when its own usage.Fact.Key() is cited by exactly one selection
// record in its own namespace — its own. A key claimed by more than one
// record (a native session reused across a credential rotation) stays
// unknown — unless every claiming record proves the very credential the
// request's own record chose, which is a replay/retransmission of the
// same credential, not a rotation. A launch without any selection record
// is pre-archive; a request its own selection does not cite is unlinked.
// Cross-source and cross-scope claims never become known: an unknown
// verdict keeps its original error, never a filled-in answer.
func attributeUsage(in []usageEntry) []usageEntry {
	claims := map[string]map[string]map[string]bool{} // namespace -> key -> citing citations
	credOf := map[string]map[string]string{}          // namespace -> citation -> the record's proven credential ID
	for i := range in {
		e := &in[i]
		if e.sel == nil || e.cite == "" {
			continue
		}
		ns := credentialNamespace(e.sel)
		if credOf[ns] == nil {
			credOf[ns] = map[string]string{}
		}
		credOf[ns][e.cite] = e.sel.Credential.ID
		byKey := claims[ns]
		if byKey == nil {
			byKey = map[string]map[string]bool{}
			claims[ns] = byKey
		}
		for _, k := range e.sel.RequestKeys {
			if byKey[k] == nil {
				byKey[k] = map[string]bool{}
			}
			byKey[k][e.cite] = true
		}
	}
	for i := range in {
		e := &in[i]
		k := e.Fact.Key()
		switch {
		case e.sel == nil || e.cite == "":
			// No selection evidence for this launch/call: old archives
			// keep the unknown semantics, never a reverse inference from
			// the current configuration.
			e.attrState, e.attrReason = p.CredentialAttributionUnknown, p.CredentialAttributionReasonPreArchive
		case k == "":
			// The request has no provable identity of its own.
			e.attrState, e.attrReason = p.CredentialAttributionUnknown, p.CredentialAttributionReasonUnlinked
		default:
			ns := credentialNamespace(e.sel)
			owners := claims[ns][k]
			switch {
			case len(owners) == 1 && owners[e.cite]:
				e.attrState, e.attrReason = p.CredentialAttributionKnown, ""
			case len(owners) > 0:
				// Another record in this namespace cites the same request.
				// A different credential is a rotation of the shared native
				// session; the same credential everywhere is a replay of one
				// record's choice (retransmission, repeated delivery), which
				// stays proven rather than becoming a false rotation.
				cred, same := "", true
				first := true
				for cite := range owners {
					c := credOf[ns][cite]
					if c == "" {
						same = false
						break
					}
					if first {
						cred, first = c, false
					} else if c != cred {
						same = false
						break
					}
				}
				if same && cred != "" && owners[e.cite] && cred == e.sel.Credential.ID {
					e.attrState, e.attrReason = p.CredentialAttributionKnown, ""
				} else {
					e.attrState, e.attrReason = p.CredentialAttributionUnknown, p.CredentialAttributionReasonSessionRotated
				}
			default:
				e.attrState, e.attrReason = p.CredentialAttributionUnknown, p.CredentialAttributionReasonUnlinked
			}
		}
	}
	return in
}

// materializeCredentialSidecars copies the computed per-request verdicts
// into the exported UsageDetail sidecar fields. It runs only for admin
// callers; every non-admin surface keeps the sidecar fields empty.
func materializeCredentialSidecars(in []usageEntry) {
	for i := range in {
		e := &in[i]
		if e.attrState == "" {
			continue
		}
		e.CredentialAttribution = e.attrState
		e.CredentialAttributionReason = e.attrReason
		if e.attrState == p.CredentialAttributionKnown {
			e.CredentialSelection = e.cite
		}
	}
}

// countUnattributed counts the requests whose credential attribution could
// not be proven — old archives, unlinked requests, session rotation. The
// count is labelled, never guessed into a selection.
func countUnattributed(in []usageEntry) int {
	n := 0
	for i := range in {
		if in[i].attrState == p.CredentialAttributionUnknown {
			n++
		}
	}
	return n
}

// materializeCredentialPlans stamps the confirmed #1196 plan citation onto
// positively attributed admin rows (#1197, additive): the request's OWN
// attributed selection's credential decides — a rotated request whose
// attribution is unknown never inherits another attempt's plan, and a
// credential outside every confirmed plan stays uncited.
func materializeCredentialPlans(in []usageEntry, plans map[string]runtimePlanRef) {
	for i := range in {
		e := &in[i]
		if e.attrState != p.CredentialAttributionKnown || e.sel == nil {
			continue
		}
		if e.sel.Credential.State != p.CredentialStateIdentified {
			continue
		}
		if pl, ok := plans[e.sel.Credential.ID]; ok {
			e.PlanID, e.PlanName = pl.id, pl.name
		}
	}
}

// credentialSelectionMatches reports whether one selection record's own
// outer locator and labels match the query's narrowing filters. Every
// field is the archived record's own value; a dimension the record cannot
// prove (for example a role, which the selection vocabulary does not
// carry) filters nothing rather than guessing a match.
func credentialSelectionMatches(sel p.CredentialSelection, q p.UsageQuery) bool {
	switch {
	case q.Project != "" && sel.Project != q.Project:
		return false
	case q.Issue != "" && sel.Issue != q.Issue:
		return false
	case q.Device != "" && sel.Device != q.Device:
		return false
	case q.Channel != "" && sel.RecordChannel != q.Channel:
		return false
	case q.Conversation != "" && sel.RecordConversation != q.Conversation:
		return false
	case q.Session != "" && sel.RecordKey != q.Session:
		return false
	case q.Agent != "" && sel.Launch.Member != q.Agent:
		return false
	case q.CLI != "" && sel.CLI != q.CLI:
		return false
	case q.Provider != "" && sel.Provider != q.Provider:
		return false
	case q.Model != "" && sel.Model != q.Model:
		return false
	}
	return true
}

// selectionsForReport assembles the admin sidecar's selection list: every
// distinct archived selection that matches the query's narrowing filters
// and either contributed a matching request or provably made none — a
// selection with no usage stays independently queryable and is never
// filled with a synthetic zero. Records deduplicate by citation, so a
// retransmission of the same launch adds nothing.
func selectionsForReport(sels []credentialSelRef, contributed, allContributed map[string]bool, q p.UsageQuery) []p.CredentialSelection {
	out := []p.CredentialSelection{}
	seen := map[string]bool{}
	for i := range sels {
		r := sels[i]
		if r.cite == "" || seen[r.cite] {
			continue
		}
		seen[r.cite] = true
		if !credentialSelectionMatches(r.sel, q) {
			continue
		}
		if q.Credential != "" && r.sel.Credential.ID != q.Credential {
			continue
		}
		// A selection whose collected request evidence provably matched
		// nothing under this query is outside the intended filters; a
		// selection whose request rows were never collected (an unreadable
		// usage original, an ambiguous identity) is only absent, which is
		// not proof of absence — it stays queryable, with no guessed count.
		// A device-narrowed query keeps this exception for the rows the
		// archive cannot prove a device for: a blank row device is unknown,
		// not a mismatch, and the record's own stated device keeps it
		// queryable under the device it names.
		if !contributed[r.cite] && allContributed[r.cite] &&
			r.sel.Requests != nil && *r.sel.Requests > 0 &&
			!(q.Device != "" && r.sel.Device == q.Device) {
			continue
		}
		out = append(out, r.sel)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OccurredAt != out[j].OccurredAt {
			return out[i].OccurredAt < out[j].OccurredAt
		}
		return selectionSortKey(out[i]) < selectionSortKey(out[j])
	})
	return out
}

// selectionSortKey orders selections deterministically when they share an
// occurrence time: by their launch identity and citation, never by content
// that could vary between producers.
func selectionSortKey(s p.CredentialSelection) string {
	return fmt.Sprintf("%s\x1f%s\x1f%s\x1f%d\x1f%d\x1f%d", s.Source, s.ID,
		s.Launch.Session, s.Launch.Delegation, s.Launch.Launch, s.Launch.Attempt)
}
