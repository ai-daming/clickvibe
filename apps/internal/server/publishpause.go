package server

// The manual-open path of a paused publish receipt (#1100). The receipt is
// confirmed by reading, never re-driven: a resume of the pause re-reads the
// remote, and a still-absent PR re-enters the same bounded wait chain. The
// system side never publishes from this pause — the issue-keyed Lookup
// cannot prove remote absence, and a push could fast-forward a remote
// branch someone reset to an ancestor — so the recovery can never overwrite
// changed remote state or create a duplicate beside a PR the filtered
// lookup missed. The human's own path is the host's: the pause names the
// host page where the pull request is opened from the existing candidate
// branch by hand, and the next resume confirms it by reading.

import (
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// publishReceiptUnconfirmed is the exact, bounded cause of a confirmed-empty
// publish lookup. Only a chain whose latest read was this confirmed absence
// offers the manual-open entry: a chain paused on a transient read failure
// does not prove absence and must never prompt the human to open a second
// PR beside one that may already exist.
const publishReceiptUnconfirmed = "publish receipt unconfirmed: lookup found no PR"

// publishManualOpenHint renders the pause's actionable recovery entry: the
// host page where the human opens the pull request for the candidate branch
// by hand, with the issue reference the host lookup matches. Only a
// confirmed-empty publish wait on a host that serves such a page
// contributes a hint; the bound read-only resume keeps the pause honest
// without one.
func publishManualOpenHint(pr p.Project, h p.Host, d *decision, w *extWait, issueID string) string {
	x := d.Delivery
	if w == nil || w.Kind != "publish" || w.Reason != publishReceiptUnconfirmed ||
		x == nil || x.Pending != "publish" || x.PR.Branch == "" || h == nil || issueID == "" {
		return ""
	}
	linker, ok := h.(interface{ CreatePRURL(branch string) string })
	if !ok {
		return ""
	}
	u := linker.CreatePRURL(x.PR.Branch)
	if u == "" {
		return ""
	}
	return "若确认远端没有该 PR，请从分支 " + x.PR.Branch +
		" 手动发起 PR（描述含 Refs #" + issueID + "）：" + u +
		"；完成后点击恢复，系统只读核对，不会重复发布"
}
