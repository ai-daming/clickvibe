package protocol

import (
	"io/fs"
	"strings"
	"unicode"
)

// ArtifactPath is the slash-relative name recorded at publication.
func ArtifactPath(path string) bool {
	return path != "." && len(path) <= 1024 && fs.ValidPath(path) &&
		(len(path) < 2 || path[1] != ':') && !strings.Contains(path, "\\") &&
		!strings.ContainsFunc(path, unicode.IsControl)
}

// ArchivedArtifact describes one persisted shared publication. Ref is its
// stored event ID, scoped by the current claim. ReviewRound names a historical
// conclusion about this path and exact content.
type ArchivedArtifact struct {
	Ref            string `json:"ref"`
	Member         string `json:"member"`
	Path           string `json:"path"`
	Session        string `json:"session,omitempty"`
	Delegation     int    `json:"delegation,omitempty"`
	Status         string `json:"status,omitempty"`
	HandedBack     bool   `json:"handed_back,omitempty"`
	LatestHandback bool   `json:"latest_handback,omitempty"`
	Withdrawn      bool   `json:"withdrawn,omitempty"`
	ReviewInvite   int    `json:"review_invite,omitempty"`
	ReviewRound    int    `json:"review_round,omitempty"`
	ReviewDecision string `json:"review_decision,omitempty"`
}

type ArchivedArtifactQuery struct {
	Member     string `json:"member,omitempty"`
	Path       string `json:"path,omitempty"`
	Session    string `json:"session,omitempty"`
	Delegation *int   `json:"delegation,omitempty"`
	Before     string `json:"before,omitempty"` // next_before from the same query
}

type ArchivedArtifactPage struct {
	Artifacts  []ArchivedArtifact `json:"artifacts,omitempty"`
	NextBefore string             `json:"next_before,omitempty"`
}

// ArchivedArtifactRecovery is a small preview. All publications remain
// available through the paginated issue query.
type ArchivedArtifactRecovery struct {
	Recent []ArchivedArtifact `json:"recent,omitempty"`
	Error  string             `json:"error,omitempty"`
}

const ArtifactDigestHeader = "X-ClickVibe-Artifact-Digest"
