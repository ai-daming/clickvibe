package team

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A single reader owns discovery across all attempts of a formal Lead turn.
// The Lead joins it before waiting, checking delivery or reading comments again.
// Neither the prompt transcript nor the delivery digest advances on discovery.
type activeFeedback struct {
	cancel     context.CancelFunc
	done       chan struct{}
	err        error
	seen       map[string]string
	revision   int
	transcript string
	digest     string // human-feedback digest of the latest observed comment thread
}

func (t *team) watchFeedback(ctx context.Context) *activeFeedback {
	ctx, cancel := context.WithCancel(ctx)
	w := &activeFeedback{cancel: cancel, done: make(chan struct{}), seen: maps.Clone(t.seen)}
	go func() {
		defer close(w.done)
		tick := time.NewTicker(t.commentPollInterval())
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				cs, err := t.readCommentsBounded(ctx)
				if err != nil {
					if ctx.Err() == nil {
						w.err = err
					}
					return
				}
				w.observe(t, cs)
			}
		}
	}()
	return w
}

func (w *activeFeedback) stop() {
	w.cancel()
	<-w.done
}

func (w *activeFeedback) observe(t *team, cs []protocol.Comment) {
	var updates []msg
	questions := feedbackQuestions(cs)
	for i, c := range cs {
		if c.Role != "user" {
			continue
		}
		if old, ok := w.seen[c.ID]; ok && old == c.Text {
			continue
		}
		w.seen[c.ID] = c.Text
		w.revision++
		updates = append(updates, msg{feedbackRevision: w.revision, From: "user",
			Text: fmt.Sprintf("Feedback entry %d (new or edited): %s", i+1, linkedAnswer(questions[c.ID], c.Text))})
	}
	w.transcript = protocol.Transcript(cs)
	t.mu.Lock()
	w.digest = protocol.HumanFeedbackDigest(t.job.Issue.ID, cs)
	if len(updates) == 0 {
		t.mu.Unlock()
		return
	}
	t.inbox["lead"] = append(t.inbox["lead"], updates...)
	if m := t.members["lead"]; m != nil && m.mbActive != nil {
		m.mbActive.ping()
	}
	t.mu.Unlock()
}

// The mailbox is ordered. Only the successful attempt's initial prompt
// (including failover) or confirmed input before sealInput can cover the
// last revision. A late edit cancels a stale handoff. The normal turn-start
// transcript then supplies the latest bodies once, without a second copy.
func (w *activeFeedback) finish(t *team, out *operation, inbox, read []msg) error {
	w.stop()
	if w.err != nil {
		if protocol.IsTransient(w.err) {
			t.markExtReadWait(w.err)
		}
		return w.err
	}
	if w.revision == 0 {
		return nil
	}
	latest := func(m msg) bool { return m.feedbackRevision == w.revision }
	if !slices.ContainsFunc(inbox, latest) && !slices.ContainsFunc(read, latest) {
		t.mu.Lock()
		t.inbox["lead"] = slices.DeleteFunc(t.inbox["lead"], func(m msg) bool {
			return m.feedbackRevision != 0
		})
		t.mu.Unlock()
		const reason = "New human feedback arrived before handoff. Reconsider the action against the updated transcript."
		if out.Action == "assign" {
			for i, a := range out.Assignments {
				t.note("lead", fmt.Sprintf("item %s/%d: rejected worker id %q: %s", out.assignID, i+1, a.ID, reason))
			}
		} else {
			t.note("lead", reason)
		}
		*out = operation{}
		return nil
	}
	// A successful cv_talk or cv_comment may end without a handoff.
	// Avoid re-announcing its inputs in the following wait/turn, but
	// leave the delivery transcript untouched until a formal decision.
	t.mu.Lock()
	t.seen = w.seen
	t.feedbackHuman = w.digest
	t.idleWaits = 0
	if out.Action != "" {
		t.job.Feedback = w.transcript
	}
	t.mu.Unlock()
	return nil
}
