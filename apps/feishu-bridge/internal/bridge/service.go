// Package bridge consumes Daemon SSE event streams and Feishu thread
// messages for apps/feishu-bridge. It maps task lifecycle transitions to
// idempotent Feishu notifications (three-tier matrix quiet/compact/verbose)
// and translates in-thread human replies into Daemon Control API calls
// (reply / steer / actions) guarded by durable action plans.
//
// Every user-facing write goes through the store outbox; no Feishu API is
// touched from this package.
package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/responder"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Daemon task states (wire values per docs/contracts/daemon-api.openapi.yaml).
const (
	stateWaitingDeps = "waiting_deps"
	stateQueued      = "queued"
	stateRunning     = "running"
	stateNeedsInput  = "needs_input"
	stateReviewing   = "reviewing"
	stateReadyMerge  = "ready_to_merge"
	stateMerging     = "merging"
	stateMerged      = "merged"
	stateReconcile   = "reconcile"
	stateCancelled   = "cancelled"
)

// Attention kinds (wire values).
const (
	kindNeedsInput   = "needs_input"
	kindReadyToMerge = "ready_to_merge"
	kindReconcile    = "reconcile_required"
)

// Message is a normalized inbound Feishu group/topic message that has already
// passed dedup and self-loop filtering in the transport layer.
type Message struct {
	Bot          string
	ChatID       string
	RootID       string
	ThreadID     string
	MessageID    string
	SenderOpenID string
	Text         string
	Unsupported  bool
	// Exact root-integration DTO fields. MentionsOthers: the message
	// @mentions people besides this bot. HasAttachments: it carries file or
	// image resources. Either one disqualifies approval words and
	// authoritative slash commands. CreatedAt is the Feishu message creation
	// time (zero when unparsable); approval requires a nonzero CreatedAt not
	// older than the current attention's CreatedAt.
	MentionsOthers bool
	HasAttachments bool
	CreatedAt      time.Time
}

// Responder is the minimal read-only classification seam used for natural
// (non-command) bound-thread text. Production wires responder.New over the
// intake Pi engine; offline tests inject fakes. A nil Responder never falls
// back to writes: natural messages are consumed conservatively with a
// lawful-command hint, and only explicit slash commands / exact approval
// words (which never need the model) keep working.
type Responder interface {
	Respond(ctx context.Context, req responder.Request) (responder.Result, error)
}

// Service wires the bridge behaviour. All fields are required unless
// documented otherwise: Logger and Now fall back to sane defaults when nil.
type Service struct {
	Config *config.Config
	Store  *store.Store
	// Owners maps daemon-bound repositories (lower-case owner/repo keys,
	// matching daemonclient.Discover output) -> client. RunNode refuses to
	// run for a node that is not an owner.
	Owners map[string]*daemonclient.Client
	// Responder classifies natural-language messages read-only; see the
	// Responder interface for the nil contract.
	Responder Responder
	// Now is injectable for tests; time.Now when nil.
	Now    func() time.Time
	Logger *slog.Logger

	// dashboardWake backs the attention dashboard refresh signal (issue
	// #243): a capacity-one channel created on first use, so the zero-value
	// Service literal keeps working. Producers never block and any number
	// of notifications coalesce into at most one pending signal; the app's
	// supervised dashboard loop is the only consumer.
	dashboardOnce sync.Once
	dashboardWake chan struct{}
}

// dashboardChannel lazily creates the capacity-one wake channel.
func (s *Service) dashboardChannel() chan struct{} {
	s.dashboardOnce.Do(func() { s.dashboardWake = make(chan struct{}, 1) })
	return s.dashboardWake
}

// NotifyDashboardRefresh records that the attention dashboard may need a
// refresh (startup, SSE resync, task.updated, attention.changed). It is
// strictly nonblocking with capacity one: a burst collapses into one
// pending signal, an arrival during an in-flight refresh is preserved for
// the next pass, and frames that cannot affect the dashboard (run progress,
// heartbeats) never call it. No daemon or Feishu I/O happens here.
func (s *Service) NotifyDashboardRefresh() {
	select {
	case s.dashboardChannel() <- struct{}{}:
	default:
	}
}

// DashboardRefresh waits for the next coalesced dashboard signal, or
// returns the context error on shutdown. The channel has capacity one: the
// loop consumes exactly the signal that woke it, and anything arriving
// during a refresh is preserved for the next wait.
func (s *Service) DashboardRefresh(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.dashboardChannel():
		return nil
	}
}

// CoalesceDashboardRefresh consumes the one signal that may have queued
// during the debounce window. Signals received after it wake the next pass.
func (s *Service) CoalesceDashboardRefresh() {
	select {
	case <-s.dashboardChannel():
	default:
	}
}

// Tunable intervals. Zero values fall back to the defaults below; tests may
// override them (same package) for speed.
var (
	defaultProgressFlushEvery = 5 * time.Second
	defaultProgressAfter      = 45 * time.Second
	defaultDeferredRetryEvery = 30 * time.Second
	defaultReconnectBackoff   = 2 * time.Second
)

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// HandleMessage routes one inbound Feishu message. It returns (false, nil)
// only when no thread binding matches the message (the intake pipeline owns
// such messages); once a binding matches the message is consumed and errors
// are reported as (true, err) so the caller can retry without ever letting
// the intake pipeline hijack a bound thread.
func (s *Service) HandleMessage(ctx context.Context, msg Message) (bool, error) {
	binding, err := s.Store.BindingByThread(ctx, msg.Bot, msg.ChatID, msg.RootID, msg.ThreadID)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.handleBoundMessage(ctx, binding, msg); err != nil {
		return true, err
	}
	return true, nil
}

// owner returns the client bound to a repository. The contract is
// lower-case repo -> client (see daemonclient.Discover); a repo that is not
// configured reports a human-readable configuration problem.
func (s *Service) owner(repo string) (*daemonclient.Client, error) {
	key := strings.ToLower(strings.TrimSpace(repo))
	client, ok := s.Owners[key]
	if !ok || client == nil {
		return nil, fmt.Errorf("bridge: repository %q is not configured in owners", key)
	}
	return client, nil
}
