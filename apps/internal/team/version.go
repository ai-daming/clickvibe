package team

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The Team binds every review and delivery to the issue version it actually
// works from. The platform can change that version at any moment: a direct
// edit, a confirmed correction or an evidence note may arrive while the run
// is developing, waiting or already reviewing. observeIssue reads the
// platform's current state and adopts it, so every prompt renders the
// current body and no stale version passes as current. The program never
// classifies the change: checkboxes inside code blocks, config samples or
// design constraints read like prose to any mechanical diff, so acceptance
// equivalence is judged by the Lead and the independent Reviewer, who see
// both versions side by side — never by a pattern in the harness.

// observeIssue reconciles the working issue version with the platform. It
// reports whether the platform now holds a version different from the one
// the run had adopted. Any change is adopted immediately — every prompt
// then renders the current body and the plan recorded for the earlier
// version stops counting as current — but the caller must not bind a review
// to it in the same breath as an unnoticed change: the note shows both
// versions and the Lead judges what still applies. Transient read failures
// retry in place with the shared bounded short backoff first; once that
// window is exhausted the typed signal keeps the existing wait exit. A read
// that returns no issue or a foreign issue is a real fault, never a silent
// success.
func (t *team) observeIssue(ctx context.Context) (bool, error) {
	fresh, err := t.readIssueBounded(ctx)
	if err != nil {
		if errors.Is(err, protocol.ErrIssueUnavailable) {
			return false, nil
		}
		if protocol.IsTransient(err) {
			// The Server's own transient signal: the shared set-once wait
			// decision, so every caller of this read converts the same way.
			t.markExtReadWait(err)
		}
		return false, err
	}
	t.mu.Lock()
	cur, claimed, spec := t.job.Digest, t.job.Issue, t.spec
	t.mu.Unlock()
	if fresh.ID == "" {
		return false, errors.New("current issue read returned no issue")
	}
	if claimed.ID != "" && fresh.ID != claimed.ID {
		return false, fmt.Errorf("current issue read returned issue %s instead of %s", fresh.ID, claimed.ID)
	}
	digest := protocol.Digest(fresh)
	if digest == cur {
		return false, nil
	}
	t.mu.Lock()
	t.job.Issue, t.job.Digest = fresh, digest
	// A plan recorded for the earlier version no longer counts as current:
	// only an exact binding to the adopted version may satisfy require_spec.
	t.priorSpec, t.spec = spec, ""
	// The adopted version voids the standing approval at this moment, so
	// restoring the earlier text later cannot revive it.
	t.invalidateApproval()
	t.mu.Unlock()
	t.note("lead", issueChangedNote(claimed, fresh))
	return true, nil
}

// issueChangedNote carries the claimed version to the Lead so both sides of
// the change are comparable: the platform's current body renders in the
// prompt, the version this run claimed is quoted here. The program states
// the mechanical fact, not a judgment about what the change means.
func issueChangedNote(claimed, fresh protocol.Issue) string {
	var b strings.Builder
	b.WriteString("The Issue was edited on the platform while this run worked from an older version. The current body is rendered in # Issue; the version this run claimed is quoted below. Compare goal, acceptance and design yourself: keep the work and evidence that still apply, delegate what must change, and request review again when ready — the next review binds to the current version. A plan recorded for the earlier version no longer counts as current; record a fresh one before review when the project requires a plan.\n\nClaimed title: ")
	b.WriteString(claimed.Title)
	b.WriteString("\nClaimed body:\n")
	b.WriteString(claimed.Body)
	return b.String()
}

// reviewGate reconciles the issue version before a candidate is submitted
// to independent review. Any platform change the Lead's turn had not yet
// seen refuses this attempt once: the Lead reads the note carrying both
// versions, decides what still applies, and the explicit re-request binds
// the review to the adopted version. A failed read refuses the attempt too,
// with a bounded, redacted cause.
func (t *team) reviewGate(ctx context.Context) error {
	changed, err := t.observeIssue(ctx)
	if err != nil {
		return fmt.Errorf("read current issue: %s", protocol.Diagnostic(err.Error()))
	}
	if changed {
		return errors.New("the Issue changed on the platform; judge the change note, then request review again")
	}
	return nil
}
