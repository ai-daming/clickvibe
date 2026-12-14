package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
)

// Outbox is one idempotent Feishu send: replies, notifications, root topic
// messages and CLI-encoded operations such as discovery scans.
type Outbox struct {
	ID             int       `json:"-"`
	Key            string    `json:"key"`
	Bot            string    `json:"bot"`
	ChatID         string    `json:"chat_id"`
	ThreadID       string    `json:"thread_id"`
	RootMessageID  string    `json:"root_message_id"`
	IssueKey       string    `json:"issue_key"`
	MessageID      string    `json:"message_id"`
	Payload        []byte    `json:"payload"`
	Root           bool      `json:"root"`
	FirstAttemptAt time.Time `json:"first_attempt_at"`
	Status         string    `json:"status"`
	// CreatedAt is the row's enqueue instant. The topic-timeline probe uses
	// the row's FirstAttemptAt (the dispatch instant) as the safe below-card
	// baseline for anchors whose Feishu message predates the timeline table
	// or completed after an admission (issue #417); CreatedAt rides along
	// for diagnostics.
	CreatedAt time.Time `json:"-"`
}

// ExecutionHeartbeatInterval applies to both enqueue and PATCH admission.
const ExecutionHeartbeatInterval = 45 * time.Second

// ErrExecutionHeartbeatDeferred leaves a current heartbeat unclaimed until
// the previous attempt's cooldown expires.
var ErrExecutionHeartbeatDeferred = errors.New("execution heartbeat cooldown")

// OutboundPayload is the JSON body carried by an outbox row. The Feishu
// sender layer interprets it to post a text reply with optional mentions,
// an emoji reaction on ReplyTo, or both.
const RemoteIntakeReplyPrefix = "remote-intake:"

type OutboundPayload struct {
	RemoteIntakeSentAt int64             `json:"remote_intake_sent_at,omitempty"`
	LeadReply          *LeadReplyTarget  `json:"lead_reply,omitempty"`
	Text               string            `json:"text,omitempty"`
	MentionOpenIDs     []string          `json:"mention_open_ids,omitempty"`
	Reaction           string            `json:"reaction,omitempty"`
	ReplyTo            string            `json:"reply_to,omitempty"`
	IntakeCard         *IntakeCard       `json:"intake_card,omitempty"`
	AttentionCard      *AttentionCard    `json:"attention_card,omitempty"`
	AttentionDelivery  AttentionDelivery `json:"attention_delivery,omitempty"`
	// IntakeCreateSkipped records local suppression before any card POST attempt.
	IntakeCreateSkipped bool `json:"intake_create_skipped,omitempty"`
	// AttentionNotBeforeMS also identifies the attempt that follows a confirmed throttle.
	AttentionNotBeforeMS int64 `json:"attention_not_before_ms,omitempty"`
	// ScanRepo marks a discovery-scan operation item for the named repo.
	ScanRepo string `json:"scan_repo,omitempty"`
	// ExecutionCardPatchMessageID is the dispatch checkpoint written only by
	// BeginExecutionCardPatch: the Feishu message id a progress-card update
	// row (execution-card or Intake) claimed to PATCH before any network
	// call. Producers never set it; a restarted sender re-verifies it through
	// the same method. The JSON key stays fixed for journaled rows and
	// archived repros.
	ExecutionCardPatchMessageID string `json:"execution_card_patch_message_id,omitempty"`
	// ExecutionTaskID carries the daemon task id a progress-card update row
	// belongs to, so usage checkpoints can validate their binding without
	// decoding the card body. Optional: legacy rows omit it.
	ExecutionTaskID string `json:"execution_task_id,omitempty"`
	// ArchivedExecutionCard is the card snapshot archived by the durable
	// text-fallback conversion: the row becomes ordinary text while the
	// hydrated history (the app-provided fallback snapshot, else the
	// original execution card) survives for later inspection. It is inert —
	// card dispatch keys off IntakeCard and the patch marker, and the
	// conversion removes both.
	ArchivedExecutionCard *IntakeCard `json:"archived_execution_card,omitempty"`
	// WaitNotice journals a wait-notice row's exact delivery identity
	// (issue #455): the daemon node, the bound task, the issue and the full
	// RFC3339Nano episode first-failure instant the notice was rendered
	// for. The enqueue-side and first-send gates compare this identity
	// against the daemon's live external_wait_episode projection before any
	// delivery.
	WaitNotice *WaitNoticeJournal `json:"wait_notice,omitempty"`
	// WaitNoticeDispatching marks that the first send attempt of a
	// wait-notice row has begun. The freshness gate never re-runs past it;
	// retries keep the same payload and stable Feishu UUID per the generic
	// outbox policy and are never reinterpreted as unsent.
	WaitNoticeDispatching bool `json:"wait_notice_dispatching,omitempty"`
	// RemoteArtifact carries the metadata of one per-item artifact reply
	// (issue #506): the daemon session, node and repo it belongs to, the
	// session's original requester and the material id/name/content type.
	// It never carries bytes; content is read from the daemon at dispatch.
	RemoteArtifact *RemoteArtifact `json:"remote_artifact,omitempty"`
	// RemoteArtifactKind / RemoteArtifactResource are the dispatch journal
	// written atomically with the first attempt by ClaimRemoteArtifactDispatch:
	// the claimed payload kind ("text", "image", "file") and its exact
	// value (rendered text or resource key) a restarted process verifies
	// read-only instead of re-sending.
	RemoteArtifactKind     string `json:"remote_artifact_kind,omitempty"`
	RemoteArtifactResource string `json:"remote_artifact_resource,omitempty"`
	// RemoteArtifactReceipt is the terminal transport state ("delivered",
	// "failed", "unknown") the Daemon still has to be told about;
	// RemoteArtifactReported marks that report as done. Both survive
	// restarts, so receipts are re-reported without any Feishu replay.
	RemoteArtifactReceipt  string `json:"remote_artifact_receipt,omitempty"`
	RemoteArtifactReported bool   `json:"remote_artifact_reported,omitempty"`
	// RemoteArtifactRetries counts the single automatic retry of a daemon-
	// confirmed failed artifact row; RemoteArtifactRetryNotBeforeMS delays
	// it past the original failure so a restart continues the same attempt.
	RemoteArtifactRetries          int   `json:"remote_artifact_retries,omitempty"`
	RemoteArtifactRetryNotBeforeMS int64 `json:"remote_artifact_retry_not_before_ms,omitempty"`
	// RemoteIntakeNotice marks a one-shot failure/unknown notice row so its
	// own failure can never queue another notice (no recursion).
	RemoteIntakeNotice bool `json:"remote_intake_notice,omitempty"`
}

// RemoteArtifact is one per-item artifact reply's durable metadata.
// SessionID is the daemon intake session, NodeID the owning daemon node,
// Repo the session repository, Requester the session's original requester;
// ID/Name/ContentType mirror the intake material.
type RemoteArtifact struct {
	SessionID   string `json:"session_id"`
	NodeID      string `json:"node_id"`
	Repo        string `json:"repo"`
	Requester   string `json:"requester"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
}

// WaitNoticeJournal is the durable episode identity of one wait-notice row.
type WaitNoticeJournal struct {
	NodeID           string `json:"node_id"`
	TaskID           string `json:"task_id"`
	IssueKey         string `json:"issue_key"`
	EpisodeStartedAt string `json:"episode_started_at"` // RFC3339Nano
}

// CardPatchFallback is the optional durable fallback carried into a
// progress-card patch conversion. Text is the exact rendered fallback text
// (final text plus sanitized sections) the ordinary send delivers now and
// on every retry; History is the hydrated card snapshot to archive — nil
// keeps the payload's original IntakeCard for execution anchors.
type CardPatchFallback struct {
	Text    string
	History *IntakeCard
}

// archivedExecutionCardMarker is the OutboundPayload JSON key of
// ArchivedExecutionCard; keep it in sync with the struct tag.
const archivedExecutionCardMarker = "archived_execution_card"

// LeadReplyTarget pins the original task binding for send-time validation.
type LeadReplyTarget struct {
	IssueKey string `json:"issue_key"`
	NodeID   string `json:"node_id"`
	TaskID   string `json:"task_id"`
}

// ErrOutboxSuperseded reports that a newer snapshot of the same anchored
// card already reached the same recipient, topic root and target message (a
// newer scoped confirmed receipt or a newer journaled dispatch checkpoint),
// so an older recovered snapshot must never PATCH over it. It is distinct
// from a storage error and from "already claimed" so callers can resolve a
// superseded row locally — never by replaying a write.
var ErrOutboxSuperseded = errors.New("outbox card patch superseded by a newer delivered snapshot")

// ErrIntakeClosureDeferred leaves an unclaimed recovery row pending while a
// different Intake final has yet to attempt delivery.
var ErrIntakeClosureDeferred = errors.New("Intake final delivery is pending")

// PreflightProofOversized reports whether this row is a durable preflight
// proof (exact notice or recovery key namespace) whose text exceeds the
// transport's no-mention budget: it can never reach the requester unclipped
// and must never be dispatched or recorded as delivered. The key is checked
// before the payload is decoded; other rows are never oversized.
func (o Outbox) PreflightProofOversized() bool {
	if !IsPreflightNoticeKey(o.Key) && !IsPreflightRecoveryKey(o.Key) {
		return false
	}
	var p OutboundPayload
	if json.Unmarshal(o.Payload, &p) != nil || p.Text == "" {
		return false
	}
	return !feishu.FitsPlainOutgoingBudget(p.Text)
}

// Evidence kinds reported with ErrOutboxSuperseded. Both are bounded,
// secret-free diagnostics.
const (
	supersededByReceipt = "newer confirmed receipt"
	supersededByJournal = "newer journaled dispatch checkpoint"
)

// EffectiveCardPatchRoot mirrors the card sender's topic rule: an ordinary
// row's topic is its payload reply; an execution row falls back to its root
// message id — raw, else the binding root when the raw root is blank.
func EffectiveCardPatchRoot(p OutboundPayload, rawRoot, bindRoot string) string {
	if p.ReplyTo != "" {
		return p.ReplyTo
	}
	if p.IntakeCard != nil && strings.HasPrefix(p.IntakeCard.Anchor, executionCardAnchorPrefix) {
		if rawRoot != "" {
			return rawRoot
		}
		return bindRoot
	}
	return ""
}

// CardPatchRootEligible reports whether a row with effective topic root may
// act on an anchor row: the anchor's durable raw root must equal it, with
// the execution exception for an explicitly blank anchor root on the same
// issue (the root lands with the topic creation receipt).
func CardPatchRootEligible(anchor Outbox, root string, execution bool, issueKey string) bool {
	if anchor.RootMessageID == root {
		return true
	}
	return execution && anchor.RootMessageID == "" && anchor.IssueKey == issueKey
}

// Execution-card dispatch markers: anchors carry executionCardAnchorPrefix
// and their update rows key as <anchor>/update/<event id>.
const (
	executionCardAnchorPrefix = "execution-card:"

	// ExecutionCardUpdateInfix separates an execution card's own anchor row
	// from its update rows (<anchor>/update/<event id>). Exported so the
	// app-side dispatch can recognize the same key spans the store's bounded
	// scoped reads use; the store remains authoritative for span rules.
	ExecutionCardUpdateInfix = "/update/"

	executionCardUpdateInfix = ExecutionCardUpdateInfix

	// executionCardPatchMarker is the OutboundPayload JSON key of
	// ExecutionCardPatchMessageID; keep it in sync with the struct tag.
	executionCardPatchMarker = "execution_card_patch_message_id"

	// intakeCardMarker is the OutboundPayload JSON key of IntakeCard; keep
	// it in sync with the struct tag.
	intakeCardMarker = "intake_card"

	// textMarker is the OutboundPayload JSON key of Text; keep it in sync
	// with the struct tag.
	textMarker = "text"
)

// IntakeCard references the first message for a single batch of chat turns.
// Progress updates carry a small cumulative timeline. Final replies reuse
// their existing outbox keys, and can still fall back to a text reply.
type IntakeCard struct {
	Anchor string `json:"anchor"`
	// Phase carries the producer's lifecycle stage inside the payload:
	// "intake" for Intake progress snapshots, or the Daemon task state for
	// execution snapshots (final snapshots included). Intake completion
	// cards leave it empty.
	Phase              string            `json:"phase,omitempty"`
	Timeline           []string          `json:"timeline,omitempty"`
	Workers            []ExecutionWorker `json:"workers,omitempty"`
	ExecutionSteps     []ExecutionStep   `json:"execution_steps,omitempty"`
	OmittedSteps       int               `json:"omitted_steps,omitempty"`
	LastExecutionEvent int64             `json:"last_execution_event,omitempty"`
	WaitingForInput    bool              `json:"waiting_for_input,omitempty"`
	Finished           bool              `json:"finished,omitempty"`
	CardOnly           bool              `json:"card_only,omitempty"`
	Heartbeat          bool              `json:"execution_heartbeat,omitempty"`
	// Merged compact-summary inputs (issue #240). Both stay optional so
	// legacy persisted payloads decode unchanged. PRURL is the delivered
	// PR's web URL, empty when the merge landed without one; MergedTitle is
	// the bounded single-line issue title for the compact summary. The
	// sender falls back to the row's Issue URL and label when they are
	// absent.
	PRURL       string `json:"pr_url,omitempty"`
	MergedTitle string `json:"merged_title,omitempty"`
	// Merged statistics appear between the title and collapsed detail panel.
	MergedTiming string `json:"merged_timing,omitempty"`
	MergedTokens string `json:"merged_tokens,omitempty"`
	// PartialDelivery marks a merged snapshot of a partial delivery (issue
	// #478): the PR merged but the source Issue stays open and work remains.
	// Optional with omitempty so legacy persisted payloads decode unchanged
	// and keep rendering the ordinary completed-delivery wording.
	PartialDelivery bool `json:"partial_delivery,omitempty"`
	// Groups carries the per-actor rolling detail windows of issue #288:
	// Lead, every worker and the reviewer each keep their own bounded list
	// of detailed activities instead of interleaving in ExecutionSteps.
	// Optional with omitempty so legacy persisted payloads (only Workers /
	// ExecutionSteps) decode unchanged and keep rendering their history.
	Groups []ExecutionGroup `json:"activity_groups,omitempty"`
	// ActiveRuns is the bounded per-run observation ledger of issue #397:
	// one ExecutionRun per lead, worker and reviewer run observed through
	// lifecycle and progress frames. A liveness-only refresh advances its
	// timing without rewriting the last action. Legacy snapshots omit it.
	ActiveRuns []ExecutionRun `json:"active_runs,omitempty"`
	// RetiredRunID bounds missing-start recovery after old run evidence is dropped.
	RetiredRunID int64 `json:"retired_run_id,omitempty"`
	// LastUsageEvent orders usage checkpoints independently of real activity.
	LastUsageEvent int64 `json:"last_usage_event,omitempty"`
	// RunUsage carries the durable per-run token accounting of issue #395:
	// one record per exact daemon run id, independent of the display windows.
	RunUsage map[int64]RunUsage `json:"run_usage,omitempty"`
	// ReplyCard marks a card opened by an accepted human reply (issue #417):
	// running and reviewing transitions update that card in place instead of
	// opening yet another card, until the card closes or a queued pause patch
	// clears the marker. Optional with omitempty so legacy persisted payloads
	// decode unchanged and never count as reply cards.
	ReplyCard bool `json:"execution_reply_card,omitempty"`
	// WaitSummary carries the parked external-wait overlay's top summary
	// line (issue #455), and WaitSince the durable wait start the automatic
	// admission renders its “已自动恢复，等待 X 分钟” line from. WaitEpisode is
	// the exact RFC3339Nano episode identity (the overlay's first failure
	// instant) the card was parked for, and WaitResumed records the episode
	// whose resume line was already appended: a same-episode retry or
	// re-park never repeats the line, while a genuinely new episode's
	// admission announces itself again. All four are scoped to the card's
	// own task; legacy payloads decode unchanged and never look parked.
	WaitSummary string    `json:"wait_summary,omitempty"`
	WaitSince   time.Time `json:"wait_since,omitzero"`
	WaitEpisode string    `json:"wait_episode,omitempty"`
	WaitResumed string    `json:"wait_resumed,omitempty"`
}

// ExecutionRunLimit bounds the active projection and its rendered summary.
const ExecutionRunLimit = 32

// ExecutionRun is one entry of an execution card's active-run ledger
// (issue #397): the latest observation of one lead, worker or reviewer
// run. StartedAt/LastObservedAt carry only real frame timestamps — never
// fabricated receipt times — and ElapsedMS prefers the runtime computed
// from that pair, falling back to the frame's own elapsed budget. Every
// field is optional so legacy persisted payloads decode unchanged.
type ExecutionRun struct {
	Role           string    `json:"role,omitempty"` // lead | worker | reviewer
	ActorID        string    `json:"actor_id,omitempty"`
	Title          string    `json:"title,omitempty"`
	Activity       string    `json:"activity,omitempty"`
	RunID          int64     `json:"run_id,omitempty"`
	Turn           int       `json:"turn,omitempty"`
	StartedAt      time.Time `json:"started_at,omitzero"`
	LastObservedAt time.Time `json:"last_observed_at,omitzero"`
	ElapsedMS      int64     `json:"elapsed_ms,omitempty"`
	Finished       bool      `json:"finished,omitempty"`
}

type ExecutionStep struct {
	Text  string    `json:"text"`
	At    time.Time `json:"at,omitzero"`
	Since time.Time `json:"since,omitzero"`
	Count int       `json:"count,omitempty"`
	// Notice carries the normalized task/actor identity behind a
	// transport-notice step so accepted consecutive identical notices
	// share one durable group. Ordinary activity and older rows keep the
	// zero value; identity is never guessed.
	Notice ExecutionNotice `json:"notice,omitzero"`
}

// ExecutionNotice identifies the producer of a transport-notice timeline
// step: the persistent worker actor when known, the legacy role/run pair
// otherwise. Actor identity deliberately ignores the run id so one actor
// keeps its group across attempt runs.
type ExecutionNotice struct {
	TaskID  string `json:"task,omitempty"`
	ActorID string `json:"actor,omitempty"`
	Role    string `json:"role,omitempty"`
	RunID   int64  `json:"run,omitempty"`
}

const ExecutionHistoryLimit = 16

// ExecutionGroupDetailLimit bounds one actor group's rolling detail window
// (issue #288): each Lead, worker and reviewer group shows only its latest
// detailed activities; older events roll off.
const ExecutionGroupDetailLimit = 3

// ExecutionGroupLimit bounds the card's completed and untracked worker
// groups (issue #288) so many finished actors cannot blow the card
// budget; the group whose latest event is oldest rolls off first. Lead
// and Reviewer role groups and still-running worker groups (their
// Workers identity) never roll off, however old or numerous.
const ExecutionGroupLimit = 12

// ExecutionGroup is one actor's rolling window of detailed execution
// activity (issue #288). Worker groups are identified by the persistent
// actor id with the legacy run id as fallback; Lead and Reviewer keep
// stable role groups. Events holds at most ExecutionGroupDetailLimit
// steps, oldest first; every text is already sanitized when persisted.
type ExecutionGroup struct {
	Role    string          `json:"role,omitempty"` // lead | worker | reviewer
	ActorID string          `json:"actor_id,omitempty"`
	RunID   int64           `json:"run_id,omitempty"`
	Title   string          `json:"title"`
	Events  []ExecutionStep `json:"events,omitempty"`
}

// IsRunning reports whether this group's identity matches a still-running
// row in workers: the persistent actor id first, the legacy run id only
// when the group carries no actor id. Lead and Reviewer groups are never
// running.
func (g ExecutionGroup) IsRunning(workers []ExecutionWorker) bool {
	if g.Role != "worker" {
		return false
	}
	for _, worker := range workers {
		if worker.Status != "running" {
			continue
		}
		if g.ActorID != "" && g.ActorID == worker.ActorID ||
			g.ActorID == "" && g.RunID != 0 && g.RunID == worker.RunID {
			return true
		}
	}
	return false
}

type ExecutionWorker struct {
	RunID int64 `json:"run_id"`
	// ActorID/Turn identify the persistent worker actor and its 1-based
	// turn; both are optional so legacy persisted rows decode unchanged and
	// legacy daemon frames keep matching by exact run id. Turn is only
	// recorded when ActorID is known: a legacy attempt never claims an
	// actor turn. Label keeps the known run label so labelless updates can
	// preserve it.
	ActorID   string    `json:"actor_id,omitempty"`
	Turn      int       `json:"turn,omitempty"`
	Label     string    `json:"label,omitempty"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Activity  string    `json:"activity,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// RunUsage records model and counter evidence for an exact run. Each counter
// can become authoritative independently when a terminal snapshot carries it.
type RunUsage struct {
	Role        string `json:"role,omitempty"`
	ActorID     string `json:"actor_id,omitempty"`
	Model       string `json:"model,omitempty"`
	ModelKey    string `json:"model_key,omitempty"`
	ModelSource uint8  `json:"model_source,omitempty"`
	TokensIn    *int64 `json:"tokens_in,omitempty"`
	TokensOut   *int64 `json:"tokens_out,omitempty"`
	TerminalIn  bool   `json:"terminal_in,omitempty"`
	TerminalOut bool   `json:"terminal_out,omitempty"`
	Finished    bool   `json:"finished,omitempty"`
}

const outboxColumns = "id,key,bot,chat_id,thread_id,root_message_id,issue_key,message_id,payload,root," +
	"first_attempt_at,status,created_at"

func scanOutbox(row rowScanner) (Outbox, error) {
	return scanOutboxExtra(row)
}

func scanOutboxExtra(row rowScanner, extra ...any) (Outbox, error) {
	var o Outbox
	var root int
	var firstAttempt, created int64
	bindNulls := make([]any, len(extra))
	for i := range bindNulls {
		bindNulls[i] = new(sql.NullString)
	}
	dest := []any{&o.ID, &o.Key, &o.Bot, &o.ChatID, &o.ThreadID, &o.RootMessageID, &o.IssueKey,
		&o.MessageID, &o.Payload, &root, &firstAttempt, &o.Status, &created}
	dest = append(dest, bindNulls...)
	if err := row.Scan(dest...); err != nil {
		return Outbox{}, ifMissing(err)
	}
	for i, ns := range bindNulls {
		if ns.(*sql.NullString).Valid {
			*(extra[i].(*string)) = ns.(*sql.NullString).String
		}
	}
	o.Root = root != 0
	o.FirstAttemptAt = fromMS(firstAttempt)
	o.CreatedAt = fromMS(created)
	return o, nil
}

// OutboxItem looks up a durable receipt by its semantic key.
func (s *Store) OutboxItem(ctx context.Context, key string) (Outbox, error) {
	return scanOutbox(s.db.QueryRowContext(ctx, "SELECT "+outboxColumns+" FROM outbox WHERE key=?", key))
}

// LatestIntakeCardProgress includes unsent snapshots so a final card can
// recover its timeline even when an intermediate update was unavailable.
func (s *Store) LatestIntakeCardProgress(ctx context.Context, anchor string, before int) (Outbox, error) {
	prefix := anchor + "/update/"
	return scanOutbox(s.db.QueryRowContext(ctx, "SELECT "+outboxColumns+" FROM outbox "+
		"WHERE id < ? AND (key=? OR (key >= ? AND key < ?)) ORDER BY id DESC LIMIT 1",
		before, anchor, prefix, anchor+"/update0"))
}

// LatestExecutionCardProgress finds the current snapshot across the first
// card and any cards opened when the task resumed.
func (s *Store) LatestExecutionCardProgress(ctx context.Context, firstAnchor string) (Outbox, error) {
	return scanOutbox(s.db.QueryRowContext(ctx, latestExecutionCardQuery,
		firstAnchor, firstAnchor+"/", firstAnchor+"0"))
}

const latestExecutionCardQuery = "SELECT " + outboxColumns + " FROM outbox " +
	"WHERE key=? OR (key >= ? AND key < ?) ORDER BY id DESC LIMIT 1"

// EnqueueExecutionHeartbeat only appends to the card projection used by the
// coordinator. A concurrently queued lifecycle snapshot invalidates it.
func (s *Store) EnqueueExecutionHeartbeat(ctx context.Context, firstAnchor string, baseID int, item Outbox) (int, error) {
	var nextID int
	err := s.Change(ctx, func(tx *Tx) error {
		nextID = 0
		latest, err := scanOutbox(tx.QueryRow(latestExecutionCardQuery, firstAnchor, firstAnchor+"/", firstAnchor+"0"))
		if errors.Is(err, ErrNotFound) || (err == nil && latest.ID != baseID) {
			return nil
		}
		if err != nil {
			return err
		}
		var previous OutboundPayload
		if err := json.Unmarshal(latest.Payload, &previous); err != nil {
			return err
		}
		next, err := decodeCardPatchUpdate(item, item.Key)
		if err != nil {
			return err
		}
		old, card := previous.IntakeCard, next.IntakeCard
		if old == nil || old.Finished || old.WaitingForInput || card.Anchor != old.Anchor ||
			(old.Phase != "" && old.Phase != card.Phase) ||
			card.LastExecutionEvent < old.LastExecutionEvent || card.LastUsageEvent < old.LastUsageEvent ||
			(card.LastExecutionEvent == old.LastExecutionEvent && card.LastUsageEvent == old.LastUsageEvent) ||
			card.Finished || card.WaitingForInput || !card.CardOnly || !card.Heartbeat || next.Text != "" ||
			next.ExecutionTaskID == "" || previous.ExecutionTaskID != "" && previous.ExecutionTaskID != next.ExecutionTaskID {
			return nil
		}
		switch card.Phase {
		case "running", "reviewing", "merging":
		default:
			return nil
		}
		anchor, err := readOutboxTx(tx, card.Anchor)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !CardPatchRootEligible(anchor, EffectiveCardPatchRoot(next, item.RootMessageID, ""), true, item.IssueKey) {
			return nil
		}
		current, err := executionTaskStillBound(tx, item, next.ExecutionTaskID)
		if err != nil || !current {
			return err
		}
		added, err := enqueueOutboxTx(tx, item, s.now())
		if err != nil || !added {
			return err
		}
		row, err := readOutboxTx(tx, item.Key)
		nextID = row.ID
		return err
	})
	return nextID, err
}

func executionTaskStillBound(tx *Tx, item Outbox, taskID string) (bool, error) {
	binding, err := readBindingTx(tx, item.IssueKey)
	if errors.Is(err, ErrNotFound) {
		return true, nil // legacy anchors can predate the task link
	}
	if err != nil {
		return false, err
	}
	return (binding.TaskID == "" || binding.TaskID == taskID) &&
		(binding.Bot == "" || item.Bot == "" || binding.Bot == item.Bot) &&
		(binding.ChatID == "" || item.ChatID == "" || binding.ChatID == item.ChatID) &&
		(binding.ThreadID == "" || item.ThreadID == "" || binding.ThreadID == item.ThreadID) &&
		(binding.RootMessageID == "" || item.RootMessageID == "" || binding.RootMessageID == item.RootMessageID), nil
}

// EnqueueExecutionResume atomically opens the coalesced heartbeat burst's
// fresh anchor (issue #417): the same stale-window and binding guards as
// EnqueueExecutionHeartbeat apply — a concurrently queued lifecycle snapshot
// invalidates the resume, a changed task binding refuses it — and the row is
// only inserted when the window was still current. It returns the new row id
// for the caller's baseID continuity, or 0 when the window went stale. The
// item must already carry the full snapshot with Anchor == Key, Heartbeat
// cleared and the phase still active: the app ignores anchor creates marked
// as heartbeats.
func (s *Store) EnqueueExecutionResume(ctx context.Context, firstAnchor string, baseID int, item Outbox) (int, error) {
	var nextID int
	err := s.Change(ctx, func(tx *Tx) error {
		nextID = 0
		latest, err := scanOutbox(tx.QueryRow(latestExecutionCardQuery, firstAnchor, firstAnchor+"/", firstAnchor+"0"))
		if errors.Is(err, ErrNotFound) || (err == nil && latest.ID != baseID) {
			return nil // stale window: a newer snapshot already exists
		}
		if err != nil {
			return err
		}
		// The item is an anchor creation (Key == Anchor), not an update row,
		// so the shape is validated directly instead of through the PATCH
		// row decoder.
		var next OutboundPayload
		if err := json.Unmarshal(item.Payload, &next); err != nil {
			return err
		}
		var previous OutboundPayload
		if err := json.Unmarshal(latest.Payload, &previous); err != nil {
			return err
		}
		card := next.IntakeCard
		old := previous.IntakeCard
		if old == nil || card == nil || card.Anchor != item.Key ||
			old.Finished || old.WaitingForInput || card.Finished || card.WaitingForInput ||
			!card.CardOnly || card.Heartbeat || card.LastExecutionEvent < old.LastExecutionEvent ||
			card.LastUsageEvent < old.LastUsageEvent || next.ExecutionTaskID == "" ||
			(previous.ExecutionTaskID != "" && previous.ExecutionTaskID != next.ExecutionTaskID) {
			return nil
		}
		switch card.Phase {
		case "running", "reviewing", "merging":
		default:
			return nil
		}
		current, err := executionTaskStillBound(tx, item, next.ExecutionTaskID)
		if err != nil {
			return err
		}
		if !current {
			return nil // the task moved bindings; the window retries instead
		}
		added, err := enqueueOutboxTx(tx, item, s.now())
		if err != nil {
			return err
		}
		if !added {
			return nil // the resume anchor already exists; drop the window
		}
		row, err := readOutboxTx(tx, item.Key)
		if err != nil {
			return err
		}
		nextID = row.ID
		return nil
	})
	return nextID, err
}

// LatestExecutionUsageCheckpoint finds the newest usage checkpoint row
// (issue #395) in the caller's dedicated namespace: the latest inserted
// key from baseKey+"/" through baseKey+"0" — the same bounded key ordering
// the execution card progress uses. A namespace without checkpoints is
// ErrNotFound.
func (s *Store) LatestExecutionUsageCheckpoint(ctx context.Context, baseKey string) (Outbox, error) {
	return scanOutbox(s.db.QueryRowContext(ctx, "SELECT "+outboxColumns+" FROM outbox "+
		"WHERE key >= ? AND key < ? ORDER BY id DESC LIMIT 1",
		baseKey+"/", baseKey+"0"))
}

// effectiveOutboxScopeTx resolves a row's effective recipient and binding
// root inside the transaction. The recipient follows the PendingOutbox rule
// (a non-empty binding for the row's issue wins over the raw columns);
// storage errors propagate.
func effectiveOutboxScopeTx(tx *Tx, item Outbox) (bot, chat, bindRoot string, err error) {
	bot, chat = item.Bot, item.ChatID
	if item.IssueKey != "" {
		binding, err := readBindingTx(tx, item.IssueKey)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return "", "", "", err
		}
		if binding.Bot != "" {
			return binding.Bot, binding.ChatID, binding.RootMessageID, nil
		}
	}
	return bot, chat, "", nil
}

const newerOutboxInRecipient = " FROM outbox o LEFT JOIN thread_bindings b ON b.issue_key = o.issue_key" +
	" WHERE o.id > ? AND COALESCE(NULLIF(b.bot,''),o.bot) = ?" +
	" AND (CASE WHEN COALESCE(b.bot,'') != '' THEN b.chat_id ELSE o.chat_id END) = ?"

// These queries use the same binding root and admission rules as PendingOutbox.
const cardCandidateTopic = ", o.root_message_id, o.issue_key" +
	", CASE WHEN b.bot != '' THEN COALESCE(b.root_message_id,'') ELSE '' END"
const pendingOutboxSelectable = "(o.root = 1 OR o.issue_key = ''" +
	" OR ((o.root_message_id != '' OR b.root_message_id != '')" +
	" AND ((o.bot = '' AND o.chat_id = '') OR (b.bot != '' AND b.chat_id != ''))))"

// HasNewerExecutionCardUpdate checks for a newer snapshot eligible for
// coalescing. item carries the effective recipient from PendingOutbox; the
// effective recipient scope is enforced in SQL, so pending candidates with
// blank stored bot/chat inherit their binding. A candidate must decode to a
// valid update row of the same anchor, be deliverable per PendingOutbox
// while pending, and satisfy the anchor row's root eligibility and the
// current row's effective topic root.
func (s *Store) HasNewerExecutionCardUpdate(ctx context.Context, item Outbox, anchor Outbox, currentRoot string) (bool, error) {
	return hasNewerExecutionCardUpdate(func(query string, args ...any) (*sql.Rows, error) {
		return s.db.QueryContext(ctx, query, args...)
	}, item, anchor, currentRoot)
}

func hasNewerExecutionCardUpdate(query func(string, ...any) (*sql.Rows, error), item Outbox, anchor Outbox, currentRoot string) (bool, error) {
	rows, err := query("SELECT o.key, o.payload"+cardCandidateTopic+newerOutboxInRecipient+
		" AND o.key >= ? AND o.key < ?"+
		" AND (o.status != ? OR "+pendingOutboxSelectable+")",
		item.ID, item.Bot, item.ChatID, anchor.Key+executionCardUpdateInfix, anchor.Key+"/update0", OutboxPending)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var candidate Outbox
		var bindRoot string
		if err := rows.Scan(&candidate.Key, &candidate.Payload, &candidate.RootMessageID,
			&candidate.IssueKey, &bindRoot); err != nil {
			return false, err
		}
		p, err := decodeCardPatchUpdate(candidate, candidate.Key)
		if err != nil || p.IntakeCard.Anchor != anchor.Key {
			continue
		}
		candRoot := EffectiveCardPatchRoot(p, candidate.RootMessageID, bindRoot)
		if candRoot != currentRoot || !CardPatchRootEligible(anchor, candRoot, true, candidate.IssueKey) {
			continue
		}
		return true, nil
	}
	return false, rows.Err()
}

// executionPatchCoveredTx reports whether an execution progress-card row's
// anchored card no longer sits at the topic bottom: a newer visible
// non-progress message was observed after the anchor's dispatch baseline.
// It decides nothing else — the caller classifies the row (bottom
// replacement for finals and accepted replies, wait for plain progress).
// Ordinary Intake rows and already-claimed or parked rows are out of
// scope.
func executionPatchCoveredTx(tx *Tx, item Outbox, p OutboundPayload) (bool, error) {
	card := p.IntakeCard
	if card == nil || !strings.HasPrefix(card.Anchor, executionCardAnchorPrefix) {
		return false, nil
	}
	anchor, err := readOutboxTx(tx, card.Anchor)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	bot, chat, bindRoot, err := effectiveOutboxScopeTx(tx, item)
	if err != nil {
		return false, err
	}
	root := EffectiveCardPatchRoot(p, item.RootMessageID, bindRoot)
	return topicVisibleBelow(tx.ctx, tx, bot, chat, root, item.ThreadID, anchor.MessageID, anchor)
}

// latestExecutionRowIDTx returns the outbox id of the newest row in the
// execution-card namespace of firstAnchor (the anchor itself, its resume
// cards and their updates), or 0 when the namespace is empty. The range is
// the same bounded key span LatestExecutionCardProgress uses.
func latestExecutionRowIDTx(tx *Tx, firstAnchor string) (int, error) {
	var id int
	err := tx.QueryRow("SELECT id FROM outbox"+
		" WHERE key=? OR (key >= ? AND key < ?) ORDER BY id DESC LIMIT 1",
		firstAnchor, firstAnchor+"/", firstAnchor+"0").Scan(&id)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return id, nil
}

// replaceCoveredCardPatchTx converts a covered final or accepted-reply
// patch row into an idempotent bottom-card create (issue #417 review): the
// row's exact snapshot — final state, queued phase and reply step, reply
// marker for same-card continuation — is re-anchored to
// <firstAnchor>/resume/<row id>, a key derived from the covered row's own
// identity so delivery retries insert-or-hit the same row and can never
// duplicate. It reports whether the replacement was inserted; when the
// resume row already exists the caller's supersession completes the covered
// row unchanged and the earlier replacement still delivers the state.
func replaceCoveredCardPatchTx(tx *Tx, item Outbox, p OutboundPayload, now time.Time) (bool, error) {
	firstAnchor, _, _ := strings.Cut(p.IntakeCard.Anchor, "/resume/")
	newKey := fmt.Sprintf("%s/resume/%d", firstAnchor, item.ID)
	card := *p.IntakeCard
	card.Anchor = newKey
	card.Heartbeat = false
	encoded, err := setPayloadField(item.Payload, intakeCardMarker, card)
	if err != nil {
		return false, fmt.Errorf("%w: covered card patch %s replacement refused: %v", ErrConflict, item.Key, err)
	}
	replacement := Outbox{
		Key: newKey, Bot: item.Bot, ChatID: item.ChatID, ThreadID: item.ThreadID,
		RootMessageID: item.RootMessageID, IssueKey: item.IssueKey, Payload: encoded,
	}
	// Insert-or-hit: a retried delivery finds the earlier replacement and
	// never creates a second bottom card.
	added, err := enqueueOutboxTx(tx, replacement, now)
	if err != nil {
		return false, err
	}
	return added, nil
}

// supersedingCardEvidence is the supersession probe the PATCH checkpoint
// transaction runs on a first claim: strictly newer rows (id >) in the same
// effective recipient scope (PendingOutbox rule — binding wins over raw
// columns; an empty effective scope never wildcard-matches) carrying
// evidence for the exact durable target: a confirmed receipt (sent with
// message_id = target) or a journaled checkpoint (pending/parked with the
// decoded marker = target). A sent row with an empty receipt — a definite
// rejection kept its old marker — is never evidence. Candidates are narrowed
// by id, recipient, and the receipt or marker name, must share the current
// row's effective topic root, and — when the durable anchor row exists —
// must also satisfy its root eligibility, including the same-issue
// exception for an execution anchor with a blank root.
func supersedingCardEvidence(tx *Tx, item Outbox, p OutboundPayload, anchor, target string) (string, bool, error) {
	if anchor == "" || strings.TrimSpace(target) == "" {
		return "", false, nil
	}
	effBot, effChat, bindRoot, err := effectiveOutboxScopeTx(tx, item)
	if err != nil {
		return "", false, err
	}
	if effBot == "" || effChat == "" {
		// No effective recipient identity: a scoped match is impossible and
		// a wildcard would be unsound.
		return "", false, nil
	}
	currentRoot := EffectiveCardPatchRoot(p, item.RootMessageID, bindRoot)
	execution := strings.HasPrefix(anchor, executionCardAnchorPrefix)
	anchorRow, err := readOutboxTx(tx, anchor)
	anchorFound := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", false, err
	}
	rows, err := tx.Query(
		"SELECT o.key, o.status, o.payload"+cardCandidateTopic+newerOutboxInRecipient+
			" AND ((o.status=? AND o.message_id=?)"+
			" OR (o.status IN (?,?) AND instr(CAST(o.payload AS TEXT), ?) > 0))",
		item.ID, effBot, effChat, OutboxSent, target, OutboxPending, OutboxParked,
		`"`+executionCardPatchMarker+`"`)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var candidate Outbox
		var candBindRoot string
		if err := rows.Scan(&candidate.Key, &candidate.Status, &candidate.Payload,
			&candidate.RootMessageID, &candidate.IssueKey, &candBindRoot); err != nil {
			return "", false, err
		}
		cp, err := decodeCardPatchUpdate(candidate, candidate.Key)
		if err != nil || cp.IntakeCard.Anchor != anchor {
			continue
		}
		candRoot := EffectiveCardPatchRoot(cp, candidate.RootMessageID, candBindRoot)
		if candRoot != currentRoot {
			continue
		}
		if anchorFound && !CardPatchRootEligible(anchorRow, candRoot, execution, candidate.IssueKey) {
			continue
		}
		if candidate.Status == OutboxSent {
			return supersededByReceipt, true, nil
		}
		if cp.ExecutionCardPatchMessageID == target {
			return supersededByJournal, true, nil
		}
	}
	return "", false, rows.Err()
}

func readOutboxTx(tx *Tx, key string) (Outbox, error) {
	return scanOutbox(tx.QueryRow("SELECT "+outboxColumns+" FROM outbox WHERE key=?", key))
}

// enqueueOutboxTx inserts an outbox item unless its stable semantic key
// already exists; duplicates are silently ignored and reported as false.
func enqueueOutboxTx(tx *Tx, item Outbox, now time.Time) (bool, error) {
	if item.Key == "" {
		return false, errors.New("outbox item requires a stable semantic key")
	}
	if item.IssueKey != "" {
		canonical, err := canonicalIssueKey(item.IssueKey)
		if err != nil {
			return false, fmt.Errorf("enqueue outbox %s: %v", item.Key, err)
		}
		item.IssueKey = canonical
	}
	var seen int
	if err := tx.QueryRow("SELECT COUNT(*) FROM outbox WHERE key=?", item.Key).Scan(&seen); err != nil {
		return false, err
	}
	if seen > 0 {
		return false, nil
	}
	payload := item.Payload
	if payload == nil {
		payload = []byte{}
	}
	_, err := tx.Exec(
		"INSERT INTO outbox (key,bot,chat_id,thread_id,root_message_id,issue_key,message_id,payload,root,"+
			"status,first_attempt_at,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
		item.Key, item.Bot, item.ChatID, item.ThreadID, item.RootMessageID, item.IssueKey,
		item.MessageID, payload, boolInt(item.Root), OutboxPending, 0, ms(now))
	return err == nil, err
}

// EnqueueOutbox durably queues a Feishu send. Items are deduplicated by
// their stable semantic key; re-enqueueing the same key returns false.
func (s *Store) EnqueueOutbox(ctx context.Context, item Outbox) (bool, error) {
	if item.Key == "" {
		return false, errors.New("outbox item requires a stable semantic key")
	}
	enqueued := false
	err := s.Change(ctx, func(tx *Tx) error {
		inserted, err := enqueueOutboxTx(tx, item, s.now())
		enqueued = inserted
		return err
	})
	return enqueued, err
}

// EnqueueExecutionUsageCheckpoint durably records one usage checkpoint
// (issue #395) in the caller's dedicated key namespace. The row inserts
// through the shared stable-key dedupe and is marked sent in the same
// transaction, so the checkpoint never becomes an eligible Feishu send and
// never re-delivers: it is durable fold state for the execution card, not
// an outbox notification. Re-enqueueing the same key returns false and
// leaves the committed row untouched.
func (s *Store) EnqueueExecutionUsageCheckpoint(ctx context.Context, item Outbox) (bool, error) {
	inserted := false
	err := s.Change(ctx, func(tx *Tx) error {
		ok, err := enqueueOutboxTx(tx, item, s.now())
		if err != nil || !ok {
			inserted = ok
			return err
		}
		result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?",
			OutboxSent, item.Key, OutboxPending)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("%w: usage checkpoint %s vanished concurrently", ErrConflict, item.Key)
		}
		inserted = true
		return nil
	})
	return inserted, err
}

// EnqueueMessageReceipt acknowledges an admitted human message. The key is
// independent of intake or task state, so both routing paths deduplicate.
func (s *Store) EnqueueMessageReceipt(ctx context.Context, bot, chatID, messageID string) error {
	if messageID == "" {
		return nil
	}
	payload, err := json.Marshal(OutboundPayload{Reaction: "OK", ReplyTo: messageID})
	if err != nil {
		return err
	}
	_, err = s.EnqueueOutbox(ctx, Outbox{
		Key: "react:receipt:" + bot + ":" + messageID,
		Bot: bot, ChatID: chatID, Payload: payload,
	})
	return err
}

// PendingOutbox returns eligible pending outbox items in insertion order
// with the thread/root locator auto-filled from the issue binding. The
// eligibility filter is applied before LIMIT via a joined query so blocked
// old rows cannot starve unrelated items. Root records and non-issue items
// have no reply dependency. An issue-specific reply (regardless of whether an
// explicit bot/chat is set) requires an effective reply root — the item's
// own root message id or the binding's — and its recipient scope is
// enforced from the established binding.
func (s *Store) PendingOutbox(ctx context.Context, limit int) ([]Outbox, error) {
	if limit <= 0 {
		return nil, errors.New("limit must be positive")
	}
	now := s.now()
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+outboxPrefix("o.", outboxColumns)+", b.bot, b.chat_id, b.root_message_id, b.thread_id"+
			" FROM outbox o LEFT JOIN thread_bindings b ON b.issue_key = o.issue_key"+
			" WHERE o.status = ?"+
			" AND "+pendingOutboxSelectable+
			" AND "+pendingOutboxAttentionReady+
			" AND "+pendingExecutionHeartbeatReady+
			" ORDER BY o.id LIMIT ?",
		OutboxPending, ms(now), ms(now.Add(-outboxRetryDeadline)), ms(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		var bindBot, bindChat, bindRoot, bindThread string
		item, err := scanOutboxExtra(rows, &bindBot, &bindChat, &bindRoot, &bindThread)
		if err != nil {
			return nil, err
		}
		if item.IssueKey != "" && bindBot != "" {
			// Enforce the established recipient scope and fill missing
			// locators from the binding.
			item.Bot = bindBot
			item.ChatID = bindChat
			if item.RootMessageID == "" {
				item.RootMessageID = bindRoot
			}
			if item.ThreadID == "" {
				item.ThreadID = bindThread
			}
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

const pendingExecutionHeartbeatReady = `CASE WHEN o.key GLOB 'execution-card:*' AND json_valid(CAST(o.payload AS TEXT)) THEN
	COALESCE(json_extract(CAST(o.payload AS TEXT), '$.execution_heartbeat_not_before_ms'), 0) <= ?
	ELSE true END`

// BeginOutbox durably marks the start of a Feishu send attempt for the
// item's first attempt and reports eligibility. It returns false when the
// item is not pending. Expired attempts and oversized preflight proof park
// locally without another Feishu write.
func (s *Store) BeginOutbox(ctx context.Context, key string) (bool, error) {
	eligible := false
	err := s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return nil
		}
		now := s.now()
		expired := !item.FirstAttemptAt.IsZero() && now.Sub(item.FirstAttemptAt) >= outboxRetryDeadline
		if expired || item.PreflightProofOversized() {
			_, err := tx.Exec(
				"UPDATE outbox SET status=? WHERE key=? AND status=?",
				OutboxParked, key, OutboxPending)
			return err
		}
		var p OutboundPayload
		if recognizedIntakeAnchor(key) && json.Unmarshal(item.Payload, &p) == nil &&
			intakeProgress(p) && p.IntakeCard.Anchor == key {
			final, err := intakeAnchorFinalExists(tx, item, p, "")
			if err != nil {
				return err
			}
			if final {
				if !item.FirstAttemptAt.IsZero() {
					// A prior create attempt may have landed without an ID.
					// Preserve it for inspection and never replay it after finalization.
					_, err := tx.Exec("UPDATE outbox SET status=? WHERE key=?", OutboxParked, key)
					return err
				}
				_, err := tx.Exec("UPDATE outbox SET status=?, payload=json_set(CAST(payload AS TEXT),"+
					" '$.intake_create_skipped', json('true')) WHERE key=?", OutboxSent, key)
				return err
			}
			blocked, err := olderIntakeClosurePending(tx, item)
			if err != nil || blocked {
				return err
			}
		}
		if item.FirstAttemptAt.IsZero() {
			if _, err := tx.Exec(
				"UPDATE outbox SET first_attempt_at=? WHERE key=? AND status=?",
				ms(now), key, OutboxPending); err != nil {
				return err
			}
		}
		eligible = true
		return nil
	})
	return eligible, err
}

// stampPayloadMarker adds marker under executionCardPatchMarker to the
// payload's top-level JSON object. Nested values stay json.RawMessage, so
// unknown keys and number literals from older producers survive byte-exact.
func stampPayloadMarker(payload []byte, marker string) ([]byte, error) {
	return setPayloadField(payload, executionCardPatchMarker, marker)
}

// setPayloadField keeps the other top-level JSON values byte-exact.
func setPayloadField(payload []byte, key string, value any) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	fields[key] = encoded
	return json.Marshal(fields)
}

// heartbeatCooldown looks across the task's resumed anchors. Every claim
// counts, including a definite refusal and an uncertain dispatch.
func heartbeatCooldown(tx *Tx, p OutboundPayload) (int64, error) {
	firstAnchor, _, _ := strings.Cut(p.IntakeCard.Anchor, "/resume/")
	var last int64
	err := tx.QueryRow(`SELECT COALESCE(MAX(CASE WHEN json_valid(CAST(payload AS TEXT)) THEN
		CASE WHEN json_extract(CAST(payload AS TEXT), '$.execution_task_id') = ?
		THEN json_extract(CAST(payload AS TEXT), '$.execution_heartbeat_dispatch_ms') END END), 0)
		FROM outbox WHERE key >= ? AND key < ?`,
		p.ExecutionTaskID, firstAnchor+"/", firstAnchor+"0").Scan(&last)
	if last == 0 || err != nil {
		return 0, err
	}
	return last + ExecutionHeartbeatInterval.Milliseconds(), nil
}

// removePayloadKeys removes the named top-level keys from the payload's
// JSON object. Nested values stay json.RawMessage, so unknown keys and
// number literals from older producers survive byte-exact.
func removePayloadKeys(payload []byte, keys ...string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	for _, k := range keys {
		delete(fields, k)
	}
	return json.Marshal(fields)
}

// replacePayloadText sets the top-level text key to text, preserving every
// other key byte-exact: nested values stay json.RawMessage, so unknown keys
// and number literals from older producers survive.
func replacePayloadText(payload []byte, text string) ([]byte, error) {
	return setPayloadField(payload, textMarker, text)
}

const intakeCardKeyPrefix = "notice:intake:"
const intakeCardClosurePhase = "intake:close"

// mergedExecutionCardPhase is the terminal daemon state whose execution
// card renders the compact merged layout. It is the only CardOnly snapshot
// the definite-rejection text fallback may convert (issue #395).
const mergedExecutionCardPhase = "merged"

// MergedExecutionCardFallback checks the stored payload shape for the
// definite-rejection fallback. Hydrated history can enrich the rendering
// after eligibility has been established.
func (p OutboundPayload) MergedExecutionCardFallback() bool {
	card := p.IntakeCard
	if card == nil || p.Text == "" || p.ExecutionTaskID == "" || len(card.RunUsage) == 0 {
		return false
	}
	return card.Finished && card.CardOnly && !card.WaitingForInput &&
		card.Phase == mergedExecutionCardPhase &&
		strings.HasPrefix(card.Anchor, executionCardAnchorPrefix)
}

// The dedicated recovery key permits one closure opportunity per anchor.
const (
	intakeRecoveryCloseSuffix       = "/recovery-close"
	intakeLegacyRecoveryCloseSuffix = "/superseded"
)

func intakeProgress(p OutboundPayload) bool {
	card := p.IntakeCard
	return card != nil && recognizedIntakeAnchor(card.Anchor) && card.Phase == "intake" &&
		!card.Finished && !card.WaitingForInput
}

// Keep these guarded expressions identical in the queries and indexes. TEXT
// matches the affinity of the anchor key and root message ID columns, so
// SQLite can seek on the indexed expressions when comparing to those columns.
const (
	intakeCardAnchorExpr  = `CAST(CASE WHEN json_valid(payload) THEN json_extract(payload,'$.intake_card.anchor') END AS TEXT)`
	intakeFinalAnchorExpr = `CAST(CASE WHEN json_valid(payload) THEN json_extract(payload,'$.intake_final_anchor') END AS TEXT)`
	intakeReplyToExpr     = `CAST(CASE WHEN json_valid(payload) THEN json_extract(payload,'$.reply_to') END AS TEXT)`
)

const intakeEvidenceScope = ` AND bot=a.bot AND chat_id=a.chat_id AND ` + intakeReplyToExpr + `=a.root_message_id`

// Probe both anchors independently. Legacy mixed payloads can carry
// different values for the card anchor and the plain-text final marker.
// NOT INDEXED keeps SQLite on the matching row IDs even when the evidence
// predicates include status.
const intakeEvidenceCandidates = `SELECT 1 FROM outbox f NOT INDEXED WHERE f.key<>a.key AND f.id IN (
	SELECT id FROM outbox WHERE ` + intakeCardAnchorExpr + `=a.key` + intakeEvidenceScope + `
	UNION ALL
	SELECT id FROM outbox WHERE ` + intakeFinalAnchorExpr + `=a.key` + intakeEvidenceScope + `)`

const intakeFinishedCard = `CASE WHEN json_valid(f.payload) THEN
	json_extract(f.payload,'$.intake_card.anchor')=a.key AND
	json_extract(f.payload,'$.intake_card.finished')=1 END`

// Local finalization also survives conversion to a plain text reply.
const intakeFinalForAnchor = `(` + intakeFinishedCard + ` OR
	CASE WHEN json_valid(f.payload) THEN
		json_extract(f.payload,'$.intake_final_anchor')=a.key END)`

const intakeFinalPending = intakeFinishedCard + ` AND f.status='pending' AND
	CASE WHEN json_valid(f.payload) THEN
		coalesce(json_extract(f.payload,'$.execution_card_patch_message_id'),'')='' END`

// A sent row with an empty receipt is local-only, even when a legacy
// rejection left the journaled target in its payload.
const intakeFinalConfirmed = intakeFinishedCard + ` AND f.status='sent' AND
	a.message_id<>'' AND f.message_id=a.message_id`

const intakePatchAmbiguous = `f.status IN ('pending','parked') AND
	a.message_id<>'' AND CASE WHEN json_valid(f.payload) THEN
		json_extract(f.payload,'$.intake_card.anchor')=a.key AND
		json_extract(f.payload,'$.execution_card_patch_message_id')=a.message_id END`

const intakeFinalDelivery = `((` + intakeFinalPending + `) OR (` + intakeFinalConfirmed +
	`) OR (` + intakeFinishedCard + ` AND ` + intakePatchAmbiguous + `))`

// A confirmed ordinary analysis failure closes its round. The key carries
// the round so existing receipts can remain immutable when analysis retries.
const intakeFailureBase = `(substr(a.key,1,instr(a.key,':card:')-1)||':analysis-retry:'||
	substr(a.key,instr(a.key,':card:')+6))`
const intakeFailureRoundText = `substr(f.key,length(` + intakeFailureBase + `)+10)`
const intakeFailureRound = `CASE WHEN json_valid(f.payload) THEN
	CASE WHEN json_extract(f.payload,'$.intake_card.finished')=1 AND
		json_extract(f.payload,'$.intake_card.anchor')=a.key AND
		coalesce(json_extract(f.payload,'$.intake_card.phase'),'')='' AND
		coalesce(json_extract(f.payload,'$.intake_card.card_only'),0)=0 AND
		coalesce(json_extract(f.payload,'$.execution_card_patch_message_id'),a.message_id) IN ('',a.message_id) THEN
		CASE WHEN f.key=` + intakeFailureBase + ` THEN 1
			WHEN substr(f.key,1,length(` + intakeFailureBase + `)+9)=` + intakeFailureBase + `||'/attempt/'
				AND ` + intakeFailureRoundText + `=CAST(CAST(` + intakeFailureRoundText + ` AS INTEGER) AS TEXT)
				AND CAST(` + intakeFailureRoundText + ` AS INTEGER)>=2
			THEN CAST(` + intakeFailureRoundText + ` AS INTEGER)
			ELSE 0 END
		ELSE 0 END ELSE 0 END`

// An unclaimed retry snapshot or one with a real delivery/checkpoint keeps
// a reopened card visible to the startup/abandonment sweep.
const intakeRetryUpdateSuffix = `substr(r.key,length(a.key)+17)`
const intakeRetryUpdateRound = `substr(` + intakeRetryUpdateSuffix + `,1,instr(` + intakeRetryUpdateSuffix + `,'/')-1)`
const intakeReopenedAfterFinal = `(` + intakeFinalConfirmed + ` AND ` + intakeFailureRound + `>0 AND EXISTS (
	SELECT 1 FROM outbox r WHERE r.id>f.id AND r.bot=a.bot AND r.chat_id=a.chat_id
	AND r.key>=a.key||'/update/attempt/' AND r.key<a.key||'/update/attempt0'
	AND ` + intakeRetryUpdateRound + `=CAST(CAST(` + intakeRetryUpdateRound + ` AS INTEGER) AS TEXT)
	AND CAST(` + intakeRetryUpdateRound + ` AS INTEGER)>` + intakeFailureRound + `
	AND CASE WHEN json_valid(r.payload) THEN
		json_extract(r.payload,'$.intake_card.anchor')=a.key AND
		json_extract(r.payload,'$.reply_to')=a.root_message_id AND
		json_extract(r.payload,'$.intake_card.phase')='intake' AND
		coalesce(json_extract(r.payload,'$.intake_card.finished'),0)=0 AND
		coalesce(json_extract(r.payload,'$.intake_card.waiting_for_input'),0)=0 AND
		(r.status='pending' OR (a.message_id<>'' AND
			((r.status='sent' AND r.message_id=a.message_id) OR
			 (r.status='parked' AND json_extract(r.payload,'$.execution_card_patch_message_id')=a.message_id))))
	END))`

// A finished recovery payload consumes the automatic closure opportunity
// even after local completion with an empty receipt. The phase identifies
// legacy recovery rows that share the /superseded suffix with business finals.
const intakeRecoveryCloseRow = `CASE WHEN json_valid(f.payload) THEN
	f.key IN (a.key||'` + intakeLegacyRecoveryCloseSuffix + `', a.key||'` + intakeRecoveryCloseSuffix + `') AND
	json_extract(f.payload,'$.intake_card.anchor')=a.key AND
	json_extract(f.payload,'$.intake_card.finished')=1 AND
	json_extract(f.payload,'$.intake_card.phase')='` + intakeCardClosurePhase + `' END`

const intakeProgressAnchor = `CASE WHEN json_valid(a.payload) THEN
	json_extract(a.payload,'$.intake_card.anchor')=a.key AND
	json_extract(a.payload,'$.intake_card.phase')='intake' AND
	coalesce(json_extract(a.payload,'$.intake_card.finished'),0)=0 AND
	coalesce(json_extract(a.payload,'$.intake_card.waiting_for_input'),0)=0 AND
	json_extract(a.payload,'$.reply_to')=a.root_message_id
	END`

var closeIntakeCardsSQL = "SELECT " + outboxPrefix("a.", outboxColumns) +
	" FROM outbox a WHERE a.key>=? AND a.key<? AND a.key<>? AND " + intakeProgressAnchor +
	" AND NOT EXISTS (" + intakeEvidenceCandidates +
	" AND ((" + intakeFinalDelivery + " AND NOT " + intakeReopenedAfterFinal + ") OR (" + intakeRecoveryCloseRow + "))) ORDER BY a.id"

// CloseIntakeCards stages an outbox final for each abandoned progress anchor.
// An empty intakeID is the startup sweep across all sessions, even terminal
// sessions and collecting sessions without unhandled messages. An ambiguous
// progress PATCH does not finalize the anchor locally. The recovery row does,
// and its dispatch gate checks the outstanding claim before any PATCH.
func (s *Store) CloseIntakeCards(ctx context.Context, intakeID, keepThrough, text string) error {
	prefix := intakeCardKeyPrefix
	if intakeID != "" {
		prefix += intakeID + ":card:"
	}
	keep := prefix + keepThrough
	return s.Change(ctx, func(tx *Tx) error {
		rows, err := tx.Query(closeIntakeCardsSQL, prefix, prefix[:len(prefix)-1]+";", keep)
		if err != nil {
			return err
		}
		var anchors []Outbox
		for rows.Next() {
			item, err := scanOutbox(rows)
			if err != nil {
				rows.Close()
				return err
			}
			if recognizedIntakeAnchor(item.Key) {
				anchors = append(anchors, item)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, anchor := range anchors {
			payload, err := json.Marshal(OutboundPayload{
				ReplyTo: anchor.RootMessageID, Text: text,
				IntakeCard: &IntakeCard{Anchor: anchor.Key, Finished: true, CardOnly: true, Phase: intakeCardClosurePhase},
			})
			if err != nil {
				return err
			}
			_, err = enqueueOutboxTx(tx, Outbox{
				Key: anchor.Key + intakeRecoveryCloseSuffix, Bot: anchor.Bot, ChatID: anchor.ChatID,
				ThreadID: anchor.ThreadID, RootMessageID: anchor.RootMessageID, Payload: payload,
			}, s.now())
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func intakeAnchorFinalExists(tx *Tx, item Outbox, p OutboundPayload, condition string, args ...any) (bool, error) {
	if condition != "" {
		condition = " AND " + condition
	}
	return intakeAnchorEvidenceExists(tx, item, p, intakeFinalForAnchor+condition, args...)
}

func intakeAnchorEvidenceSQL(evidence string) string {
	return "SELECT EXISTS (SELECT 1 FROM outbox a WHERE a.key=? AND a.bot=? AND a.chat_id=? AND a.root_message_id=?" +
		" AND EXISTS (" + intakeEvidenceCandidates + " AND " + evidence + "))"
}

func intakeAnchorEvidenceExists(tx *Tx, item Outbox, p OutboundPayload, evidence string, args ...any) (bool, error) {
	scope := []any{p.IntakeCard.Anchor, item.Bot, item.ChatID, p.ReplyTo}
	var exists bool
	err := tx.QueryRow(intakeAnchorEvidenceSQL(evidence), append(scope, args...)...).Scan(&exists)
	return exists, err
}

// The unary + keeps SQLite on the anchor key range for the older rows.
const olderIntakeClosurePendingSQL = "SELECT EXISTS (SELECT 1 FROM outbox a" +
	" WHERE a.key>=? AND a.key<? AND a.id<? AND a.bot=? AND a.chat_id=? AND a.root_message_id=? AND " +
	intakeProgressAnchor + " AND +a.status=? AND trim(a.message_id)<>''" +
	" AND EXISTS (" + intakeEvidenceCandidates + " AND " + intakeFinalForAnchor +
	" AND f.status=? AND CASE WHEN json_valid(f.payload) THEN json_extract(f.payload,'$.intake_card.finished')=1 AND" +
	" coalesce(json_extract(f.payload,'$.execution_card_patch_message_id'),'')='' END))"

// A newer card can wait behind the older card's first closure dispatch.
// The analysis and its substantive final remain independent of this gate.
func olderIntakeClosurePending(tx *Tx, item Outbox) (bool, error) {
	id, _, _ := strings.Cut(item.Key, ":card:")
	prefix := id + ":card:"
	var exists bool
	err := tx.QueryRow(olderIntakeClosurePendingSQL,
		prefix, id+":card;", item.ID, item.Bot, item.ChatID, item.RootMessageID, OutboxSent, OutboxPending).Scan(&exists)
	return exists, err
}

// recognizedIntakeAnchor reports whether anchor matches the production
// Intake anchor shape notice:intake:<id>:card:<through> written by
// intakeCardKey in internal/intake/runner.go, with non-empty components.
func recognizedIntakeAnchor(anchor string) bool {
	rest, ok := strings.CutPrefix(anchor, intakeCardKeyPrefix)
	if !ok {
		return false
	}
	id, through, ok := strings.Cut(rest, ":card:")
	return ok && id != "" && through != ""
}

func intakeRetryRound(key, anchor string) (int, bool) {
	if suffix, ok := strings.CutPrefix(key, anchor+"/update/attempt/"); ok {
		round, seq, ok := strings.Cut(suffix, "/")
		if n, err := strconv.Atoi(round); ok && err == nil && n >= 2 && strconv.Itoa(n) == round {
			if update, err := strconv.Atoi(seq); err == nil && update >= 0 && strconv.Itoa(update) == seq {
				return n, true
			}
		}
	}
	id, through, _ := strings.Cut(anchor, ":card:")
	suffix, ok := strings.CutPrefix(key, id+":analysis-retry:"+through+"/attempt/")
	if n, err := strconv.Atoi(suffix); ok && err == nil && n >= 2 && strconv.Itoa(n) == suffix {
		return n, false
	}
	return 0, false
}

func intakePatchSuperseded(tx *Tx, item Outbox, p OutboundPayload) (string, bool, error) {
	card := p.IntakeCard
	if !recognizedIntakeAnchor(card.Anchor) {
		return "", false, nil
	}
	round, retryProgress := intakeRetryRound(item.Key, card.Anchor)
	// Pending or parked claims can still be in flight. A competing Intake
	// snapshot cannot PATCH this target even if its outbox ID is greater.
	// Preflight has its own delivery and parked-proof contract.
	if !isPreflightDeliveryKey(item.Key) {
		hit, err := intakeAnchorEvidenceExists(tx, item, p, "f.key<>? AND "+intakePatchAmbiguous, item.Key)
		if err != nil || hit {
			return "an earlier Intake PATCH needs verification", hit, err
		}
	}
	switch {
	case intakeProgress(p):
		condition := "(f.id<? OR CASE WHEN json_valid(f.payload) THEN json_extract(f.payload,'$.intake_card.phase')=? END)"
		args := []any{item.ID, intakeCardClosurePhase}
		if retryProgress {
			condition += " AND NOT (" + intakeFinalConfirmed + " AND " + intakeFailureRound + " BETWEEN 1 AND ?)"
			args = append(args, round-1)
		}
		hit, err := intakeAnchorFinalExists(tx, item, p, condition, args...)
		return "locally finalized Intake card", hit, err
	case card.Phase == intakeCardClosurePhase:
		hit, err := intakeAnchorEvidenceExists(tx, item, p,
			"f.key<>? AND "+intakeFinalConfirmed+" AND NOT "+intakeReopenedAfterFinal, item.Key)
		if err != nil || hit {
			return "Intake closure already confirmed", hit, err
		}
		pending, err := intakeAnchorEvidenceExists(tx, item, p, "f.key<>? AND "+intakeFinalPending, item.Key)
		if err == nil && pending {
			err = ErrIntakeClosureDeferred
		}
		return "", false, err
	case card.Finished:
		condition := "f.id<? AND " + intakeFinalConfirmed
		args := []any{item.ID}
		id, through, _ := strings.Cut(card.Anchor, ":card:")
		if isPreflightDeliveryKey(item.Key) {
			condition = "f.id<? AND ((" + intakeFinalConfirmed + ") OR (" + intakeFinishedCard + " AND " + intakePatchAmbiguous + "))"
		} else if round > 0 {
			condition = "((" + condition + " AND NOT (" + intakeFailureRound + " BETWEEN 1 AND ?)) OR (f.id<? AND (" + intakeRecoveryCloseRow + ")))"
			args = append(args, round-1, item.ID)
		} else if !strings.HasPrefix(item.Key, id+":analysis-retry:"+through) {
			// A successful business final can settle a retry even when
			// analysis completed before a retry heartbeat was due.
			condition += " AND " + intakeFailureRound + "=0"
		}
		hit, err := intakeAnchorEvidenceExists(tx, item, p, condition, args...)
		return "earlier Intake final already handled this card", hit, err
	default:
		return "", false, nil
	}
}

// decodeCardPatchUpdate decodes the row's payload and verifies it is a
// progress-card update row a sender may PATCH. Two shapes qualify:
//
//   - execution-card updates: an execution-card: anchor whose row key is
//     exactly <anchor>/update/<event id> (strict guard, unchanged);
//   - Intake progress rows: a recognized Intake anchor
//     (notice:intake:<id>:card:<through>) on any non-anchor row — a suffix
//     of the anchor (<anchor>/update/<n>, <anchor>/<suffix> final rows), a
//     reply key (notice:intake:<id>:reply:<through>) or a promote receipt
//     (notify:<issue>:promoted[n]); see internal/intake/runner.go.
//
// Undecodable, non-card, anchor-keyed or otherwise unrecognized rows are
// ErrConflict; callers check the status and the journaled
// ExecutionCardPatchMessageID themselves.
func decodeCardPatchUpdate(item Outbox, key string) (OutboundPayload, error) {
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		return p, fmt.Errorf("%w: execution card patch %s refused: undecodable payload", ErrConflict, key)
	}
	card := p.IntakeCard
	if card == nil {
		return p, fmt.Errorf("%w: execution card patch %s refused: not a progress card row", ErrConflict, key)
	}
	anchor := card.Anchor
	switch {
	case strings.HasPrefix(anchor, executionCardAnchorPrefix):
		if !strings.HasPrefix(item.Key, anchor+executionCardUpdateInfix) {
			return p, fmt.Errorf("%w: execution card patch %s refused: not an update row of an execution card",
				ErrConflict, key)
		}
	case recognizedIntakeAnchor(anchor):
		if item.Key == anchor {
			return p, fmt.Errorf("%w: execution card patch %s refused: an intake anchor row is sent, not patched",
				ErrConflict, key)
		}
	default:
		return p, fmt.Errorf("%w: execution card patch %s refused: not a progress card update row",
			ErrConflict, key)
	}
	return p, nil
}

// BeginExecutionCardPatch is the durable dispatch checkpoint before a
// progress-card PATCH (execution-card <anchor>/update/ rows and any
// non-anchor row of a recognized Intake anchor alike): in one transaction it
// verifies the pending row, refuses a first claim superseded by a newer
// confirmed receipt or journaled checkpoint in the same effective recipient
// scope and durable target (ErrOutboxSuperseded — converting a stale
// text-bearing final to ordinary text first, committed atomically, so a
// failed conversion stays an ordinary storage failure), and CASes the
// payload marker to the target. Only the first claim returns true; the same
// target re-verifies read-only false; a mismatched target or any missing,
// undecodable, non-card or non-pending row errors out. Status and receipts
// stay untouched; callers must not touch Feishu before this commit. An
// optional fallback replaces the payload text with CardPatchFallback.Text
// inside the same conversion transaction, so the exact rendered fallback
// (final text plus sanitized sections) is what a later ordinary send
// delivers; its History snapshot, or the original IntakeCard of an
// execution anchor, is archived on the converted text row.
func (s *Store) BeginExecutionCardPatch(ctx context.Context, key, messageID string, fallback ...CardPatchFallback) (bool, error) {
	if strings.TrimSpace(messageID) == "" {
		return false, errors.New("execution card patch requires the target feishu message id")
	}
	first := false
	var superseded error
	var deferred bool
	err := s.Change(ctx, func(tx *Tx) error {
		first, superseded, deferred = false, nil, false
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: execution card patch %s refused: status %s", ErrConflict, key, item.Status)
		}
		p, err := decodeCardPatchUpdate(item, key)
		if err != nil {
			return err
		}
		switch p.ExecutionCardPatchMessageID {
		case "":
			// First claim: refuse when a strictly newer snapshot of this
			// anchored card already confirmed or possibly dispatched to the
			// same effective recipient and target — supersession is distinct
			// from an already-claimed re-verify and from any storage error.
			evidence, hit, err := supersedingCardEvidence(tx, item, p, p.IntakeCard.Anchor, messageID)
			if err != nil {
				return err
			}
			card := p.IntakeCard
			if !hit && card.Heartbeat {
				current, err := executionTaskStillBound(tx, item, p.ExecutionTaskID)
				if err != nil {
					return err
				}
				hit, evidence = !current, "execution task binding changed"
			}
			if !hit && card.Heartbeat {
				anchor, err := readOutboxTx(tx, card.Anchor)
				if err != nil {
					return err
				}
				bot, chat, root, err := effectiveOutboxScopeTx(tx, item)
				if err != nil {
					return err
				}
				item.Bot, item.ChatID = bot, chat
				hit, err = hasNewerExecutionCardUpdate(tx.Query, item, anchor, EffectiveCardPatchRoot(p, item.RootMessageID, root))
				if err != nil {
					return err
				}
				evidence = "newer queued execution snapshot"
			}
			if !hit {
				evidence, hit, err = intakePatchSuperseded(tx, item, p)
				if err != nil {
					return err
				}
			}
			// Issue #417: the definitive below-card check runs inside this
			// first-claim transaction, after the effective recipient scope
			// is resolved — a visible topic message admitted while the auth
			// or gate work ran still stops the PATCH here, before any
			// dispatch. Already-claimed or parked rows never reach this
			// branch. Disposition by row class: only the newest execution
			// projection is replaced, and only when it is a final or an
			// accepted reply — its bottom-card create keeps the status and
			// the reply visible below the newer conversation even when no
			// later event arrives, and never regresses a newer queued phase
			// (an older queued ReplyCard row with a running/reviewing/final
			// successor waits; the successor's snapshot already carries the
			// reply step). A covered plain progress or heartbeat checkpoint
			// waits for eligible progress, whose fresh card inherits the
			// persisted snapshot; a replacement key that already exists
			// means an earlier delivery pass created the bottom card, which
			// still carries the state.
			if !hit {
				covered, err := executionPatchCoveredTx(tx, item, p)
				if err != nil {
					return err
				}
				if covered {
					card := p.IntakeCard
					replaceable := card.Finished || card.ReplyCard
					firstAnchor, _, _ := strings.Cut(card.Anchor, "/resume/")
					latestID, err := latestExecutionRowIDTx(tx, firstAnchor)
					if err != nil {
						return err
					}
					switch {
					case replaceable && latestID == item.ID:
						if _, err := replaceCoveredCardPatchTx(tx, item, p, s.now()); err != nil {
							return err
						}
						evidence, hit = "newer visible topic message below the card; replaced with a bottom card create", true
					case replaceable:
						evidence, hit = "newer visible topic message below the card; a newer execution snapshot already carries the state", true
					default:
						evidence, hit = "newer visible topic message below the card; progress waits for eligible progress", true
					}
				}
			}
			if hit {
				if card.Finished && !card.CardOnly && p.Text != "" {
					// Persist the durable text conversion before reporting
					// supersession, so ordinary pending text retries never
					// re-enter this PATCH/claim path. A failed conversion
					// aborts the transaction and surfaces as a storage
					// failure — never the sentinel.
					if err := convertCardPatchToTextTx(tx, item, p, fallback...); err != nil {
						return err
					}
				}
				superseded = fmt.Errorf("%w: card patch %s: %s for target %s",
					ErrOutboxSuperseded, key, evidence, messageID)
				// Commit the (possibly converted) state, then report.
				return nil
			}
			payload := item.Payload
			if card.Heartbeat {
				due, err := heartbeatCooldown(tx, p)
				if err != nil {
					return err
				}
				now := s.now()
				if due > ms(now) {
					_, err = tx.Exec(`UPDATE outbox SET payload=json_set(CAST(payload AS TEXT),
						'$.execution_heartbeat_not_before_ms', ?) WHERE key=? AND status=?`,
						due, key, OutboxPending)
					deferred = true
					return err
				}
				// Round up so millisecond storage cannot shorten the interval.
				payload, err = setPayloadField(payload, "execution_heartbeat_dispatch_ms", ms(now.Add(time.Millisecond-time.Nanosecond)))
				if err != nil {
					return err
				}
			}
			// Journal the target on the durable snapshot that will be
			// patched, without touching status or receipt fields.
			encoded, err := stampPayloadMarker(payload, messageID)
			if err != nil {
				return fmt.Errorf("%w: execution card patch %s refused: %v", ErrConflict, key, err)
			}
			result, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?",
				encoded, key, OutboxPending)
			if err != nil {
				return err
			}
			if affected, err := result.RowsAffected(); err != nil {
				return err
			} else if affected != 1 {
				return fmt.Errorf("%w: execution card patch %s changed concurrently", ErrConflict, key)
			}
			first = true
		case messageID:
			// Already claimed and committed, possibly by a process that has
			// since restarted: verify without writing.
		default:
			return fmt.Errorf("%w: execution card patch %s claimed for %s, not %s",
				ErrConflict, key, p.ExecutionCardPatchMessageID, messageID)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if superseded != nil {
		// Reported only after the transaction — including any stale
		// text-bearing conversion — committed successfully.
		return false, superseded
	}
	if deferred {
		return false, ErrExecutionHeartbeatDeferred
	}
	return first, nil
}

// convertCardPatchToTextTx leaves the row key and text delivery data intact
// so subsequent polls use the existing UUID reconciliation. An optional
// fallback replaces the payload text byte-exactly first and archives its
// hydrated History snapshot — or, without one, the original IntakeCard of
// an execution anchor — under archived_execution_card. The archive is
// display-only history: the conversion still removes intake_card and the
// journaled patch marker, so archival can never re-activate card dispatch.
func convertCardPatchToTextTx(tx *Tx, item Outbox, p OutboundPayload, fallback ...CardPatchFallback) error {
	payload := item.Payload
	if len(fallback) > 0 && strings.TrimSpace(fallback[0].Text) != "" {
		encoded, err := replacePayloadText(payload, fallback[0].Text)
		if err != nil {
			return fmt.Errorf("%w: card patch text fallback %s refused: %v", ErrConflict, item.Key, err)
		}
		payload = encoded
	}
	var archive *IntakeCard
	if len(fallback) > 0 && fallback[0].History != nil {
		archive = fallback[0].History
	} else if p.IntakeCard != nil && strings.HasPrefix(p.IntakeCard.Anchor, executionCardAnchorPrefix) {
		archive = p.IntakeCard
	}
	if archive != nil {
		encoded, err := setPayloadField(payload, archivedExecutionCardMarker, archive)
		if err != nil {
			return fmt.Errorf("%w: card patch text fallback %s refused: %v", ErrConflict, item.Key, err)
		}
		payload = encoded
	}
	encoded, err := removePayloadKeys(payload, intakeCardMarker, executionCardPatchMarker)
	if err != nil {
		return fmt.Errorf("%w: card patch text fallback %s refused: %v", ErrConflict, item.Key, err)
	}
	// The text fallback keeps the batch's local finalization evidence even
	// after the card snapshot and its rejected or superseded claim are removed.
	if p.IntakeCard != nil && recognizedIntakeAnchor(p.IntakeCard.Anchor) {
		encoded, err = setPayloadField(encoded, "intake_final_anchor", p.IntakeCard.Anchor)
		if err != nil {
			return err
		}
	}
	result, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?",
		encoded, item.Key, OutboxPending)
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return fmt.Errorf("%w: card patch text fallback %s changed concurrently", ErrConflict, item.Key)
	}
	return nil
}

// ParkExecutionCardPatch parks a claimed progress-card update row for local
// human reconciliation, with zero Feishu I/O. In one transaction it verifies
// the row is a progress-card update (decodeCardPatchUpdate shapes) whose
// durable marker equals messageID exactly (the target
// BeginExecutionCardPatch journaled) and then transitions
// the status pending -> parked. Parking the same already-parked row with the
// same target is idempotent. A missing row is ErrNotFound; a sent, unclaimed
// or different-target row — and any undecodable, non-card or non-update row —
// is ErrConflict, so parking never overwrites a confirmed receipt and never
// parks a row against a stale target. The payload keeps the journaled target
// and the receipt field stays empty, leaving the exact dispatch checkpoint
// visible for the human follow-up.
//
// The same shapes and guards apply to ordinary Intake update and final
// rows as to execution-card updates.
func (s *Store) ParkExecutionCardPatch(ctx context.Context, key, messageID string) error {
	if strings.TrimSpace(messageID) == "" {
		return errors.New("execution card patch parking requires the target feishu message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		return parkExecutionCardPatchTx(tx, item, key, messageID)
	})
}

// parkExecutionCardPatchTx is the shared parking body of
// ParkExecutionCardPatch and ParkPreflightNoticeWithRecovery: the exact
// status guard (pending -> parked, already-parked idempotent no-op) and the
// exact-target re-verification inside the caller's transaction.
func parkExecutionCardPatchTx(tx *Tx, item Outbox, key, messageID string) error {
	p, err := decodeCardPatchUpdate(item, key)
	if err != nil {
		return err
	}
	switch p.ExecutionCardPatchMessageID {
	case messageID:
		if item.Status == OutboxParked {
			// Already parked for the same target: idempotent no-op.
			return nil
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: execution card patch %s refused: status %s", ErrConflict, key, item.Status)
		}
		result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?",
			OutboxParked, key, OutboxPending)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return fmt.Errorf("%w: execution card patch %s changed concurrently", ErrConflict, key)
		}
		return nil
	case "":
		return fmt.Errorf("%w: execution card patch %s refused: no claimed target to park", ErrConflict, key)
	default:
		return fmt.Errorf("%w: execution card patch %s claimed for %s, not %s",
			ErrConflict, key, p.ExecutionCardPatchMessageID, messageID)
	}
}

// preflightRecoverySource reports whether item is EXACTLY an ambiguous,
// claimed durable preflight notice row whose plain-text recovery may be
// staged: the exact original preflight notice key namespace, the expected
// Intake progress card anchor for the same intake and batch, a finished
// card (never CardOnly) carrying the nonempty trusted original notice
// text, the exact journaled dispatch target, an empty remote receipt, a
// valid same-topic reply, and a resolved recipient. Every other row never
// stages a recovery, so generic and execution-card rows keep their
// plain-park behavior byte-exact.
func preflightRecoverySource(item Outbox, target string) (OutboundPayload, bool) {
	if item.Root || strings.TrimSpace(target) == "" || item.MessageID != "" {
		return OutboundPayload{}, false // journal target required; receipt must be empty
	}
	if item.Status != OutboxPending && item.Status != OutboxParked {
		return OutboundPayload{}, false
	}
	if item.Bot == "" || item.ChatID == "" {
		return OutboundPayload{}, false // recipient guard
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil || p.IntakeCard == nil {
		return OutboundPayload{}, false
	}
	card := p.IntakeCard
	anchor := PreflightNoticeCardAnchor(item.Key)
	switch {
	case !IsPreflightNoticeKey(item.Key): // exact original preflight key
	case anchor == "" || card.Anchor != anchor: // expected anchor, same intake/batch
	case !card.Finished || card.CardOnly: // final evidence/question snapshot only
	case strings.TrimSpace(p.Text) == "": // nonempty trusted original text
	case !feishu.FitsPlainOutgoingBudget(p.Text): // oversized originals never stage
	case p.ExecutionCardPatchMessageID != target: // exact journaled dispatch target
	case p.ReplyTo == "" || p.ReplyTo != item.RootMessageID: // valid topic reply
	default:
		return p, true
	}
	return OutboundPayload{}, false
}

// derivePreflightRecoveryRow is the ONE recovery-row derivation shared by
// staging and completion validation: from a qualifying notice row it builds
// the exact expected recovery row — key in the separate exact namespace,
// routing copied verbatim, plain-text payload carrying the original notice
// text byte-exact (no prefix, so the shared 3500-rune cap is not eaten) on
// the same topic. ok is false for keys outside the notice namespace.
func derivePreflightRecoveryRow(item Outbox, p OutboundPayload) (Outbox, bool) {
	key := PreflightRecoveryKeyForNotice(item.Key)
	if key == "" {
		return Outbox{}, false
	}
	payload, err := json.Marshal(OutboundPayload{Text: p.Text, ReplyTo: p.ReplyTo})
	if err != nil {
		return Outbox{}, false
	}
	return Outbox{
		Key:           key,
		Bot:           item.Bot,
		ChatID:        item.ChatID,
		ThreadID:      item.ThreadID,
		RootMessageID: item.RootMessageID,
		IssueKey:      item.IssueKey,
		Payload:       payload,
	}, true
}

// stagePreflightRecoveryTx enqueues the derived recovery row inside the
// caller's transaction and reports whether a new row was inserted;
// enqueueOutboxTx dedupes by the stable recovery key, so re-staging is
// idempotent.
func stagePreflightRecoveryTx(tx *Tx, item Outbox, p OutboundPayload, now time.Time) (bool, error) {
	recovery, ok := derivePreflightRecoveryRow(item, p)
	if !ok {
		return false, fmt.Errorf("%w: preflight recovery %s refused: not a preflight notice key", ErrConflict, item.Key)
	}
	return enqueueOutboxTx(tx, recovery, now)
}

// ParkPreflightNoticeWithRecovery handles one ambiguous claimed preflight
// notice row (the final evidence/question PATCH whose dispatch outcome is
// unknown): in ONE transaction it parks the original — pending -> parked
// with the journaled target kept and the remote receipt left empty, exactly
// like ParkExecutionCardPatch — and stages the durable plain-text recovery
// row in the separate exact recovery namespace. A staging failure rolls the
// whole transaction back, so a park never commits without its recovery
// attempt; the journaled marker still blocks every future PATCH and a later
// poll or intake turn retries the park+stage.
//
// Rows outside the narrow recovery predicate park exactly like
// ParkExecutionCardPatch (generic and execution-card behavior is
// unchanged), and parking an already-parked qualifying row re-stages
// idempotently. A missing row is ErrNotFound; stale targets and non-update
// shapes stay ErrConflict.
func (s *Store) ParkPreflightNoticeWithRecovery(ctx context.Context, key, messageID string) error {
	if strings.TrimSpace(messageID) == "" {
		return errors.New("preflight notice parking requires the claimed feishu message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if p, ok := preflightRecoverySource(item, messageID); ok {
			if err := parkExecutionCardPatchTx(tx, item, key, messageID); err != nil {
				return err
			}
			// Same transaction: a failed staging aborts the park too.
			_, err := stagePreflightRecoveryTx(tx, item, p, s.now())
			return err
		}
		return parkExecutionCardPatchTx(tx, item, key, messageID)
	})
}

// StagePreflightRecovery stages the plain-text recovery for an ALREADY
// parked preflight notice row — a legacy row parked before recovery
// staging existed, or a park whose atomic staging rolled back — on the
// next intake turn. The same narrow predicate applies (exact preflight
// notice key, expected same-batch anchor, finished card with nonempty
// trusted original text, journaled target, empty receipt, valid topic
// reply, resolved recipient), plus the parked status; the recovery row
// dedupes by its stable key, so repeated staging is idempotent. It reports
// whether a new recovery row was inserted. A missing row is ErrNotFound;
// pending rows and any other non-qualifying shape are ErrConflict and are
// left untouched.
func (s *Store) StagePreflightRecovery(ctx context.Context, key string) (bool, error) {
	staged := false
	err := s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxParked {
			return fmt.Errorf("%w: preflight recovery %s refused: status %s", ErrConflict, key, item.Status)
		}
		p, ok := parkedRecoveryPayload(item)
		if !ok {
			return fmt.Errorf("%w: preflight recovery %s refused: not a qualifying parked notice", ErrConflict, key)
		}
		inserted, err := stagePreflightRecoveryTx(tx, item, p, s.now())
		staged = inserted
		return err
	})
	return staged, err
}

// parkedRecoveryPayload extracts the claimed target and applies the shared
// recovery predicate. The caller checks the parked status.
func parkedRecoveryPayload(item Outbox) (OutboundPayload, bool) {
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil || p.IntakeCard == nil {
		return OutboundPayload{}, false
	}
	return preflightRecoverySource(item, p.ExecutionCardPatchMessageID)
}

// CanStagePreflightRecovery reports whether this snapshot of a parked
// notice qualifies for recovery. StagePreflightRecovery checks the current
// row again inside its write transaction.
func (o Outbox) CanStagePreflightRecovery() bool {
	if o.Status != OutboxParked {
		return false
	}
	_, ok := parkedRecoveryPayload(o)
	return ok
}

// PrepareCardPatchTextFallback durably converts a claimed progress-card
// update row into an ordinary text row before the app sends fallback text,
// for a card write Feishu DEFINITELY processed and refused (wrapped
// ErrIntakeCardRejected — no uncertainty remains). In one transaction it
// verifies the row is a progress-card update (decodeCardPatchUpdate shapes)
// that is still pending, whose durable ExecutionCardPatchMessageID equals
// messageID exactly (the same target BeginExecutionCardPatch journaled),
// and whose payload is a finished text-bearing card or an eligible
// merged CardOnly execution reply. For that merged reply the caller must
// supply the rendered text and matching card history.
//
// Conversion removes the card and dispatch marker. Supplied text replaces
// the original result, and the execution history is archived for display.
// The row retains its routing, idempotency key, status, receipt and other
// payload fields. Missing rows return ErrNotFound. Ineligible rows return
// ErrConflict without changing the payload.
func (s *Store) PrepareCardPatchTextFallback(ctx context.Context, key, messageID string, fallback ...CardPatchFallback) error {
	if strings.TrimSpace(messageID) == "" {
		return errors.New("card patch text fallback requires the claimed feishu message id")
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		p, err := decodeCardPatchUpdate(item, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: card patch text fallback %s refused: status %s", ErrConflict, key, item.Status)
		}
		card := p.IntakeCard
		switch {
		case p.ExecutionCardPatchMessageID == "":
			return fmt.Errorf("%w: card patch text fallback %s refused: no claimed target", ErrConflict, key)
		case p.ExecutionCardPatchMessageID != messageID:
			return fmt.Errorf("%w: card patch text fallback %s claimed for %s, not %s",
				ErrConflict, key, p.ExecutionCardPatchMessageID, messageID)
		case !card.Finished || card.CardOnly || p.Text == "":
			if item.Root || !p.MergedExecutionCardFallback() {
				return fmt.Errorf("%w: card patch text fallback %s refused: not a finished text-bearing card", ErrConflict, key)
			}
			if len(fallback) == 0 || strings.TrimSpace(fallback[0].Text) == "" ||
				fallback[0].History == nil || fallback[0].History.Anchor != card.Anchor {
				return fmt.Errorf("%w: card patch text fallback %s refused: merged card-only row requires rendered text and archived history", ErrConflict, key)
			}
		}
		return convertCardPatchToTextTx(tx, item, p, fallback...)
	})
}

// ExecutionFallbackKeyPrefix namespaces the derived text rows of refused
// execution-card creates OUTSIDE the execution-card projection namespace:
// the key never enters the <firstAnchor>/ key span, so the fallback can
// never become LatestExecutionCardProgress's newest projection or shift
// latestExecutionRowIDTx's newest-row classification — a backlog of newer
// running/reviewing/final rows keeps its lifecycle order at refusal time.
const ExecutionFallbackKeyPrefix = "execution-fallback:"

// PrepareExecutionCreateTextFallback converts one definitively-refused
// execution-card anchor create into a durable, idempotent plain-text
// fallback row (issue #417 review): Feishu processed and refused the card
// create (a wrapped ErrIntakeCardRejected), so the carried status — an
// accepted reply whose ordinary acknowledgement the Bridge suppressed
// because this card owns it, or a lifecycle final — must survive as text.
// In one transaction the refused row completes without a fabricated
// receipt — keeping its key, payload and archived snapshot untouched for
// later inspection; the row can never be re-dispatched because its status
// is sent — and a derived text row under executionFallbackKeyPrefix+key —
// a distinct deterministic delivery identity, so the refused create's
// Feishu UUID is never reused for the send — carries the pre-rendered
// fallback (status line plus the card's sanitized sections, archived under
// archived_execution_card) on the row's actual bound topic. Insert-or-hit
// keeps any replay from duplicating the fallback; a persistence failure
// leaves the refused row pending, so the next poll re-observes the
// deterministic refusal and retries the conversion (the ordinary retry
// deadline parks it as the local recovery record if the store keeps
// failing). The caller renders text from the newest lifecycle snapshot
// queued for the same anchor/task (NewestExecutionAnchorUpdate) — or from
// the refused row alone when none exists — and names that row's key in
// latestUpdateKey: a newer update row that appeared meanwhile aborts the
// conversion, keeping the refused row pending so the next poll renders the
// newer state and a stale claim never persists over an existing backlog.
// Only reply-card and finished anchor creates qualify: a refused plain
// progress create keeps the established create-retry/park contract
// (complete without a receipt on refusal, pending under uncertainty).
// NewestExecutionAnchorUpdate returns the newest lifecycle snapshot queued
// for one refused execution anchor after the given row id — the update row
// whose card state (queued / active / final) the refusal fallback must
// carry so the visible status never regresses behind an already-queued
// backlog. The lookup walks the bounded <anchor>/update/ key span (the
// same index range the coalescing probes use), decodes each candidate and
// enforces the anchor and — when the refused row names a task — the task
// scope, so another round's or another task's rows are never folded.
func (s *Store) NewestExecutionAnchorUpdate(ctx context.Context, anchor, taskID string, afterID int) (Outbox, error) {
	var found Outbox
	err := s.Change(ctx, func(tx *Tx) error {
		row, err := newestExecutionAnchorUpdateTx(tx, anchor, taskID, int64(afterID))
		if err != nil {
			return err
		}
		found = row
		return nil
	})
	if err != nil {
		return Outbox{}, err
	}
	return found, nil
}

// executionClosureEligible reports whether one decoded execution update row
// carries a closure/wait state the refused chain must keep visible: a final
// (cancelled, merged) or a wait-for-human state (needs_input,
// ready_to_merge, reconcile). Plain active and queued progress rows keep
// their silent-completion contract.
func executionClosureEligible(card *IntakeCard) bool {
	return card != nil && (card.Finished || card.WaitingForInput)
}

// executionRoundCreateSegment reports whether key is a resumed-round create
// row of firstAnchor: exactly one further segment <n> after the
// <firstAnchor>/resume/ prefix. Rows with a further segment (update rows,
// heartbeats) are same-card progress, never a newer round, and must not
// fence a still-current wait (issue #417 review F5).
func executionRoundCreateSegment(firstAnchor, key string) bool {
	rest, ok := strings.CutPrefix(key, firstAnchor+"/resume/")
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return false
	}
	if _, err := strconv.Atoi(rest); err != nil {
		return false
	}
	return true
}

// NewestExecutionRoundAfter returns the newest resumed-round create row of
// firstAnchor enqueued after afterID (issue #417 review F5): the durable
// cross-round fence for stranded refusal fallbacks. A newer round of the
// same conversation — its accepted reply or resumed work supersedes the
// older round's wait/closure — orders above the stranded row's derived
// text, so the caller never stages or sends that text below it. The walk
// is the bounded <firstAnchor>/resume/ key range (same index the projection
// spans use, per-row JSON decoded in Go — no per-row SQL JSON extraction);
// non-create rows in the span (updates, heartbeats) never qualify, so
// checkpoint or heartbeat activity cannot coalesce a still-current wait.
// Scope is blank-compatible on task, bot, chat and effective root — legacy
// rows with missing fields fence and are fenced exactly as before, while a
// foreign task or another topic's round is not ordering evidence for this
// conversation. ErrNotFound when no qualifying round exists; iteration
// errors outrank the negative answer.
// newerRoundEvidenceQuery walks one conversation's resumed-round span with
// the same binding-aware effective-recipient filter the delivery pending
// query applies (PendingOutbox): raw rows with blank bot/chat inherit the
// thread binding, so routing-equivalent rounds fence and explicitly
// mismatched recipients do not. The last column is the binding-resolved
// raw root for the effective-topic comparison.
var newerRoundEvidenceQuery = "SELECT " + outboxPrefix("o.", outboxColumns) +
	", CASE WHEN b.bot != '' THEN COALESCE(b.root_message_id,'') ELSE '' END" +
	newerOutboxInRecipient +
	" AND o.key >= ? AND o.key < ?" +
	" ORDER BY o.id DESC"

// executionRoundReplacementPayload reads one candidate round's matched
// durable refusal fallback payload (execution-fallback:<row key>); a
// missing row reports ErrNotFound like every other store read.
func (s *Store) executionRoundReplacementPayload(ctx context.Context, key string) ([]byte, error) {
	var payload []byte
	if err := s.db.QueryRowContext(ctx,
		"SELECT payload FROM outbox WHERE key = ?", key,
	).Scan(&payload); err != nil {
		return nil, ifMissing(err)
	}
	return payload, nil
}

// executionRoundReplacementTookResponsibility reports whether one durable
// refusal-fallback payload actually took responsibility for the candidate
// round's newer state (issue #417 review F5): a pure text fallback with no
// live card, a nonblank status text, and an archived snapshot anchored on
// exactly this round. Delivery state never matters — pending or parked
// replacements keep their genuine recovery responsibility; only durable
// existence with the expected shape does.
func executionRoundReplacementTookResponsibility(candidate Outbox, payload []byte) bool {
	var p OutboundPayload
	if json.Unmarshal(payload, &p) != nil || p.IntakeCard != nil ||
		p.ArchivedExecutionCard == nil || p.ArchivedExecutionCard.Anchor != candidate.Key ||
		strings.TrimSpace(p.Text) == "" {
		return false
	}
	return true
}

// NewerExecutionRoundEvidence returns the newest same-scope resumed-round
// create row of firstAnchor enqueued after afterID that carries qualifying
// superseding evidence (issue #417 review F5): the durable cross-round
// fence for stranded refusal fallbacks. A newer round of the same
// conversation — its accepted reply or resumed work supersedes the older
// round's wait/closure — orders above the stranded row's derived text, so
// the caller never stages or sends that text below it. The walk is the
// bounded <firstAnchor>/resume/ key range joined to the thread binding
// (same index range and effective-recipient rules the pending delivery
// query applies; per-row JSON decoded in Go — no per-row SQL JSON
// extraction); non-create rows in the span (updates, heartbeats) never
// qualify, so checkpoint or heartbeat activity cannot coalesce a
// still-current wait. ANY qualifying round in the span counts — a newer
// still-pending round never masks an older one's confirmed delivery. Task
// scope is blank-compatible, and the topic comparison resolves blank raw
// roots through the binding; legacy rows with missing fields fence and are
// fenced exactly as before, while a foreign task or another topic's round
// is not ordering evidence for this conversation. ErrNotFound when no
// qualifying round exists; iteration errors outrank the negative answer.
func (s *Store) NewerExecutionRoundEvidence(ctx context.Context, firstAnchor, taskID string, afterID int, scope Outbox, scopeRoot string) (Outbox, error) {
	return newerExecutionRoundEvidence(ctx,
		func(query string, args ...any) (*sql.Rows, error) {
			return s.db.QueryContext(ctx, query, args...)
		},
		s.executionRoundReplacementPayload,
		firstAnchor, taskID, afterID, scope, scopeRoot)
}

// newerExecutionRoundEvidence carries the seams of the evidence walk (the
// same function-typed style as hasNewerExecutionCardUpdate): the bounded
// key-range walk and the per-candidate replacement point read are plain
// function values, so tests can exercise every proof branch — a real
// missing replacement, a replacement that fails shape checks, and SQLite
// or context read failures, which must propagate instead of collapsing
// into "no evidence".
func newerExecutionRoundEvidence(ctx context.Context,
	query func(string, ...any) (*sql.Rows, error),
	replacementPayload func(context.Context, string) ([]byte, error),
	firstAnchor, taskID string, afterID int, scope Outbox, scopeRoot string,
) (Outbox, error) {
	rows, err := query(newerRoundEvidenceQuery,
		afterID, scope.Bot, scope.ChatID, firstAnchor+"/resume/", firstAnchor+"/resume0")
	if err != nil {
		return Outbox{}, err
	}
	// The single-connection pool forbids nested queries while rows are
	// open, so the scope-filtered candidates are collected first; the
	// deferred close guarantees release on every exit and the explicit
	// close below hands the connection back before the point reads.
	defer rows.Close()
	var candidates []Outbox
	for rows.Next() {
		var bindRoot string
		candidate, err := scanOutboxExtra(rows, &bindRoot)
		if err != nil {
			return Outbox{}, err
		}
		if !executionRoundCreateSegment(firstAnchor, candidate.Key) {
			continue
		}
		var p OutboundPayload
		if err := json.Unmarshal(candidate.Payload, &p); err != nil || p.IntakeCard == nil ||
			p.IntakeCard.Anchor != candidate.Key {
			continue // not a round create row
		}
		// Task scope: a named task never fences against a newer round of
		// another task; blank legacy task ids stay compatible.
		if taskID != "" && p.ExecutionTaskID != "" && p.ExecutionTaskID != taskID {
			continue
		}
		// Topic scope: effective bot and chat are already filtered in SQL;
		// the root resolves payload reply, raw root, then the binding — a
		// round on another root never orders above this conversation's text.
		candRoot := p.ReplyTo
		if candRoot == "" {
			candRoot = candidate.RootMessageID
			if candRoot == "" {
				candRoot = bindRoot
			}
		}
		if scopeRoot != "" && candRoot != "" && scopeRoot != candRoot {
			continue
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return Outbox{}, err
	}
	rows.Close()
	// Newest first: the walk order already holds, and ANY qualifying round
	// in the span counts — a newer still-pending round never masks an older
	// one's confirmed delivery. Qualifying evidence is a confirmed Feishu
	// card receipt, or a definitively refused create (sent without a
	// receipt) whose matched durable replacement took responsibility for
	// the newer state; anything not sent is unproven and proves nothing. A
	// real missing replacement (ErrNotFound) proves the round shows
	// nothing; every other read failure propagates — an undecided fence
	// never collapses into "no evidence".
	for _, candidate := range candidates {
		switch {
		case candidate.Status != OutboxSent:
			continue
		case candidate.MessageID != "":
			return candidate, nil
		}
		payload, err := replacementPayload(ctx, ExecutionFallbackKeyPrefix+candidate.Key)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return Outbox{}, err
		}
		if executionRoundReplacementTookResponsibility(candidate, payload) {
			return candidate, nil
		}
	}
	return Outbox{}, ErrNotFound
}

// NewerExecutionClosureExists reports whether a newer eligible closure/wait
// row of the same refused anchor and task exists after item's id (issue
// #417 review F3). A stranded older closure defers to it instead of staging
// its own bottom text, so an outdated status never lands below the later
// one. The walk is the same bounded update-span range the newest-row
// selection uses (key-range hit, per-row JSON decoded in Go — no per-row
// SQL JSON extraction), and iteration errors outrank the negative answer.
func (s *Store) NewerExecutionClosureExists(ctx context.Context, item Outbox, anchor, taskID string) (bool, error) {
	rows, err := s.db.Query(
		"SELECT "+outboxColumns+" FROM outbox"+
			" WHERE key >= ? AND key < ? AND id > ? ORDER BY id ASC",
		anchor+executionCardUpdateInfix, anchor+"/update0", item.ID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		candidate, err := scanOutbox(rows)
		if err != nil {
			return false, err
		}
		p, err := decodeCardPatchUpdate(candidate, candidate.Key)
		if err != nil || p.IntakeCard.Anchor != anchor {
			continue
		}
		if taskID != "" && p.ExecutionTaskID != "" && p.ExecutionTaskID != taskID {
			continue
		}
		if executionClosureEligible(p.IntakeCard) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// RefreshExecutionFallbackText re-renders one staged refusal fallback's
// text at its FIRST dispatch boundary (issue #417 review): the initial
// send picks up the newest eligible lifecycle state queued for the same
// anchor/task since the conversion, so a lifecycle update that arrived
// only after staging still reaches the topic instead of leaving a stale
// "requeued" claim. The re-render is durable BEFORE the send and strictly
// bounded to rows that were never attempted (pending with a zero
// first_attempt_at): once a dispatch has begun the text is immutable — the
// payload and its Feishu UUID never change, retries keep the exact same
// send, and uncertain outcomes are never replayed into a rewrite. The
// newest-row consistency check matches the conversion: latestUpdateKey
// must still be the newest applicable update row, otherwise the refresh
// aborts and the staged text sends unchanged. shape guards (no live card,
// archived snapshot present) keep ordinary text rows out of scope.
func (s *Store) RefreshExecutionFallbackText(ctx context.Context, key, latestUpdateKey, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: execution fallback refresh %s refused: empty text", ErrConflict, key)
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: execution fallback refresh %s refused: status %s", ErrConflict, key, item.Status)
		}
		if !item.FirstAttemptAt.IsZero() {
			return fmt.Errorf("%w: execution fallback refresh %s refused: dispatch already began; the text is immutable", ErrConflict, key)
		}
		var p OutboundPayload
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &p); err != nil {
				return fmt.Errorf("%w: execution fallback refresh %s refused: undecodable payload", ErrConflict, key)
			}
		}
		if p.IntakeCard != nil || p.ArchivedExecutionCard == nil {
			return fmt.Errorf("%w: execution fallback refresh %s refused: not a refusal fallback row", ErrConflict, key)
		}
		anchor := p.ArchivedExecutionCard.Anchor
		if !strings.HasPrefix(anchor, executionCardAnchorPrefix) {
			return fmt.Errorf("%w: execution fallback refresh %s refused: archived snapshot has no execution anchor", ErrConflict, key)
		}
		latest, err := newestExecutionAnchorUpdateTx(tx, anchor, p.ExecutionTaskID, 0)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if latest.Key != latestUpdateKey {
			return fmt.Errorf("%w: execution fallback refresh %s refused: newest lifecycle row %q does not match the rendered %q",
				ErrConflict, key, latest.Key, latestUpdateKey)
		}
		encoded, err := replacePayloadText(item.Payload, text)
		if err != nil {
			return fmt.Errorf("%w: execution fallback refresh %s refused: %v", ErrConflict, key, err)
		}
		result, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=? AND status=?",
			encoded, key, OutboxPending)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return fmt.Errorf("%w: execution fallback refresh %s changed concurrently", ErrConflict, key)
		}
		return nil
	})
}

// newestExecutionAnchorUpdateTx is the in-transaction selection the
// fallback conversion verifies against: newest-by-id card update of the
// anchor's own update span passing the anchor and task scope checks.
func newestExecutionAnchorUpdateTx(tx *Tx, anchor, taskID string, afterID int64) (Outbox, error) {
	rows, err := tx.Query(
		"SELECT "+outboxColumns+" FROM outbox"+
			" WHERE key >= ? AND key < ? AND id > ? ORDER BY id DESC",
		anchor+executionCardUpdateInfix, anchor+"/update0", afterID)
	if err != nil {
		return Outbox{}, err
	}
	defer rows.Close()
	for rows.Next() {
		candidate, err := scanOutbox(rows)
		if err != nil {
			return Outbox{}, err
		}
		p, err := decodeCardPatchUpdate(candidate, candidate.Key)
		if err != nil || p.IntakeCard.Anchor != anchor {
			continue
		}
		// Task scope: a named task on the refused row never folds a newer
		// snapshot naming a different task; blank legacy task ids stay
		// compatible within the same anchor.
		if taskID != "" && p.ExecutionTaskID != "" && p.ExecutionTaskID != taskID {
			continue
		}
		return candidate, nil
	}
	// Iteration errors must outrank the not-found sentinel: an exhausted
	// scan with a driver error is never "no applicable row".
	if err := rows.Err(); err != nil {
		return Outbox{}, err
	}
	return Outbox{}, ErrNotFound
}

func (s *Store) PrepareExecutionCreateTextFallback(ctx context.Context, key, latestUpdateKey, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: execution create text fallback %s refused: empty text", ErrConflict, key)
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: execution create text fallback %s refused: status %s", ErrConflict, key, item.Status)
		}
		var p OutboundPayload
		if len(item.Payload) > 0 {
			if err := json.Unmarshal(item.Payload, &p); err != nil {
				return fmt.Errorf("%w: execution create text fallback %s refused: undecodable payload", ErrConflict, key)
			}
		}
		if p.IntakeCard == nil {
			return fmt.Errorf("%w: execution create text fallback %s refused: not a card create row", ErrConflict, key)
		}
		card := p.IntakeCard
		if item.Key != card.Anchor || !strings.HasPrefix(card.Anchor, executionCardAnchorPrefix) {
			return fmt.Errorf("%w: execution create text fallback %s refused: not an execution anchor create", ErrConflict, key)
		}
		if !card.ReplyCard && !card.Finished {
			return fmt.Errorf("%w: execution create text fallback %s refused: plain progress create keeps the create-retry contract", ErrConflict, key)
		}
		// Consistency: the rendered text folded the newest lifecycle status
		// as of the caller's read. If a newer update row appeared since (the
		// SSE loop keeps enqueueing), refuse so the refused row stays pending
		// and the next poll re-renders with the newer state — a stale claim
		// never persists over an existing newer backlog.
		latest, err := newestExecutionAnchorUpdateTx(tx, card.Anchor, p.ExecutionTaskID, int64(item.ID))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if latest.Key != latestUpdateKey {
			return fmt.Errorf("%w: execution create text fallback %s refused: newest lifecycle row %q does not match the rendered %q",
				ErrConflict, key, latest.Key, latestUpdateKey)
		}
		replyTo := p.ReplyTo
		if replyTo == "" {
			replyTo = item.RootMessageID
		}
		encoded, err := replacePayloadText(item.Payload, text)
		if err != nil {
			return fmt.Errorf("%w: execution create text fallback %s refused: %v", ErrConflict, key, err)
		}
		if encoded, err = setPayloadField(encoded, "reply_to", replyTo); err != nil {
			return fmt.Errorf("%w: execution create text fallback %s refused: %v", ErrConflict, key, err)
		}
		if encoded, err = setPayloadField(encoded, archivedExecutionCardMarker, card); err != nil {
			return fmt.Errorf("%w: execution create text fallback %s refused: %v", ErrConflict, key, err)
		}
		if encoded, err = removePayloadKeys(encoded, intakeCardMarker); err != nil {
			return fmt.Errorf("%w: execution create text fallback %s refused: %v", ErrConflict, key, err)
		}
		derived := Outbox{
			Key: ExecutionFallbackKeyPrefix + key, Bot: item.Bot, ChatID: item.ChatID, ThreadID: item.ThreadID,
			RootMessageID: item.RootMessageID, IssueKey: item.IssueKey, Payload: encoded,
		}
		// Insert-or-hit: a replayed conversion finds the earlier fallback row
		// and can never create a second send identity.
		if _, err := enqueueOutboxTx(tx, derived, s.now()); err != nil {
			return err
		}
		result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?",
			OutboxSent, key, OutboxPending)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return fmt.Errorf("%w: execution create text fallback %s changed concurrently", ErrConflict, key)
		}
		return nil
	})
}

// PrepareExecutionClosureTextFallback converts one definitively-stranded
// execution closure/wait update row into a durable, idempotent bottom text
// row (issue #417 review F3): the row's anchor create was definitively
// refused (proof: the anchor's own refusal fallback row exists and carries
// the archived snapshot of the same anchor), so a later cancelled/merged
// final or wait state can never PATCH a card — the old silent completion
// made the state invisible. In one transaction the closure row completes
// without a fabricated receipt (payload kept untouched for inspection;
// sent status alone stops re-dispatch) and a derived text row under
// executionFallbackKeyPrefix+key — a distinct stable delivery identity per
// later final state, so the closure's Feishu UUID is never reused and a
// re-poll or restart insert-or-hits the same row instead of duplicating the
// send — carries the pre-rendered closure text (status line plus the
// closure card's sanitized sections, archived under archived_execution_card)
// on the row's actual bound topic. The initial refusal fallback row and its
// sent text are never touched. Only update rows of the refused anchor's own
// update span with a closure/wait state qualify; a row naming a different
// task, or pointing at another effective recipient/topic than the proof
// row, is refused (never fold or stage a foreign task, and the derived text
// only lands on the refused chain's own topic). A persistence failure leaves
// the closure row pending, so the next poll
// re-observes the stranded state and retries the conversion deterministically.
func (s *Store) PrepareExecutionClosureTextFallback(ctx context.Context, key, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: execution closure text fallback %s refused: empty text", ErrConflict, key)
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if item.Status != OutboxPending {
			return fmt.Errorf("%w: execution closure text fallback %s refused: status %s", ErrConflict, key, item.Status)
		}
		p, err := decodeCardPatchUpdate(item, key)
		if err != nil {
			return err
		}
		card := p.IntakeCard
		if !strings.HasPrefix(card.Anchor, executionCardAnchorPrefix) || !executionClosureEligible(card) {
			return fmt.Errorf("%w: execution closure text fallback %s refused: not an eligible closure row", ErrConflict, key)
		}
		// Proof: the anchor's refusal fallback row exists and carries the
		// archived snapshot of exactly this anchor. A plain sent-without-receipt
		// anchor row is never proof on its own.
		proof, err := readOutboxTx(tx, ExecutionFallbackKeyPrefix+card.Anchor)
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w: execution closure text fallback %s refused: no refusal fallback proof for %s", ErrConflict, key, card.Anchor)
		}
		if err != nil {
			return err
		}
		var proofPayload OutboundPayload
		if json.Unmarshal(proof.Payload, &proofPayload) != nil || proofPayload.ArchivedExecutionCard == nil ||
			proofPayload.ArchivedExecutionCard.Anchor != card.Anchor {
			return fmt.Errorf("%w: execution closure text fallback %s refused: refusal fallback row does not prove the refused chain of %s", ErrConflict, key, card.Anchor)
		}
		// Task scope: a named task on the closure row never converts against a
		// proof row naming a different task; blank legacy task ids stay
		// compatible within the same anchor.
		if p.ExecutionTaskID != "" && proofPayload.ExecutionTaskID != "" && p.ExecutionTaskID != proofPayload.ExecutionTaskID {
			return fmt.Errorf("%w: execution closure text fallback %s refused: foreign task %s on refused anchor %s", ErrConflict, key, p.ExecutionTaskID, card.Anchor)
		}
		// Effective recipient/topic scope: the derived bottom text must land
		// on the topic the refused chain lived on (the no-anchor-eligibility
		// dispatch branch also runs on wrong-topic anchors). The sender's
		// topic rule applies to both rows and recipients resolve against the
		// binding; blank legacy bot/chat columns stay compatible.
		closureRoot := p.ReplyTo
		if closureRoot == "" {
			closureRoot = item.RootMessageID
		}
		proofRoot := proofPayload.ReplyTo
		if proofRoot == "" {
			proofRoot = proof.RootMessageID
		}
		closureBot, closureChat, _, err := effectiveOutboxScopeTx(tx, item)
		if err != nil {
			return err
		}
		proofBot, proofChat, _, err := effectiveOutboxScopeTx(tx, proof)
		if err != nil {
			return err
		}
		if closureRoot == "" || closureRoot != proofRoot ||
			(closureBot != "" && proofBot != "" && closureBot != proofBot) ||
			(closureChat != "" && proofChat != "" && closureChat != proofChat) {
			return fmt.Errorf("%w: execution closure text fallback %s refused: foreign topic or recipient on refused anchor %s", ErrConflict, key, card.Anchor)
		}
		replyTo := p.ReplyTo
		if replyTo == "" {
			replyTo = item.RootMessageID
		}
		encoded, err := replacePayloadText(item.Payload, text)
		if err != nil {
			return fmt.Errorf("%w: execution closure text fallback %s refused: %v", ErrConflict, key, err)
		}
		if encoded, err = setPayloadField(encoded, "reply_to", replyTo); err != nil {
			return fmt.Errorf("%w: execution closure text fallback %s refused: %v", ErrConflict, key, err)
		}
		if encoded, err = setPayloadField(encoded, archivedExecutionCardMarker, card); err != nil {
			return fmt.Errorf("%w: execution closure text fallback %s refused: %v", ErrConflict, key, err)
		}
		if encoded, err = removePayloadKeys(encoded, intakeCardMarker); err != nil {
			return fmt.Errorf("%w: execution closure text fallback %s refused: %v", ErrConflict, key, err)
		}
		derived := Outbox{
			Key: ExecutionFallbackKeyPrefix + key, Bot: item.Bot, ChatID: item.ChatID, ThreadID: item.ThreadID,
			RootMessageID: item.RootMessageID, IssueKey: item.IssueKey, Payload: encoded,
		}
		// Insert-or-hit: a replayed conversion finds the earlier fallback row
		// and can never create a second send identity.
		if _, err := enqueueOutboxTx(tx, derived, s.now()); err != nil {
			return err
		}
		result, err := tx.Exec("UPDATE outbox SET status=? WHERE key=? AND status=?",
			OutboxSent, key, OutboxPending)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return fmt.Errorf("%w: execution closure text fallback %s changed concurrently", ErrConflict, key)
		}
		return nil
	})
}

// ListParkedOutbox returns items parked past the retry deadline, for status
// display and manual inspection.
func (s *Store) ListParkedOutbox(ctx context.Context) ([]Outbox, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+outboxColumns+" FROM outbox WHERE status=? ORDER BY id", OutboxParked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		item, err := scanOutbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// CompleteOutbox marks an item sent. Root records require the Feishu
// message id and atomically fill the binding's empty root_message_id and
// thread_id (threadID when given, else messageID). Action or reaction
// completions may omit the message id. Repeated completion with the same
// message id is idempotent; a conflicting id is ErrConflict.
//
// Completing a durable preflight notice with a nonempty remote id also
// atomically records the handled internal assistant delivery receipt keyed
// to that item: the position barrier the intake runner uses to admit only
// turns that arrived after the requester could actually have seen the
// notice. Empty (or whitespace-only) acknowledgements never commit a
// receipt; upgrading a previously sent-empty notice to the real remote id
// commits the receipt in that same transaction.
//
// A recovery row completes only under the same one-transaction proof: a
// nonblank remote id distinct from the original journal target, and an
// exact match against the recovery derived from the PARKED original (same
// derivation as staging) — route/thread, qualifying original and
// byte-exact plain-text payload. A fabricated recovery-shaped row is
// refused without ever being marked sent, and a sent-empty recovery state
// can never exist or be upgraded.
func (s *Store) CompleteOutbox(ctx context.Context, key, messageID string, threadID ...string) error {
	return s.completeOutbox(ctx, key, messageID, false, 0, 0, "", threadID...)
}

// CompleteOutboxCreate records one confirmed message creation together with
// the response's server creation timestamp, so the topic timeline row for
// a delivered card carries the comparable authoritative creation fact
// (issue #417 review) instead of the local completion instant. The row's
// created_at keeps its local observation semantics; only the
// remote_created_at column receives the server fact, and only when the
// receipt carried a usable timestamp.
func (s *Store) CompleteOutboxCreate(ctx context.Context, key, messageID, threadID string, sentAtMS int64) error {
	return s.completeOutbox(ctx, key, messageID, false, 0, sentAtMS, "", threadID)
}

// CompleteRemoteIntakeReply durably records a Feishu acknowledgement and
// its timestamp together so a restarted Bridge can prove prompt delivery.
func (s *Store) CompleteRemoteIntakeReply(ctx context.Context, key, messageID, threadID string, sentAtMS int64) error {
	if !strings.HasPrefix(key, RemoteIntakeReplyPrefix) || strings.TrimSpace(messageID) == "" {
		return ErrConflict
	}
	return s.completeOutbox(ctx, key, messageID, true, sentAtMS, 0, "", threadID)
}

// CompleteRemoteIntakeArtifactReply records the Feishu acknowledgement and,
// for artifact rows, the delivered per-item receipt in the same transaction,
// leaving no window where a sent row lacks its durable receipt.
func (s *Store) CompleteRemoteIntakeArtifactReply(ctx context.Context, key, messageID, threadID string, sentAtMS int64, receipt string) error {
	if !strings.HasPrefix(key, RemoteIntakeReplyPrefix) || strings.TrimSpace(messageID) == "" {
		return ErrConflict
	}
	if receipt != "" && receipt != RemoteArtifactDelivered {
		return fmt.Errorf("remote artifact completion receipt %q is not %q", receipt, RemoteArtifactDelivered)
	}
	return s.completeOutbox(ctx, key, messageID, true, sentAtMS, 0, receipt, threadID)
}

func (s *Store) completeOutbox(ctx context.Context, key, messageID string, remote bool, sentAtMS, createdSentAtMS int64, receipt string, threadID ...string) error {
	thread := ""
	if len(threadID) > 0 {
		thread = threadID[0]
	}
	// Only a real, non-blank remote id proves delivery; whitespace-only
	// ids are ignored for the preflight receipt.
	confirmedID := strings.TrimSpace(messageID)
	recoveryKey := IsPreflightRecoveryKey(key)
	if recoveryKey && confirmedID == "" {
		return fmt.Errorf("%w: recovery outbox %s requires a nonblank feishu message id", ErrConflict, key)
	}
	return s.Change(ctx, func(tx *Tx) error {
		item, err := readOutboxTx(tx, key)
		if err != nil {
			return err
		}
		if remote {
			var p OutboundPayload
			if item.Root || json.Unmarshal(item.Payload, &p) != nil || p.ReplyTo == "" || p.ReplyTo != item.RootMessageID || p.IntakeCard != nil || p.AttentionCard != nil || p.ScanRepo != "" || p.Reaction != "" {
				return ErrConflict
			}
			if item.Status == OutboxSent && (item.MessageID == "" || p.RemoteIntakeSentAt <= 0) {
				return ErrConflict
			}
		}
		if item.PreflightProofOversized() {
			// Fail closed on oversized proof: such text can never reach the
			// requester unclipped, so no completion — pending, sent replay
			// or upgrade — may ever record it as delivered.
			return fmt.Errorf("%w: preflight proof %s exceeds the outgoing budget and is refused", ErrConflict, key)
		}
		if recoveryKey && item.Status == OutboxPending {
			// Recovery proof only: validate the exact derived recovery against
			// the parked original BEFORE any state change.
			if err := validatePreflightRecoveryCompletionTx(tx, item, key, confirmedID); err != nil {
				return err
			}
		}
		switch item.Status {
		case OutboxSent:
			if messageID != "" && item.MessageID != "" && item.MessageID != messageID {
				return fmt.Errorf("%w: outbox %s already sent as %s", ErrConflict, key, item.MessageID)
			}
			if messageID != "" && item.MessageID == "" {
				if recoveryKey {
					// A recovery row can never sit sent-empty: the completion
					// above always carries a validated nonblank id, so an
					// upgrade path would only fabricate history.
					return fmt.Errorf("%w: recovery outbox %s cannot be upgraded from an empty acknowledgement", ErrConflict, key)
				}
				if _, err := tx.Exec("UPDATE outbox SET message_id=? WHERE key=?", messageID, key); err != nil {
					return err
				}
				// Upgrading a previously empty acknowledgement to the real
				// remote id is the same confirmed delivery: commit the preflight
				// receipt in this same transaction.
				if confirmedID != "" && isPreflightDeliveryKey(item.Key) {
					if err := insertPreflightReceiptTx(tx, item.Key, s.now()); err != nil {
						return err
					}
				}
			}
			if receipt != "" {
				if err := stampRemoteArtifactReceiptTx(tx, key, item.Payload, receipt); err != nil {
					return err
				}
			}
			return nil
		case OutboxParked:
			return fmt.Errorf("%w: outbox %s is parked past the retry deadline", ErrConflict, key)
		}
		if item.Root && strings.TrimSpace(messageID) == "" {
			return fmt.Errorf("root outbox %s requires a feishu message id to complete", key)
		}
		result, err := tx.Exec(
			"UPDATE outbox SET status=?,"+
				" message_id=CASE WHEN ? != '' THEN ? ELSE message_id END"+
				" WHERE key=? AND status=?",
			OutboxSent, messageID, messageID, key, OutboxPending)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("%w: outbox %s changed concurrently", ErrConflict, key)
		}
		if receipt != "" {
			if err := stampRemoteArtifactReceiptTx(tx, key, item.Payload, receipt); err != nil {
				return err
			}
		}
		if item.Root && item.IssueKey != "" {
			binding, err := readBindingTx(tx, item.IssueKey)
			if err != nil {
				return err
			}
			threadValue := thread
			if threadValue == "" {
				threadValue = messageID
			}
			// A root record reserves the binding locator only when the exact
			// locators match or the stored ones were empty; an already
			// confirmed different root is refused before marking "sent" so a
			// replay can never flip the answer.
			if binding.RootMessageID != "" && binding.RootMessageID != messageID {
				return fmt.Errorf("%w: issue %s root already confirmed as %s", ErrConflict, item.IssueKey, binding.RootMessageID)
			}
			if binding.ThreadID != "" && threadValue != "" && binding.ThreadID != threadValue {
				return fmt.Errorf("%w: issue %s thread already confirmed as %s", ErrConflict, item.IssueKey, binding.ThreadID)
			}
			// A root record completes a placeholder topic: fill the binding
			// locator only while it is still empty and never overwrite a
			// trusted locator or create a second root.
			if _, err := tx.Exec(
				"UPDATE thread_bindings SET"+
					" root_message_id=CASE WHEN root_message_id='' THEN ? ELSE root_message_id END,"+
					" thread_id=CASE WHEN thread_id='' THEN ? ELSE thread_id END,"+
					" updated_at=?"+
					" WHERE issue_key=? AND root_message_id=''",
				messageID, threadValue, ms(s.now()), item.IssueKey); err != nil {
				return err
			}
		}
		if remote {
			if sentAtMS <= 0 {
				sentAtMS = ms(s.now())
			}
			if _, err := tx.Exec("UPDATE outbox SET payload=json_set(CAST(payload AS TEXT), '$.remote_intake_sent_at', ?), thread_id=CASE WHEN ? != '' THEN ? ELSE thread_id END WHERE key=?", sentAtMS, thread, thread, key); err != nil {
				return err
			}
		}
		// Confirmed delivery of a specific preflight notice or recovery: the
		// atomic handled internal receipt. A receipt write failure fails the
		// whole completion, so "sent" and "provably delivered" stay one durable
		// fact; the item stays pending and Feishu's client-UUID dedupe keeps
		// the eventual retry from double-sending.
		if confirmedID != "" {
			if isPreflightDeliveryKey(item.Key) {
				if err := insertPreflightReceiptTx(tx, item.Key, s.now()); err != nil {
					return err
				}
				return recordTopicTimelineDeliveryTx(tx, item, confirmedID, thread, s.now(), createdSentAtMS)
			}
			if err := recordIntakeScopeDelivery(tx, item, s.now()); err != nil {
				return err
			}
			return recordTopicTimelineDeliveryTx(tx, item, confirmedID, thread, s.now(), createdSentAtMS)
		}
		return nil
	})
}

// recordTopicTimelineDeliveryTx records one delivered message in the topic
// timeline (issue #417) inside the completion transaction, so "sent" and
// "observed" stay one durable fact. A patch of a card message never records
// a row — patching does not move the message's timeline position — while
// every posted message (a card-anchor creation or visible text) does. The
// effective recipient scope follows the PendingOutbox rule: a binding for
// the row's issue wins over blank legacy columns, so evidence stays scoped
// to the actual bot/chat. Undecodable payloads record nothing and never
// fail the completion.
func recordTopicTimelineDeliveryTx(tx *Tx, item Outbox, messageID, thread string, now time.Time, createdSentAtMS int64) error {
	var p OutboundPayload
	if len(item.Payload) > 0 && json.Unmarshal(item.Payload, &p) != nil {
		return nil
	}
	bot, chat, bindRoot, err := effectiveOutboxScopeTx(tx, item)
	if err != nil {
		return err
	}
	root := item.RootMessageID
	if root == "" {
		root = bindRoot
	}
	if item.Root {
		root = messageID // the topic root message defines the root alias
	}
	topic := item.ThreadID
	if topic == "" {
		topic = thread
	}
	card := 0
	if p.IntakeCard != nil {
		if item.Key != p.IntakeCard.Anchor {
			return nil // PATCH receipt: the anchor message keeps its position
		}
		if strings.HasPrefix(p.IntakeCard.Anchor, executionCardAnchorPrefix) {
			// Only execution-card anchor creations hold a timeline position.
			card = 1
		}
		// Ordinary Intake card creates (progress cards, preflight notices)
		// are visible conversation like any posted message, so they record
		// card=0 below.
	} else if p.Text == "" {
		return nil // reactions, scans and other non-post completions
	}
	remoteAt := int64(0)
	if createdSentAtMS > 0 {
		remoteAt = createdSentAtMS
	}
	return insertTopicMessageTx(tx, bot, chat, root, topic, messageID, card, "outbox", ms(now), remoteAt)
}

// recordIntakeScopeDelivery scopes a confirmed plain-text reply to its
// Intake conversation. Card checkpoints and locally resolved rows cannot
// produce this receipt. Legacy sent rows stay unproven.
func recordIntakeScopeDelivery(tx *Tx, item Outbox, now time.Time) error {
	intakeID, _, ok := prefixedIntakeKey(item.Key, "scope:")
	if !ok || item.Root {
		return nil
	}
	var payload OutboundPayload
	if json.Unmarshal(item.Payload, &payload) != nil || payload.IntakeCard != nil ||
		payload.Reaction != "" || payload.AttentionCard != nil || payload.ScanRepo != "" ||
		payload.ExecutionCardPatchMessageID != "" || len(payload.MentionOpenIDs) != 0 ||
		payload.ReplyTo == "" || strings.TrimSpace(payload.Text) == "" || !feishu.FitsPlainOutgoingBudget(payload.Text) {
		return nil
	}
	in, err := readIntakeTx(tx, intakeID)
	if err != nil {
		return err
	}
	if item.Bot != in.Bot || item.ChatID != in.ChatID || payload.ReplyTo != in.RootMessageID {
		return nil
	}
	return insertIntakeReceiptTx(tx, intakeID, IntakeScopeReceiptMessageID(item.Key), "", IntakeScopeReceiptIntent, now)
}

// isPreflightDeliveryKey reports whether a confirmed-delivery receipt is
// keyed to the row: exact preflight notice keys and exact preflight
// recovery keys only. Progress and reply keys never commit a receipt.
func isPreflightDeliveryKey(key string) bool {
	return IsPreflightNoticeKey(key) || IsPreflightRecoveryKey(key)
}

// validatePreflightRecoveryCompletionTx proves, inside the caller's
// transaction, that the completing row IS the recovery derived from the
// parked original: the original notice row (exact intake/through) must
// exist, be parked and pass the full qualifying predicate, and the
// completing row's routing and plain-text payload must match the derived
// recovery exactly. The remote id must also differ from the original's
// journaled dispatch target. Any mismatch is ErrConflict and leaves every
// row untouched, so fabricated recovery-shaped text can never produce a
// receipt.
func validatePreflightRecoveryCompletionTx(tx *Tx, recovery Outbox, key, remoteID string) error {
	intakeID, through, ok := preflightRecoveryComponents(key)
	if !ok {
		return fmt.Errorf("%w: recovery outbox %s does not name an intake", ErrConflict, key)
	}
	original, err := readOutboxTx(tx, PreflightNoticeKey(intakeID, through))
	if err != nil {
		return fmt.Errorf("%w: recovery outbox %s refused: no parked original notice (%v)", ErrConflict, key, err)
	}
	var op OutboundPayload
	if err := json.Unmarshal(original.Payload, &op); err != nil {
		return fmt.Errorf("%w: recovery outbox %s refused: undecodable original", ErrConflict, key)
	}
	p, qualified := preflightRecoverySource(original, op.ExecutionCardPatchMessageID)
	if !qualified || original.Status != OutboxParked {
		return fmt.Errorf("%w: recovery outbox %s refused: original is not a qualifying parked notice", ErrConflict, key)
	}
	if remoteID == p.ExecutionCardPatchMessageID {
		return fmt.Errorf("%w: recovery outbox %s refused: remote id matches the original journal target", ErrConflict, key)
	}
	expected, ok := derivePreflightRecoveryRow(original, p)
	if !ok {
		return fmt.Errorf("%w: recovery outbox %s refused: undecodable original", ErrConflict, key)
	}
	if recovery.Root || recovery.Bot != expected.Bot || recovery.ChatID != expected.ChatID ||
		recovery.ThreadID != expected.ThreadID || recovery.RootMessageID != expected.RootMessageID ||
		recovery.IssueKey != expected.IssueKey {
		return fmt.Errorf("%w: recovery outbox %s refused: routing does not match the parked original", ErrConflict, key)
	}
	if !bytes.Equal(recovery.Payload, expected.Payload) {
		return fmt.Errorf("%w: recovery outbox %s refused: payload does not match the parked original", ErrConflict, key)
	}
	return nil
}

// outboxPrefix prefixes each column of a comma-separated column list.
func outboxPrefix(prefix, columns string) string {
	return intakePrefix(prefix, columns)
}

// RemoteIntakeLocator recovers the opposite side of a known Feishu locator
// from a confirmed remote Intake reply, even after restarting the bridge.
func (s *Store) RemoteIntakeLocator(ctx context.Context, bot, chat, locator string, byThread bool) (string, error) {
	if bot == "" || chat == "" || locator == "" {
		return "", ErrNotFound
	}
	selected, condition := "thread_id", "root_message_id"
	if byThread {
		selected, condition = condition, selected
	}
	q := "SELECT DISTINCT " + selected + " FROM outbox WHERE bot=? AND chat_id=? AND " + condition + "=? AND " + selected + "!='' AND status=? AND key LIKE ? LIMIT 2"
	rows, err := s.db.QueryContext(ctx, q, bot, chat, locator, OutboxSent, RemoteIntakeReplyPrefix+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", err
		}
		return "", ErrNotFound
	}
	var found string
	if err := rows.Scan(&found); err != nil {
		return "", err
	}
	if rows.Next() {
		return "", ErrConflict
	}
	return found, rows.Err()
}
