package protocol

// WorkerSource identifies the original delegation, including across claims
// where a member ID and delegation number may be reused.
type WorkerSource struct {
	Session    string `json:"session"`
	Member     string `json:"member"`
	Delegation int    `json:"delegation"`
}

func (s WorkerSource) Valid() bool {
	return progressHex(s.Session, 32) && ValidID(s.Member) && s.Delegation > 0
}

func (w ProgressWorker) Source() WorkerSource {
	return WorkerSource{Session: w.Session, Member: w.Member, Delegation: w.Delegation}
}

// WorkerProgressSummary supplements a fetched ProgressWorker with facts
// from structured collaboration records and the validated progress commit.
type WorkerProgressSummary struct {
	Source WorkerSource `json:"source"`
	Task   string       `json:"task,omitempty"` // redacted original assign text
	// ApplicableDigest is the issue version for which the matching handback
	// still covers the assignment. Leave it empty when evidence is missing
	// or later work on this source remains uncovered.
	ApplicableDigest string `json:"applicable_digest,omitempty"`
	Withdrawn        bool   `json:"withdrawn,omitempty"`
	// CoveredBy identifies a linked successor in the same snapshot whose
	// confirmed handback or adoption retains the original Head.
	CoveredBy WorkerSource `json:"covered_by,omitzero"`
	// AdoptedBy is the integrated commit that adopted a verified continuation
	// absent from the snapshot. It leaves the original handback unchanged.
	AdoptedBy string `json:"adopted_by,omitempty"`
}

// WorkerProgressFor attaches at most one summary to a Worker from the
// validated snapshot at version. A missing or ambiguous match supplies no
// collaboration facts.
func (j Job) WorkerProgressFor(version string, source WorkerSource) (WorkerProgressSummary, bool) {
	if j.Progress == nil || version == "" || version != j.Progress.Version {
		return WorkerProgressSummary{}, false
	}
	var match WorkerProgressSummary
	found := false
	for _, summary := range j.WorkerProgress {
		if summary.Source != source {
			continue
		}
		if found {
			return WorkerProgressSummary{}, false
		}
		match, found = summary, true
	}
	return match, found
}
