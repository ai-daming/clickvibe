package connector

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// confirmRecord keeps the outcome of one draft version confirmation so a
// repeat (double click, retry, restart) never creates a second issue.
type confirmRecord struct {
	IssueID string    `json:"issue_id"`
	URL     string    `json:"url,omitempty"`
	Title   string    `json:"title,omitempty"`
	Body    string    `json:"body,omitempty"`
	At      time.Time `json:"at"`
}

// conversation is the shared Web/Feishu intake dialogue for one proposer.
type conversation struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // web, development or feishu
	User    string `json:"user"` // web username/sid or feishu open_id
	Project string `json:"project"`
	Chat    string `json:"chat,omitempty"` // feishu chat_id
	Root    string `json:"root,omitempty"` // feishu topic root message id
	// Bot records the Feishu app (app_id) that owns this conversation.
	// Swapping the bot configuration on the same data directory must never
	// let the new bot continue, confirm or notify on the old bot's
	// conversations; empty means a Web conversation or a legacy Feishu
	// conversation created before bot attribution existed. No persisted
	// source can prove who owns a legacy conversation, so it is never
	// stamped by the first bot that responds to it: the binding stays
	// unknown and the conversation keeps serving its chat as before.
	Bot     string `json:"bot,omitempty"`
	IssueID string `json:"issue_id,omitempty"`
	// Issues holds the persisted many-issue associations of this
	// conversation (issue #952 wave 1). Each association is one previously
	// created, reused or explicitly linked issue; the legacy single binding
	// above stays the authoritative first association so old readers and
	// old state files keep working unchanged. issueLinks() is the single
	// read path: legacy conversations surface exactly one association.
	Issues []issueLink `json:"issues,omitempty"`
	// Auto marks a topic root the connector created itself for a non-Feishu
	// issue (GitHub/Web) in the bound group chat; there is no original
	// proposer, so every allowed group member may reply and act.
	Auto bool `json:"auto,omitempty"`
	// RootPending is the saved but unconfirmed auto-root request: the dedup
	// key of the first attempt with its exact message body and start time.
	// It persists before any POST so a restart, an unknown outcome or the
	// expired Feishu uuid window (one hour) can never produce a duplicate
	// top-level message; past the window the saved body drives a
	// reconciliation of the original message instead of a resend.
	RootPending *fsRootPending        `json:"root_pending,omitempty"`
	IssueURL    string                `json:"issue_url,omitempty"`
	Reused      bool                  `json:"reused"`
	Messages    []message             `json:"messages"`
	Drafts      []draft               `json:"drafts"`
	Confirms    map[int]confirmRecord `json:"confirms"`
	NextVersion int                   `json:"next_version"`
	// Delivery records the per-part send result of assistant attachments
	// in the original Feishu topic, keyed by material id. true means the
	// recipient actually received that part. Persisted so a restart cannot
	// lose the fact that consent still awaits a missing attachment. nil
	// means no delivery fact was ever recorded: only legacy conversations
	// created before delivery tracking have no ledger. Every new Feishu
	// conversation starts with an empty (non-nil) ledger, so the window
	// before the first send, a failed write-back and a restart all stay
	// distinguishable from legacy. The absence of omitempty is deliberate:
	// an empty ledger must survive a restart as an empty ledger.
	Delivery map[string]bool `json:"delivery"`
	// ProgressCardID is the Feishu message id of the single progress status
	// card in the original topic; empty means no card was ever sent, so the
	// first progress tick after a restart cannot duplicate it. The reserved
	// sentinel "-" is persisted before the first POST and replaced by the
	// echoed message id, so an unknown outcome never reposts either.
	// It is the progress card of the conversation's primary issue (the
	// legacy single-issue association); every further associated issue
	// keeps its own card in ProgressCards.
	ProgressCardID string `json:"progress_card_id,omitempty"`
	// ProgressCards maps each non-primary associated issue of a multi-issue
	// topic to its own progress card message id, with the same semantics
	// (and the same "-" before-first-POST sentinel) as ProgressCardID. One
	// card per issue means a second started issue never patches over the
	// first issue's card: reads and writes go through
	// progressCardIDFor/setProgressCardIDFor, which route the primary issue
	// to the legacy field so older state files keep working unchanged.
	ProgressCards map[string]string `json:"progress_cards,omitempty"`
	// DoneMarked is the persisted one-attempt marker for the topic root's
	// completion emoji reaction. It is set to the sentinel BEFORE the POST:
	// the Reactions API carries no dedup uuid, so a restart, an unknown
	// outcome or a duplicate completion notice can never post the reaction
	// a second time. Empty means the completion reaction was never armed.
	DoneMarked string `json:"done_marked,omitempty"`
	// Runtime-only progress attempt bookkeeping (never persisted), per issue:
	// progLast is the last attempted summary, progShown the last summary the
	// card actually rendered (a confirmed send or patch), progAt the last
	// attempt time. Together they drive the identical-summary skip and the
	// 30s same-stage throttle; a failed attempt never updates progShown, so
	// the next tick always sees the difference and recovers in place.
	// progUncertain marks an unconfirmed patch outcome (fsOutcomeUnknown):
	// Feishu may have applied the attempted summary while progShown still
	// names the older one, so progShown cannot vouch for the card until one
	// patch confirms again. Interleaved ticks of two issues in one topic
	// must not consume each other's throttle window, suppress each other's
	// retries or clear each other's uncertainty.
	progStates map[string]*fsProgressAttempt `json:"-"`
	// progressStartPend is runtime-only bookkeeping for the clicked「开始开发」
	// card of the one start request that currently owns this conversation's
	// round: StartDevelopment records the card's message id only after the
	// round token was verified, under the engine lock, and createGuarded
	// consumes it inside the same critical section that binds the issue —
	// claiming the progress slot before the binding ever becomes visible, so
	// a racing onProgress can never observe an empty slot and POST a second
	// card into the original topic. No unauthenticated callback selection
	// writes it, and it is cleared on every round outcome.
	progressStartPend string `json:"-"`
	// PendingStartCard carries the clicked「开始开发」card's message id of the
	// request journalled in Pending (#954). It is written in the same
	// critical section and the same saveLocked that make Pending durable, so
	// a create whose outcome stayed unknown — or whose binding persist later
	// failed — keeps the original card attribution across a restart: when the
	// resume reconciles the SAME request (createGuarded re-runs under the
	// journalled key), the progress slot is re-claimed for the original
	// clicked card and progress PATCHes it, never a second POST. It is
	// cleared together with Pending (bind success, archive), so a Web-side or
	// card-less journal keeps the empty value and degrades to the existing
	// first-send path — older state files and non-card channels are
	// unaffected. Recorded only from the round-token-verified staging above,
	// so the authorization boundary is unchanged.
	PendingStartCard string `json:"pending_start_card,omitempty"`
	// ActionCardID is the Feishu message id of the newest pending
	// human-action card (needs_input / paused / approval) delivered to this
	// topic's /actions send. It is recorded only after the provider echoed
	// the id, so a Web Console action can fold exactly that card in place;
	// empty means no known pending card (legacy bindings fold nothing), and
	// the sentinel "-" marks a card already folded by another entry, so a
	// repeated or restarted trigger can never fold or receipt twice.
	ActionCardID string `json:"action_card_id,omitempty"`
	// ActionCardKey is the request key (/actions send) that produced
	// ActionCardID; it identifies the card generation alongside the id.
	ActionCardKey string `json:"action_card_key,omitempty"`
	// ActionCards maps each associated issue of a topic to its own pending
	// action-card slot, so a Web Console action on one issue folds exactly
	// that issue's card and never another issue's (#954 multi-issue topics).
	// Every send records the slot here (primary included) as provenance; the
	// legacy ActionCardID field above stays authoritative for the primary
	// issue so older state files keep working unchanged. A topic hosting
	// several issues whose state predates this map cannot prove which issue
	// a legacy-slot card belongs to — such reads degrade to receipt-only and
	// never fold another issue's card.
	ActionCards map[string]fsActionCardSlot `json:"action_cards,omitempty"`
	// WebFoldedReqs holds the request ids of the recent Web-side desk
	// actions whose fold/receipt this topic already delivered. They are
	// persisted BEFORE the provider POSTs (same at-most-once convention as
	// ProgressCardID), so a replay of any recorded operation — e.g. a
	// server-side idempotent retry that arrives after a connector restart,
	// after the provider uuid window, or after a newer operation — can never
	// receipt twice, while a fresh request id still receipts normally. A
	// superseded card generation folds by its own message id and only records
	// its request id, never touching the newer card's record.
	WebFoldedReqs []string `json:"web_folded_reqs,omitempty"`
	// Attention holds the human-intervention round token whose <at> reminder
	// was already persisted for this topic ("approval:<head>",
	// "needs_input:<notice>", "paused:<notice>", "question:<qid>"): a
	// repeated callback or a restart re-delivers the notice without
	// mentions, and the next fresh state announcement that shows the issue
	// left every intervention state — however the human answered — retires it
	// so a later stall of the same kind can remind again.
	Attention string `json:"attention,omitempty"`
	// AttentionAt is the source identity of the announcement that opened the
	// Attention round.
	AttentionAt string `json:"attention_at,omitempty"`
	// AttentionStamp is the newest producer stamp (Comment.At, unix nanos;
	// 0 unknown) this topic has delivered. Producer announcements order by
	// this floor — never by callback arrival: a genuinely newer announcement
	// carries a stamp strictly above it, a replayed or delayed older one a
	// stamp at or below it.
	AttentionStamp int64 `json:"attention_stamp,omitempty"`
	// AttentionKeys is the durable, never-evicted ledger of processed source
	// identities (key + newest producer stamp). Server announcement keys are
	// per-lease labels that legitimately repeat; a key seen again is a replay
	// only when its producer stamp is not strictly newer. Lead question ids
	// carry no producer stamp and are retained forever, so a replay after any
	// number of later events can never re-mention.
	AttentionKeys []fsAttentionKey `json:"attention_keys,omitempty"`
	// Confirmable is the one draft version a new user message has not yet
	// invalidated; 0 means no confirmable draft. busy is runtime-only.
	Confirmable int `json:"confirmable"`
	// DevRound is the still-valid「开始开发」button token for the latest
	// discussion round; empty means no button. It binds the explicit
	// start-development authorization to one round: any later user message
	// clears it, and only a matching token may start the authorized
	// contract round. Persisted so a restart cannot resurrect an expired
	// button; absent in older state files reads as none.
	DevRound string `json:"dev_round,omitempty"`
	// IntakeCardID is the Feishu message id of the single pre-issue
	// progress card in the original topic, mirroring ProgressCardID's
	// semantics: the reserved sentinel "-" is persisted before the first
	// POST and replaced by the echoed message id, so an unknown first-send
	// outcome never duplicates the progress card. The final reply still
	// travels the ordinary reliable reply path.
	IntakeCardID string `json:"intake_card_id,omitempty"`
	// round is the live action stream of the current/last intake round.
	// Runtime-only on purpose (see RoundState). roundRef holds the client
	// reference of a new conversation's first talk submission until the
	// round opens; only the Web console supplies it.
	round    *RoundState `json:"-"`
	roundRef string      `json:"-"`
	// Intake-card in-place update bookkeeping, all runtime-only: intakeSeq
	// is the round the current IntakeCardID belongs to, intakeLast the last
	// rendered event number (unchanged-content skip), intakeAt the last
	// patch time (throttle) and intakeFailed a same-round patch-failure
	// suppression until a state change.
	intakeSeq    int64     `json:"-"`
	intakeLast   int       `json:"-"`
	intakeAt     time.Time `json:"-"`
	intakeFailed bool      `json:"-"`
	// intakePending is the merged latest action awaiting the end of the
	// throttle window; intakeTimer fires its one flush. Both runtime-only
	// and per-round: the fold and a new round drop them.
	intakePending *RoundState   `json:"-"`
	intakeTimer   *time.Timer   `json:"-"`
	busy          bool          `json:"-"`
	confirming    chan struct{} `json:"-"`
	// roundDone closes when the in-flight analysis round finishes
	// (runtime-only); queued messages wait on it before running their own round.
	roundDone chan struct{} `json:"-"`

	Pending   *draft    `json:"pending,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	// Archived holds the checksummed gzip payload of Messages/Drafts after
	// 90 idle days. Identity fields above stay live; ArchivedRefs lists
	// the local material ids the archived messages reference, so
	// reclamation never needs to decompress an archive.
	Archived     []byte    `json:"archived,omitempty"`
	ArchivedAt   time.Time `json:"archived_at,omitzero"`
	ArchivedRefs []string  `json:"archived_refs,omitempty"`
	// ArchiveTitle is the pre-archive list title (first user sentence per
	// the existing Web rule, bounded to 42 runes), captured once at seal
	// time so the list keeps finding the conversation by title without
	// ever decompressing the payload or exposing its body. Absent in older
	// archives, which the Web list falls back to「已归档会话」for.
	ArchiveTitle string `json:"archive_title,omitempty"`
	// Desk (#955): DeskClosure is this conversation's persisted closure
	// secret for the optional desk capability, generated on first round and
	// stable across restarts and archives; only its scoped nonsecret digest
	// ever travels or is persisted by the Server. DeskRev is the minimal
	// durable provenance recorded when a DeskSubmit was confirmed (the
	// accepted revision); DeskItems is the Connector's durable copy of the
	// series' item-key→issue mapping. An entry is written only from a
	// confirmed prepare/release result and a missing entry refuses the
	// matching release (a save failure can never become a release). Nothing
	// here is Intake-asserted.
	DeskClosure string                `json:"desk_closure,omitempty"`
	DeskRev     protocol.DeskRevision `json:"desk_rev,omitempty"`
	DeskItems   map[string]deskLink   `json:"desk_items,omitempty"`
	// ActiveScope (#957) is the durable exact ProposalScope bound to the
	// current active DevRound — see ActiveScope in scope_957.go. Nil means
	// no active multi-item scope; absent in older state files reads as nil.
	ActiveScope *ActiveScope `json:"active_scope,omitempty"`
	// StartGroups (#957) appends one durable receipt per start of the
	// active scope, so a second start never overwrites the first group's
	// partial results. Absent in older state files reads as none.
	StartGroups []StartGroup `json:"start_groups,omitempty"`
	// ScopeGroupCards (#957) keeps each start group's one provider card
	// slot: the confirmed message id (or the reserved sentinel before any
	// send) and the digest of the content the card provably renders. It is
	// the delivery-recovery fact for the per-start progress card — see
	// sendScopeGroupCard. Absent in older state files reads as none.
	ScopeGroupCards map[string]scopeCardSlot `json:"scope_group_cards,omitempty"`
	// DeliveryCards (#958) keeps each settled start group's one delivery
	// summary message slot: the confirmed provider message id (or the
	// reserved sentinel before any send) and the DeliverySummary.Version the
	// message provably carries. It is the delivery-recovery fact for the
	// per-start summary — see sendDeliverySummary — so a restart, a replayed
	// trigger or a lost receipt recovers the same single message and never
	// posts a second one. Absent in older state files reads as none.
	DeliveryCards map[string]scopeCardSlot `json:"delivery_cards,omitempty"`
	// DeliveryWebCards (#958) keeps each settled start group's Web-side
	// delivery summary slot: the facts version and the rendered text the
	// Web requirement dialog displays. Separate from the provider-id slot
	// above so the two channels' delivery facts never collide. Absent in
	// older state files reads as none.
	DeliveryWebCards map[string]scopeCardSlot `json:"delivery_web_cards,omitempty"`
	// ProgFacts (#957) keeps, per actual issue, the last confirmed progress
	// tick the connector rendered (stage phrase, decision flag, terminal
	// flag). It is the durable projection of the existing OnProgress facts —
	// no new status source — so the per-start group card derives each
	// issue's runtime display (待领取 before the first tick, then the
	// authoritative stage) and stays stable across restarts. Written only
	// from a confirmed render in markProgress; absent in older state files
	// reads as none.
	ProgFacts map[string]scopeProgFact `json:"prog_facts,omitempty"`
	// DeliverySettles (#958) keeps, per start group, the settlement fact of
	// the one delivery summary: whether the group has settled and, per
	// actual issue, the last confirmed authoritative desk item fact
	// (status/merged/no-changes) the settlement read. Written only from a
	// confirmed desk.Item read — never from a progress tick — so the
	// summary derives from the 工单 facts themselves (Web conversations
	// feed no progress ticks). Absent in older state files reads as none.
	DeliverySettles map[string]deliverySettle `json:"delivery_settles,omitempty"`
	// StartCard (#957) is the newest confirmed「开始开发」card slot: the
	// round token it was delivered for, its provider message id and the
	// content digest it provably renders. reconcileScopeCards uses it to
	// invalidate the old entry in place exactly once when its token is no
	// longer the conversation's valid one; absent in older state files
	// reads as none.
	StartCard *startCardSlot `json:"start_card,omitempty"`
	// Private intake archive (#641): every message, draft version,
	// confirmation/refusal, Issue binding and original attachment of this
	// conversation is queued in ArchiveOutbox and confirmed into the
	// Server's permanent private archive. ArchiveToken is the persisted
	// capability the Server resolves back to this original conversation,
	// including after a restart. ArchiveIdentity freezes the original
	// visibility scope at first capture so a later routing field change can
	// never move existing records to another scope. ArchiveReconciled
	// records that pre-existing state has been backfilled; ArchiveNextSeq
	// and ArchiveNextMsg allocate stable archive order blocks and message
	// IDs. None of these fields grant access to any other conversation.
	ArchiveToken      string                `json:"archive_token,omitempty"`
	ArchiveIdentity   *protocol.IntakeScope `json:"archive_identity,omitempty"`
	ArchiveReconciled bool                  `json:"archive_reconciled,omitempty"`
	ArchiveNextSeq    int64                 `json:"archive_next_seq,omitempty"`
	ArchiveNextMsg    int64                 `json:"archive_next_msg,omitempty"`
	ArchiveOutbox     []archiveFact         `json:"archive_outbox,omitempty"`
}

// scopeCardSlot is one start group's provider card slot (#957). ID holds
// the confirmed message id; the shared "-" sentinel marks a reserved or
// unresolved first send. Version is the digest of the content the card
// provably renders after the last confirmed send or patch, so an unchanged
// receipt never rewrites the card.
type scopeCardSlot struct {
	ID      string `json:"id,omitempty"`
	Version string `json:"version,omitempty"`
	// At records when the slot was reserved (RFC3339): the fact-check a
	// lost or unknown delivery receipt needs before any resend — the
	// bounded platform-history verification can only prove absence within
	// the window that starts at the reservation, never earlier.
	At string `json:"at,omitempty"`
	// Text is the rendered delivery-summary text for the Web-side slot
	// (#958): the exact user-facing text recorded for Version, so the Web
	// dialog shows the same deterministic rendering recovery delivered.
	Text string `json:"text,omitempty"`
}

// scopeProgFact is one issue's last confirmed progress tick as the group
// card derives it (#957): the Server's authoritative stage phrase plus the
// decision and terminal flags. Stage empty means no confirmed tick yet —
// the display then names the queue state (待领取).
type scopeProgFact struct {
	Stage       string `json:"stage,omitempty"`
	NeedsAction bool   `json:"needs_action,omitempty"`
	Terminal    bool   `json:"terminal,omitempty"`
}

// startCardSlot is the conversation's newest confirmed「开始开发」card
// (#957): Round is the round token the card was delivered for, ID the
// confirmed provider message id and Version the rendered content digest.
// Written only after a confirmed send; cleared when the entry is
// invalidated in place or consumed by its own start round.
type startCardSlot struct {
	Round   string `json:"round"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
}

// deskLink is the Connector's durable item-key→issue mapping entry of one
// desk series revision (issue #955). Written only from a confirmed
// prepare/release result; a newer revision replaces an older record and an
// older result never regresses a recorded issue ID.
type deskLink struct {
	Revision  protocol.DeskRevision `json:"revision"`
	RequestID string                `json:"request_id,omitempty"`
	IssueID   string                `json:"issue_id"`
	Released  bool                  `json:"released,omitempty"`
}

// archiveFact is one pending private-archive write in a conversation's
// durable outbox. It is persisted before any destructive trim, eviction,
// compression or material reclamation and resent idempotently after a
// restart until the Server confirms it. Attachment facts may carry either
// local original bytes to upload (MaterialID) or an honest Missing reason.
type archiveFact struct {
	Key         string                   `json:"key"`
	Kind        string                   `json:"kind"`
	Seq         int64                    `json:"seq"`
	Time        string                   `json:"time,omitempty"`
	Missing     string                   `json:"missing,omitempty"`
	Message     *protocol.IntakeMessage  `json:"message,omitempty"`
	Draft       *protocol.IntakeDraft    `json:"draft,omitempty"`
	Decision    *protocol.IntakeDecision `json:"decision,omitempty"`
	MaterialID  string                   `json:"material_id,omitempty"`
	Name        string                   `json:"name,omitempty"`
	ContentType string                   `json:"content_type,omitempty"`
	Size        int64                    `json:"size,omitempty"`
}

// archiveTombstone keeps the original visibility identity (and durable
// archive token) of an evicted conversation so its private archive stays
// attributable to the same owner and never becomes unreachable or public.
type archiveTombstone struct {
	Token string               `json:"token,omitempty"`
	Scope protocol.IntakeScope `json:"scope"`
}

// issueLink is one persisted conversation-to-issue association (issue #952):
// the conversation may carry several of them; the legacy IssueID field is the
// first one and keeps old readers working unchanged.
type issueLink struct {
	ID  string    `json:"id"`
	URL string    `json:"url,omitempty"`
	At  time.Time `json:"at"`
}

// issueLinks returns the conversation's issue associations. A legacy
// conversation with only the single IssueID field reads as exactly one
// association; a repeated association (same ID as the legacy field) is
// returned once. Empty when the conversation has no association.
func (c *conversation) issueLinks() []issueLink {
	seen := map[string]bool{}
	var links []issueLink
	add := func(id, url string, at time.Time) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		links = append(links, issueLink{ID: id, URL: url, At: at})
	}
	if c.IssueID != "" {
		add(c.IssueID, c.IssueURL, time.Time{})
	}
	for _, l := range c.Issues {
		add(l.ID, l.URL, l.At)
	}
	return links
}

// issueIDs returns just the association IDs, for the shared dialog request
// evidence contract.
func (c *conversation) issueIDs() []string {
	links := c.issueLinks()
	ids := make([]string, 0, len(links))
	for _, l := range links {
		ids = append(ids, l.ID)
	}
	return ids
}

// fsProgressAttempt is the runtime-only per-issue progress attempt
// bookkeeping (see conversation.progStates).
type fsProgressAttempt struct {
	// last is the last attempted summary; shown the last summary the card
	// actually rendered (a confirmed send or patch). A failed attempt
	// updates last but never shown, so the next tick always sees the
	// difference and recovers the card in place. uncertain marks an
	// unconfirmed patch outcome: the provider may have applied the attempt
	// while shown still names the older one, so shown cannot vouch for the
	// card until one patch confirms again.
	last      protocol.ProgressSummary
	shown     protocol.ProgressSummary
	at        time.Time
	uncertain bool
	// hold is runtime-only: closed by the clicked「开始开发」callback once its
	// own display patch has returned, so onProgress orders its PATCH of the
	// claimed card after the start display (settleProgressHold).
	hold chan struct{}
	// cardWriteHeld is runtime-only and decides — atomically under the
	// engine lock — who owns the claimed card's next write in the start
	// window: the start callback claims it right before dispatching its
	// display PATCH (claimStartCardWrite), and an onProgress hold wait that
	// ran out of budget claims it only when the callback has not claimed
	// first, in which case the not-yet-dispatched display yields outright.
	// Once held by the start display, progress never sends its next
	// same-card write before the display PATCH has returned: the hold only
	// closes after that write (settleProgressHold). No compensation write
	// exists — at most one writer owns the card in this window.
	cardWriteHeld bool
}

// progressCardIDFor returns the issue's own progress card slot: the legacy
// ProgressCardID field for the primary issue, ProgressCards otherwise.
// Empty means no card was ever attempted for this issue.
func (c *conversation) progressCardIDFor(issue string) string {
	if issue == "" || issue == c.IssueID {
		return c.ProgressCardID
	}
	return c.ProgressCards[issue]
}

// setProgressCardIDFor records the issue's progress card slot, routing the
// primary issue to the legacy field so existing readers and older state
// files stay unchanged. Caller holds eng.mu.
func (c *conversation) setProgressCardIDFor(issue, id string) {
	if issue == "" || issue == c.IssueID {
		c.ProgressCardID = id
		return
	}
	if c.ProgressCards == nil {
		c.ProgressCards = map[string]string{}
	}
	c.ProgressCards[issue] = id
}

// fsActionCardSlot is one issue's pending action-card generation on a
// topic: the echoed message id plus the /actions send key that produced it.
type fsActionCardSlot struct {
	ID  string `json:"id,omitempty"`
	Key string `json:"key,omitempty"`
}

// actionCardFor returns the issue's own pending action-card slot and whether
// its ownership is proven. A per-issue map entry is always proven. The
// legacy ActionCardID field is proven only when the topic hosts a single
// issue (or for unscoped callers): in a multi-issue topic an old state file's
// shared slot may hold another issue's card, so ownership is unproven and
// callers must not fold from it. The sentinel "-" is returned like any id;
// callers treat it as already folded. Caller holds eng.mu.
func (c *conversation) actionCardFor(issue string) (fsActionCardSlot, bool) {
	if issue != "" {
		if s, ok := c.ActionCards[issue]; ok {
			return s, true
		}
		if len(c.issueLinks()) > 1 {
			return fsActionCardSlot{}, false
		}
	}
	return fsActionCardSlot{ID: c.ActionCardID, Key: c.ActionCardKey}, true
}

// setActionCardFor records the issue's pending action-card slot. The
// primary issue (and unscoped sends) also update the legacy fields so
// existing readers and older state files stay unchanged; every issue
// additionally gets a per-issue provenance entry. Caller holds eng.mu.
func (c *conversation) setActionCardFor(issue, id, key string) {
	if issue == "" || issue == c.IssueID {
		c.ActionCardID, c.ActionCardKey = id, key
	}
	if issue != "" {
		if c.ActionCards == nil {
			c.ActionCards = map[string]fsActionCardSlot{}
		}
		c.ActionCards[issue] = fsActionCardSlot{ID: id, Key: key}
	}
}

// setProgFact records one issue's last confirmed progress tick (#957).
// Caller holds eng.mu.
func (c *conversation) setProgFact(issue string, s protocol.ProgressSummary) {
	if c.ProgFacts == nil {
		c.ProgFacts = map[string]scopeProgFact{}
	}
	c.ProgFacts[issue] = scopeProgFact{Stage: s.Stage, NeedsAction: s.NeedsAction, Terminal: s.Terminal}
}

// scopeRuntimeLabel derives the group card's runtime display label for one
// actual issue from the durable progress facts (#957) — never a second
// status source: before the first confirmed tick the released item sits in
// the queue (待领取); afterwards the last authoritative stage wins, with
// the decision and terminal flags named explicitly. Caller holds eng.mu.
func (c *conversation) scopeRuntimeLabel(issue string) string {
	f, ok := c.ProgFacts[issue]
	if !ok || f.Stage == "" {
		return "待领取"
	}
	switch {
	case f.Terminal:
		return "已完成"
	case f.NeedsAction:
		return "待拍板"
	}
	return clipRunes(f.Stage, 40)
}

// progressAttemptFor returns the issue's runtime attempt state, creating
// it on first use. Caller holds eng.mu.
func (c *conversation) progressAttemptFor(issue string) *fsProgressAttempt {
	if c.progStates == nil {
		c.progStates = map[string]*fsProgressAttempt{}
	}
	st := c.progStates[issue]
	if st == nil {
		st = &fsProgressAttempt{}
		c.progStates[issue] = st
	}
	return st
}

// hasIssue reports whether the conversation is associated with the issue.
func (c *conversation) hasIssue(id string) bool {
	if id == "" {
		return false
	}
	for _, l := range c.issueLinks() {
		if l.ID == id {
			return true
		}
	}
	return false
}

// associateIssue records one new conversation-to-issue association. The
// first association keeps the legacy IssueID/IssueURL fields populated so
// every existing consumer stays readable; later associations append to
// Issues only. Re-associating a known issue is a no-op.
func (c *conversation) associateIssue(id, url string, at time.Time) {
	for _, l := range c.issueLinks() {
		if l.ID == id {
			return
		}
	}
	if c.IssueID == "" {
		c.IssueID, c.IssueURL = id, url
		return
	}
	c.Issues = append(c.Issues, issueLink{ID: id, URL: url, At: at})
}

// state is the whole persisted intake state. One JSON file, atomic rename.
type state struct {
	Queue   []fsJob                  `json:"queued_feishu,omitempty"`
	Convs   map[string]*conversation `json:"convs"`
	Feishu  map[string]string        `json:"feishu"` // chat+"\x00"+user -> conv id
	Creates map[string]createRecord  `json:"creates"`
	// Sends is the durable ledger of identified web development sends
	// (#728): each record binds one (user, project, issue, request_id)
	// scope to its exact content fingerprint and reconciliation status.
	Sends  map[string]sendRecord  `json:"sends,omitempty"`
	Events map[string]eventRecord `json:"events"`
	// AuditInbox holds inbound admission audit facts persisted atomically
	// with the queue/dedup receipt before ACK; startup replays them to the
	// local durable ledger so an interruption before the Server call cannot
	// lose the received fact.
	AuditInbox map[string]protocol.Event `json:"audit_inbox,omitempty"`
	// Refs is the shared, durable ledger of message references (issue #954):
	// ordinary messages, assistant replies and issue cards that later turns
	// may resolve inside the same isolated scope. It is legacy-JSON safe:
	// a state file without the field loads as an empty ledger.
	Refs []fsRef `json:"refs,omitempty"`
	// Materials registers every local attachment file this store owns
	// before its bytes are written (write-ahead ownership). ClearAt is
	// the first persisted confirmation that no valid reference remains.
	Materials map[string]materialRecord `json:"materials,omitempty"`
	NextConv  int64                     `json:"next_conv"`
	// ArchiveTombstones remembers evicted conversations' original scope and
	// archive token; it is provenance and durability only, never a widening
	// of visibility.
	ArchiveTombstones map[string]archiveTombstone `json:"archive_tombstones,omitempty"`
	// SharedRebuilds (#999) records, per shared-topic session boundary
	// (bot\x00chat\x00root), that one shared round's model output was not
	// provably disclosed to the topic. The flag lives on the TOPIC, not on
	// the sending member's conversation: the shared native session spans
	// every member's conversation of the topic, so the next round of ANY
	// member must consume it (attaching one-shot Request.SharedRebuild) and
	// Intake then rebuilds the shared session generation from the
	// ledger-only SharedMemory transcript. The flag is dropped only after a
	// round whose Intake call completed without transport error, so a
	// timeout, a lost response or a restart can never lose it; a redundant
	// second rebuild is idempotent and harmless. Legacy-JSON safe: a state
	// file without the field loads as no pending rebuild.
	SharedRebuilds map[string]string `json:"shared_rebuilds,omitempty"`
}

type createRecord struct {
	IssueID string    `json:"issue_id"`
	URL     string    `json:"url,omitempty"`
	Title   string    `json:"title,omitempty"`
	Body    string    `json:"body,omitempty"`
	At      time.Time `json:"at"`
}

type eventRecord struct {
	At time.Time `json:"at"`
	// Status records the send-outcome class of an approval-notice part
	// (issue #783): "unknown" marks an attempt whose outcome could not be
	// determined, so no later replay of the same notice ever resends the
	// part. An empty status means the attempt either confirmed or was made
	// by the terminal-completion path, whose claim semantics are unchanged.
	Status string `json:"status,omitempty"`
	// Terminal (#1106) marks that the closed-and-merged Server approval
	// receipt was already attempted against the card this event routed to.
	// The marker lives on the origin mid:<id> record — the same record that
	// gates every replay — so the terminal dedup shares the origin's exact
	// lifetime: while the origin remains routable the marker suppresses all
	// replays, and once the origin evicts under table pressure no replay
	// routes here at all, so no provider I/O can recur.
	Terminal bool `json:"terminal,omitempty"`
}

// materialRecord is the ownership and reclamation ledger entry for one
// file under <data_dir>/materials. ClearAt is persisted, never derived
// from file mtime; a re-appearing reference clears it again.
type materialRecord struct {
	RegisteredAt time.Time `json:"registered_at"`
	ClearAt      time.Time `json:"clear_at,omitempty"`
	// Conv 是登记时的来源会话 ID：业务 save 结束前（busy）在途附件
	// 不算孤儿，防止被阻塞评论期间提前登记解除时刻。
	Conv string `json:"conv,omitempty"`
}

const (
	maxConvs          = 500
	maxMessagesPerCov = 200
	maxDraftsPerConv  = 20
	maxCreateRecords  = 2000
	maxEventRecords   = 5000
	// materialClearAfter is the confirmed reference-free period before a
	// registered material file is reclaimed.
	materialClearAfter = 7 * 24 * time.Hour
	// eventKeepAfter keeps event receipts longer than the Feishu redelivery
	// window (about one hour), so an evicted receipt can never meet the
	// redelivery it was recorded to absorb. Only receipts past this age are
	// evicted for room; a map entirely full of fresh receipts admits no new
	// event until room frees, instead of evicting a receipt whose
	// redelivery could still replay side effects.
	eventKeepAfter = 25 * time.Hour
)

type store struct {
	mu   sync.Mutex
	path string // empty: memory only
	st   state
	now  func() time.Time
	// lastTemp throttles the interrupted-write reclamation to one round
	// per hour, so a long-running process still reclaims residue that was
	// younger than the window at startup.
	lastTemp time.Time
	// lastArchive throttles the idle-conversation archive sweep the same
	// way; ordinary saves never pay for it.
	lastArchive time.Time
	// committedClears mirrors the ClearAt values of the last successful
	// state commit. A material is only reclaimable once its confirmation
	// time survived a real atomic commit; removeFile is injectable so the
	// failure path is testable.
	committedClears map[string]time.Time
	removeFile      func(string) error
	// archiveRequired is set by the Engine when the desk provides the #641
	// private archive. It makes startup defer destructive maintenance until
	// legacy facts are archived and blocks compression/eviction of facts
	// that are still pending archival.
	archiveRequired bool
}

func storeTempNote(note string) {
	fmt.Fprintln(os.Stderr, "connector store:", note)
}

// sweepTemp runs one reclamation round over the data directory and
// reports the actual reclaimed count.
func (s *store) sweepTemp() int {
	n := tempwrite.Reclaim(filepath.Dir(s.path), s.now(), storeTempNote)
	if n > 0 {
		fmt.Fprintf(os.Stderr, "connector store: reclaimed %d\n", n)
	}
	return n
}

func newStore(dataDir string) (*store, error) {
	return newStoreMode(dataDir, false)
}

func newStoreMode(dataDir string, archiveRequired bool) (*store, error) {
	s := &store{now: time.Now, archiveRequired: archiveRequired, st: state{
		Convs:             map[string]*conversation{},
		Feishu:            map[string]string{},
		Creates:           map[string]createRecord{},
		Sends:             map[string]sendRecord{},
		Events:            map[string]eventRecord{},
		AuditInbox:        map[string]protocol.Event{},
		Materials:         map[string]materialRecord{},
		ArchiveTombstones: map[string]archiveTombstone{},
	}}
	if dataDir == "" {
		return s, nil
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, causef("store", nil, err)
	}
	s.path = filepath.Join(dataDir, "connector-state.json")
	// Residue from an interrupted write of a previous process predates
	// this one, so it cannot belong to a live writer here.
	s.lastTemp = s.now()
	s.lastArchive = s.now()
	s.sweepTemp()
	raw, err := os.ReadFile(s.path)
	if err == nil {
		// Unmarshal into a zero state, never into the pre-initialized maps:
		// a missing reference table must be rejected, not silently turned
		// into an empty map that mistakes unprovable references for none.
		var loaded state
		if err := json.Unmarshal(raw, &loaded); err != nil {
			return nil, failf("store", "状态文件损坏: %v", err)
		}
		if loaded.Convs == nil {
			return nil, failf("store", "状态文件缺少引用表，拒绝按空引用处理")
		}
		// 其他非引用字段沿用旧版 nil 时补空，避免无关旧格式启动失败。
		if loaded.Feishu == nil {
			loaded.Feishu = map[string]string{}
		}
		if loaded.Creates == nil {
			loaded.Creates = map[string]createRecord{}
		}
		if loaded.Sends == nil {
			loaded.Sends = map[string]sendRecord{}
		}
		if loaded.Events == nil {
			loaded.Events = map[string]eventRecord{}
		}
		if loaded.AuditInbox == nil {
			loaded.AuditInbox = map[string]protocol.Event{}
		}
		for id, c := range loaded.Convs {
			if c == nil {
				return nil, failf("store", "状态文件会话 %s 指针为空，拒绝加载", id)
			}
		}
		s.st = loaded
		if s.st.ArchiveTombstones == nil {
			s.st.ArchiveTombstones = map[string]archiveTombstone{}
		}
		for _, c := range s.st.Convs {
			if !archiveRequired {
				c.ArchiveReconciled = true
			}
			sanitizeLoadedScopeEntry(c)
		}
		if s.st.Materials == nil {
			// Old format: admit only the real materials the old messages
			// reference through an internal Ref matching their id. Unknown
			// files on disk are never scanned or registered; unregistered
			// entries are simply never reclaimed.
			s.st.Materials = map[string]materialRecord{}
			for _, c := range s.st.Convs {
				for _, m := range c.Messages {
					for _, a := range m.Attachments {
						if validMaterialID(a.ID) && a.Ref == "/api/conversations/"+c.ID+"/materials/"+a.ID {
							s.st.Materials[a.ID] = materialRecord{RegisteredAt: s.now()}
						}
					}
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, causef("store", nil, err)
	}
	// ClearAt values loaded from disk were committed by a previous
	// process; this one may reclaim against them after re-checking.
	s.committedClears = map[string]time.Time{}
	for id, rec := range s.st.Materials {
		if !rec.ClearAt.IsZero() {
			s.committedClears[id] = rec.ClearAt
		}
	}
	// removeFile stays nil: production deletion goes through the scoped
	// materials root. Tests may inject their own and restore nil.
	// When the private archive is wired, startup defers compression and
	// attachment reclamation until the Engine has persisted the durable
	// archive outbox and confirmed the legacy facts into the Server's
	// permanent archive. Store-only callers keep the historical maintenance.
	if !archiveRequired {
		s.startupMaintenance()
	}
	return s, nil
}

// startupMaintenance runs the destructive startup sweep after legacy facts
// are archived (or for store-only callers). Archive idle unarchived
// conversations loaded from an older format, then verify every archive's
// payload against its reference index. A verification failure only pauses
// material deletion; loading, routing and normal saves continue for every
// other conversation.
func (s *store) startupMaintenance() {
	if s.path != "" {
		s.sweepArchive(s.queueWaiting())
	}
	// One bounded pass backfills the title metadata of old-format archives:
	// the payload is opened once through the same validated read as material
	// verification, and only the derived bounded title is kept. Corrupt or
	// identity-mismatched archives stay empty and keep the「已归档会话」
	// fallback; nothing is overwritten.
	for _, c := range s.st.Convs {
		if c.Archived == nil || c.ArchiveTitle != "" {
			continue
		}
		if p, err := openArchive(c.Archived); err == nil &&
			p.ID == c.ID && p.Kind == c.Kind && p.User == c.User && p.Project == c.Project && p.Chat == c.Chat {
			c.ArchiveTitle = archiveTitleOf(p.Messages)
		}
	}
	if err := s.verifyArchivedMaterials(); err != nil {
		storeTempNote(fmt.Sprintf("归档核验未通过，材料回收暂停，保留附件: %v", err))
	} else if err := s.sweepMaterials(); err != nil {
		storeTempNote(fmt.Sprintf("材料回收暂停，保留原状: %v", err))
	}
	// One atomic startup commit persists the sealed archives, the migrated
	// material ledger and the startup clear confirmations together. A
	// failure keeps everything in memory for the next save.
	if s.path != "" {
		if err := s.commit(); err != nil {
			storeTempNote(fmt.Sprintf("启动状态未落盘，留待下次保存: %v", err))
		} else {
			s.markClearsCommitted()
		}
	}
}

// save persists the state atomically; callers hold the lock. Every save
// recomputes material references once: ClearAt is confirmed on the last
// release and cleared the moment a reference reappears, and sweepMaterials
// itself never commits — the single atomic commit below persists every
// marker change together with the business state, and only then do the
// confirmations become deletable in a later round. Residue reclamation
// stays throttled to one round per hour; a maintenance failure never
// blocks the business save.
func (s *store) save() error {
	if s.path == "" {
		return nil
	}
	if d := s.now().Sub(s.lastTemp); d >= time.Hour {
		s.lastTemp = s.now()
		s.sweepTemp()
	}
	// Hourly archive maintenance: newly idle conversations are sealed and
	// persisted by this same atomic save; a failure keeps them live.
	if d := s.now().Sub(s.lastArchive); d >= time.Hour {
		s.lastArchive = s.now()
		_, failed := s.sweepArchive(s.queueWaiting())
		for _, id := range failed {
			storeTempNote(fmt.Sprintf("会话 %s 归档失败，保留原内容", id))
		}
	}
	savePrevClears := map[string]time.Time{}
	for id, rec := range s.st.Materials {
		if !rec.ClearAt.IsZero() {
			savePrevClears[id] = rec.ClearAt
		}
	}
	s.sweepMaterials()
	if err := s.commit(); err != nil {
		// 提交失败：回滚本次未提交的新 ClearAt，已提交过的旧值不动；
		// 首次真正成功的提交才重新确认，避免沿用失败时刻的早期确认。
		for id, rec := range s.st.Materials {
			old, had := savePrevClears[id]
			if had {
				if !rec.ClearAt.Equal(old) {
					rec.ClearAt = old
					s.st.Materials[id] = rec
				}
			} else if !rec.ClearAt.IsZero() {
				rec.ClearAt = time.Time{}
				s.st.Materials[id] = rec
			}
		}
		return err
	}
	s.markClearsCommitted()
	return nil
}

// markClearsCommitted snapshots the non-zero ClearAt values after a
// successful atomic commit, so a later deletion can prove its confirmation
// survived; entries whose ClearAt returned to zero lose their stale
// committed value, so a re-appearing reference forces a fresh window.
func (s *store) markClearsCommitted() {
	for id, rec := range s.st.Materials {
		if rec.ClearAt.IsZero() {
			delete(s.committedClears, id)
			continue
		}
		s.committedClears[id] = rec.ClearAt
	}
}

// commit marshals and atomically writes the state file; callers hold the
// lock and no maintenance runs here.
func (s *store) commit() error {
	if s.path == "" {
		return nil
	}
	raw, err := json.Marshal(&s.st)
	if err != nil {
		return causef("store", nil, err)
	}
	// The same marked atomic-save mechanism as the server: a crash leaves
	// a reclaimable .tmpwrite-* directory, never a same-named legacy file.
	err = tempwrite.Save(s.path, filepath.Dir(s.path), 0o600, func(w io.Writer) error {
		_, werr := w.Write(raw)
		return werr
	})
	if err != nil {
		// Keep the filesystem cause when the caller adds the operation phase.
		return failf("store", "%s", redact(protocol.ExecutionDiagnosticSummary(err.Error(), maxCauseRunes/2), nil))
	}
	return nil
}

// newConversation allocates the next opaque conversation id.
func (s *store) newConversation(kind, user, project, chat string) *conversation {
	s.st.NextConv++
	id := "c" + strconv.FormatInt(s.st.NextConv, 10)
	conv := &conversation{
		ID:                id,
		Kind:              kind,
		User:              user,
		Project:           project,
		Chat:              chat,
		Confirms:          map[int]confirmRecord{},
		NextVersion:       1,
		UpdatedAt:         s.now(),
		ArchiveReconciled: true,
	}
	if kind == "feishu" {
		// Start the delivery ledger immediately, so the window before the
		// first send is a recorded empty ledger, not indistinguishable
		// from a legacy conversation without any ledger at all.
		conv.Delivery = map[string]bool{}
	}
	s.st.Convs[id] = conv
	if chat != "" {
		s.st.Feishu[chat+"\x00"+user] = id
	}
	return conv
}

// Only unbound history competes for the discussion cache. Binding records
// outlive the cache. Counting them would evict every new discussion as
// soon as the number of completed handoffs reached maxConvs.
func (s *store) evict() {
	// Archive idle unbound conversations first: an archived conversation
	// keeps its identity and confirms but never competes for the cache
	// and is never dropped by the eviction below. Conversations whose
	// seal just failed, that hold confirms, that a queued Feishu job will
	// call back into, or whose time is unknown are protected from the
	// eviction too.
	waiting := s.queueWaiting()
	var failed []string
	if s.path != "" {
		// 内存模式跳过归档：负载只驻留内存，压缩反序列化反而可能丢附件。
		_, failed = s.sweepArchive(waiting)
	}
	failedSeal := map[string]bool{}
	for _, id := range failed {
		failedSeal[id] = true
	}
	eligible := func(c *conversation) bool {
		return !c.busy && c.IssueID == "" && c.Pending == nil && c.Archived == nil &&
			len(c.Confirms) == 0 && len(c.ArchiveOutbox) == 0 &&
			(!s.archiveRequired || c.ArchiveReconciled) &&
			!waiting[c.ID] && !failedSeal[c.ID] &&
			!c.UpdatedAt.IsZero()
	}
	count := 0
	for _, c := range s.st.Convs {
		if eligible(c) {
			count++
		}
	}
	for ; count > maxConvs; count-- {
		oldest := ""
		var oldestAt time.Time
		for id, c := range s.st.Convs {
			if !eligible(c) {
				continue
			}
			if oldest == "" || c.UpdatedAt.Before(oldestAt) {
				oldest, oldestAt = id, c.UpdatedAt
			}
		}
		if oldest == "" {
			break
		}
		s.dropConv(oldest)
	}
	for key, id := range s.st.Feishu {
		if _, ok := s.st.Convs[id]; !ok {
			delete(s.st.Feishu, key)
		}
	}
	for len(s.st.Creates) > maxCreateRecords {
		s.dropOldestCreate()
	}
	for len(s.st.Events) > maxEventRecords && s.dropOldestEvent() {
	}
}

func (s *store) dropConv(id string) {
	c := s.st.Convs[id]
	if c != nil {
		// Never evict a conversation whose original facts are still waiting
		// for archive confirmation; the outbox survives a restart and is
		// retried before any later eviction round.
		if len(c.ArchiveOutbox) > 0 {
			return
		}
		if s.archiveRequired && !c.ArchiveReconciled && (len(c.Messages) > 0 || len(c.Drafts) > 0 || len(c.Confirms) > 0 || c.Pending != nil || c.Archived != nil) {
			return
		}
		// Preserve the original visibility identity and archive capability
		// of an evicted conversation; later evidence resends and owner
		// archive reads still resolve to the same private conversation.
		if c.ArchiveToken != "" || c.ArchiveIdentity != nil {
			scope := archiveScopeOf(c)
			if c.ArchiveIdentity != nil {
				scope = *c.ArchiveIdentity
			}
			if s.st.ArchiveTombstones == nil {
				s.st.ArchiveTombstones = map[string]archiveTombstone{}
			}
			s.st.ArchiveTombstones[id] = archiveTombstone{Token: c.ArchiveToken, Scope: scope}
		}
	}
	delete(s.st.Convs, id)
	if c != nil && c.Chat != "" {
		// Only clear the Feishu index when it points at the conv being
		// dropped; it may already point at a newer conversation.
		key := c.Chat + "\x00" + c.User
		if s.st.Feishu[key] == id {
			delete(s.st.Feishu, key)
		}
	}
}

func (s *store) dropOldestCreate() {
	oldestKey, oldestAt := "", time.Time{}
	for k, v := range s.st.Creates {
		if oldestKey == "" || v.At.Before(oldestAt) {
			oldestKey, oldestAt = k, v.At
		}
	}
	if oldestKey != "" {
		delete(s.st.Creates, oldestKey)
	}
}

// dropOldestEvent evicts one receipt only past the Feishu redelivery
// window; a full map of in-window receipts evicts nothing and reports
// false, so the caller must refuse the new event instead of consuming a
// receipt whose redelivery could still arrive and replay side effects.
func (s *store) dropOldestEvent() bool {
	evictableKey, evictableAt := "", time.Time{}
	for k, v := range s.st.Events {
		if s.now().Sub(v.At) >= eventKeepAfter && (evictableKey == "" || v.At.Before(evictableAt)) {
			evictableKey, evictableAt = k, v.At
		}
	}
	if evictableKey == "" {
		return false
	}
	delete(s.st.Events, evictableKey)
	return true
}

// materialRefs collects every local material id still referenced by any
// conversation in this store: live messages and archived reference
// lists. The state is already in memory, so a scan cannot silently see
// an empty index; any conversation present contributes its references.
func (s *store) materialRefs() map[string]bool {
	refs := map[string]bool{}
	busy := map[string]bool{}
	for _, c := range s.st.Convs {
		if c.busy {
			busy[c.ID] = true
		}
	}
	for id, rec := range s.st.Materials {
		if rec.Conv != "" && busy[rec.Conv] {
			refs[id] = true
		}
	}
	for _, c := range s.st.Convs {
		for _, m := range c.Messages {
			for _, a := range m.Attachments {
				if a.ID != "" {
					refs[a.ID] = true
				}
			}
		}
		for _, id := range c.ArchivedRefs {
			refs[id] = true
		}
		for _, f := range c.ArchiveOutbox {
			if f.MaterialID != "" {
				refs[f.MaterialID] = true
			}
		}
	}
	// A pending send's attachments must survive until its reconciliation
	// decides; a committed send's stay pinned by its message carrier.
	for _, rec := range s.st.Sends {
		for _, a := range rec.Attachments {
			if a.ID != "" {
				refs[a.ID] = true
			}
		}
	}
	return refs
}

// sweepMaterials runs one reclamation round over the registered materials
// of this store's data directory. Enter and leave with e.mu held; the lock
// is never released inside, so one reference snapshot taken at the top
// stays valid for the whole round — no per-candidate rescans. No commit
// happens here: phase one only sets or clears markers in memory and the
// caller's single atomic save persists them; phase two deletes only
// confirmations an earlier commit already survived (committedClears), so
// a commit failure never leads to a deletion. Entries whose disk file is
// a symlink, hard link, FIFO or other non regular file are never touched,
// and the scoped root keeps every operation inside the real materials
// directory even when the directory itself was swapped for a symlink.
func (s *store) sweepMaterials() error {
	if s.path == "" {
		return nil
	}
	now := s.now()
	refs := s.materialRefs()
	// Phase zero: before any deletion may run, cross-check every archive's
	// actual payload against its ArchivedRefs index. A missing or corrupt
	// index can never be trusted as "no reference": deletion pauses with a
	// redacted diagnostic until verification passes. Ordinary saves with
	// no deletion candidates never unpack anything.
	mayDelete := false
	for id, rec := range s.st.Materials {
		if rec.ClearAt.IsZero() || refs[id] {
			continue
		}
		committed, ok := s.committedClears[id]
		if !ok || !committed.Equal(rec.ClearAt) || now.Sub(rec.ClearAt) < materialClearAfter {
			continue
		}
		mayDelete = true
		break
	}
	if mayDelete {
		if err := s.verifyArchivedMaterials(); err != nil {
			storeTempNote(fmt.Sprintf("材料回收暂停，保留附件，归档核验未通过: %v", err))
			return nil
		}
	}
	// Phase one: first confirmation or clear on re-reference. The caller's
	// commit persists these markers; until then no deletion can run.
	for id, rec := range s.st.Materials {
		if refs[id] {
			rec.ClearAt = time.Time{}
		} else if rec.ClearAt.IsZero() {
			rec.ClearAt = now
		}
		s.st.Materials[id] = rec
	}
	if !mayDelete {
		return nil
	}
	// Phase two: delete only committed, still-unreferenced confirmations.
	root, err := openMaterialRoot(filepath.Dir(s.path))
	if err != nil {
		storeTempNote("材料回收暂停，保留原状")
		return nil
	}
	defer root.Close()
	for id, rec := range s.st.Materials {
		if !validMaterialID(id) {
			continue // a crafted or foreign name is never a deletion target
		}
		if rec.ClearAt.IsZero() || refs[id] {
			continue
		}
		committed, ok := s.committedClears[id]
		if !ok || !committed.Equal(rec.ClearAt) {
			continue // the confirmation never survived a commit
		}
		if now.Sub(rec.ClearAt) < materialClearAfter {
			continue
		}
		info, err := root.Lstat(id)
		if err != nil {
			if os.IsNotExist(err) {
				// Already gone (previous deletion lost its record update):
				// drop the stale record so the retry loop ends.
				delete(s.st.Materials, id)
				delete(s.committedClears, id)
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue // symlinks, hard-link-style specials and FIFOs are never this app's payload
		}
		if reclaimBlocked(root, id, info) {
			continue // 硬链、重解析点或无法核实的身份不回收，下轮重试
		}
		remove := s.removeFile
		if remove == nil {
			remove = root.Remove
		}
		if err := remove(id); err != nil {
			// err 只含根内相对名，不泄露路径。
			storeTempNote(fmt.Sprintf("材料回收失败，保留重试: %v", err))
			continue
		}
		delete(s.st.Materials, id)
		delete(s.committedClears, id)
	}
	return nil
}
