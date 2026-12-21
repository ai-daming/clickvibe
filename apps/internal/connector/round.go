package connector

import (
	"strings"
	"sync"
	"time"
)

// oneLine collapses control whitespace so a summary or phase is always a
// single bounded line.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r == 0 {
			return ' '
		}
		return r
	}, s)
}

// One pre-issue intake round exposes a live, ordered action stream to the
// Web Console and the Feishu progress card. The state lives only in memory:
// a process restart mid-round always leaves nothing running, so no channel
// can stay stuck in a loading state.
const (
	RoundRunning = "running"
	RoundDone    = "done"
	RoundFailed  = "failed"

	// Fixed safe phase names. Events from the model layer carry only these
	// stages and bounded summaries (relative path, tool name); unknown
	// phases collapse to the generic action phase instead of being trusted.
	// Fixed safe phase names, shared with the Intake transport's fixed
	// summary table (one entry per real discussion tool). Events from the
	// model layer carry only these stages and bounded summaries (relative
	// path, tool name); unknown phases collapse to the generic action phase
	// instead of being trusted.
	roundPhaseViewFile    = "查看文件"
	roundPhaseSearch      = "搜索代码"
	roundPhaseReadFile    = "读取文件"
	roundPhaseCode        = "查看代码"
	roundPhaseAttachment  = "查看附件"
	roundPhaseOrganizeAtt = "整理附件"
	roundPhaseOrganize    = "整理需求"
	roundPhaseCreate      = "创建工单"
	roundPhaseAction      = "action"

	maxRoundEvents       = 100
	maxRoundSummaryRunes = 120
	maxRoundPhaseRunes   = 40

	// maxRoundRefRunes bounds the client-supplied first-round correlation
	// reference (a random UUID on the Web console); anything longer or
	// non-single-line is rejected, never guessed or clipped into a claim.
	maxRoundRefRunes = 64
)

var roundPhases = map[string]bool{
	roundPhaseViewFile:    true,
	roundPhaseSearch:      true,
	roundPhaseReadFile:    true,
	roundPhaseCode:        true,
	roundPhaseAttachment:  true,
	roundPhaseOrganizeAtt: true,
	roundPhaseOrganize:    true,
	roundPhaseCreate:      true,
	roundPhaseAction:      true,
}

// RoundEvent is one sanitized step of the current round.
type RoundEvent struct {
	Seq     int       `json:"seq"` // 1-based order within the round
	Phase   string    `json:"phase"`
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
}

// RoundState is the engine's authoritative round state for one conversation.
// Once State leaves running, late events are dropped engine-side; channels
// never need to decide terminality themselves.
type RoundState struct {
	Seq   int64  `json:"seq"` // 1-based round counter per conversation
	State string `json:"state"`
	// Ref echoes the client_ref the Web console generated for this round's
	// first talk submission. It exists only on a new conversation's first
	// round: the console claims its own round by exact reference, never by
	// project or start time, and matching an already terminal round is
	// allowed so a short round is never missed.
	Ref       string       `json:"ref,omitempty"`
	Error     string       `json:"error,omitempty"` // failed only: one sanitized line
	Events    []RoundEvent `json:"events,omitempty"`
	StartedAt time.Time    `json:"started_at"`
	EndedAt   time.Time    `json:"ended_at,omitempty"`
}

// snapshot returns an independent copy safe to hand outside the engine lock.
func (r *RoundState) snapshot() RoundState {
	if r == nil {
		return RoundState{}
	}
	out := *r
	out.Events = append([]RoundEvent(nil), r.Events...)
	return out
}

// beginRoundLocked opens a new running round for the conversation. Caller
// holds e.mu and the engine's roundMu is taken inside.
func (e *Engine) beginRoundLocked(c *conversation) {
	e.roundMu.Lock()
	defer e.roundMu.Unlock()
	seq := int64(1)
	if c.round != nil {
		seq = c.round.Seq + 1
	}
	// The client reference belongs to exactly one round: consume it here so
	// a later round of the same conversation can never reclaim it.
	ref := c.roundRef
	c.roundRef = ""
	c.round = &RoundState{Seq: seq, State: RoundRunning, Ref: ref, StartedAt: e.st.now()}
	e.notifyRound(c)
}

// roundEvent appends one sanitized action event. Events after the terminal
// state, or without a live round, are dropped engine-side. It runs on the
// streaming reader while the round goroutine holds e.mu, so it takes only
// the dedicated roundMu; the e.mu → roundMu order everywhere else keeps the
// stream ordered and deadlock-free.
func (e *Engine) roundEvent(c *conversation, phase, summary string) {
	e.roundMu.Lock()
	defer e.roundMu.Unlock()
	r := c.round
	if r == nil || r.State != RoundRunning {
		return
	}
	phase = oneLine(phase)
	if len([]rune(phase)) > maxRoundPhaseRunes {
		phase = string([]rune(phase)[:maxRoundPhaseRunes])
	}
	if !roundPhases[phase] {
		phase = roundPhaseAction
	}
	summary = oneLine(redact(summary, e.secrets))
	if runes := []rune(summary); len(runes) > maxRoundSummaryRunes {
		summary = string(runes[:maxRoundSummaryRunes]) + "…"
	}
	n := 1
	if len(r.Events) > 0 {
		n = r.Events[len(r.Events)-1].Seq + 1
	}
	r.Events = append(r.Events, RoundEvent{Seq: n, Phase: phase, Summary: summary, At: e.st.now()})
	if len(r.Events) > maxRoundEvents {
		r.Events = r.Events[len(r.Events)-maxRoundEvents:]
	}
	e.notifyRound(c)
}

// endRoundLocked closes the round. Terminal state is idempotent: a second
// end and every later event are ignored. Caller holds e.mu and the engine's
// roundMu is taken inside.
func (e *Engine) endRoundLocked(c *conversation, state, cause string) {
	e.roundMu.Lock()
	defer e.roundMu.Unlock()
	r := c.round
	if r == nil || r.State != RoundRunning {
		return
	}
	if state != RoundDone && state != RoundFailed {
		state = RoundFailed
	}
	if state == RoundFailed && cause != "" {
		r.Error = redact(cause, e.secrets)
	}
	r.State, r.EndedAt = state, e.st.now()
	e.notifyRound(c)
}

// notifyRound enqueues one ordered notification for the registered update
// callback. Caller holds roundMu; the hub delivers outside any engine lock.
func (e *Engine) notifyRound(c *conversation) {
	if e.rounds != nil {
		e.rounds.push(c.ID, c.round.snapshot())
	}
}

// roundHub serially delivers round updates in arrival order (arrival is
// already serialized by roundMu), so channels such as the Feishu
// card hub can patch cards without reordering.
type roundHub struct {
	mu    sync.Mutex
	cond  *sync.Cond
	queue []roundNote
	fn    func(convID string, rs RoundState)
}

type roundNote struct {
	convID string
	rs     RoundState
}

func newRoundHub(fn func(convID string, rs RoundState)) *roundHub {
	h := &roundHub{fn: fn}
	h.cond = sync.NewCond(&h.mu)
	go h.run()
	return h
}

func (h *roundHub) push(convID string, rs RoundState) {
	h.mu.Lock()
	h.queue = append(h.queue, roundNote{convID, rs})
	h.mu.Unlock()
	h.cond.Signal()
}

func (h *roundHub) run() {
	for {
		h.mu.Lock()
		for len(h.queue) == 0 {
			h.cond.Wait()
		}
		note := h.queue[0]
		h.queue = h.queue[1:]
		h.mu.Unlock()
		h.fn(note.convID, note.rs)
	}
}
