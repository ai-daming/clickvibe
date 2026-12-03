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

	// Scoped attachment states are read from SQLite only (never remote) and
	// gate which repair is valid.
	attachments, err := db.Attachments(ctx, id)
	if err != nil {
		return fmt.Errorf("load attachments for %s: %w", id, err)
	}
	uncertain := uncertainUploadCount(attachments)

	if reopen {
		// Explicit operator resolution through the existing store
		// transition, which durably downgrades upload_unknown rows to
		// manual_required; uploaded rows keep their committed URLs and
		// uncertain uploads are never rearmed.
		if err := db.TransitionIntake(ctx, id, store.IntakePromotionUnknown, store.IntakeCollecting); err != nil {
			return fmt.Errorf("reopen intake %s: %w", id, err)
		}
		if uncertain > 0 {
			fmt.Printf("intake %s reopened for collection; %d attachment upload(s) marked manual_required — re-attach them manually after the requester re-confirms\n", id, uncertain)
		} else {
			fmt.Printf("intake %s reopened for collection\n", id)
		}
		return nil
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
	// with the canonical clickable GitHub issue URL.
	receipt := store.Outbox{
		Key:           "receipt:" + id,
		Bot:           in.Bot,
		ChatID:        in.ChatID,
		RootMessageID: in.RootMessageID,
		ThreadID:      in.ThreadID,
		IssueKey:      issue,
		Payload: mustJSON(store.OutboundPayload{
			Text: fmt.Sprintf("已人工核对：需求已创建为 Issue %s（此前发送结果不明，未重复建单）。%s",
				issue, issueURL(repo, issue)),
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
	if err := db.CompletePromotion(ctx, id, binding, receipt, scan); err != nil {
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

func mustJSON(v store.OutboundPayload) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		// OutboundPayload marshals unconditionally; this is unreachable.
		panic(err)
	}
	return data
}
