package team

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// TestWorkerWaitForHuman: while the Lead waits on an active Worker, the wait
// polls the comment channel on virtual time. A transient read failure is
// logged once as a sanitized system note that never reaches the inbox; a
// new or edited user comment wakes the wait within one commentPoll without
// consuming t.seen; the next absorbComments turns it into exactly one system
// reminder in the Lead inbox and never duplicates the user text.
func TestWorkerWaitForHuman(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := &pollSink{memSink: memSink{repo: "r"}}
		sink.comments = []p.Comment{
			{ID: "h1", Role: "user", Text: "history request"},
			{ID: "a1", Role: "assistant", Text: "thinking"},
			{ID: "l1", Role: "lead", Text: "own question?"},
		}
		tm := &team{
			active: 1, sink: sink,
			members: map[string]*member{"lead": {role: "lead"}},
			inbox:   map[string][]msg{}, busy: map[string]bool{},
			wake: make(chan struct{}, 1),
		}
		ctx := t.Context()
		// The first absorb is the historical baseline: h1 becomes digested
		// history and must not enter the inbox.
		if err := tm.absorbComments(ctx); err != nil {
			t.Fatal(err)
		}
		if len(tm.inbox["lead"]) != 0 || tm.seen["h1"] != "history request" {
			t.Fatal("bad baseline absorb", tm.inbox["lead"], tm.seen)
		}
		sink.mu.Lock()
		sink.fail = 2 // the next read fails, the one after it succeeds
		sink.mu.Unlock()

		done := make(chan bool, 1)
		go func() { done <- tm.waitWorkers(ctx, false) }()
		// 2.5 polls: the first poll read fails, the second succeeds and finds
		// nothing fresh; the wait must still be running.
		time.Sleep(5 * commentPoll / 2)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("wait woke without a fresh user comment")
		default:
		}
		if sink.reads < 3 {
			t.Fatal("expected a failed read followed by a successful one", sink.reads)
		}
		if !sink.hasEvent("note", "comment read failed, retrying") || sink.hasEvent("note", "tok_secret") {
			t.Fatal("expected exactly one sanitized note for the failed read", sink.kinds())
		}
		if len(tm.inbox["lead"]) != 0 {
			t.Fatal("the wait must not inject inbox messages", tm.inbox["lead"])
		}

		// A new user comment wakes the wait within one poll.
		sink.mu.Lock()
		sink.comments = append(sink.comments, p.Comment{ID: "u2", Role: "user", Text: "progress?"})
		sink.mu.Unlock()
		time.Sleep(commentPoll)
		synctest.Wait()
		select {
		case fresh := <-done:
			if !fresh {
				t.Fatal("new user comment must return control to the Lead")
			}
		default:
			t.Fatal("new user comment did not wake the wait within one poll")
		}
		if tm.active != 1 {
			t.Fatal("worker stopped running", tm.active)
		}
		if _, ok := tm.seen["u2"]; ok {
			t.Fatal("the wait consumed t.seen")
		}
		if len(tm.inbox["lead"]) != 0 {
			t.Fatal("the wait must not inject inbox messages", tm.inbox["lead"])
		}

		// The next absorb digests u2 as exactly one system reminder, without
		// repeating the user text; absorbing the same comments again adds none.
		if err := tm.absorbComments(ctx); err != nil {
			t.Fatal(err)
		}
		if len(tm.inbox["lead"]) != 1 || tm.inbox["lead"][0].From != "system" || !strings.Contains(tm.inbox["lead"][0].Text, "Feedback entry 4") {
			t.Fatal("expected exactly one system reminder", tm.inbox["lead"])
		}
		if strings.Contains(tm.inbox["lead"][0].Text, "progress?") || tm.seen["u2"] != "progress?" {
			t.Fatal("reminder repeats the user text or left it undigested", tm.inbox["lead"], tm.seen)
		}
		if err := tm.absorbComments(ctx); err != nil {
			t.Fatal(err)
		}
		if len(tm.inbox["lead"]) != 1 {
			t.Fatal("the same comments were reminded again", tm.inbox["lead"])
		}

		// A same-ID edit of the digested user comment wakes a wait-all too.
		done2 := make(chan bool, 1)
		go func() { done2 <- tm.waitWorkers(ctx, true) }()
		synctest.Wait()
		sink.mu.Lock()
		sink.comments[3].Text = "progress? and what about status"
		sink.mu.Unlock()
		time.Sleep(commentPoll)
		synctest.Wait()
		select {
		case fresh := <-done2:
			if !fresh {
				t.Fatal("edited comment must return to Lead before review")
			}
		default:
			t.Fatal("edited comment did not wake the wait within one poll")
		}
		if _, ok := tm.seen["u2"]; ok && tm.seen["u2"] != "progress?" {
			t.Fatal("the wait digested the edited comment")
		}
		if err := tm.absorbComments(ctx); err != nil {
			t.Fatal(err)
		}
		if len(tm.inbox["lead"]) != 2 || tm.inbox["lead"][1].From != "system" || !strings.Contains(tm.inbox["lead"][1].Text, "Feedback entry 4") {
			t.Fatal("expected exactly one reminder for the edit", tm.inbox["lead"])
		}
		if err := tm.absorbComments(ctx); err != nil {
			t.Fatal(err)
		}
		if len(tm.inbox["lead"]) != 2 {
			t.Fatal("the edited comment was reminded again", tm.inbox["lead"])
		}
		if got := tm.drain("lead"); len(got) != 2 || got[0].From != "system" || got[1].From != "system" {
			t.Fatal("drain did not return the two reminders", got)
		}
		if len(tm.inbox["lead"]) != 0 {
			t.Fatal("drain left messages behind", tm.inbox["lead"])
		}
	})
}

// TestTeamStartRequiresLeadWorktree: the start event is only logged after
// the Lead worktree exists; a worktree failure at an invalid base stops the
// run with a "worktree" diagnostic and never emits "start".
func TestTeamStartRequiresLeadWorktree(t *testing.T) {
	job := baseJob(initRepo(t))
	job.Base = strings.Repeat("f", 40)
	sink := &memSink{}
	_, err := Run(t.Context(), job, p.Models{Lead: []string{"false"}}, t.TempDir(), sink)
	if err == nil || !strings.Contains(err.Error(), "worktree") {
		t.Fatal("expected a worktree failure", err)
	}
	if sink.hasEvent("start", "") {
		t.Fatal("start logged before the lead worktree existed", sink.kinds())
	}
}
