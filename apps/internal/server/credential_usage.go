package server

// Credential-selection reads, per-request attribution and admin gates for
// #1194. The Server never derives a selection itself: it reads back the
// records producers archived — the Team launch's selection.json journal
// original cited by its JournalSummary Files entry, and the Intake call's
// own CredentialSelection field — and serves them only on the admin
// surfaces, joined to per-request usage facts strictly through proven
// request keys (usage.Fact.Key()). Everything unprovable stays labelled
// unknown, never guessed, never filled with a zero or a success.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialSelRef is one distinct archived credential-selection record
// with the citation the admin surface serves it under: the record's own
// ID when the producer set one, else the archived original's digest.
type credentialSelRef struct {
	sel  p.CredentialSelection
	cite string
}

// adminRequest reports whether the request passed the Server's own
// management authentication (the console gate's verified admin stamp).
func adminRequest(ctx context.Context) bool {
	_, ok := p.AdminUser(ctx)
	return ok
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
// by digest through the same original store every journal file uses. An
// unreadable, unparseable or invalid record, or one whose launch identity
// does not match the citing summary, becomes a bounded gap and no
// selection — the record is never served, and the launch's requests fall
// back to labelled unknown attribution.
func (s *Server) readLaunchSelection(ctx context.Context, l launchRef, gaps *[]p.LogGap) *p.CredentialSelection {
	if l.selectionDigest == "" {
		return nil
	}
	id := launchIdentity(l.sum)
	gap := func(reason string) {
		*gaps = append(*gaps, p.LogGap{Scope: "journal:" + id,
			Reason: reason, From: l.sum.StartedAt, To: l.sum.EndedAt})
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
	return sel.RecordChannel + "\x1f" + sel.RecordConversation + "\x1f" + sel.RecordKey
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
	credOf := map[string]string{}                    // citation -> the record's proven credential ID
	for i := range in {
		e := &in[i]
		if e.sel == nil || e.cite == "" {
			continue
		}
		credOf[e.cite] = e.sel.Credential.ID
		ns := credentialNamespace(e.sel)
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
			owners := claims[credentialNamespace(e.sel)][k]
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
					c := credOf[cite]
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
func selectionsForReport(sels []credentialSelRef, contributed map[string]bool, q p.UsageQuery) []p.CredentialSelection {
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
		// A selection whose launch made provable requests must have
		// contributed at least one matching request to this report; a
		// selection with no recorded usage (nil total or a proven zero)
		// stands on its own.
		if !contributed[r.cite] && r.sel.Requests != nil && *r.sel.Requests > 0 {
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

// selectionOriginalDigest reports whether the exact digest is the archived
// original bytes of a launch credential-selection record in this project
// issue: a JournalSummary Files entry naming the selection sidecar's
// relative name with this digest. The check runs against the issue's own
// journal summaries, so whichever storage form carries the bytes (online
// file, streamed original or compressed copy — they all share the one
// digest) is classified by the original's permission, not its shape. An
// unreadable index answers conservatively: the digest is treated as
// protected, so an ordinary caller can never talk an unknown form past
// the gate.
func (s *Server) selectionOriginalDigest(ctx context.Context, project, issue, digest string) bool {
	if project == "" || issue == "" || digest == "" {
		return false
	}
	db, err := s.openIndexForRead()
	if err != nil {
		return true
	}
	defer db.Close()
	// Bounded scan: the journal summaries of exactly this project issue,
	// expanded through the same authoritative-body reader the log page
	// uses. A summary event's body carries its own Files list, so the
	// match is on the producer's own citation, never on a path or naming
	// convention.
	rows, err := db.QueryContext(ctx,
		`SELECT `+logRowColumns+` FROM events WHERE project=? AND issue=? AND kind=? ORDER BY time_ns DESC LIMIT 4096`,
		project, issue, p.JournalKind)
	if err != nil {
		return true
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return true
		}
		r, err := scanLogIndexRow(rows)
		if err != nil {
			return true
		}
		e, err := s.expandLogRow(ctx, r)
		if err != nil {
			return true
		}
		if e.Text == "" {
			continue
		}
		var sum p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &sum) != nil {
			continue
		}
		for _, f := range sum.Files {
			if f.Rel == p.CredentialSelectionName && f.Digest == digest {
				return true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return true
	}
	return false
}
