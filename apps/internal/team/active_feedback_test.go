package team

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestActiveFeedbackStaleAssignment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &memSink{comments: []protocol.Comment{{ID: "user1", Role: "user", Text: "new direction"}}}
		tm := &team{sink: sink, seen: map[string]string{}, inbox: map[string][]msg{}}
		w := tm.watchFeedback(t.Context())
		time.Sleep(commentPoll + time.Second)
		synctest.Wait()
		out := operation{Action: "assign", assignID: "batch7", Assignments: []assignment{{ID: "one"}, {ID: "two"}}}
		if err := w.finish(tm, &out, nil, nil); err != nil || out.Action != "" {
			t.Fatal("stale batch", out, err)
		}
		notes := tm.inbox["lead"]
		if len(notes) != 2 {
			t.Fatalf("expected one refusal per assignment: %+v", notes)
		}
		for i, want := range []string{`item batch7/1: rejected worker id "one"`, `item batch7/2: rejected worker id "two"`} {
			if notes[i].From != "system" || !strings.Contains(notes[i].Text, want) || !strings.Contains(notes[i].Text, "human feedback") {
				t.Fatal("missing refusal metadata", notes[i])
			}
		}
	})
}

func TestActiveFeedbackReaderShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{}, blockAfter: 1}
		tm := &team{sink: sink, seen: map[string]string{}}
		w := tm.watchFeedback(t.Context())
		time.Sleep(commentPoll + time.Second)
		synctest.Wait()
		if sink.reads() != 1 {
			t.Fatal("missing in-flight read")
		}
		w.stop()
		if w.err != nil || sink.reads() != 1 {
			t.Fatal("stop did not join reader cleanly", w.err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		sink := &flakyCommentsSink{memSink: &memSink{}, fails: 5}
		tm := &team{sink: sink, seen: map[string]string{}}
		w := tm.watchFeedback(t.Context())
		time.Sleep(commentPoll + commentRetryWindow)
		synctest.Wait()
		err := w.finish(tm, &operation{}, nil, nil)
		if !protocol.IsTransient(err) || tm.extWait == nil || !tm.extWait.read || sink.reads() != 1+commentRetryAttempts {
			t.Fatalf("missed bounded read auto-wait: err=%v signal=%v reads=%d", err, tm.extWait, sink.reads())
		}
	})
}

func TestActiveFeedback(t *testing.T) {
	for _, mode := range []string{"covered", "unconfirmed", "edited-again", "reverted", "talk", "failover", "read-error"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				m := &member{id: "lead", role: "lead"}
				sink := &memSink{comments: []protocol.Comment{{ID: "a", Role: "user", Text: "before"}}}
				tm := &team{sink: sink, members: map[string]*member{"lead": m}, inbox: map[string][]msg{}}
				if err := tm.absorbComments(ctx); err != nil {
					t.Fatal(err)
				}
				initial := tm.job.Feedback
				s := newSession(ctx, tm, m, false)
				w := tm.watchFeedback(ctx)
				defer w.stop()
				synctest.Wait()
				sink.mu.Lock()
				sink.comments = append(sink.comments, protocol.Comment{ID: "b", Role: "lead", Text: "progress"})
				sink.mu.Unlock()
				time.Sleep(commentPoll)
				synctest.Wait()
				if id, _ := s.takeNativeInput(); id != 0 {
					t.Fatal("Lead woke on own comment")
				}
				sink.mu.Lock()
				sink.comments[0].Text = "after"
				sink.comments = append(sink.comments, protocol.Comment{ID: "c", Role: "user", Text: "status?"})
				sink.mu.Unlock()
				time.Sleep(2 * commentPoll)
				synctest.Wait()
				id, body := s.takeNativeInput()
				if id == 0 || strings.Count(body, "after") != 1 || strings.Count(body, "status?") != 1 || strings.Contains(body, "progress") {
					t.Fatalf("active input %d %q", id, body)
				}
				if mode != "unconfirmed" {
					s.confirmInput(id)
				}
				if tm.job.Feedback != initial || tm.seen["a"] != "before" {
					t.Fatal("advanced before handoff")
				}
				sink.mu.Lock()
				if mode == "edited-again" {
					sink.comments[0].Text = "latest"
				}
				if mode == "reverted" {
					sink.comments[0].Text = "before"
				}
				if mode == "read-error" {
					sink.readErr = errors.New("channel unavailable")
				}
				sink.mu.Unlock()
				time.Sleep(commentPoll)
				synctest.Wait()
				if mode == "reverted" {
					n, text := s.takeNativeInput()
					if n == 0 || !strings.Contains(text, "before") || strings.Contains(text, "after") {
						t.Fatal("lost reversal", text)
					}
					s.confirmInput(n)
				}
				var inbox []msg
				if mode == "failover" {
					s.finishInput(true)
					inbox = tm.drain("lead")
					if len(inbox) != 2 {
						t.Fatalf("missing fallback input: %+v", inbox)
					}
					s = newSession(ctx, tm, m, false)
				}
				s.sealInput()
				out := operation{Action: "review"}
				if mode == "talk" {
					out.Action = ""
				}
				err := w.finish(tm, &out, inbox, s.finishInput(false))
				if mode == "read-error" {
					if !errors.Is(err, sink.readErr) || tm.job.Feedback != initial {
						t.Fatalf("lost read error: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if mode == "unconfirmed" || mode == "edited-again" {
					if out.Action != "" || tm.job.Feedback != initial || tm.seen["a"] != "before" {
						t.Fatalf("stale review accepted: %+v", out)
					}
					if err := tm.absorbComments(ctx); err != nil {
						t.Fatal(err)
					}
					if hasDirectInput(tm.inbox["lead"], "lead") {
						t.Fatal("replayed body beside transcript")
					}
				} else {
					if mode == "talk" && tm.job.Feedback != initial {
						t.Fatal("visible feedback alone advanced digest")
					}
					if (mode != "talk" && out.Action != "review") || tm.seen["a"] != sink.comments[0].Text || len(tm.inbox["lead"]) != 0 {
						t.Fatalf("lost confirmed decision: %+v", out)
					}
					if err := tm.absorbComments(ctx); err != nil || len(tm.inbox["lead"]) != 0 {
						t.Fatal("replayed revision", err)
					}
				}
				if tm.job.Feedback != protocol.Transcript(sink.comments) {
					t.Fatal("wrong transcript", tm.job.Feedback)
				}
			})
		})
	}
}
