package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// repairTimeout bounds offline repair operations.
const repairTimeout = 30 * time.Second

// issueKeyRe matches a canonical owner/repo#number key. The repository name
// may lead with punctuation (GitHub meta repositories such as .github), and
// the issue number must be a positive integer.
var issueKeyRe = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]{0,37})/([A-Za-z0-9._-]{1,100})#([1-9][0-9]*)$`)

// PrintStatus writes a read-only operational snapshot. It opens the store
// read-only (no secrets resolved, no flock taken) so it works while the
// service runs. Unknown promotions and parked outbox items are listed with
// IDs and metadata only — payloads are never read or printed.
func PrintStatus(cfg config.Config, w io.Writer) error {
	db, err := store.OpenReadOnly(cfg.Database)
	if err != nil {
		return fmt.Errorf("open store read-only: %w", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), repairTimeout)
	defer cancel()

	unknown, err := db.ListIntakes(ctx, store.IntakePromotionUnknown)
	if err != nil {
		return fmt.Errorf("list unknown promotions: %w", err)
	}
	fmt.Fprintf(w, "unknown_promotions: %d\n", len(unknown))
	for _, in := range unknown {
		fmt.Fprintf(w, "- intake %s bot=%s chat=%s repo=%s requester=%s root=%s thread=%s issue=%s created=%s updated=%s\n",
			in.ID, in.Bot, in.ChatID, in.Repo, in.RequesterOpenID, in.RootMessageID,
			in.ThreadID, in.IssueKey,
			in.CreatedAt.Format(time.RFC3339), in.UpdatedAt.Format(time.RFC3339))
	}

	parked, err := db.ListParkedOutbox(ctx)
	if err != nil {
		return fmt.Errorf("list parked outbox: %w", err)
	}
	fmt.Fprintf(w, "parked_outbox: %d\n", len(parked))
	for _, item := range parked {
		first := ""
		if !item.FirstAttemptAt.IsZero() {
			first = item.FirstAttemptAt.Format(time.RFC3339)
		}
		fmt.Fprintf(w, "- outbox key=%s bot=%s chat=%s issue=%s first_attempt=%s\n",
			item.Key, item.Bot, item.ChatID, item.IssueKey, first)
	}
	return nil
}

// ResolvePromotion resolves an intake in the promotion_unknown state after a
// human has checked the actual outcome on GitHub. Exactly one of --issue
// (issue != "") or --reopen (reopen == true) must be given.
//
// The store is opened in write mode, which takes the single-instance flock:
// a still-running service is refused, guaranteeing repair happens only when
// the service is stopped.
func ResolvePromotion(cfg config.Config, id, issue string, reopen bool) error {
	if id == "" {
		return errors.New("--resolve-promotion requires an intake id")
	}
	// Exactly one of --issue / --reopen, validated BEFORE the store is
	// opened so flag mistakes fail fast and never touch the service lock.
	if (issue != "") == reopen {
		return errors.New("resolve-promotion requires exactly one of --issue or --reopen")
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		if errors.Is(err, store.ErrLocked) {
			return errors.New("feishu-bridge is still running; stop the service before repairing promotions")
		}
		return fmt.Errorf("open store: %w", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), repairTimeout)
	defer cancel()

	in, err := db.IntakeByID(ctx, id)
	if err != nil {
		return fmt.Errorf("load intake %s: %w", id, err)
	}
	if in.State != store.IntakePromotionUnknown {
		return fmt.Errorf("intake %s is %s; only promotion_unknown can be resolved", id, in.State)
	}

	// Durable promotion-journal classification — the same source the
	// startup EnqueuePromotionUnknown notice consults. The journal decides
	// which repairs are valid; attachment rows are only read where they are
	// actually the authority (legacy empty phase, or detailing the reopen
	// guidance for a pre-create interruption).
	var uncertain int
	var legacyManual []string
	var preCreateReadErr error
	switch {
	case in.PromotionPhase == store.PromotionPreCreate:
		// The pre-create marker proves gh issue create was never dispatched
		// for this attempt: no issue can exist, so only --reopen is valid.
		// Rows are read best-effort to detail the reopen guidance; a read
		// failure never invalidates the repair itself.
		rows, rerr := db.Attachments(ctx, id)
		if rerr != nil {
			preCreateReadErr = rerr
		} else {
			uncertain = uncertainUploadCount(rows)
		}
	case in.PromotionPhase == store.PromotionIssueCreate:
		// Known dispatched path: the marker's CAS guarantees every upload
		// settled before dispatch, so attachment rows are never queried and
		// explicit issue reconciliation stays valid.
	default:
		// Legacy empty phase: attachment-state inference only. A durable
		// uncertain upload proves gh issue create was never dispatched.
		rows, rerr := db.Attachments(ctx, id)
		if rerr != nil {
			// The diagnostic is preserved and no repair is performed rather
			// than risking an invalid prompt.
			return fmt.Errorf("load attachments for %s: %w", id, rerr)
		}
		uncertain = uncertainUploadCount(rows)
		legacyManual = manualRequiredNames(rows)
	}

	if reopen {
		// Explicit operator resolution through the existing store
		// transition, which durably downgrades upload_unknown rows to
		// manual_required; uploaded rows keep their committed URLs and
		// uncertain uploads are never rearmed.
		if err := db.TransitionIntake(ctx, id, store.IntakePromotionUnknown, store.IntakeCollecting); err != nil {
			return fmt.Errorf("reopen intake %s: %w", id, err)
		}
		if preCreateReadErr != nil {
			fmt.Printf("intake %s reopened for collection (attachment states unreadable: %v — verify them manually after the requester re-confirms)\n", id, preCreateReadErr)
		} else if uncertain > 0 {
			fmt.Printf("intake %s reopened for collection; %d attachment upload(s) marked manual_required — re-attach them manually after the requester re-confirms\n", id, uncertain)
		} else {
			fmt.Printf("intake %s reopened for collection\n", id)
		}
		return nil
	}

	// A durable pre-create marker proves no issue write can have happened:
	// --issue would bind a wrong one. The rejected action leaves the state
	// unchanged; --reopen is the only valid repair here.
	if in.PromotionPhase == store.PromotionPreCreate {
		if uncertain > 0 {
			return fmt.Errorf("intake %s carries the pre-create journal marker with %d attachment upload(s) of unknown outcome: the issue was never dispatched, so --issue would bind a wrong issue — use --resolve-promotion %s --reopen instead (uncertain files will need manual re-attachment)", id, uncertain, id)
		}
		return fmt.Errorf("intake %s carries the pre-create journal marker: the issue create was never dispatched for this attempt, so --issue would bind a wrong issue — use --resolve-promotion %s --reopen instead", id, id)
	}

	// A durable uncertain upload proves gh issue create was never
	// dispatched, so the intake cannot have created any issue: --issue
	// would bind a wrong one. The rejected action leaves the state
	// unchanged; --reopen is the only valid repair here.
	if uncertain > 0 {
		return fmt.Errorf("intake %s has %d attachment upload(s) with unknown outcome; the issue was never dispatched, so --issue would bind a wrong issue — use --resolve-promotion %s --reopen instead (uncertain files will need manual re-attachment)", id, uncertain, id)
	}

	if issue == "" {
		return errors.New("resolve-promotion requires exactly one of --issue or --reopen")
	}
	repo, err := issueRepoOf(issue)
	if err != nil {
		return err
	}
	// Canonical repo comparison (case-insensitive, trimmed) guarantees a
	// copy-pasted issue from another repository is refused, never committed
	// against the wrong repo's authorization.
	if !strings.EqualFold(strings.TrimSpace(repo), strings.ToLower(strings.TrimSpace(in.Repo))) {
		return fmt.Errorf("intake %s belongs to repo %s; refusing to commit issue %s", id, in.Repo, issue)
	}
	if in.RootMessageID == "" {
		return fmt.Errorf("intake %s has no root message id; cannot commit a topic binding", id)
	}

	binding := store.Binding{
		IssueKey:        issue,
		Bot:             in.Bot,
		ChatID:          in.ChatID,
		RootMessageID:   in.RootMessageID,
		ThreadID:        in.ThreadID,
		RequesterOpenID: in.RequesterOpenID,
	}
	// Receipt goes back to the intake topic as a reply on the root message,
	// with the canonical clickable GitHub issue URL. The operator-confirmed
	// wording and the main receipt key are preserved; when this attempt's
	// manual attachments are provable, the receipt lists them in order and
	// a long listing continues in additional bounded receipt replies under
	// stable keys — all committed in this one CompletePromotion
	// transaction. Names come from local rows only: no external upload,
	// issue mutation, readback, or retry happens in a repair.
	//
	// A journal-aware attempt lists its exact ordered manual snapshot
	// committed together with the issue-create marker (empty snapshot stays
	// empty even when other attachments exist, e.g. images that rendered in
	// the body); a legacy empty phase falls back to the intake's provable
	// manual_required rows (the promotion code only flags admitted files).
	manual := in.ManualAttachmentNames
	if in.PromotionPhase == "" {
		manual = legacyManual
	}
	receiptHead := fmt.Sprintf("已人工核对：需求已创建为 Issue %s（此前发送结果不明，未重复建单）。%s",
		issue, issueURL(repo, issue))
	receiptTexts := intake.PromotionReceipts(receiptHead, manual)
	receipt := store.Outbox{
		Key:           "receipt:" + id,
		Bot:           in.Bot,
		ChatID:        in.ChatID,
		RootMessageID: in.RootMessageID,
		ThreadID:      in.ThreadID,
		IssueKey:      issue,
		Payload: mustJSON(store.OutboundPayload{
			Text: receiptTexts[0],
		}),
	}
	// Discovery scan is durable and idempotent; the daemon owns the wake-up.
	// The explicit root/thread locators keep the item eligible and scoped to
	// the intake topic even before any binding row exists.
	scan := store.Outbox{
		Key:           "scan:" + id,
		Bot:           in.Bot,
		ChatID:        in.ChatID,
		RootMessageID: in.RootMessageID,
		ThreadID:      in.ThreadID,
		IssueKey:      issue,
		Payload: mustJSON(store.OutboundPayload{
			ScanRepo: repo,
		}),
	}
	// The manual listing continues in additional bounded receipt replies,
	// each with its own stable key, committed in the same transaction.
	items := []store.Outbox{receipt, scan}
	for i, text := range receiptTexts[1:] {
		items = append(items, store.Outbox{
			Key:           fmt.Sprintf("receipt:%s:%d", id, i+2),
			Bot:           in.Bot,
			ChatID:        in.ChatID,
			RootMessageID: in.RootMessageID,
			ThreadID:      in.ThreadID,
			IssueKey:      issue,
			Payload: mustJSON(store.OutboundPayload{
				Text: text,
			}),
		})
	}
	if err := db.CompletePromotion(ctx, id, binding, items...); err != nil {
		return fmt.Errorf("complete promotion %s: %w", id, err)
	}
	fmt.Printf("intake %s committed to %s; receipt and scan queued\n", id, issue)
	return nil
}

// issueURL renders the canonical clickable GitHub issue URL for an
// owner/repo#number key.
func issueURL(repo, issue string) string {
	_, number, _ := strings.Cut(strings.TrimSpace(issue), "#")
	return "https://github.com/" + repo + "/issues/" + strings.TrimSpace(number)
}

// issueRepoOf validates an owner/repo#number key and returns the repo part.
func issueRepoOf(issue string) (string, error) {
	// Canonical form tolerates incidental whitespace anywhere in the key.
	compact := strings.ReplaceAll(strings.TrimSpace(issue), " ", "")
	m := issueKeyRe.FindStringSubmatch(compact)
	if m == nil {
		return "", fmt.Errorf("issue %q must be owner/repo#number", issue)
	}
	return m[1] + "/" + m[2], nil
}

// uncertainUploadCount counts attachment rows whose upload outcome is
// durably unknown (upload_unknown, reclassified by crash recovery) or still
// in flight (uploading, left behind by a local store error). Either state
// proves the gh issue create call was never dispatched: the runner settles
// every upload before create. Settled rows (uploaded, manual_required) and
// untouched pending rows never prove it.
func uncertainUploadCount(rows []store.Attachment) int {
	n := 0
	for _, a := range rows {
		if a.UploadState == store.AttachmentUploadUnknown || a.UploadState == store.AttachmentUploading {
			n++
		}
	}
	return n
}

// manualRequiredNames returns the ordered sender-visible names of the
// intake's provably manual_required attachment rows: manual_required is
// only ever set for durably admitted files by the promotion settle code,
// so the names are safe to surface in a repair receipt. Each name is the
// preserved Feishu display name, falling back to the stored local file
// name for legacy rows and unnamed resources. Used only for legacy
// attempts whose journal phase is empty.
func manualRequiredNames(rows []store.Attachment) []string {
	var names []string
	for _, a := range rows {
		if a.UploadState == store.AttachmentManualRequired {
			names = append(names, a.ManualListName())
		}
	}
	return names
}

func mustJSON(v store.OutboundPayload) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		// OutboundPayload marshals unconditionally; this is unreachable.
		panic(err)
	}
	return data
}
