package intake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// settleTimeout bounds the detached local bookkeeping that records upload
// and promotion outcomes when the request context is already canceled; no
// remote I/O may run on a settle context.
const settleTimeout = 5 * time.Second

// settleContext returns a short bounded context detached from ctx's
// cancellation, for settling/unknown recording only (no remote I/O). It
// keeps critical local bookkeeping alive when a request is canceled mid
// promotion.
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
}

// attachmentImageMIME maps the supported image extensions to the explicit
// MIME type declared on upload; classification is case-insensitive.
var attachmentImageMIME = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

// imageUploadClassification maps a stored display name to the upload MIME
// type; only png/jpg/jpeg/gif/webp (case-insensitive) classify as uploads.
func imageUploadClassification(name string) (string, bool) {
	mime, ok := attachmentImageMIME[strings.ToLower(filepath.Ext(name))]
	return mime, ok
}

// uploadRole is the promotion role one admitted attachment row plays.
type uploadRole int

const (
	// roleUpload: a pending supported image to POST after the pending ->
	// uploading CAS.
	roleUpload uploadRole = iota
	// roleFlagManual: a pending row that cannot upload (unsupported type,
	// missing or invalid local file) and is flagged manual_required.
	roleFlagManual
	// roleRender: an already uploaded row with a trusted asset URL reused
	// without a new POST.
	roleRender
	// roleListManual: receipt listing only — rows that must not transition
	// and must never render (previously manual rows, untrusted stored
	// URLs, rows stuck in uploading/upload_unknown).
	roleListManual
)

// uploadEntry is one admitted attachment's planned promotion role.
type uploadEntry struct {
	att         store.Attachment
	role        uploadRole
	url         string // trusted asset URL, roleRender only
	contentType string // roleUpload only
	localPath   string // safe canonical path, roleUpload only
}

// uploadPlan is the preflight result for one confirmed new-issue promotion.
type uploadPlan struct {
	// repoID is resolved lazily by exactly one GET per attempt and only
	// when a supported pending upload is planned; it is zero otherwise.
	repoID  int64
	entries []uploadEntry // ordered by attachment insertion order
}

// resolveAttachmentFile verifies that the recorded local path of a is a
// regular file that resolves (following symlinks) inside the intended
// per-message attachment directory, and returns the safe canonical path
// used for the upload. Escapes — including a symlinked file or directory
// pointing outside the intake workspace — are rejected before any open or
// upload happens.
func resolveAttachmentFile(baseDir string, a store.Attachment) (string, error) {
	msgDir, err := attachmentMessageDir(baseDir, a.IntakeID, a.MessageID)
	if err != nil {
		return "", err
	}
	if !withinDir(msgDir, a.LocalPath) {
		return "", errors.New("attachment path is outside the message attachment directory")
	}
	resolved, err := filepath.EvalSymlinks(a.LocalPath)
	if err != nil {
		return "", fmt.Errorf("resolve attachment file: %s", ghDiagnostic(err.Error()))
	}
	evalBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve attachment workspace: %s", ghDiagnostic(err.Error()))
	}
	evalDir, err := filepath.EvalSymlinks(msgDir)
	if err != nil {
		return "", fmt.Errorf("resolve attachment directory: %s", ghDiagnostic(err.Error()))
	}
	// The message directory must resolve to exactly the intended literal
	// path inside the workspace: a symlinked message directory pointing
	// anywhere else (another intake, outside the workspace) is an escape.
	if wantDir := filepath.Join(evalBase, a.IntakeID, a.MessageID); evalDir != wantDir {
		return "", errors.New("attachment message directory does not resolve to the intended path")
	}
	if !withinDir(evalDir, resolved) {
		return "", errors.New("attachment file escapes the message attachment directory")
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat attachment file: %s", ghDiagnostic(err.Error()))
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("attachment is not a regular file")
	}
	return resolved, nil
}

// admittedMessageIDs returns the message ids durably admitted at or before
// the confirmation message; the confirmation row itself must exist.
func admittedMessageIDs(msgs []store.Message, through string) (map[string]bool, error) {
	admitted := make(map[string]bool)
	found := false
	for _, m := range msgs {
		admitted[m.MessageID] = true
		if m.MessageID == through {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("confirmation message %s is not durably admitted", through)
	}
	return admitted, nil
}

// classifyAttachmentForUpload maps one admitted attachment row to its
// promotion role. Only a pending supported image whose local file resolves
// to a regular file inside the intended message attachment directory may
// upload; everything else either renders a trusted recovered URL, is
// flagged manual_required, or is listed for manual inclusion only.
func (s *Service) classifyAttachmentForUpload(a store.Attachment) uploadEntry {
	switch a.UploadState {
	case store.AttachmentUploaded:
		if err := validateAttachmentURL(a.AssetURL); err != nil {
			slog.Warn("stored attachment url fails the trust boundary; listing manual",
				"intake", a.IntakeID, "attachment", a.ID)
			return uploadEntry{att: a, role: roleListManual}
		}
		return uploadEntry{att: a, role: roleRender, url: a.AssetURL}
	case store.AttachmentPending:
		mime, ok := imageUploadClassification(a.FileName)
		if !ok || validAttachmentName(a.FileName) != nil || validAttachmentContentType(mime) != nil {
			return uploadEntry{att: a, role: roleFlagManual}
		}
		path, err := resolveAttachmentFile(s.opts.AttachmentDir, a)
		if err != nil {
			slog.Warn("attachment file unusable for upload; flagging manual",
				"intake", a.IntakeID, "attachment", a.ID, "error", err)
			return uploadEntry{att: a, role: roleFlagManual}
		}
		return uploadEntry{att: a, role: roleUpload, contentType: mime, localPath: path}
	default:
		// manual_required stays manual; rows stuck in uploading or
		// upload_unknown are never rearmed and only listed.
		return uploadEntry{att: a, role: roleListManual}
	}
}

// planAttachmentUploads preflights the attachment upload work for one
// confirmed NEW-issue promotion BEFORE the promotion claim: only rows
// belonging to durably admitted messages through the confirmation are
// selected (files downloaded ahead of admission or from later messages are
// excluded). In chronological plan traversal, trusted recovered rows that
// really fit are accounted ahead of the first pending upload that could
// fit (a recovered row itself above the limit consumes no room), and a
// pending image that definitively cannot fit that exact remaining space
// (same body accounting as the settle phase, heading and canonical URL
// length included) is reclassified as manual overflow before any lookup —
// so when every pending image is deterministically manual overflow the
// repository-id call is skipped altogether. Once a potentially uploadable
// entry exists the GET is already necessary, and no later preclassification
// may assume it succeeds or fails: earlier upload outcomes change which
// later recovered and pending images fit, so their fit decisions stay with
// the settle phase. The lazy repository-id GET still runs exactly once per
// attempt and only when a potentially uploadable pending image remains, so
// a lookup failure keeps the intake collecting with a bounded redacted
// notice.
func (s *Service) planAttachmentUploads(ctx context.Context, in *store.Intake, through string, baseLen int) (*uploadPlan, error) {
	msgs, err := s.be.Messages(ctx, in.ID)
	if err != nil {
		return nil, fmt.Errorf("read intake messages: %w", err)
	}
	admitted, err := admittedMessageIDs(msgs, through)
	if err != nil {
		return nil, err
	}
	atts, err := s.be.Attachments(ctx, in.ID)
	if err != nil {
		return nil, fmt.Errorf("read intake attachments: %w", err)
	}
	plan := &uploadPlan{}
	pending := 0
	// fit tracks the trusted recovered rows that really render, in
	// chronological order, ahead of the first pending upload that could
	// fit; a recovered row above the limit consumes no room.
	var fit []issueAttachment
	for _, a := range atts {
		if !admitted[a.MessageID] {
			continue
		}
		e := s.classifyAttachmentForUpload(a)
		if pending == 0 {
			// Deterministic prefix: no upload outcome is involved yet, so
			// exactly which recovered rows render is known here.
			if e.role == roleRender {
				if img := (issueAttachment{Name: e.att.FileName, URL: e.url}); attachmentLineFits(baseLen, fit, img) {
					fit = append(fit, img)
				}
			} else if e.role == roleUpload &&
				!attachmentLineFits(baseLen, fit, issueAttachment{Name: e.att.FileName, URL: canonicalAssetURLPlaceholder()}) {
				// Overflow by construction: the image cannot fit the exact
				// space left by the recovered rows that really render before
				// it, so no POST — and no repository-id lookup — can ever be
				// needed for it. The settle phase flags it manual exactly
				// like a mid-list overflow.
				e.role = roleFlagManual
			}
		}
		if e.role == roleUpload {
			// The first potentially uploadable entry makes the GET
			// necessary; from here on no entry is preclassified — earlier
			// upload outcomes change which later images fit, and the settle
			// phase decides those with the actual rendered set.
			pending++
		}
		plan.entries = append(plan.entries, e)
	}
	if pending == 0 {
		return plan, nil
	}
	id, err := s.opts.GitHub.RepositoryID(ctx, s.ghConfigDirFor(*in), in.Repo)
	if err != nil {
		return nil, fmt.Errorf("resolve repository id: %w", err)
	}
	if id <= 0 {
		return nil, fmt.Errorf("repository id lookup returned %d", id)
	}
	plan.repoID = id
	return plan, nil
}

// attachmentPreflightNotice renders the bounded redacted collecting-state
// notice inviting a fresh confirmation after a preflight failure.
func attachmentPreflightNotice(err error) string {
	return "附件上传准备暂时失败：" + ghDiagnostic(err.Error()) + "。请稍后再说一次「可以了」，我再帮你建单。"
}

// sanitizeReceiptName strips control characters from a file name quoted in
// a Feishu receipt. The full downloaded name is preserved; overall message
// bounding is owned by the receipt chunking and notice rendering.
func sanitizeReceiptName(name string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, name)
}

func createdIssueReceiptHead(url string, draft *Draft) string {
	title := boundReceiptLine(ghDiagnostic(draft.Title), 120)
	goal := []rune(ghDiagnostic(draft.Goal))
	sentences := 0
	for i, r := range goal {
		switch r {
		case '。', '！', '？':
			sentences++
		case '.', '!', '?':
			if i+1 == len(goal) || goal[i+1] == ' ' {
				sentences++
			}
		}
		if sentences == 2 {
			goal = goal[:i+1]
			break
		}
	}
	return "需求已建 Issue：" + url + "\n标题：" + title + "\n目标：" + boundReceiptLine(string(goal), 240)
}

func boundReceiptLine(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

// receiptChunkRunes is the target size for grouping manual attachment names.
// An individual name can use the rest of the Feishu message budget.
const receiptChunkRunes = 2500

// PromotionReceipts renders one persisted creation receipt as one or more
// bounded Feishu messages. head is the complete heading of every chunk — the
// creation confirmation including the actual Issue URL. The runner includes
// the draft summary and manual repair supplies its operator-confirmed wording.
// The manual listing names every downloaded file in full (only control
// characters are sanitized): a list that fits one message renders exactly
// the original single success reply, while a longer list continues in
// additional receipt messages.
func PromotionReceipts(head string, manual []string) []string {
	if len(manual) == 0 {
		return []string{head}
	}
	const (
		firstIntro = "\n以下附件未能自动附到 Issue，请手动添加："
		contIntro  = "\n以下附件未能自动附到 Issue，请手动添加（续）："
	)
	// Per-message budget for the joined file names: the chunk prefix (issue
	// URL plus intro) is reserved on top of it. A single long name gets
	// its own chunk and is split only at the hard Feishu message limit.
	budget := receiptChunkRunes - utf8.RuneCountInString(head) - utf8.RuneCountInString(contIntro)
	var chunks []string
	var b strings.Builder
	used := 0
	for i, name := range manual {
		n := []rune(sanitizeReceiptName(name))
		w := len(n)
		if b.Len() == 0 {
			intro := contIntro
			if i == 0 {
				intro = firstIntro
			}
			b.WriteString(head)
			b.WriteString(intro)
			used = 0
		} else if used+1+w > budget { // +1: the 、 separator
			chunks = append(chunks, b.String())
			b.Reset()
			b.WriteString(head)
			b.WriteString(contIntro)
			used = 0
		} else {
			b.WriteString("、")
			used++
		}
		room := feishu.MaxPlainOutgoingRunes - utf8.RuneCountInString(b.String())
		for room > 0 && len(n) > room {
			b.WriteString(string(n[:room]))
			chunks = append(chunks, b.String())
			n = n[room:]
			b.Reset()
			b.WriteString(head)
			b.WriteString(contIntro)
			room = feishu.MaxPlainOutgoingRunes - utf8.RuneCountInString(b.String())
			used = 0
		}
		b.WriteString(string(n))
		used += len(n)
	}
	return append(chunks, b.String())
}

// settleAttachmentUploads performs every planned upload for one confirmed
// new-issue promotion AFTER the claim, and renders the Attachments section
// contents. Per entry, in attachment insertion order:
//
//   - trusted recovered uploads render their stored URL without a new POST;
//   - pending uploads reserve their exact final body size (canonical asset
//     URL length) before dispatch, mark pending -> uploading atomically,
//     POST exactly once, validate the returned URL at the trust boundary,
//     and persist uploading -> uploaded with the asset URL;
//   - a definitive refusal only marks uploading -> manual_required and
//     continues;
//   - any ambiguous POST outcome or post-POST persistence problem stops the
//     create, records promotion_unknown (the intake transition reclassifies
//     uploading -> upload_unknown) and reports false;
//   - images that cannot fit the body are flagged manual_required (pending)
//     or listed for manual inclusion (already uploaded) without changing
//     their upload state beyond that.
//
// Cancellation is re-checked before dispatching each POST; a known outcome
// (validated asset URL or definitive refusal) is settled on a short
// detached local context so a canceled request can neither discard a valid
// asset URL nor turn the refusal into upload_unknown. manual lists the file
// names to surface in the success receipt. No upload is ever replayed: an
// aborted settle leaves the intake in promotion_unknown until an operator
// reopens it.
func (s *Service) settleAttachmentUploads(ctx context.Context, in *store.Intake, plan *uploadPlan, through string, baseLen int) (rendered []issueAttachment, manual []string, ok bool) {
	cfgDir := s.ghConfigDirFor(*in)
	abort := func(cause error) bool {
		s.abortPromotionPreCreate(ctx, *in, through, cause)
		return false
	}
	for _, e := range plan.entries {
		// Receipt/journal listings carry the sender-visible display name with
		// the legacy/unnamed fallback to the stored local file name; upload
		// filenames and issue-body rendering keep the stored local name.
		listName := e.att.ManualListName()
		switch e.role {
		case roleRender:
			img := issueAttachment{Name: e.att.FileName, URL: e.url}
			if attachmentLineFits(baseLen, rendered, img) {
				rendered = append(rendered, img)
			} else {
				// Uploaded stays uploaded; only the receipt lists it.
				manual = append(manual, listName)
			}
		case roleListManual:
			manual = append(manual, listName)
		case roleFlagManual:
			if err := s.be.TransitionAttachmentUpload(ctx, in.ID, e.att.ID,
				store.AttachmentPending, store.AttachmentManualRequired, ""); err != nil {
				return nil, nil, abort(fmt.Errorf("flag attachment %d manual_required: %w", e.att.ID, err))
			}
			manual = append(manual, listName)
		case roleUpload:
			candidate := issueAttachment{Name: e.att.FileName, URL: canonicalAssetURLPlaceholder()}
			if !attachmentLineFits(baseLen, rendered, candidate) {
				// Skip the excess pending image before dispatch: never
				// upload a file whose canonical URL cannot fit.
				if err := s.be.TransitionAttachmentUpload(ctx, in.ID, e.att.ID,
					store.AttachmentPending, store.AttachmentManualRequired, ""); err != nil {
					return nil, nil, abort(fmt.Errorf("flag overflow attachment %d manual_required: %w", e.att.ID, err))
				}
				manual = append(manual, listName)
				continue
			}
			// Never dispatch the write on a canceled context: nothing has
			// run for this entry, so this aborts pre-create instead of
			// guessing unknown.
			if err := ctx.Err(); err != nil {
				return nil, nil, abort(err)
			}
			if err := s.be.TransitionAttachmentUpload(ctx, in.ID, e.att.ID,
				store.AttachmentPending, store.AttachmentUploading, ""); err != nil {
				return nil, nil, abort(fmt.Errorf("mark attachment %d uploading: %w", e.att.ID, err))
			}
			url, uerr := s.opts.GitHub.UploadAttachment(ctx, cfgDir, plan.repoID,
				e.att.FileName, e.contentType, e.localPath)
			if uerr != nil && errors.Is(uerr, ErrAttachmentRejected) {
				// Definitive refusal only: settle manual on the detached
				// local context and continue — cancellation must not turn a
				// definitive refusal into upload_unknown.
				if terr := s.settleUploadOutcome(ctx, e.att, store.AttachmentManualRequired, ""); terr != nil {
					return nil, nil, abort(fmt.Errorf("record upload refusal for attachment %d: %w", e.att.ID, errors.Join(uerr, terr)))
				}
				manual = append(manual, listName)
				continue
			}
			if uerr != nil {
				// Ambiguous outcome (timeout, 5xx, transport): the POST may
				// have happened. Never replay; stop create.
				return nil, nil, abort(fmt.Errorf("attachment upload for %s: %w", sanitizeReceiptName(e.att.FileName), uerr))
			}
			if verr := validateAttachmentURL(url); verr != nil {
				return nil, nil, abort(fmt.Errorf("attachment upload for %s returned an untrusted url: %w",
					sanitizeReceiptName(e.att.FileName), verr))
			}
			// Known success: persist the trusted asset URL on the detached
			// local context so cancellation cannot discard it.
			if serr := s.settleUploadOutcome(ctx, e.att, store.AttachmentUploaded, url); serr != nil {
				return nil, nil, abort(fmt.Errorf("persist uploaded attachment %d: %w", e.att.ID, serr))
			}
			rendered = append(rendered, issueAttachment{Name: e.att.FileName, URL: url})
		}
	}
	return rendered, manual, true
}

func (s *Service) settleUploadOutcome(ctx context.Context, attachment store.Attachment, state, assetURL string) error {
	ctx, cancel := settleContext(ctx)
	defer cancel()
	return s.be.TransitionAttachmentUpload(ctx, attachment.IntakeID, attachment.ID, store.AttachmentUploading, state, assetURL)
}

// recordPromotionUnknown transitions promoting→promotion_unknown and
// enqueues the once-per-transition admin notice for the given (already
// phase-tagged) cause ONLY when the resulting state is verifiably
// promotion_unknown: a failed local transition (or a row a live attempt
// still owns) never emits repair instructions, and there is no fallback to
// the pre-transition snapshot. All bookkeeping runs on a short detached
// settle context so a canceled request never loses it; there is no remote
// I/O here. A failed transition is logged and never treated as a successful
// state change.
func (s *Service) recordPromotionUnknown(ctx context.Context, in store.Intake, cause error) {
	settleCtx, cancel := settleContext(ctx)
	defer cancel()
	if err := s.be.TransitionIntake(settleCtx, in.ID, StatePromoting, StatePromotionUnknwn); err != nil &&
		!errors.Is(err, store.ErrConflict) {
		slog.Warn("intake promotion unknown transition failed; state unchanged",
			"intake", in.ID, "error", err)
	}
	fresh, err := s.be.IntakeByID(settleCtx, in.ID)
	if err != nil {
		slog.Warn("could not refetch intake after the promotion unknown transition",
			"intake", in.ID, "error", err)
		return
	}
	if fresh == nil || fresh.State != StatePromotionUnknwn {
		// Still promoting (or moved by another actor): a live attempt or
		// operator action owns the row; never offer --reopen for it.
		return
	}
	route, _ := s.routeFor(fresh.Bot, fresh.ChatID)
	if err := EnqueuePromotionUnknown(settleCtx, s.be, route, *fresh, cause); err != nil {
		slog.Warn("could not enqueue promotion unknown notice", "intake", in.ID, "error", err)
	}
}

// abortPromotionPreCreate handles a failure that happened after the claim
// but before the gh issue create call was dispatched (upload ambiguity,
// post-POST persistence problem, pre-create local error, or a canceled
// context): no issue write happened, so the intake lands in
// promotion_unknown with the attachment-phase admin notice whose only
// repair is reopening — never a generic create-unknown card.
func (s *Service) abortPromotionPreCreate(ctx context.Context, in store.Intake, through string, cause error) {
	s.recordPromotionUnknown(ctx, in, attachmentPhaseCause(cause))
	settleCtx, cancel := settleContext(ctx)
	defer cancel()
	s.finishIntakeCard(settleCtx, &in, through, "upload-interrupted",
		"本轮建单未完成，管理员会跟进处理。")
}
