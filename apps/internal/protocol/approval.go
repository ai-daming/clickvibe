package protocol

// ApprovalContext contains the Server's display facts for a pending human
// approval. Use Item.PR.URL for the candidate's pull request link.
type ApprovalContext struct {
	Reason           string   `json:"reason,omitempty"`            // human-readable explanation of the current approval gate
	ProtectedPaths   []string `json:"protected_paths,omitempty"`   // matched repository-relative changed paths
	ReapprovalReason string   `json:"reapproval_reason,omitempty"` // human-readable explanation when earlier approval cannot be reused
	Source           string   `json:"source,omitempty"`            // candidate origin, such as rework or queue reverification

	Stats           *ApprovalStats `json:"stats,omitempty"`
	DeliverySummary string         `json:"delivery_summary,omitempty"`
	ReviewSummary   string         `json:"review_summary,omitempty"`
	CIStatus        string         `json:"ci_status,omitempty"` // hosted CI status, empty when unavailable

	// Head and Base bind these facts to the exact candidate: the delivered
	// candidate commit and the target baseline the changes were measured
	// against. Empty when the Server has not resolved them yet.
	Head string `json:"head,omitempty"`
	Base string `json:"base,omitempty"`

	// Files is the per-file change detail for that same Head/Base pair;
	// binary files carry Binary and leave the counts at zero. Empty means
	// unavailable; DetailUnavailable then says why, and Stats stays present.
	Files []ApprovalFileChange `json:"files,omitempty"`
	// DetailUnavailable explains why Files is missing (for example the diff
	// could not be enumerated). Empty when Files is present.
	DetailUnavailable string `json:"detail_unavailable,omitempty"`
}

// ApprovalFileChange describes one file's change between the candidate's
// baseline and head.
type ApprovalFileChange struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	// Binary marks a file whose line counts are not applicable; counts are 0.
	Binary bool `json:"binary,omitempty"`
}

// ApprovalStats counts changes relative to the candidate's baseline.
// A nil Stats means unavailable. A present Stats includes measured zeros.
type ApprovalStats struct {
	Files     int `json:"files"`
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
}
