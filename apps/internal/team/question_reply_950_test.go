package team

// #950 team wait-loop regressions. These tests exercise the real Run /
// awaitReply / absorbComments loop and the shared host comment codec
// (Encode/Decode): the model CLIs are fake shell scripts, the local git repo
// is real, the sink stands in for the Server's comment channel, and every
// persisted comment is decoded from its stored wire body so only the
// machine-persisted QuestionID can bind an explicit answer.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host/comments"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type persistedEntry struct {
	id     string
	body   string
	author string
	own    bool
}

// persistedChannelSink models the Server's persisted issue-comment channel:
// own comments (Lead questions and server-written user replies) round-trip
// through the hidden marker metadata, while native comments stay plain user
// text and can never acquire a trusted QuestionID from their prose.
type persistedChannelSink struct {
	*memSink
	entries        []persistedEntry
	nextID         int
	questionID     string
	questions      int
	firstQuestion  string
	phase          string
	answeredPhases []string
	onPost         func(*persistedChannelSink, protocol.Comment)
	onRead         func(*persistedChannelSink)
}

func (s *persistedChannelSink) Comment(_ context.Context, c protocol.Comment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	id := fmt.Sprintf("c-%d", s.nextID)
	s.entries = append(s.entries, persistedEntry{id: id, body: comments.Encode(c), own: true})
	s.comments = append(s.comments, c)
	if c.Role == "lead" && c.NeedsInput {
		s.questionID = c.RequestID
		s.questions++
		if s.questions == 1 {
			s.firstQuestion = c.RequestID
		}
	}
	if s.onPost != nil {
		s.onPost(s, c)
	}
	return nil
}

func (s *persistedChannelSink) Comments(_ context.Context) ([]protocol.Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readCalls++
	s.reads++
	if s.readCanceled {
		return nil, context.Canceled
	}
	if s.onRead != nil {
		s.onRead(s)
	}
	return s.decodedLocked(), nil
}

func (s *persistedChannelSink) Log(ctx context.Context, e protocol.Event) error {
	if e.Kind == "answered" {
		s.mu.Lock()
		s.answeredPhases = append(s.answeredPhases, s.phase)
		s.mu.Unlock()
	}
	return s.memSink.Log(ctx, e)
}

func (s *persistedChannelSink) decodedLocked() []protocol.Comment {
	out := make([]protocol.Comment, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, comments.Decode(protocol.Comment{ID: e.id, Text: e.body, Author: e.author}, e.own))
	}
	return out
}

// appendNativeLocked stores a human's native comment: no machine marker and
// no trusted metadata, exactly like a GitHub/GitSocial comment by someone
// other than the machine account.
func (s *persistedChannelSink) appendNativeLocked(id, author, text string) {
	s.entries = append(s.entries, persistedEntry{id: id, author: author, body: text, own: false})
}

// appendOwnAnswerLocked stores a server-written user comment carrying the
// exact question identity it was verified against.
func (s *persistedChannelSink) appendOwnAnswerLocked(id, requestID, text, questionID string) {
	s.entries = append(s.entries, persistedEntry{
		id:   id,
		body: comments.Encode(protocol.Comment{Role: "user", RequestID: requestID, Text: text, QuestionID: questionID}),
		own:  true,
	})
}

// TestNeedsInputWaitsForExactPersistedAnswer covers the core #950 wait loop:
// after cv_needs_input, an ordinary HEIC supplement and a stale answer bound
// to another question neither end the wait nor emit lead.answered; only the
// new persisted answer bound to the exact q.RequestID ends it. The Lead's
// next turn still receives the complete transcript, including the ordinary
// supplement.
func TestNeedsInputWaitsForExactPersistedAnswer(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-exact-answer"
	j.Digest = "wait-exact-digest"
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 2 ]; then
  grep -q '另外请支持 HEIC 图片' "$d.in-$n.md" || exit 31
  grep -q '\[user pm\] 另外请支持 HEIC 图片' "$d.in-$n.md" || exit 32
  grep -q '方案 B' "$d.in-$n.md" || exit 33
  grep -q '方案 A' "$d.in-$n.md" || exit 34
  grep -q '方案 B (answer to feedback entry 1)' "$d.in-$n.md" || exit 36
  grep -q 'Feedback entry' "$d.in-$n.md" || exit 35
fi`, []string{
		`{"name":"cv_needs_input","arguments":{"summary":"选哪个模型？","options":["方案 A","方案 B"]}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"已按明确答复继续"}}`,
	})
	sink := &persistedChannelSink{memSink: &memSink{repo: repo}}
	polls := 0
	sink.onPost = func(s *persistedChannelSink, c protocol.Comment) {
		if c.NeedsInput {
			polls = 0
			s.phase = "waiting"
		}
	}
	sink.onRead = func(s *persistedChannelSink) {
		if s.questionID == "" {
			return
		}
		polls++
		switch polls {
		case 1:
			// Ordinary native feedback arrives after the question.
			s.phase = "heic"
			s.appendNativeLocked("user-heic", "pm", "另外请支持 HEIC 图片")
		case 2:
			// A persisted answer to a replaced/other question arrives late.
			s.phase = "stale"
			s.appendOwnAnswerLocked("user-stale", "ans-old", "方案 A", "q-old")
		case 3:
			// One more poll proves the stale/unbound entries left the wait
			// active; the next read delivers the exact answer.
			s.phase = "after-stale"
		case 4:
			s.phase = "correct"
			s.appendOwnAnswerLocked("user-answer", "ans-b", "方案 B", s.questionID)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, j, protocol.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink, withCommentPollForTest(10*time.Millisecond))
	if err != nil || res.Status != "no_changes" || res.Summary != "已按明确答复继续" {
		t.Fatalf("Run: %v %+v events=%v", err, res, sink.kinds())
	}
	sink.mu.Lock()
	// The Lead question persisted its real options and identity; ordinary
	// user text has no QuestionID; only the server-written replies carry one.
	decoded := sink.decodedLocked()
	questionID := sink.questionID
	phases := append([]string(nil), sink.answeredPhases...)
	events := append([]protocol.Event(nil), sink.events...)
	var asked, heic, stale, answer *protocol.Comment
	for i := range decoded {
		c := &decoded[i]
		switch c.ID {
		case "c-1":
			if c.Role == "lead" && c.RequestID == questionID {
				cc := *c
				asked = &cc
			}
		case "user-heic":
			cc := *c
			heic = &cc
		case "user-stale":
			cc := *c
			stale = &cc
		case "user-answer":
			cc := *c
			answer = &cc
		}
	}
	sink.mu.Unlock()
	if asked == nil || asked.RequestID != questionID || len(asked.Options) != 2 || asked.Options[0] != "方案 A" || asked.Options[1] != "方案 B" {
		t.Fatalf("persisted question lost its identity/options: %+v", asked)
	}
	if heic == nil || heic.Role != "user" || heic.Author != "pm" || heic.QuestionID != "" || heic.Text != "另外请支持 HEIC 图片" {
		t.Fatalf("native supplement decoded wrong: %+v", heic)
	}
	if stale == nil || stale.Role != "user" || stale.QuestionID != "q-old" || stale.Text != "方案 A" {
		t.Fatalf("stale persisted answer decoded wrong: %+v", stale)
	}
	if answer == nil || answer.Role != "user" || answer.QuestionID != questionID || answer.Text != "方案 B" || answer.RequestID != "ans-b" {
		t.Fatalf("explicit answer decoded wrong: %+v", answer)
	}
	var answered []protocol.Event
	for _, e := range events {
		if e.Kind == "answered" {
			answered = append(answered, e)
		}
	}
	if len(answered) != 1 || answered[0].Agent != "lead" || answered[0].Role != "lead" ||
		answered[0].To != questionID || answered[0].Text != "Human reply received" {
		t.Fatalf("answered must fire once for the exact question: %+v", answered)
	}
	if len(phases) != 1 || phases[0] != "correct" {
		t.Fatalf("answered fired before the exact reply: phases=%v", phases)
	}
	// Read the saved Lead turn-2 input directly to keep the transcript claim
	// independent of the model's exit code alone.
	turn2, rerr := os.ReadFile(filepath.Join(bin, "lead.lines.in-2.md"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, want := range []string{
		"Feedback entry",
		"[user pm] 另外请支持 HEIC 图片",
		"[user] 方案 A",
		"[user] 方案 B",
	} {
		if !strings.Contains(string(turn2), want) {
			t.Fatalf("Lead turn 2 transcript missing %q:\n%s", want, turn2)
		}
	}
}

// TestNeedsInputReplacementIgnoresStaleAnswer covers question replacement:
// a platform edit wakes the first wait and closes the old question with the
// distinct platform-change reason, the Lead asks a replacement question, the
// old question's persisted answer arriving later never ends the new wait,
// and only the new question's bound answer emits a human-reply answered
// event with the new question ID.
func TestNeedsInputReplacementIgnoresStaleAnswer(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/wait-replace-question"
	j.Issue.Body = "goal\n- [ ] export works"
	j.Digest = protocol.Digest(j.Issue)
	issue := j.Issue
	sink := &persistedChannelSink{memSink: &memSink{repo: repo, issue: &issue}}
	polls := 0
	sink.onPost = func(s *persistedChannelSink, c protocol.Comment) {
		if !c.NeedsInput {
			return
		}
		polls = 0
		s.phase = "waiting"
		if s.questions == 1 {
			// A direct platform edit arrives while the first question waits.
			edited := *s.memSink.issue
			edited.Body = "goal\n- [x] export works"
			s.memSink.issue = &edited
		}
	}
	sink.onRead = func(s *persistedChannelSink) {
		if s.questions != 2 {
			return
		}
		polls++
		switch polls {
		case 1:
			s.phase = "stale-q1"
			s.appendOwnAnswerLocked("user-q1-answer", "ans-q1", "方案 B", s.firstQuestion)
		case 2:
			s.phase = "after-stale"
		case 3:
			s.phase = "q2-answer"
			s.appendOwnAnswerLocked("user-q2-answer", "ans-q2", "方案 A", s.questionID)
		}
	}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 2 ]; then
  grep -q 'The Issue was edited on the platform' "$d.in-$n.md" || exit 41
fi
if [ "$n" = 3 ]; then
  grep -q '方案 B' "$d.in-$n.md" || exit 42
  grep -q '方案 A' "$d.in-$n.md" || exit 43
fi`, []string{
		`{"name":"cv_needs_input","arguments":{"summary":"第一个问题：选哪个模型？","options":["方案 A","方案 B"]}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"替换问题：确认哪个方案？","options":["方案 A","方案 B"]}}`,
		`{"name":"cv_no_changes","arguments":{"summary":"已按新问题答复继续"}}`,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, j, protocol.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink, withCommentPollForTest(10*time.Millisecond))
	if err != nil || res.Status != "no_changes" || res.Summary != "已按新问题答复继续" {
		t.Fatalf("Run: %v %+v events=%v", err, res, sink.kinds())
	}
	sink.mu.Lock()
	questions, firstQuestion, questionID := sink.questions, sink.firstQuestion, sink.questionID
	phases := append([]string(nil), sink.answeredPhases...)
	events := append([]protocol.Event(nil), sink.events...)
	sink.mu.Unlock()
	if questions != 2 || firstQuestion == "" || firstQuestion == questionID {
		t.Fatalf("two distinct questions were not recorded: first=%q second=%q count=%d", firstQuestion, questionID, questions)
	}
	var answered []protocol.Event
	for _, e := range events {
		if e.Kind == "answered" {
			answered = append(answered, e)
		}
	}
	if len(answered) != 2 {
		t.Fatalf("expected the platform change close and the replacement reply, got %+v (q1=%s q2=%s)", answered, firstQuestion, questionID)
	}
	if answered[0].To != firstQuestion || !strings.Contains(answered[0].Text, "The Issue changed on the platform") || strings.Contains(answered[0].Text, "Human reply received") {
		t.Fatalf("platform edit must close only q1 with its distinct reason: %+v (q1=%s)", answered[0], firstQuestion)
	}
	if answered[1].To != questionID || answered[1].Text != "Human reply received" {
		t.Fatalf("only the replacement question's bound reply is a human answer: %+v (q2=%s)", answered[1], questionID)
	}
	if len(phases) != 2 || phases[0] != "waiting" || phases[1] != "q2-answer" {
		t.Fatalf("platform edit or stale q1 reply mis-sequenced the answers: phases=%v", phases)
	}
	if !sink.hasEvent("note", "The Issue was edited on the platform") {
		t.Fatalf("platform edit must still wake with its change note: %v", sink.kinds())
	}
	// The replacement wait actually polled past the stale answer before the
	// new answer arrived.
	turn3, rerr := os.ReadFile(filepath.Join(bin, "lead.lines.in-3.md"))
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, want := range []string{"方案 B", "方案 A"} {
		if !strings.Contains(string(turn3), want) {
			t.Fatalf("Lead turn 3 transcript missing %q:\n%s", want, turn3)
		}
	}
}

// TestNeedsInputCancelAndTimeoutEmitNoAnswered covers cancellation/pause
// (the run context is revoked while the question waits) and timeout: neither
// records an answered event or clears the pending question, even when an
// ordinary supplement is present.
func TestNeedsInputCancelAndTimeoutEmitNoAnswered(t *testing.T) {
	useSandboxStandinIfNestedDenied(t)
	t.Run("run cancellation after supplement", func(t *testing.T) {
		repo, bin, dir := parallelFixture(t)
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/wait-cancel"
		j.Digest = "wait-cancel-digest"
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_needs_input","arguments":{"summary":"选哪个模型？","options":["方案 A","方案 B"]}}`,
			`{"name":"cv_no_changes","arguments":{"summary":"must never be reached"}}`,
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sink := &persistedChannelSink{memSink: &memSink{repo: repo}}
		reads := 0
		sink.onRead = func(s *persistedChannelSink) {
			if s.questionID == "" {
				return
			}
			reads++
			if reads == 1 {
				s.phase = "supplement"
				s.appendNativeLocked("user-heic", "pm", "另外请支持 HEIC 图片")
			} else if reads == 2 {
				s.phase = "cancel-after-supplement"
				cancel()
			}
		}
		_, err := Run(ctx, j, protocol.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink, withCommentPollForTest(10*time.Millisecond))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation must surface as context.Canceled, got %v", err)
		}
		if n := invocations(t, bin, "lead"); n != 1 {
			t.Fatalf("the cancelled wait must not start another Lead turn: %d", n)
		}
		if sink.hasEvent("answered", "") || len(sink.answeredPhases) != 0 {
			t.Fatalf("cancellation must never emit lead.answered: %v phases=%v", sink.kinds(), sink.answeredPhases)
		}
	})

	t.Run("timeout in awaitReply", func(t *testing.T) {
		sink := &pollSink{memSink: memSink{repo: "r", comments: []protocol.Comment{
			{ID: "u-heic", Role: "user", Author: "pm", Text: "另外请支持 HEIC 图片"},
			{ID: "u-stale", Role: "user", Text: "方案 A", QuestionID: "q-old"},
		}}}
		tm := &team{sink: sink, seen: map[string]string{}, inbox: map[string][]msg{}}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		woken, err := tm.awaitReply(ctx, "q-live")
		if woken != "" || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wait timeout must return no answer and the deadline cause: woken=%q err=%v", woken, err)
		}
		if len(tm.inbox["lead"]) != 0 {
			t.Fatalf("timeout must not inject answered/notes: %+v", tm.inbox["lead"])
		}
	})
}
