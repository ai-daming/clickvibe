package team

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type reviewResponse struct {
	comment          protocol.Comment
	inputs           map[string]string
	conflictReported bool
}

// Review sessions own their frozen candidate and review history. A second
// Lead turn can answer users while they run. It leaves the formal feedback
// cursor and digest for the ordinary Lead and final delivery gate.
func (t *team) watchReviewDialogue(ctx context.Context, brief, cand string) func() {
	t.mu.Lock()
	lead := t.members["lead"]
	t.mu.Unlock()
	if lead == nil || t.seen == nil {
		return func() {}
	}
	if !toolNames(memberTools(t, lead, false))["cv_comment"] {
		return func() {}
	}
	answered := maps.Clone(t.seen)
	maps.Copy(answered, t.reviewAnswered)
	poll, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var pending *reviewResponse
		defer func() {
			// The reviewer may conclude immediately after an ambiguous
			// write. Give that request the same read-back and bounded
			// recovery before handing over to the formal feedback gate.
			if pending == nil || ctx.Err() != nil {
				return
			}
			cs, err := t.readReviewComments(ctx)
			if err == nil {
				t.retryReviewReply(ctx, pending, cs, true)
			} else if ctx.Err() == nil {
				t.reviewDialogueFailure(ctx, "reconcile reply", err)
			}
		}()
		var readFailed bool
		for {
			select {
			case <-poll.Done():
				return
			case <-time.After(t.commentPollInterval()):
			}
			cs, err := t.readReviewComments(poll)
			if poll.Err() != nil {
				return
			}
			if err != nil {
				if !readFailed {
					t.reviewDialogueFailure(ctx, "read comments", err)
					readFailed = true
				}
				continue
			}
			readFailed = false
			if pending != nil {
				stored, confirmed := t.retryReviewReply(ctx, pending, cs, false)
				if !confirmed {
					continue
				}
				if !stored {
					cs = append(cs, pending.comment)
				}
				maps.Copy(answered, pending.inputs)
				pending = nil
			}
			if !freshUser(cs, answered) || poll.Err() != nil {
				continue
			}
			response := t.prepareReviewReply(ctx, lead, brief, cand, cs, answered)
			if response == nil {
				continue
			}
			if err := t.postReviewReply(ctx, response); err == nil {
				maps.Copy(answered, response.inputs)
			} else {
				if ctx.Err() == nil {
					t.reviewDialogueFailure(ctx, "post comment", err)
				}
				pending = response
			}
		}
	}()
	// Cancel an outstanding read immediately, and join any Lead reply already
	// underway before the normal Lead resumes or the approval gate reads.
	return func() {
		cancel()
		<-done
	}
}

func (t *team) readReviewComments(ctx context.Context) ([]protocol.Comment, error) {
	read, cancel := context.WithTimeout(ctx, commentRetryWindow)
	defer cancel()
	return t.readCommentsBounded(read)
}

func (t *team) retryReviewReply(ctx context.Context, response *reviewResponse, cs []protocol.Comment, closing bool) (stored, confirmed bool) {
	i := slices.IndexFunc(cs, func(c protocol.Comment) bool {
		return c.RequestID == response.comment.RequestID
	})
	if i >= 0 && (cs[i].Role != "lead" || cs[i].Text != response.comment.Text) {
		if !response.conflictReported {
			t.reviewDialogueFailure(ctx, "reconcile reply", errors.New("comment request ID conflicts with the issue history"))
			response.conflictReported = true
		}
		return false, false
	}
	// The host deduplicates the exact request, including when the prior
	// write landed but the notification was never queued.
	err := t.postReviewReply(ctx, response)
	if err != nil && closing && ctx.Err() == nil {
		t.reviewDialogueFailure(ctx, "reconcile reply", err)
	}
	return i >= 0, err == nil
}

func (t *team) prepareReviewReply(ctx context.Context, lead *member, brief, cand string, cs []protocol.Comment, answered map[string]string) *reviewResponse {
	t.mu.Lock()
	if t.busy[lead.id] {
		t.mu.Unlock()
		return nil
	}
	t.busy[lead.id] = true
	lead.running = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.busy, lead.id)
		lead.running = false
		t.mu.Unlock()
	}()

	inputs := make(map[string]string)
	var history []protocol.Comment
	var inbox []msg
	for _, c := range cs {
		if old, ok := answered[c.ID]; c.Role != "user" || ok && old == c.Text {
			history = append(history, c)
			continue
		}
		inputs[c.ID] = c.Text
		inbox = append(inbox, msg{From: "user", Text: protocol.Transcript([]protocol.Comment{c})})
	}
	transcript := protocol.Transcript(history)
	out, err := t.callTurn(ctx, lead, inbox, "Independent review is considering this brief.\n"+brief, cand, true, &transcript)
	if err != nil {
		if ctx.Err() == nil {
			t.reviewDialogueFailure(ctx, "prepare reply", err)
		}
		return nil
	}
	if out.Action != "comment" {
		t.reviewDialogueFailure(ctx, "prepare reply", errors.New("Lead turn ended without cv_comment"))
		return nil
	}
	return &reviewResponse{
		comment: protocol.Comment{RequestID: rand.Text(), Role: "lead", Text: out.Message},
		inputs:  inputs,
	}
}

func (t *team) postReviewReply(ctx context.Context, response *reviewResponse) error {
	write, cancel := context.WithTimeout(ctx, commentRetryWindow)
	defer cancel()
	if err := t.sink.Comment(write, response.comment); err != nil {
		return err
	}
	t.recordReviewReply(ctx, response)
	return nil
}

func (t *team) recordReviewReply(ctx context.Context, response *reviewResponse) {
	if t.reviewAnswered == nil {
		t.reviewAnswered = make(map[string]string)
	}
	maps.Copy(t.reviewAnswered, response.inputs)
	_ = t.logf(ctx, "lead", "lead", "comment", "", response.comment.Text)
}

func (t *team) reviewDialogueFailure(ctx context.Context, phase string, err error) {
	log, cancel := context.WithTimeout(ctx, commentRetryWindow)
	defer cancel()
	t.logBestEffort(log, "lead", "lead", "note", "", "review conversation "+phase+": "+protocol.DiagnosticTail(t.failureCauseText(err.Error())))
}
