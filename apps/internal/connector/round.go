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
	roundPhaseReadFile   = "read_file"
	roundPhaseSearch     = "search"
	roundPhaseAttachment = "read_attachment"
	roundPhaseOrganize   = "organize"
	roundPhaseCreate     = "create_issue"
	roundPhaseAction     = "action"

	maxRoundEvents       = 100
	maxRoundSummaryRunes = 120
	maxRoundPhaseRunes   = 40
)

var roundPhases = map[string]bool{
	roundPhaseReadFile:   true,
	roundPhaseSearch:     true,
	roundPhaseAttachment: true,
	roundPhaseOrganize:   true,
	roundPhaseCreate:     true,
	roundPhaseAction:     true,
}

// RoundEvent is one sanitized step of the current round.
type RoundEvent struct {
	N       int       `json:"n"` // 1-based order within the round
	Phase   string    `json:"phase"`
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
}

// RoundState is the engine's authoritative round state for one conversation.
// Once State leaves running, late events are dropped engine-side; channels
// never need to decide terminality themselves.
type RoundState struct {
	Seq       int64        `json:"seq"` // 1-based round counter per conversation
	State     string       `json:"state"`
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
// holds e.mu.
func (e *Engine) beginRoundLocked(c *conversation) {
	seq := int64(1)
	if c.round != nil {
		seq = c.round.Seq + 1
	}
	c.round = &RoundState{Seq: seq, State: RoundRunning, StartedAt: e.st.now()}
	e.notifyRound(c)
}

// roundEventLocked appends one sanitized action event. Events after the
// terminal state, or without a live round, are dropped engine-side. Caller
// does NOT hold e.mu (the model layer emits from its own goroutine while the
// round is in flight); the engine lock keeps the stream ordered.
func (e *Engine) roundEvent(c *conversation, phase, summary string) {
	e.mu.Lock()
	defer e.mu.Unlock()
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
		n = r.Events[len(r.Events)-1].N + 1
	}
	r.Events = append(r.Events, RoundEvent{N: n, Phase: phase, Summary: summary, At: e.st.now()})
	if len(r.Events) > maxRoundEvents {
		r.Events = r.Events[len(r.Events)-maxRoundEvents:]
	}
	e.notifyRound(c)
}

// endRoundLocked closes the round. Terminal state is idempotent: a second
// end and every later event are ignored. Caller holds e.mu.
func (e *Engine) endRoundLocked(c *conversation, state, cause string) {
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
// callback. Caller holds e.mu; the hub delivers outside any engine lock.
func (e *Engine) notifyRound(c *conversation) {
	if e.rounds != nil {
		e.rounds.push(c.ID, c.round.snapshot())
	}
}

// roundHub serially delivers round updates in arrival order (arrival is
// already serialized by the engine lock), so channels such as the Feishu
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
