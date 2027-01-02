package server

// The ordinary-caller projection of a JournalSummary's own citation list
// (#1194). The parent summary event's body names every journal original it
// cites — including the admin-only credential-selection sidecar — so the
// bytes boundary of wave A alone is not enough: an ordinary caller reading
// the parent's text, search excerpt, list snippet or export would still
// learn the private slot's rel and digest. Every serialized view answers
// through this one projection: Files entries citing the persisted write-time
// admin marker — or naming the known credential-selection spool slot even
// when its bytes never landed — stay out of an ordinary caller's view,
// together with their rel, digest, size and any download URL. An admin
// caller and every internal consumer see the authoritative summary
// unchanged, and the stored event is never rewritten.

import (
	"context"
	"encoding/json"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// publicJournalBody returns the ordinary-caller view of one event body:
// for a journal summary it drops the private citation entries; every other
// kind, an admin caller and a summary without private citations come back
// byte-for-byte unchanged. A body that cannot be re-serialized comes back
// empty — the ordinary view fails closed instead of falling back to the
// unprojected text.
func (s *Server) publicJournalBody(ctx context.Context, project, issue, kind, text string) string {
	if kind != p.JournalKind || text == "" || project == "" || issue == "" {
		return text
	}
	if _, admin := p.AdminUser(ctx); admin {
		return text
	}
	var sum p.JournalSummary
	if err := json.Unmarshal([]byte(text), &sum); err != nil || len(sum.Files) == 0 {
		return text
	}
	adir := s.artifactDir(project, issue)
	kept := sum.Files[:0:0]
	hidden := false
	for _, f := range sum.Files {
		// The known credential-selection slot is private by its spool role
		// even when its original never landed or was reclaimed; every other
		// entry answers through the persisted write-time manifest marker.
		if f.Rel == p.CredentialSelectionName || f.Rel == p.CredentialSelectionSpoolName ||
			(f.Digest != "" && s.originalAdminOnly(adir, f.Digest)) {
			hidden = true
			continue
		}
		kept = append(kept, f)
	}
	if !hidden {
		return text
	}
	sum.Files = kept
	b, err := json.Marshal(sum)
	if err != nil {
		return ""
	}
	return string(b)
}

// publicEventReferences clears an admin-only original event's content
// reference for an ordinary caller: the digest, managed path and derived
// status stay out of every serialized list and export view. The row itself
// stays, so pagination, ordering and coverage keep their shape — only the
// private citation disappears, exactly as the byte read denies it. An admin
// caller and the stored event keep the full reference.
func (s *Server) publicEventReferences(ctx context.Context, e p.Event) p.Event {
	if e.Kind != p.OriginalKind || !p.ArtifactDigest(e.To) || e.Project == "" || e.Issue == "" {
		return e
	}
	if _, admin := p.AdminUser(ctx); admin {
		return e
	}
	if !s.originalAdminOnly(s.artifactDir(e.Project, e.Issue), e.To) {
		return e
	}
	e.To = ""
	e.Text = ""
	e.ArtifactStatus = ""
	return e
}

// publicJournalRowSummary returns the list summary an ordinary caller sees
// for one indexed row. A journal-kind row's stored snippet is recomputed
// from the redacted body when it reaches a private citation, and a private
// original row's stored path snippet is dropped; an admin caller and every
// ordinary row keep the stored snippet untouched. An unreadable body fails
// closed to an empty summary rather than the stored prefix.
func (s *Server) publicJournalRowSummary(ctx context.Context, r logIndexRow, summary string) string {
	if _, admin := p.AdminUser(ctx); admin {
		return summary
	}
	// A private original's row snippet is its managed digest path.
	if r.Kind == p.OriginalKind {
		if r.OrigDigest != "" && s.originalAdminOnly(s.artifactDir(r.Project, r.Issue), r.OrigDigest) {
			return ""
		}
		return summary
	}
	if r.Kind != p.JournalKind || summary == "" || r.Project == "" || r.Issue == "" {
		return summary
	}
	if !strings.Contains(summary, p.CredentialSelectionName) &&
		!strings.Contains(summary, p.CredentialSelectionSpoolName) {
		return summary
	}
	e, err := s.expandLogRow(ctx, r)
	if err != nil {
		return ""
	}
	body := s.publicJournalBody(ctx, r.Project, r.Issue, e.Kind, e.Text)
	sn, _ := logSnippet(body)
	return sn
}
