// Package intake implements the Feishu -> GitHub issue intake pipeline:
// per-thread serial debounce, multi-turn collection with a read-only coding
// agent, duplicate-issue detection and idempotent issue creation as
// specified in docs/design/feishu-bridge.md sections 2.3, 3, 5.2, 6 and 9.
package intake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Intake states mirror the store constants.
const (
	StateCollecting      = store.IntakeCollecting
	StatePromoting       = store.IntakePromoting
	StatePromoted        = store.IntakePromoted
	StatePromotionUnknwn = store.IntakePromotionUnknown
	StateCancelled       = store.IntakeCancelled
)

// Role values for intake_messages rows.
const (
	RoleUser      = store.RoleUser
	RoleAssistant = store.RoleAssistant
)

// Download downloads one Feishu message resource. dest is a DIRECTORY (the
// transport picks the final file name inside it and reports it back in the
// returned feishu.Attachment.Path). It returns
// feishu.ErrAttachmentTooLarge when the resource exceeds the configured
// per-attachment limit.
type Download func(ctx context.Context, bot, messageID string, res feishu.Resource, dest string, maxBytes int64) (feishu.Attachment, error)

// Backend is the narrow persistence surface the service needs. *store.Store
// satisfies it directly via storeAdapter; tests inject fakes.
type Backend interface {
	CreateIntake(ctx context.Context, in store.Intake) (*store.Intake, error)
	IntakeByID(ctx context.Context, id string) (*store.Intake, error)
	IntakeByThread(ctx context.Context, bot, chat, root, thread string) (*store.Intake, error)
	ListIntakes(ctx context.Context, state string) ([]store.Intake, error)
	SetIntakeThread(ctx context.Context, id, root, thread string) error
	SetDuplicate(ctx context.Context, id, key string) error
	ClaimPromotion(ctx context.Context, id, throughMessageID string) error
	// MarkIssueCreateStarted stamps the durable issue-create journal marker
	// together with this attempt's exact ordered manual attachment list,
	// immediately before the issue create dispatch. It is the conservative
	// permission to dispatch: only a promoting intake carrying the pre-create
	// marker qualifies; any other state or phase is ErrConflict and the
	// caller must never dispatch the create.
	MarkIssueCreateStarted(ctx context.Context, id string, manualAttachmentNames []string) error
	TransitionIntake(ctx context.Context, id, from, to string) error
	// TransitionAttachmentUpload performs the scoped compare-and-set on one
	// attachment's upload lifecycle; the owning intake must be promoting.
	TransitionAttachmentUpload(ctx context.Context, intakeID string, attachmentID int64, from, to, assetURL string) error
	CompletePromotion(ctx context.Context, id string, b store.Binding, items ...store.Outbox) error
	AddMessage(ctx context.Context, m store.Message) (bool, error)
	Messages(ctx context.Context, intakeID string) ([]store.Message, error)
	MarkMessagesHandled(ctx context.Context, intakeID, throughMessageID string) error
	ListPendingIntakes(ctx context.Context) ([]store.Intake, error)
	AddAttachment(ctx context.Context, a store.Attachment) error
	Attachments(ctx context.Context, intakeID string) ([]store.Attachment, error)
	BindingByIssue(ctx context.Context, key string) (*store.Binding, error)
	BindingByThread(ctx context.Context, bot, chat, root, thread string) (*store.Binding, error)
	EnqueueOutbox(ctx context.Context, item store.Outbox) (bool, error)
	OutboxItem(ctx context.Context, key string) (store.Outbox, error)
	CloseIntakeCards(ctx context.Context, intakeID, keepThrough, text string) error
	// StagePreflightRecovery idempotently stages the durable plain-text
	// recovery row for an already-parked preflight notice row (legacy park
	// or a park whose atomic staging rolled back). It reports whether a new
	// recovery row was inserted; non-qualifying shapes are ErrConflict.
	StagePreflightRecovery(ctx context.Context, noticeKey string) (bool, error)
}

// storeAdapter is a zero-forwarding adapter: *store.Store already
// implements the whole Backend surface.
type storeAdapter struct{ *store.Store }

// Options configures the intake service. New performs no validation and
// starts no goroutines; Run validates and returns an error on bad options.
type Options struct {
	Store              *store.Store
	Routes             []config.Route
	AttachmentDir      string
	MaxAttachmentBytes int64
	Debounce           time.Duration
	Agent              Agent
	GitHub             GitHub

	// DefaultBranch reads the repository default from its owning Daemon.
	DefaultBranch func(ctx context.Context, repo string) (string, error)

	// Download is the Feishu resource downloader provided by the transport
	// owner. Required.
	Download Download

	// backend overrides the store for offline tests (same package only).
	backend Backend
	// pollInterval / maxConcurrent are tunable for tests; zero uses defaults.
	pollInterval  time.Duration
	maxConcurrent int
}

// Service implements the Feishu intake pipeline. Submit is called by the
// durable inbox worker for already-routed group messages; Run supervises
// durable pending intakes, debounce and model invocation.
type Service struct {
	opts Options
	be   Backend

	// mu guards scheduling and the card cleanup map. An admitted attempt
	// owns its cleanup entry until it releases the in-flight marker.
	mu             sync.Mutex
	inflight       map[string]bool
	failureBackoff map[string]time.Time
	failureCount   map[string]int
	cardCleanup    map[string]*intakeCardCleanup
}

// New returns a Service without touching the network or spawning
// goroutines. Option validation happens in Run.
func New(opts Options) *Service {
	if opts.backend == nil && opts.Store != nil {
		opts.backend = storeAdapter{opts.Store}
	}
	if opts.MaxAttachmentBytes <= 0 {
		opts.MaxAttachmentBytes = 20 << 20
	}
	if opts.Debounce <= 0 {
		opts.Debounce = 2500 * time.Millisecond
	}
	return &Service{
		opts:           opts,
		be:             opts.backend,
		inflight:       map[string]bool{},
		failureBackoff: map[string]time.Time{},
		failureCount:   map[string]int{},
		cardCleanup:    map[string]*intakeCardCleanup{},
	}
}

// routeFor returns the route matching the message's exact bot/chat pair.
func (s *Service) routeFor(bot, chatID string) (config.Route, bool) {
	for _, r := range s.opts.Routes {
		if r.Bot == bot && r.ChatID == chatID {
			return r, true
		}
	}
	return config.Route{}, false
}

// Submit records one already-routed group message into its intake session.
// It returns nil for messages that must be ignored (non-mention chatter in
// unbound threads, terminal threads, loopback senders) so the durable inbox
// worker can ack them. While an intake is promoting or its promotion result
// is unknown, store.ErrPromotionPending is returned so the durable inbox
// retains the row and retries after the issue binding exists.
func (s *Service) Submit(ctx context.Context, route config.Route, msg feishu.Message) error {
	// Defensive checks: exact route identity and required IDs.
	if msg.SenderType == "app" || msg.SenderOpenID == "" || msg.MessageID == "" {
		return nil
	}
	if msg.ChatID != route.ChatID {
		return nil
	}

	root := msg.RootID
	if root == "" {
		// The SDK often leaves thread fields empty on the initial group
		// message; the message itself becomes the thread root.
		root = msg.MessageID
	}
	thread := msg.ThreadID

	in, err := s.be.IntakeByThread(ctx, route.Bot, route.ChatID, root, thread)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("intake: lookup by thread: %w", err)
	}

	if in == nil {
		// No existing intake: only an explicit @bot mention in an
		// allow_intake route may open a new session.
		if !msg.MentionedBot || !route.AllowIntake {
			return nil
		}
		created, cerr := s.be.CreateIntake(ctx, store.Intake{
			ID:              newID("in"),
			Bot:             route.Bot,
			ChatID:          route.ChatID,
			Repo:            route.Repo,
			RootMessageID:   root,
			ThreadID:        thread,
			RequesterOpenID: msg.SenderOpenID,
			State:           StateCollecting,
		})
		if cerr != nil {
			return fmt.Errorf("intake: create: %w", cerr)
		}
		in = created
		if msg.Unsupported {
			// First message of a brand-new session that we cannot parse.
			if err := s.enqueueNotice(ctx, in, "unsupported:"+msg.MessageID,
				"暂时不支持这种消息格式，请用文字、截图或文件描述你的需求～", msg.MessageID); err != nil {
				return err
			}
			return nil
		}
	} else {
		// Existing session: persist the real thread id the first time we
		// observe one (replies-in-thread carry it; the initial message did
		// not).
		if thread != "" && in.ThreadID == "" {
			if err := s.be.SetIntakeThread(ctx, in.ID, in.RootMessageID, thread); err != nil {
				return fmt.Errorf("intake: set thread: %w", err)
			}
			in.ThreadID = thread
		}
		switch in.State {
		case StatePromoted:
			// Lifecycle interactions are handled upstream via thread_bindings.
			return nil
		case StatePromoting, StatePromotionUnknwn:
			// Mid-promotion: never feed the model, never open a second
			// intake; make the durable inbox worker retry after binding.
			return store.ErrPromotionPending
		case StateCancelled:
			// A terminal prior thread: do not open a second intake for it.
			return nil
		}
		if msg.Unsupported {
			if err := s.enqueueNotice(ctx, in, "unsupported:"+msg.MessageID,
				"暂时不支持这种消息格式，请用文字、截图或文件描述～", in.RootMessageID); err != nil {
				return err
			}
			return nil
		}
	}

	// Queue before admitting the first supported turn. If submission fails
	// after opening the intake, a durable inbox replay uses the same key.
	if msg.SenderOpenID == in.RequesterOpenID {
		rows, err := s.be.Messages(ctx, in.ID)
		if err != nil {
			return fmt.Errorf("intake opening receipt: read history: %s", ghDiagnostic(err.Error()))
		}
		if len(rows) == 0 {
			if err := s.enqueueNotice(ctx, in, "opening:"+msg.MessageID,
				"收到！欢迎用文字、截图或文件补充需求。补充完毕后，需求提出人可以告诉我创建 Issue。", msg.MessageID); err != nil {
				return fmt.Errorf("intake opening receipt: %s", ghDiagnostic(err.Error()))
			}
		}
	}

	// Register attachments BEFORE recording the message so a persisted
	// pending batch never runs with missing attachments. Each resource is
	// downloaded again on retry: the transport is stable-hash idempotent
	// and AddAttachment dedupes, so a failure after an earlier resource of
	// the same message was persisted preserves the later ones.
	if err := s.downloadAndRegister(ctx, route.Bot, in, msg); err != nil {
		return err
	}

	_, selectsBranch, _ := parseTargetBranch(msg.Text)
	selectsBranch = selectsBranch && msg.SenderOpenID == in.RequesterOpenID &&
		(msg.Kind == "text" || msg.Kind == "") && !msg.MentionsOthers

	ok, err := s.be.AddMessage(ctx, store.Message{
		IntakeID:     in.ID,
		MessageID:    msg.MessageID,
		SenderOpenID: msg.SenderOpenID,
		Role:         RoleUser,
		Text:         msg.Text,
		CreatedAt:    time.Now(),
		// SentAt carries the sender-side Feishu CreateTime (zero when
		// missing or malformed, persisting as unknown); the store bounds it
		// against the local admission time on both write and read.
		SentAt:                msg.CreatedAt,
		TargetBranchSelection: selectsBranch,
	})
	if err != nil {
		return fmt.Errorf("intake: add message: %w", err)
	}
	_ = ok // duplicate replays are no-ops
	return nil
}

// downloadAndRegister downloads all scoped (image/file) resources for msg
// into AttachmentDir/<intakeID>/<messageID>/ (a directory handed to the
// transport) and registers them. Oversize resources enqueue one
// idempotency-keyed per-message/per-kind notice instead of failing.
func (s *Service) downloadAndRegister(ctx context.Context, bot string, in *store.Intake, msg feishu.Message) error {
	if len(msg.Resources) == 0 {
		return nil
	}
	dir, err := attachmentMessageDir(s.opts.AttachmentDir, in.ID, msg.MessageID)
	if err != nil {
		return fmt.Errorf("intake: attachment dir: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("intake: attachment dir: %w", err)
	}
	oversize := map[string]bool{}
	for _, res := range msg.Resources {
		if res.Kind != AttachmentKindImage && res.Kind != AttachmentKindFile {
			continue // unscoped kinds never reach here; Unsupported handles them
		}
		if res.Key == "" || !safeID(res.Key) || !safeID(msg.MessageID) || !safeID(in.ID) {
			continue // never build arbitrary paths from untrusted IDs
		}
		at, derr := s.opts.Download(ctx, bot, msg.MessageID, res, dir, s.opts.MaxAttachmentBytes)
		if errors.Is(derr, feishu.ErrAttachmentTooLarge) {
			oversize[res.Kind] = true
			continue
		}
		if derr != nil {
			return fmt.Errorf("intake: download %s: %w", res.Kind, derr)
		}
		// The reported local path must stay inside the intended directory.
		if !withinDir(dir, at.Path) {
			return fmt.Errorf("intake: download path outside intake workspace")
		}
		// at.Name is the transport's hash-prefixed, bounded local file name —
		// the only name used for paths and upload parameters. The sender-visible
		// Feishu resource name is preserved separately for user-facing listings;
		// a blank (empty or whitespace-only) resource name stores as empty so
		// listings fall back to the local file name.
		if err := s.be.AddAttachment(ctx, store.Attachment{
			IntakeID:    in.ID,
			MessageID:   msg.MessageID,
			FileType:    res.Kind,
			FileName:    at.Name,
			DisplayName: strings.TrimSpace(res.Name),
			LocalPath:   at.Path,
			SizeBytes:   at.Size,
		}); err != nil {
			return fmt.Errorf("intake: add attachment: %w", err)
		}
	}
	for kind := range oversize {
		key := "oversize:" + kind + ":" + msg.MessageID
		replyTo := msg.RootID
		if replyTo == "" {
			replyTo = msg.MessageID
		}
		if err := s.enqueueNotice(ctx, in, key,
			"这个附件太大了，请压缩后或拆分多条消息再发一次～", replyTo); err != nil {
			return err
		}
	}
	return nil
}

// enqueueNotice durably enqueues a Feishu reply inside the intake topic
// under the stable per-topic key suffix.
func (s *Service) enqueueNotice(ctx context.Context, in *store.Intake, keySuffix, text, replyTo string) error {
	threadMeta := threadMeta(in)
	_, err := s.be.EnqueueOutbox(ctx, store.Outbox{
		Key:      "notice:intake:" + in.ID + ":" + keySuffix,
		Bot:      in.Bot,
		ChatID:   in.ChatID,
		ThreadID: threadMeta,
		IssueKey: in.IssueKey,
		Payload:  mustMarshal(store.OutboundPayload{Text: text, ReplyTo: replyTo}),
	})
	if err != nil {
		return fmt.Errorf("intake: enqueue notice: %w", err)
	}
	return nil
}

// attachmentMessageDir builds the per-message download directory, rejecting
// untrusted id components.
func attachmentMessageDir(base, intakeID, messageID string) (string, error) {
	if !safeID(intakeID) || !safeID(messageID) {
		return "", errors.New("intake/message id contains invalid characters")
	}
	return filepath.Join(base, intakeID, messageID), nil
}

// withinDir reports whether path is inside (or equal to) dir after cleaning.
func withinDir(dir, path string) bool {
	if path == "" {
		return false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// safeID rejects path-traversal or separator characters in Feishu IDs used
// to build local paths.
var idRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func safeID(id string) bool { return idRe.MatchString(id) }

var imageExts = map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true}

// safeAttachmentName sanitizes a display name for local disk use; image
// kinds always end with a correct image extension so the agent can pass
// them as @ files.
func safeAttachmentName(name, kind string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			b.WriteRune(r)
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		out = "attachment"
	}
	if kind == AttachmentKindImage {
		ext := ""
		if i := strings.LastIndexByte(out, '.'); i >= 0 {
			ext = strings.ToLower(out[i:])
		}
		if !imageExts[ext] {
			out += ".png"
		}
	}
	return out
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to time-based uniqueness; still unique enough per process.
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(b[:])
}

func threadMeta(in *store.Intake) string {
	if in.ThreadID != "" {
		return in.ThreadID
	}
	return in.RootMessageID
}

func mustMarshal(v store.OutboundPayload) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return data
}

// EnqueuePromotionUnknown records ONE durable admin notice for an intake
// whose promotion outcome is unknown. The stable key anchors on the intake
// id and its UpdatedAt so each distinct unknown transition notifies exactly
// once and is never replayed after resolution. Safe to call from the app's
// startup recovery too.
//
// The notice names the pipeline phase the failure is provably in, using
// the same durable classification as the app's ResolvePromotion repair:
// the intake's durable promotion journal takes precedence over legacy
// phase hints. A pre-create journal marker proves gh
// issue create was never dispatched — the runner writes the issue-create
// marker only after every upload settled — so the notice reports the
// attachment upload phase and offers only the --resolve-promotion <id>
// --reopen repair, distinguishing a generic pre-create interruption (no
// uncertain upload) from upload_unknown rows (existing file guidance). An
// issue-create marker means a write may have occurred: the genuinely
// ambiguous issue-creation notice is kept and attachment rows are never
// fetched. A legacy attempt with an empty phase is classified from the
// scoped attachment rows — a SQLite read only, never remote state; an
// uncertain row proves pre-create, otherwise the conservative
// possible-Issue prompt is kept, and when the rows cannot be read the
// diagnostic is logged and the ambiguous notice is the safe fallback that
// prescribes no specific repair.
func EnqueuePromotionUnknown(ctx context.Context, db interface {
	EnqueueOutbox(context.Context, store.Outbox) (bool, error)
	Attachments(context.Context, string) ([]store.Attachment, error)
}, route config.Route, in store.Intake, cause error) error {
	threadMeta := in.ThreadID
	if threadMeta == "" {
		threadMeta = in.RootMessageID
	}
	var mentions []string
	if route.Bot == in.Bot && route.ChatID == in.ChatID {
		mentions = route.MergeApprovers
	}
	text := ambiguousCreateNoticeText(in, cause)
	switch in.PromotionPhase {
	case store.PromotionPreCreate:
		// Durable pre-create journal: no issue could have been dispatched.
		uncertain := false
		rows, err := db.Attachments(ctx, in.ID)
		if err != nil {
			slog.Warn("could not read attachment rows to detail a pre-create interruption",
				"intake", in.ID, "error", ghDiagnostic(err.Error()))
		} else {
			uncertain = hasUncertainUpload(rows)
		}
		text = attachmentPhaseNoticeText(in, cause, uncertain)
	case store.PromotionIssueCreate:
		// Durable issue-create marker: the create may have happened.
		// Attachment rows are contractually settled by the marker's CAS and
		// are never fetched for this known dispatched path.
	default:
		if phase, tagged := markedPromotionPhase(cause); tagged {
			if phase == phaseAttachmentUpload {
				text = attachmentPhaseNoticeText(in, cause, true)
			}
		} else if rows, err := db.Attachments(ctx, in.ID); err != nil {
			slog.Warn("could not read attachment rows to classify an unknown promotion",
				"intake", in.ID, "error", ghDiagnostic(err.Error()))
		} else if hasUncertainUpload(rows) {
			text = attachmentPhaseNoticeText(in, cause, true)
		}
	}
	_, err := db.EnqueueOutbox(ctx, store.Outbox{
		Key:           fmt.Sprintf("intake:promotion-unknown:%s:%d", in.ID, in.UpdatedAt.UnixMilli()),
		Bot:           in.Bot,
		ChatID:        in.ChatID,
		RootMessageID: in.RootMessageID,
		ThreadID:      threadMeta,
		IssueKey:      in.IssueKey,
		Payload: mustMarshal(store.OutboundPayload{
			Text:           text,
			ReplyTo:        in.RootMessageID,
			MentionOpenIDs: mentions,
		}),
	})
	if err != nil {
		return fmt.Errorf("intake: enqueue promotion-unknown: %w", err)
	}
	return nil
}

// promotionPhase identifies the promotion pipeline stage a recorded
// unknown outcome is provably in, so EnqueuePromotionUnknown can skip the
// attachment-state read when the caller already knows the stage.
type promotionPhase int

const (
	// phaseAttachmentUpload: the failure happened before the gh issue
	// create mutation was dispatched — an attachment upload was still in
	// flight or ended uncertain. The issue provably does not exist.
	phaseAttachmentUpload promotionPhase = iota + 1
	// phaseIssueCreate: the gh issue create call was dispatched; the
	// outcome is genuinely ambiguous. Uploads are contractually settled
	// before create, so attachment rows are never fetched for this phase.
	phaseIssueCreate
)

// phaseCause tags an unknown-promotion cause with its pipeline phase. It
// forwards Error and Unwrap so wrapped diagnostics keep the underlying
// detail.
type phaseCause struct {
	phase promotionPhase
	cause error
}

func (e phaseCause) Error() string { return e.cause.Error() }
func (e phaseCause) Unwrap() error { return e.cause }

// attachmentPhaseCause marks a promotion failure recorded before the gh
// issue create call was dispatched: an attachment upload was still in
// flight or ended uncertain, so the issue provably does not exist. The
// runner wraps pre-create causes with it; the admin notice then reports the
// attachment upload phase without re-reading attachment rows.
func attachmentPhaseCause(cause error) error {
	if cause == nil {
		return nil
	}
	return phaseCause{phase: phaseAttachmentUpload, cause: cause}
}

// issueCreatePhaseCause marks a cause recorded after the gh issue create
// call was dispatched: the outcome is genuinely ambiguous and attachment
// rows are contractually settled by then, so they are never fetched and can
// never reclassify the failure into the attachment phase.
func issueCreatePhaseCause(cause error) error {
	if cause == nil {
		return nil
	}
	return phaseCause{phase: phaseIssueCreate, cause: cause}
}

// markedPromotionPhase reports the phase a cause was tagged with, if any.
func markedPromotionPhase(cause error) (promotionPhase, bool) {
	var tagged phaseCause
	if errors.As(cause, &tagged) {
		return tagged.phase, true
	}
	return 0, false
}

// hasUncertainUpload reports whether any attachment row proves the
// pre-create phase: durably upload_unknown (crash recovery), or still
// uploading after a local store error. Settled rows (uploaded,
// manual_required) and untouched pending rows never prove it.
func hasUncertainUpload(rows []store.Attachment) bool {
	for _, a := range rows {
		if a.UploadState == store.AttachmentUploadUnknown || a.UploadState == store.AttachmentUploading {
			return true
		}
	}
	return false
}

// attachmentPhaseNoticeText renders the pre-create admin notice: the
// attachment upload phase did not finish, so no issue was dispatched and
// binding one would be wrong. The only valid repair is reopening the
// intake. With uncertain uploads the notice keeps the existing file
// guidance (uncertain files must be re-attached manually once the requester
// re-confirms); without them it is the generic pre-create interruption
// notice. The cause is redacted and bounded; a nil cause (startup crash
// recovery) falls back to an explanatory line.
func attachmentPhaseNoticeText(in store.Intake, cause error, filesUncertain bool) string {
	phase := "提交 Issue 前"
	if filesUncertain {
		phase = "附件上传阶段"
	}
	text := fmt.Sprintf("⚠️ 需求建单在%s中断（话题根消息 %s），Issue 尚未创建。", phase, in.RootMessageID)
	if cause != nil {
		text += "\n原因：" + ghDiagnostic(cause.Error())
	} else if filesUncertain {
		text += "\n原因：服务在附件上传完成前重启，上传结果未知。"
	}
	if filesUncertain {
		text += "\n请管理员先核对附件上传情况，确认后执行：--resolve-promotion " + in.ID + " --reopen"
		text += "\n重开收集后，上传结果不明的附件需要人工补传；需求提出人重新明确确认后才会继续建单，请勿人工重复建单。"
	} else {
		text += "\n请管理员执行：--resolve-promotion " + in.ID + " --reopen"
		text += "\n重开收集后，请需求提出人重新确认建单。"
	}
	return text
}

// ambiguousCreateNoticeText renders the issue-phase admin notice: the gh
// create outcome is genuinely ambiguous, so the issue may exist. This is
// the unchanged prompt behavior for issue-only scenarios.
func ambiguousCreateNoticeText(in store.Intake, cause error) string {
	text := fmt.Sprintf("⚠️ 需求建单结果不明确（话题根消息 %s），可能已创建 Issue。", in.RootMessageID)
	if cause != nil {
		text += "\n原因：" + ghDiagnostic(cause.Error())
	}
	text += "\n请管理员用 --resolve-promotion 核对处理，请勿人工重复建单。"
	return text
}
