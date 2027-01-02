package server

// Read-side projection of a #642 journal summary detail. The summary
// event itself already stores the bounded JSON body; this additive view
// parses it on detail expansion and resolves each listed file against the
// log index and the issue's published original store, so a query can read
// the associations, explicit gaps and original availability without
// guessing or trusting recovery prose.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// journalProjection returns the additive journal detail for one expanded
// summary event, or nil for every other kind or an unparseable body. The
// summary's own body remains the authoritative event text; nothing here
// infers a CLI launch link from time or identities.
func (s *Server) journalProjection(ctx context.Context, db *sql.DB, e p.Event) (*p.LogJournal, error) {
	if e.Kind != p.JournalKind || e.Text == "" || e.Project == "" || e.Issue == "" {
		return nil, nil
	}
	var sum p.JournalSummary
	if err := json.Unmarshal([]byte(e.Text), &sum); err != nil {
		return nil, nil
	}
	j := &p.LogJournal{
		Version: sum.Version, Kind: sum.Kind, Session: sum.Session,
		Member: sum.Member, Role: sum.Role, Delegation: sum.Delegation,
		Instance: sum.Instance, Launch: sum.Launch, Attempt: sum.Attempt,
		CLI: sum.CLI, Model: sum.Model, ArgvKey: sum.ArgvKey,
		StartedAt: sum.StartedAt, EndedAt: sum.EndedAt,
		Outcome: sum.Outcome, Cause: sum.Cause,
		Gaps: append([]string(nil), sum.Gaps...),
	}
	if len(sum.Files) == 0 {
		return j, nil
	}
	adir := s.artifactDir(e.Project, e.Issue)
	j.Files = make([]p.LogJournalFile, 0, len(sum.Files))
	for _, f := range sum.Files {
		jf := p.LogJournalFile{Rel: f.Rel, Digest: f.Digest, Size: f.Size, Status: "missing"}
		if artifactDigest(f.Digest) {
			present, err := journalOriginalIndexed(ctx, db, e.Project, e.Issue, f.Digest)
			if err != nil {
				return nil, err
			}
			if present {
				jf.Status = publishedOriginalContentStatus(adir, f.Digest)
				// #1194: the credential-selection sidecar's download link is
				// admin-only; an ordinary reader still sees the availability
				// state, but never the URL to its bytes.
				if jf.Status == "online" &&
					(f.Rel != p.CredentialSelectionName || adminRequest(ctx)) {
					jf.DownloadURL = p.LogArtifactURL(e.Project, e.Issue, f.Digest)
				}
			}
		}
		j.Files = append(j.Files, jf)
	}
	return j, nil
}

// journalOriginalIndexed reports whether the issue's log index carries
// the original event for a content digest: a Files entry without it is
// explicitly unavailable, never treated as archived just because a path
// or digest was named.
func journalOriginalIndexed(ctx context.Context, db *sql.DB, project, issue, digest string) (bool, error) {
	var one int
	err := db.QueryRowContext(ctx,
		`SELECT 1 FROM events WHERE project=? AND issue=? AND kind=? AND orig_digest=? AND art_path=? LIMIT 1`,
		project, issue, p.OriginalKind, digest, p.OriginalRel(digest)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// publishedOriginalContentStatus checks one published original's manifest
// and segment presence without reading or hashing the body: "online" only
// when the manifest validates and every segment is a regular file,
// "missing" when the directory/manifest/segment is absent, and "corrupt"
// when the manifest is invalid. A download still performs full digest
// verification.
func publishedOriginalContentStatus(adir, digest string) string {
	m, err := openOriginalManifest(adir, digest)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "missing"
		}
		return "corrupt"
	}
	for _, seg := range m.Segments {
		info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, digest, p.OriginalSegmentFile(seg.Index)))
		if err != nil || !info.Mode().IsRegular() {
			return "missing"
		}
	}
	return "online"
}
