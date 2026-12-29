package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type archiveHistoryReader interface {
	ListArchivedArtifacts(context.Context, protocol.ArchivedArtifactQuery) (protocol.ArchivedArtifactPage, error)
	FetchArchivedArtifact(context.Context, string, io.Writer) error
}

func (t *team) listArchivedArtifacts(ctx context.Context, q protocol.ArchivedArtifactQuery) (string, error) {
	reader, ok := t.sink.(archiveHistoryReader)
	if !ok {
		return "", errors.New("archived artifact discovery is unavailable")
	}
	page, err := reader.ListArchivedArtifacts(ctx, q)
	if err != nil {
		return "", fmt.Errorf("list archived artifacts: %s", protocol.ExecutionDiagnosticText(err.Error(), t.dir, t.job.Claim))
	}
	if len(page.Artifacts) == 0 {
		return "No shared archive publications match this query.", nil
	}
	data, err := json.Marshal(page)
	return string(data), err
}

func (t *team) readArchiveReference(ctx context.Context, ref string, offset *int64) (string, error) {
	if !protocol.ArtifactDigest(ref) || (offset != nil && *offset < 0) {
		return "", errors.New("archived artifact needs a valid reference and non-negative offset")
	}
	reader, ok := t.sink.(archiveHistoryReader)
	if !ok {
		return "", errors.New("archived artifact references are unavailable")
	}
	// Stage the verified download before paging. Every call uses the live
	// claim, including later offsets of the same reference.
	f, err := os.CreateTemp(t.dir, "archived-artifact-*")
	if err != nil {
		return "", errors.New("could not stage archived artifact download")
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := reader.FetchArchivedArtifact(ctx, ref, f); err != nil {
		return "", fmt.Errorf("read archived artifact: %s", protocol.ExecutionDiagnosticText(err.Error(), t.dir, t.job.Claim))
	}
	return artifactPage(f, ref, offset)
}

func archivedArtifactHandoff(recovery *protocol.ArchivedArtifactRecovery) string {
	if recovery == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintln(&b, "\n# Archived shared artifacts")
	fmt.Fprintln(&b, "\nUse cv_team with {\"archive\":true} to discover historical publications, optionally filtered by member, artifact path, session or delegation. Read a specific version with {\"ref\":\"<ref>\"}. Treat archived material as historical evidence within its recorded scope.")
	if recovery.Error != "" {
		fmt.Fprintln(&b, recovery.Error)
	}
	for _, f := range recovery.Recent {
		state := "published"
		switch {
		case f.LatestHandback:
			state = "latest handback"
		case f.HandedBack:
			state = "earlier handback"
		case f.Delegation > 0:
			state = "published without a confirmed handback"
		}
		if f.Withdrawn {
			state += ", Worker delegation withdrawn"
		}
		if f.ReviewInvite > 0 && f.ReviewRound == 0 {
			state += fmt.Sprintf(", review invited (round %d)", f.ReviewInvite)
		}
		if f.ReviewRound > 0 {
			state += fmt.Sprintf(", reviewed version (round %d, %s)", f.ReviewRound, f.ReviewDecision)
		}
		fmt.Fprintf(&b, "- %q from %q (session %s, delegation %d, %s, content %s), ref %s\n",
			f.Path, f.Member, f.Session, f.Delegation, state, f.Status, f.Ref)
	}
	return b.String()
}
