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
}

// ApprovalStats counts changes relative to the candidate's baseline.
// A nil Stats means unavailable. A present Stats includes measured zeros.
type ApprovalStats struct {
	Files     int `json:"files"`
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
}
