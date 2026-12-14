package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// Durable external-wait substrate (issue #454). A task parked on a waitable
// external failure keeps the legacy queued state and carries a persisted
// client overlay, so unmodified clients see a normal queued task while
// current clients render the optional external_wait member. The interrupted
// phase is pinned in resume_state exactly like the other parked transitions.
// Admission (Claim) is gated by the persisted due instant on every claim
// path, including the queued merge priority, and a parked task holds no
// concurrency slot because slot accounting only counts active states.
//
// The episode {class,attempts,first_failed_at,cause,...} is the durable
// unit that survives admission: a claim is an attempt, not recovery, so
// consecutive failures keep escalating the configured backoff and keep the
// once-per-episode notice clock running. The episode clears on proven
// progress (explicit clear), terminal states and reconcile pauses, and a
// needs-human episode's group membership leaves only on those ends or on an
// actionable cause change.

// Wait failure classes accepted on a park. The values match the typed
// classification carried by Git and GitHub CLI failures.
const (
	WaitClassWaitable   = "waitable"
	WaitClassNeedsHuman = "needs_human"
)

// External event types. task.wait_needs_human is created once per durable
// cause group; task.wait_needs_human_members carries that group's identity
// and full membership on every actual join or leave, so readers that already
// consumed the initial notice can update instead of seeing a second notice.
// task.wait_notice is the once-per-episode informational notice.
const (
	EventWaitNeedsHuman       = "task.wait_needs_human"
	EventWaitNeedsHumanMember = "task.wait_needs_human_members"
	EventWaitNotice           = "task.wait_notice"
)

// maxWaitCauseRunes matches the bounded single-line cause the CLI adapters
// already produce; the store applies it defensively so any caller stays
// within the persisted bound.
const maxWaitCauseRunes = 240

// ExternalWait is the client-facing overlay of one parked wait. It is
// present only while the task is parked in the queued state; admission
// clears it so an active attempt is never exposed as currently waiting.
type ExternalWait struct {
	Phase         string    `json:"phase"`
	Class         string    `json:"class"`
	Reason        string    `json:"reason"`
	Attempts      int       `json:"attempts"`
	FirstFailedAt time.Time `json:"first_failed_at"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
}

// GitHub notice delivery states carried by WaitEpisode.NoticeGithub
// (issue #455). The empty state has not attempted the episode's GitHub
// comment yet; Attempted marks the initial write whose remote outcome is
// unknown, so the next pass must reconcile through the marker read-back
// before any replay; Replaying marks the single absence-authorized replay
// claimed durably — its pass performs the only POST that state ever
// issues, and later passes reconcile by read-back alone. A positive
// decimal value records the delivered comment id; Refused closes the
// delivery after a positively identified deterministic refusal; Parked
// closes it after an unresolved replay. All three terminal states leave
// the selection, so a settled, refused or parked notice never repeats
// across reprocessing and restarts, and the POST budget stays bounded at
// one initial write plus one replay.
const (
	WaitNoticeGithubAttempted = "attempted"
	WaitNoticeGithubReplaying = "replaying"
	WaitNoticeGithubRefused   = "refused"
	WaitNoticeGithubParked    = "parked"
)

// WaitEpisode is the internal, non-public episode bookkeeping that survives
// admission. FirstFailedAt starts the episode's notice clock; NoticeAt
// records that the once-per-episode notice already fired, which restarts and
// intervening attempts must not repeat. NoticeGithub carries that notice's
// GitHub comment delivery state with the same episode lifetime: it survives
// claims and re-parks and disappears only when the episode ends, so a
// recovered wait can never publish a stale unsent notice. PeerWait records
// that the latest park of the episode answered a lane blockage caused by
// another task's wait instead of a new external failure of this task; the
// next ordinary park clears it.
type WaitEpisode struct {
	Class         string    `json:"class"`
	CauseKey      string    `json:"cause_key"`
	Reason        string    `json:"reason"`
	Phase         string    `json:"phase"`
	Attempts      int       `json:"attempts"`
	FirstFailedAt time.Time `json:"first_failed_at"`
	NoticeAt      time.Time `json:"notice_at"`
	PeerWait      bool      `json:"peer_wait,omitempty"`
	NoticeGithub  string    `json:"notice_github,omitempty"`
	// ModelRetryAttempts and ModelFirstFailedAt carry the independent
	// Reviewer's temporary model-limit budget (issue #516) across parks:
	// a generic park — including an unrelated GitHub wait between two model
	// failures — preserves them, so the bounded model retry deadline and
	// attempt count survive restarts, admissions and intervening waits.
	// ModelNotBefore persists an explicit provider retry instant; retry_now
	// cannot advance the due gate before it.
	ModelRetryAttempts int       `json:"model_retry_attempts,omitempty"`
	ModelFirstFailedAt time.Time `json:"model_first_failed_at,omitempty"`
	ModelNotBefore     time.Time `json:"model_not_before,omitempty"`
}

// WaitNoticeGithubCommentID returns the delivered GitHub comment id
// recorded on the episode, or 0 when the delivery state is not a recorded
// id (not attempted, unknown outcome, or definitively refused).
func (e *WaitEpisode) WaitNoticeGithubCommentID() int64 {
	id, err := strconv.ParseInt(e.NoticeGithub, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// waitNoticeGithubSettled reports whether the episode's GitHub notice
// delivery reached a terminal state: a recorded comment id, a positively
// identified refusal, or a parked unresolved replay. The three live states
// (not attempted, unknown initial write, claimed replay) select for the
// pass; only the replaying state is ever allowed to write again, and only
// inside the pass that claims it.
func (e *WaitEpisode) waitNoticeGithubSettled() bool {
	switch e.NoticeGithub {
	case "", WaitNoticeGithubAttempted, WaitNoticeGithubReplaying:
		return false
	default:
		return true
	}
}

// validWaitNoticeGithubState accepts exactly the delivery-state vocabulary
// the store persists: the three live states and a positive delivered id.
func validWaitNoticeGithubState(state string) bool {
	switch state {
	case "", WaitNoticeGithubAttempted, WaitNoticeGithubReplaying,
		WaitNoticeGithubRefused, WaitNoticeGithubParked:
		return true
	}
	id, err := strconv.ParseInt(state, 10, 64)
	return err == nil && id > 0
}

// validWaitNoticeGithubTransition enforces the delivery state machine at
// the persistence boundary, so a caller bug can never re-arm a terminal
// delivery, replay an already settled state, or move a state the
// publishing pass never owns:
//
//	""          -> attempted                     (initial claim)
//	attempted   -> replaying                     (absence-authorized replay claim)
//	attempted   -> refused                       (positively identified refusal)
//	replaying   -> refused | parked              (refusal, or unresolved replay parked)
//	attempted | replaying -> <positive id>       (read-back settlement)
func validWaitNoticeGithubTransition(from, to string) bool {
	if id, err := strconv.ParseInt(to, 10, 64); err == nil && id > 0 {
		return from == WaitNoticeGithubAttempted || from == WaitNoticeGithubReplaying
	}
	switch {
	case from == "" && to == WaitNoticeGithubAttempted:
		return true
	case from == WaitNoticeGithubAttempted && to == WaitNoticeGithubReplaying,
		from == WaitNoticeGithubAttempted && to == WaitNoticeGithubRefused,
		from == WaitNoticeGithubReplaying && to == WaitNoticeGithubRefused,
		from == WaitNoticeGithubReplaying && to == WaitNoticeGithubParked:
		return true
	}
	return false
}

// WaitGroupMember is one task's entry in a persisted needs-human cause
// group. Phase and Reason retain that member's own wait context.
type WaitGroupMember struct {
	TaskID string `json:"task_id"`
	Phase  string `json:"phase"`
	Reason string `json:"reason"`
}

// waitNeedsHumanEvent is the payload of both needs-human event types: the
// per-group notice on creation and the membership updates that follow.
type waitNeedsHumanEvent struct {
	Group   string            `json:"group"`
	Class   string            `json:"class"`
	Cause   string            `json:"cause"`
	Members []WaitGroupMember `json:"members"`
}

// waitNoticeEvent is the once-per-episode informational notice. For a task
// currently mid-attempt (claimed but not yet parked again) NextAttemptAt
// stays nil: there is no scheduled next attempt to report.
type waitNoticeEvent struct {
	TaskID        string     `json:"task_id"`
	Phase         string     `json:"phase"`
	Class         string     `json:"class"`
	Reason        string     `json:"reason"`
	Attempts      int        `json:"attempts"`
	FirstFailedAt time.Time  `json:"first_failed_at"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
}

// ExternalWaitPark names one park of an active task onto an external
// failure. FailedAt and NextAttempt are explicit so tests pin the clock;
// NextAttempt is the caller's now plus the configured backoff for the
// resulting attempt (Config.ExternalBackoffDelay). ResumePhase and
// ResumeAction are the caller's ordinary resume derivation: the phase the
// automatic admission will restore and the ordinary queued action it will
// carry. Explicit consent never passes through — anything but the ordinary
// resume action is rejected, and any persisted explicit-consent marker is
// replaced on park. PeerWait marks a park taken on a lane blockage caused by
// another task's wait (mergequeue.ErrPublishWaiting) rather than a new
// external failure of this task: the episode records it so the recorded
// publishing batch can treat the member as retaining its authorization
// while every other gate — eligibility, fresh claims, pruning — still sees
// a parked wait.
type ExternalWaitPark struct {
	Class        string
	CauseKey     string
	Reason       string
	FailedAt     time.Time
	NextAttempt  time.Time
	ResumePhase  string
	ResumeAction string
	PeerWait     bool
}

// waitGroupKey derives the stable group identity from the failure class and
// the normalized actionable cause. Callers own the normalization: the key
// input must already exclude per-task paths, timestamps and request ids, so
// genuinely different repair targets stay in different groups.
func waitGroupKey(class, causeKey string) string {
	sum := sha256.Sum256([]byte(class + "\x00" + causeKey))
	return hex.EncodeToString(sum[:])
}

// boundWaitCause folds control runes into spaces and caps the cause at the
// shared single-line bound. Redaction remains the producer's duty; the store
// only enforces the persisted shape.
func boundWaitCause(cause string) string {
	line := strings.Join(strings.Fields(
		strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, cause)), " ")
	runes := []rune(line)
	if len(runes) <= maxWaitCauseRunes {
		return line
	}
	const marker = "…"
	keep := maxWaitCauseRunes - len([]rune(marker))
	head := keep * 2 / 3
	tail := keep - head
	return string(runes[:head]) + marker + string(runes[len(runes)-tail:])
}

func validWaitClass(class string) bool {
	return class == WaitClassWaitable || class == WaitClassNeedsHuman
}

// validResumePhase names the phases an automatic admission may restore. They
// are exactly the active phases a park can interrupt.
func validResumePhase(phase string) bool {
	return phase == Running || phase == Reviewing || phase == Merging
}

// ParkExternalWait parks the caller's observed task snapshot onto an
// external failure inside the caller's transaction, for finalization paths
// that already hold ownership (scheduler finishTask and the runner's fail
// path). Safety is checked against the reloaded row: the expected revision
// and execution generation must both still match, so a concurrent claim or
// a stale snapshot can never park a task it does not own. The park pins
// ResumeState to park.ResumePhase, replaces any persisted explicit-consent
// action with the ordinary one, preserves the pending-effect journal, and
// emits the ordinary task.updated event with the overlay. A needs-human park
// joins its cause group in the same transaction: the group's creation emits
// one task.wait_needs_human, and an actual membership join emits the
// membership-update event. No attention row is created.
func (tx *Tx) ParkExternalWait(expected Task, park ExternalWaitPark) (Task, error) {
	current, err := tx.Task(expected.ID)
	if err != nil {
		return Task{}, err
	}
	if current.Revision != expected.Revision || current.ExecutionGeneration != expected.ExecutionGeneration {
		return current, ErrConflict
	}
	// An active task parks from the failure of its own stage. A queued merge
	// hand-off parks again when its Git lane fails waitably before the
	// hand-off is admitted — that parked shape is the only queued state a
	// park accepts, and it can only keep pinning the merge phase.
	active := IsActive(current.State)
	mergeParked := current.State == Queued && current.ResumeState == Merging
	if !active && !mergeParked {
		return current, ErrConflict
	}
	if !active && park.ResumePhase != Merging {
		return current, ErrConflict
	}
	if !validWaitClass(park.Class) {
		return current, fmt.Errorf("external wait class %q is not a wait failure class", park.Class)
	}
	if strings.TrimSpace(park.CauseKey) == "" || strings.ContainsFunc(park.CauseKey, unicode.IsControl) {
		return current, fmt.Errorf("external wait cause key must be a normalized, single-line actionable cause")
	}
	if strings.TrimSpace(park.Reason) == "" {
		return current, fmt.Errorf("external wait reason must carry the redacted cause")
	}
	if park.FailedAt.IsZero() || park.NextAttempt.IsZero() {
		return current, fmt.Errorf("external wait park requires explicit failure and next-attempt instants")
	}
	if !validResumePhase(park.ResumePhase) {
		return current, fmt.Errorf("external wait resume phase %q is not a resumable active phase", park.ResumePhase)
	}
	if park.ResumeAction != "" && park.ResumeAction != reconcile.Resume {
		return current, fmt.Errorf("external wait resume action %q is not the ordinary resume action", park.ResumeAction)
	}

	// The episode continues across admissions: a claim is an attempt, not
	// recovery. Only real progress, a terminal or deterministic pause, or an
	// actionable cause change ends it. PeerWait always reflects the latest
	// park: an ordinary park clears it, so a genuine failure after a
	// lane-blockage park blocks the recorded batch again.
	previous := current.WaitEpisode
	reason := boundWaitCause(park.Reason)
	episode := WaitEpisode{
		Class:    park.Class,
		CauseKey: park.CauseKey,
		Reason:   reason,
		Phase:    park.ResumePhase,
		Attempts: 1,
		PeerWait: park.PeerWait,
	}
	if previous != nil {
		episode.Attempts = previous.Attempts + 1
		episode.FirstFailedAt = previous.FirstFailedAt
		episode.NoticeAt = previous.NoticeAt
		episode.NoticeGithub = previous.NoticeGithub
		episode.ModelRetryAttempts = previous.ModelRetryAttempts
		episode.ModelFirstFailedAt = previous.ModelFirstFailedAt
		episode.ModelNotBefore = previous.ModelNotBefore
	} else {
		episode.FirstFailedAt = park.FailedAt
	}
	parked := ExternalWait{
		Phase:         park.ResumePhase,
		Class:         park.Class,
		Reason:        reason,
		Attempts:      episode.Attempts,
		FirstFailedAt: episode.FirstFailedAt,
		NextAttemptAt: park.NextAttempt,
	}
	causeChanged := previous != nil &&
		(previous.CauseKey != park.CauseKey || previous.Class != park.Class)

	// A waitable or needs-human external failure supersedes the hosted-CI
	// wait's DUE SCHEDULE only: the external overlay alone owns the next
	// attempt. The CI record itself survives when its binding still matches
	// the parked task — same resumable phase, same candidate HEAD, no
	// pending write intent — so an intermittent classified outage does not
	// reset the CI episode's clock (FirstPendingAt), discard a validated
	// deferred approval, or force a second Reviewer turn once the outage
	// recovers. Obsolete bindings and pending write intents (reconciliation
	// has priority) still retire the record atomically here; the next
	// admission revalidates the full binding (PR/Issue digests, base) and
	// retires the record there when it no longer matches.
	if current.CIWait != nil && (current.PendingEffect != "" ||
		current.CIWait.Phase != park.ResumePhase || current.CIWait.PRNumber != current.PRNumber ||
		(park.ResumePhase == Merging && current.CIWait.HeadSHA != current.ReviewedSHA)) {
		current.CIWait = nil
	}
	// The pending-effect journal survives: the next admission reconciles an
	// uncertain remote write before replaying it. Explicit consent never
	// rides an automatic admission, so the action is always the ordinary one.
	current.ExternalWait = &parked
	current.WaitEpisode = &episode
	current.WaitDue = park.NextAttempt
	current.State = Queued
	current.ResumeState = park.ResumePhase
	current.ReconcileAction = park.ResumeAction
	if err := tx.SaveTask(&current); err != nil {
		return current, err
	}
	if causeChanged && previous.Class == WaitClassNeedsHuman {
		// The previous needs-human episode's group no longer lists this task.
		if err := tx.waitGroupLeave(current.ID, previous.Class, previous.CauseKey, park.FailedAt); err != nil {
			return current, err
		}
	}
	if parked.Class == WaitClassNeedsHuman {
		if err := tx.waitGroupJoin(current, parked, park.FailedAt); err != nil {
			return current, err
		}
	}
	return current, nil
}

// ExternalWaitParkReview is the review model-wait park (issue #516): the
// task is parked on the ordinary queued state with resume_state=reviewing
// so the due admission re-enters the ordinary review entry gates, and the
// wait episode's Class is WaitClassWaitable so every generic wait consumer
// (overlay projection, notices, recovery guidance) renders the same
// temporary-wait semantics as any other parked failure. The reason is the
// caller's bounded, redacted single line naming the retry instant.
type ExternalWaitParkReview struct {
	ReviewBinding
	RunID       int64
	Reason      string
	FailedAt    time.Time
	NextAttempt time.Time
	// ProviderNotBefore freezes an explicit provider retry instant into the
	// episode; zero keeps ordinary retry-now semantics.
	ProviderNotBefore time.Time
}

// ParkExternalWaitReview parks a reviewing task on the temporary
// model-limit wait inside the caller's transaction, after FinishRun. The
// caller's current snapshot must still own the task (revision and
// execution generation match; state reviewing, no pending effect), so a
// concurrent claim, cancel or human takeover turns the park into a benign
// conflict. The park carries the wait episode with the caller's already
// persisted attempt budget, preserving FirstFailedAt so the finite total
// deadline survives restarts and admissions.
func (tx *Tx) ParkExternalWaitReview(expected Task, park ExternalWaitParkReview, attempts int) (Task, error) {
	if expected.State != Reviewing || expected.PendingEffect != "" || park.NextAttempt.IsZero() || park.FailedAt.IsZero() {
		return expected, ErrConflict
	}
	if park.Reason == "" {
		return expected, fmt.Errorf("external wait review park requires the redacted reason")
	}
	next := boundWaitCause(park.Reason)
	episode := WaitEpisode{
		Class:              WaitClassWaitable,
		CauseKey:           "reviewer_rate_limit",
		Reason:             next,
		Phase:              Reviewing,
		Attempts:           attempts + 1,
		FirstFailedAt:      park.FailedAt,
		ModelRetryAttempts: attempts + 1,
		ModelFirstFailedAt: park.FailedAt,
		ModelNotBefore:     park.ProviderNotBefore,
	}
	overlay := ExternalWait{
		Phase:         Reviewing,
		Class:         WaitClassWaitable,
		Reason:        next,
		Attempts:      episode.Attempts,
		FirstFailedAt: park.FailedAt,
		NextAttemptAt: park.NextAttempt,
	}
	current := expected
	current.ExternalWait = &overlay
	current.WaitEpisode = &episode
	current.WaitDue = park.NextAttempt
	current.State = Queued
	current.ResumeState = Reviewing
	current.ReconcileAction = reconcile.Resume
	if err := tx.SaveTask(&current); err != nil {
		return current, err
	}
	return current, nil
}

// ParkExternalWaitReview parks a reviewing task on the temporary
// model-limit wait in its own transaction, on top of the same
// revision/execution-generation guard the generic park applies.
func (s *Store) ParkExternalWaitReview(ctx context.Context, expected Task, park ExternalWaitParkReview, attempts int) (Task, error) {
	var parked Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		parked, err = tx.ParkExternalWaitReview(expected, park, attempts)
		return err
	})
	return parked, err
}

// ParkExternalWait parks an active task onto an external failure in its own
// transaction. The expected snapshot must carry the revision and execution
// generation the caller verified; a conflict means the row moved and the
// caller must re-read before deciding again.
func (s *Store) ParkExternalWait(ctx context.Context, expected Task, park ExternalWaitPark) (Task, error) {
	var parked Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		parked, err = tx.ParkExternalWait(expected, park)
		return err
	})
	return parked, err
}

// RetryExternalWait advances one currently waiting task's next attempt to
// now inside the caller's transaction. Only a parked task is eligible: an
// active attempt is not waiting and a fresh queued task never was. The
// state and pinned phase are unchanged, so the execution generation is
// preserved. The CAS save keeps a concurrent admission or cancel from
// losing the update.
func (tx *Tx) RetryExternalWait(id string, now time.Time) (Task, error) {
	task, err := tx.Task(id)
	if err != nil {
		return Task{}, err
	}
	if task.ExternalWait == nil || task.WaitDue.IsZero() {
		return Task{}, ErrConflict
	}
	// An explicit persisted provider deadline for the Reviewer model wait
	// (issue #516) bounds retry-now: the due gate may not move before it.
	// Generic waits and model waits without a provider hint keep the
	// ordinary retry-now semantics.
	if episode := task.WaitEpisode; episode != nil && episode.ModelNotBefore.After(now) {
		return task, &ReviewRetryNotBeforeError{NotBefore: episode.ModelNotBefore}
	}
	task.ExternalWait.NextAttemptAt = now
	task.WaitDue = now
	return task, tx.SaveTask(&task)
}

// ReviewRetryNotBeforeError refuses a manual retry-now advance before the
// persisted explicit provider deadline of a Reviewer model wait. It wraps
// ErrConflict — the existing 409 class — and its single-line message names
// the phase, the bounded provider instant and the actions that remain
// valid for the parked wait (automatic resume, the wait's guarded cancel).
type ReviewRetryNotBeforeError struct {
	NotBefore time.Time
}

func (e *ReviewRetryNotBeforeError) Error() string {
	return "Code review temporary model limit wait: the provider's explicit retry instant (" +
		e.NotBefore.UTC().Format(time.RFC3339) + ") has not been reached yet, so an early retry is unavailable. " +
		"The review resumes automatically at that instant, or the task can be cancelled through the wait\u0027s guarded cancel."
}

func (e *ReviewRetryNotBeforeError) Unwrap() error { return ErrConflict }

// RetryExternalWait advances one currently waiting task's next attempt to
// now in its own transaction.
func (s *Store) RetryExternalWait(ctx context.Context, id string, now time.Time) (Task, error) {
	var task Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		task, err = tx.RetryExternalWait(id, now)
		return err
	})
	return task, err
}

// ClearWaitEpisode ends the wait episode on proven progress, inside the
// caller's transaction. The expected snapshot must carry the revision and
// execution generation the caller verified. Only an unparked task clears:
// a parked wait ends through admission, retry scheduling, cancellation or
// the deterministic pause paths. A needs-human episode's group membership
// leaves in the same transaction.
func (tx *Tx) ClearWaitEpisode(expected Task) (Task, error) {
	current, err := tx.Task(expected.ID)
	if err != nil {
		return Task{}, err
	}
	if current.Revision != expected.Revision || current.ExecutionGeneration != expected.ExecutionGeneration {
		return current, ErrConflict
	}
	if current.ExternalWait != nil || current.WaitDue != (time.Time{}) {
		return current, ErrConflict
	}
	if current.WaitEpisode == nil {
		return current, nil
	}
	episode := *current.WaitEpisode
	current.WaitEpisode = nil
	if err := tx.SaveTask(&current); err != nil {
		return current, err
	}
	if episode.Class == WaitClassNeedsHuman {
		if err := tx.waitGroupLeave(current.ID, episode.Class, episode.CauseKey, time.Now().UTC()); err != nil {
			return current, err
		}
	}
	return current, nil
}

// ClearWaitEpisode ends the wait episode on proven progress in its own
// transaction, guarded by the caller's verified snapshot.
func (s *Store) ClearWaitEpisode(ctx context.Context, expected Task) (Task, error) {
	var cleared Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		cleared, err = tx.ClearWaitEpisode(expected)
		return err
	})
	return cleared, err
}

// clearEpisodeForPause drops the wait bookkeeping when a save transitions a
// task to a state that ends every episode: a terminal state or a
// deterministic reconcile pause that hands control back to a human. A
// needs-human episode's group membership leaves in the same transaction; a
// leave failure fails the whole save like any other write in it.
func (tx *Tx) clearEpisodeForPause(task *Task) error {
	if task.WaitEpisode == nil {
		return nil
	}
	episode := *task.WaitEpisode
	task.ExternalWait = nil
	task.WaitEpisode = nil
	task.WaitDue = time.Time{}
	if episode.Class != WaitClassNeedsHuman {
		return nil
	}
	return tx.waitGroupLeave(task.ID, episode.Class, episode.CauseKey, time.Now().UTC())
}

// NoticeDueExternalWaits emits the once-per-episode notice for every task
// whose episode has accumulated horizon since its first failure and whose
// notice has not fired yet, stamping the episode in the same transaction.
// Selection reads the episode rather than the parked overlay, so a due
// claim at the one-hour boundary cannot swallow the notice: the stamp
// survives the claim and the next evaluation fires. Each stamp write is
// revision-checked without bumping the revision, so a concurrent park or
// clear simply wins and the next evaluation re-checks. A restarted daemon
// finds the stamp persisted and never repeats.
func (s *Store) NoticeDueExternalWaits(ctx context.Context, now time.Time, horizon time.Duration) ([]Task, error) {
	var noticed []Task
	err := s.Change(ctx, func(tx *Tx) error {
		rows, err := tx.Query(`SELECT ` + taskFields + ` FROM tasks WHERE wait_episode_json<>''`)
		if err != nil {
			return err
		}
		tasks, err := collectTasks(rows)
		if err != nil {
			return err
		}
		for _, task := range tasks {
			episode := task.WaitEpisode
			if episode == nil || !episode.NoticeAt.IsZero() ||
				now.Sub(episode.FirstFailedAt) < horizon {
				continue
			}
			event := waitNoticeEvent{
				TaskID:        task.ID,
				Phase:         episode.Phase,
				Class:         episode.Class,
				Reason:        episode.Reason,
				Attempts:      episode.Attempts,
				FirstFailedAt: episode.FirstFailedAt,
			}
			if task.ExternalWait != nil {
				next := task.ExternalWait.NextAttemptAt
				event.NextAttemptAt = &next
			}
			episode.NoticeAt = now
			encoded, err := encode(episode)
			if err != nil {
				return err
			}
			// Stamp without bumping the revision: the notice is episode
			// bookkeeping, and the revision guard alone keeps the write from
			// clobbering a concurrent park or clear.
			result, err := tx.Exec(`UPDATE tasks SET wait_episode_json=? WHERE id=? AND revision=?`,
				encoded, task.ID, task.Revision)
			if err != nil {
				return err
			}
			updated, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if updated == 0 {
				continue
			}
			if err := tx.Event(EventWaitNotice, task.ID, event); err != nil {
				return err
			}
			noticed = append(noticed, task)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return noticed, nil
}

// GitHubWaitNoticeDue lists the tasks whose wait episode has already fired
// its once-per-episode informational notice and whose GitHub comment
// delivery is still live: not attempted, an unknown-outcome initial write,
// or a claimed replay awaiting its read-back, ordered by task id for
// deterministic processing. The query's non-empty wait_episode_json predicate
// bounds the scan in SQLite to rows carrying a live episode — parked or
// mid-attempt tasks only, since recovery, terminal states and
// deterministic pauses clear the episode together with its delivery state
// — so the pass never loads settled, recovered or terminal rows and the
// selection cannot grow beyond the wait set. Selection reads the episode,
// the same bounded wait substrate the notice stamp scans, so a restart
// finds the persisted delivery state and never re-publishes a settled
// notice.
func (s *Store) GitHubWaitNoticeDue(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+taskFields+` FROM tasks
		WHERE wait_episode_json<>'' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	tasks, err := collectTasks(rows)
	if err != nil {
		return nil, err
	}
	var due []Task
	for _, task := range tasks {
		if episode := task.WaitEpisode; episode != nil && !episode.NoticeAt.IsZero() &&
			!episode.waitNoticeGithubSettled() {
			due = append(due, task)
		}
	}
	return due, nil
}

// StampWaitNoticeGithub advances one task's episode GitHub notice delivery
// state in its own transaction. The write lands only while the task still
// carries the same episode — the caller's first-failure instant — in the
// expected prior delivery state, re-read inside the transaction exactly like
// the notice stamp, so a concurrent park, claim, recovery or a second
// publisher pass can never double-claim or advance a moved episode. The
// returned task is the in-transaction snapshot the write landed on — the
// caller renders remote bodies from it, never from an older poll snapshot.
// ok is false when the episode moved on, when the task is gone, or when the
// state vocabulary is invalid; the caller must not write remotely then.
func (s *Store) StampWaitNoticeGithub(ctx context.Context, taskID string,
	firstFailedAt time.Time, from, to string) (Task, bool, error) {
	var stamped Task
	var ok bool
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		stamped, ok, err = tx.StampWaitNoticeGithub(taskID, firstFailedAt, from, to)
		return err
	})
	return stamped, ok, err
}

// StampWaitNoticeGithub is the transaction-scoped CAS behind the Store
// variant, guarded by the current revision without bumping it: the delivery
// state is episode bookkeeping, and the revision check alone keeps the write
// from clobbering a concurrent park or clear.
func (tx *Tx) StampWaitNoticeGithub(taskID string, firstFailedAt time.Time, from, to string) (Task, bool, error) {
	if !validWaitNoticeGithubState(from) || !validWaitNoticeGithubState(to) ||
		!validWaitNoticeGithubTransition(from, to) {
		return Task{}, false, fmt.Errorf("wait notice GitHub state %q -> %q is not a delivery transition", from, to)
	}
	current, err := tx.Task(taskID)
	if errors.Is(err, ErrNotFound) {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, err
	}
	episode := current.WaitEpisode
	if episode == nil || episode.NoticeAt.IsZero() ||
		!episode.FirstFailedAt.Equal(firstFailedAt) || episode.NoticeGithub != from {
		return Task{}, false, nil
	}
	episode.NoticeGithub = to
	encoded, err := encode(episode)
	if err != nil {
		return Task{}, false, err
	}
	result, err := tx.Exec(`UPDATE tasks SET wait_episode_json=? WHERE id=? AND revision=?`,
		encoded, taskID, current.Revision)
	if err != nil {
		return Task{}, false, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return Task{}, false, err
	}
	return current, updated == 1, nil
}

// NextExternalWaitDue reports the earliest next-attempt instant across the
// waiting tasks, for wake-up scheduling between claim polls. ok is false
// when nothing is waiting.
func (s *Store) NextExternalWaitDue(ctx context.Context) (time.Time, bool, error) {
	var due int64
	err := s.db.QueryRowContext(ctx,
		"SELECT COALESCE(MIN(wait_next_attempt_at),0) FROM tasks WHERE wait_next_attempt_at>0").Scan(&due)
	if err != nil || due == 0 {
		return time.Time{}, false, err
	}
	return fromNS(due), true, nil
}

// waitGroupJoin adds the task to its cause group in the caller's
// transaction. Creating the group emits the single task.wait_needs_human
// notice; an actual join afterwards emits the membership-update event with
// the full persisted membership. An already-present member is a no-op, so
// restarts and repeated parks never duplicate either event.
func (tx *Tx) waitGroupJoin(task Task, parked ExternalWait, at time.Time) error {
	key := waitGroupKey(parked.Class, task.WaitEpisode.CauseKey)
	member := WaitGroupMember{TaskID: task.ID, Phase: parked.Phase, Reason: parked.Reason}
	group, err := tx.loadWaitGroup(key)
	if err != nil {
		return err
	}
	if group == nil {
		return tx.storeWaitGroup(key, parked.Class, task.WaitEpisode.CauseKey,
			[]WaitGroupMember{member}, at, EventWaitNeedsHuman)
	}
	for _, existing := range group.members {
		if existing.TaskID == task.ID {
			return nil
		}
	}
	return tx.storeWaitGroup(key, group.class, group.cause,
		append(group.members, member), at, EventWaitNeedsHumanMember)
}

// waitGroupLeave removes the task from the named cause group. An actual
// leave emits the membership-update event with the full remaining
// membership; disbanding an emptied group emits it with an empty list so
// readers drop the notice. A missing group or a non-member is a no-op
// without an event.
func (tx *Tx) waitGroupLeave(taskID, class, causeKey string, at time.Time) error {
	key := waitGroupKey(class, causeKey)
	group, err := tx.loadWaitGroup(key)
	if err != nil {
		return err
	}
	if group == nil {
		return nil
	}
	remaining := make([]WaitGroupMember, 0, len(group.members))
	for _, member := range group.members {
		if member.TaskID != taskID {
			remaining = append(remaining, member)
		}
	}
	if len(remaining) == len(group.members) {
		return nil
	}
	return tx.storeWaitGroup(key, group.class, group.cause, remaining, at, EventWaitNeedsHumanMember)
}

type persistedWaitGroup struct {
	key     string
	class   string
	cause   string
	members []WaitGroupMember
}

func (tx *Tx) loadWaitGroup(key string) (*persistedWaitGroup, error) {
	var class, cause, members string
	var created, updated int64
	err := tx.QueryRow(`SELECT class,cause,members_json,created_at,updated_at
		FROM wait_cause_groups WHERE group_key=?`, key).Scan(&class, &cause, &members, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	group := &persistedWaitGroup{key: key, class: class, cause: cause}
	if err := json.Unmarshal([]byte(members), &group.members); err != nil {
		return nil, fmt.Errorf("decode wait cause group members: %w", err)
	}
	return group, nil
}

// storeWaitGroup persists the group membership and emits the named event
// with the full member list. An empty membership deletes the durable group
// row; the event still carries the group identity so readers can drop it.
func (tx *Tx) storeWaitGroup(key, class, cause string, members []WaitGroupMember, at time.Time, eventType string) error {
	if members == nil {
		members = []WaitGroupMember{}
	}
	encoded, err := json.Marshal(members)
	if err != nil {
		return err
	}
	if len(members) == 0 {
		if _, err := tx.Exec(`DELETE FROM wait_cause_groups WHERE group_key=?`, key); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(`INSERT INTO wait_cause_groups(group_key,class,cause,members_json,created_at,updated_at)
			VALUES (?,?,?,?,?,?)
			ON CONFLICT(group_key) DO UPDATE SET members_json=excluded.members_json, updated_at=excluded.updated_at`,
			key, class, cause, string(encoded), ns(at), ns(at)); err != nil {
			return err
		}
	}
	return tx.Event(eventType, "", waitNeedsHumanEvent{Group: key, Class: class, Cause: cause, Members: members})
}
