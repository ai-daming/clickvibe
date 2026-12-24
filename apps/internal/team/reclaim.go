package team

import (
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// reclaimHandoff describes the facts a Lead can act on after the fast
// recovery path did not return a ready result. It is prompt context only.
func reclaimHandoff(job protocol.Job, progress protocol.ProgressCommitMeta, candidate string) string {
	reason := protocol.DiagnosticTail(job.ResumeUnavailableReason)
	saved := progress.ResumeHead()
	if reason == "" && job.Head == "" && saved == "" && len(job.Rounds) == 0 && job.Handoff == nil && job.PriorPR.ID == "" {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n# Reclaim handoff\n\nThis claim has returned to Team execution.\nCurrent integrated candidate: %s\nTarget baseline: %s\nCurrent issue version: %s\n", candidate, job.Base, job.Digest)
	if job.Head != "" {
		fmt.Fprintf(&b, "Last saved formal candidate: %s\n", job.Head)
	}
	if saved != "" {
		fmt.Fprintf(&b, "Loaded development progress: %s on baseline %s at issue version %s. This snapshot records saved work and carries no approval.\n", saved, progress.Base, progress.Digest)
	}
	switch {
	case reason != "":
		fmt.Fprintf(&b, "Archived delivery could not resume at dispatch. Server reason: %s\n", reason)
	case job.ResumeEvidence != "":
		fmt.Fprintln(&b, "The claim supplied archived ready evidence, but Team could not use it to resume delivery.")
	default:
		fmt.Fprintln(&b, "This claim supplied no verified archived ready evidence.")
	}
	if pr := job.PriorPR; pr.ID != "" {
		fmt.Fprintf(&b, "At dispatch the project reported PR %s at %s on baseline %s (closed: %t, merged: %t).\n", pr.ID, pr.Head, pr.Base, pr.Closed, pr.Merged)
	}
	fmt.Fprintln(&b, "\nUse the historical reviews as evidence about the work they judged. A review record or a dispatch-time PR alone gives no basis to assume publishing is underway, a retry is scheduled, or a Worker is running. If an external result is unclear, use the Server's delivery workflow to verify the platform facts before repeating an external write.")
	fmt.Fprintln(&b, "Preserve the existing commits, compare the candidate with the current requirements, feedback and target baseline, and resolve any remaining gaps. Use cv_review when the candidate is ready for the normal checks and independent review.")
	return b.String()
}
