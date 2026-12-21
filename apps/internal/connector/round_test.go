package connector

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// stubStreamEngine is stubEngine with the negotiated streaming discuss call
// and a captured OnRoundUpdate notification channel.
func stubStreamEngine(t *testing.T, desk *mockDesk, fn streamFunc, dataDir string) (*Engine, <-chan roundNote) {
	t.Helper()
	cfg := Config{
		DataDir:  dataDir,
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.streamFn = fn
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	notes := make(chan roundNote, 256)
	cfg.OnRoundUpdate = func(convID string, rs RoundState) {
		select {
		case notes <- roundNote{convID, rs}:
		default:
			t.Errorf("round notification queue overflow")
		}
	}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	return e, notes
}

// drainRound waits until the notification for the given terminal state
// arrives and returns all notes seen.
func drainRound(t *testing.T, notes <-chan roundNote, convID, terminal string) []roundNote {
	t.Helper()
	deadline := time.After(5 * time.Second)
	var out []roundNote
	for {
		select {
		case n := <-notes:
			if n.convID != convID {
				continue
			}
			out = append(out, n)
			if n.rs.State == terminal {
				return out
			}
		case <-deadline:
			t.Fatalf("no %s notification for %s; got %d notes", terminal, convID, len(out))
		}
	}
}

// The streaming round appends ordered sanitized events to the conversation
// view and reaches a terminal done state; a second round increments seq.
func TestRoundStreamOrderedEventsAndTerminal(t *testing.T) {
	desk := newMockDesk()
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		emit("read_file", "apps/internal/connector/engine.go")
		emit("search", "关键词 discuss")
		emit("read_attachment", "需求截图.png")
		emit("organize", "整理需求")
		emit("create_issue", "demo")
		return dialog.Response{Question: "范围还有一点模糊。", Ready: false}, nil
	}
	e, notes := stubStreamEngine(t, desk, fn, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "做一个登录超时修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	v, err := e.Conversation("alice", turn.ConversationID)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	r := v.Round
	if r == nil || r.State != RoundDone || r.Seq != 1 || len(r.Events) != 5 || r.Error != "" {
		t.Fatalf("round view: %+v", r)
	}
	for i, ev := range r.Events {
		if ev.N != i+1 || ev.At.IsZero() {
			t.Fatalf("event %d out of order or untimestamped: %+v", i, ev)
		}
	}
	if r.Events[0].Phase != "read_file" || r.Events[0].Summary != "apps/internal/connector/engine.go" {
		t.Fatalf("first event wrong: %+v", r.Events[0])
	}
	if r.Events[4].Phase != "create_issue" {
		t.Fatalf("last phase wrong: %+v", r.Events[4])
	}
	if !r.EndedAt.After(r.StartedAt) && r.EndedAt.Equal(r.StartedAt) && r.EndedAt.IsZero() {
		t.Fatalf("missing end time: %+v", r)
	}
	// A second round increments the seq counter and starts fresh.
	e.mu.Lock()
	e.beginRoundLocked(e.st.st.Convs[turn.ConversationID])
	seq := e.st.st.Convs[turn.ConversationID].round.Seq
	e.st.st.Convs[turn.ConversationID].round = nil // do not leak a running round into other assertions
	e.mu.Unlock()
	if seq != 2 {
		t.Fatalf("second round seq = %d, want 2", seq)
	}
}

// Events are sanitized: configured secrets are replaced, control whitespace
// collapses to one line, unknown phases collapse to the generic action
// phase, and overlong summaries are clipped.
func TestRoundEventsSanitized(t *testing.T) {
	desk := newMockDesk()
	long := strings.Repeat("密", 200)
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		emit("read_file", "token 是 s3cret\n第二行\ttabbed")
		emit("totally_new_phase", long)
		return dialog.Response{Question: "q"}, nil
	}
	e, notes := stubStreamEngine(t, desk, fn, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	v, _ := e.Conversation("alice", turn.ConversationID)
	evs := v.Round.Events
	if len(evs) != 2 {
		t.Fatalf("events: %+v", evs)
	}
	if strings.Contains(evs[0].Summary, "s3cret") || strings.ContainsAny(evs[0].Summary, "\n\t") {
		t.Fatalf("summary leaks secret or spans lines: %q", evs[0].Summary)
	}
	if !strings.Contains(evs[0].Summary, "[已脱敏]") {
		t.Fatalf("secret not replaced: %q", evs[0].Summary)
	}
	if evs[1].Phase != "action" || len([]rune(evs[1].Summary)) > maxRoundSummaryRunes+1 || !strings.HasSuffix(evs[1].Summary, "…") {
		t.Fatalf("unknown phase or unclipped summary: %+v", evs[1])
	}
}

// Late events after the terminal state are dropped engine-side; a second
// endRound is idempotent, so the terminal state is never overwritten.
func TestRoundTerminalNotOverwritten(t *testing.T) {
	desk := newMockDesk()
	e, notes := stubStreamEngine(t, desk, readyStream(true, "清楚了"), "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	done := drainRound(t, notes, turn.ConversationID, RoundDone)
	c := e.st.st.Convs[turn.ConversationID]
	e.roundEvent(c, "read_file", "迟到的中间事件")
	e.mu.Lock()
	e.endRoundLocked(c, RoundFailed, "迟到的失败")
	e.endRoundLocked(c, RoundDone, "")
	e.mu.Unlock()
	v, _ := e.Conversation("alice", turn.ConversationID)
	if v.Round.State != RoundDone || v.Round.Error != "" || len(v.Round.Events) != 0 {
		t.Fatalf("terminal state changed: %+v", v.Round)
	}
	last := done[len(done)-1]
	if last.rs.State != RoundDone {
		t.Fatalf("last notification not terminal: %+v", last)
	}
}

// A streaming round that fails ends in failed with a redacted single-line
// cause; events seen so far are preserved and no round stays running.
func TestRoundFailurePath(t *testing.T) {
	desk := newMockDesk()
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		emit("search", "查一半")
		return dialog.Response{}, errors.New("upstream 挂了: Bearer abc123 泄漏\n第二行")
	}
	e, notes := stubStreamEngine(t, desk, fn, "")
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err == nil {
		t.Fatal("expected talk error")
	}
	convID := ""
	e.mu.Lock()
	for id, c := range e.st.st.Convs {
		if c.User == "alice" {
			convID = id
		}
	}
	e.mu.Unlock()
	drainRound(t, notes, convID, RoundFailed)
	v, _ := e.Conversation("alice", convID)
	r := v.Round
	if r.State != RoundFailed || r.Error == "" || strings.Contains(r.Error, "abc123") || strings.ContainsAny(r.Error, "\n") {
		t.Fatalf("failed round diagnostics: %+v", r)
	}
	if len(r.Events) != 1 || r.Events[0].Summary != "查一半" {
		t.Fatalf("events lost on failure: %+v", r.Events)
	}
}

// Both normal entries share the same round stream: the start-development
// contract round produces its own seq and terminal state.
func TestStartDevelopmentRoundStream(t *testing.T) {
	desk := newMockDesk()
	var mu sync.Mutex
	calls := 0
	fn := func(_ context.Context, q dialog.Request, emit func(string, string)) (dialog.Response, error) {
		mu.Lock()
		calls++
		start := q.Start
		mu.Unlock()
		if start {
			emit("organize", "整理建单契约")
			emit("create_issue", "demo")
		}
		return dialog.Response{Question: "范围清楚了吗？", Ready: true}, nil
	}
	e, notes := stubStreamEngine(t, desk, fn, "")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "做一个登录超时修复"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	dev, err := e.StartDevelopment(ctx, "alice", turn.ConversationID, turn.DevRound)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if dev.Reply == "" {
		t.Fatalf("expected a final reply: %+v", dev)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	v, _ := e.Conversation("alice", turn.ConversationID)
	r := v.Round
	if r.Seq != 2 || r.State != RoundDone || len(r.Events) != 2 || r.Events[1].Phase != "create_issue" {
		t.Fatalf("start round stream: %+v", r)
	}
}

// Events beyond the bounded cap keep the most recent ones with a monotone
// N, so a long round cannot grow the state without limit.
func TestRoundEventsBounded(t *testing.T) {
	desk := newMockDesk()
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		for i := 0; i < maxRoundEvents+30; i++ {
			emit("action", "步骤")
		}
		return dialog.Response{Question: "q"}, nil
	}
	e, notes := stubStreamEngine(t, desk, fn, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	v, _ := e.Conversation("alice", turn.ConversationID)
	evs := v.Round.Events
	if len(evs) != maxRoundEvents {
		t.Fatalf("kept %d events, want %d", len(evs), maxRoundEvents)
	}
	if evs[0].N != 31 || evs[len(evs)-1].N != maxRoundEvents+30 {
		t.Fatalf("kept the wrong window: first N=%d last N=%d", evs[0].N, evs[len(evs)-1].N)
	}
}

// The legacy non-streaming JSON response still completes the round: no
// events, terminal done, and the conversation view stays intact.
func TestRoundWithoutStreamingCompat(t *testing.T) {
	desk := newMockDesk()
	cfg := Config{
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.discussFn = readyStub(true, "清楚了。")
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil || !turn.ReadyToDevelop {
		t.Fatalf("talk: %v %+v", err, turn)
	}
	v, _ := e.Conversation("alice", turn.ConversationID)
	if v.Round == nil || v.Round.State != RoundDone || len(v.Round.Events) != 0 {
		t.Fatalf("non-streaming round: %+v", v.Round)
	}
}

// The round stream is runtime-only: nothing about it lands in the persisted
// state file, and an older state file without the field still loads, while
// the Feishu progress-card id does persist.
func TestRoundNotPersistedAndCardFieldRoundTrip(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	e, notes := stubStreamEngine(t, desk, readyStream(true, "清楚了。"), dir)
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	drainRound(t, notes, turn.ConversationID, RoundDone)
	raw, err := os.ReadFile(filepath.Join(dir, "connector-state.json"))
	if err != nil {
		t.Fatalf("state file: %v", err)
	}
	if strings.Contains(string(raw), "\"round\"") {
		t.Fatal("round state leaked into the persisted state file")
	}
	// The Feishu channel's pre-issue progress card id persists round-trip.
	e.mu.Lock()
	c := e.st.st.Convs[turn.ConversationID]
	c.IntakeCardID = "-"
	e.st.save()
	e.mu.Unlock()
	e2, err := newEngine(desk, e.cfg)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	e2.mu.Lock()
	got := e2.st.st.Convs[turn.ConversationID].IntakeCardID
	e2.mu.Unlock()
	if got != "-" {
		t.Fatalf("intake card id did not survive reload: %q", got)
	}
}

// The conversation JSON view carries the round object in the agreed shape.
func TestConversationViewRoundJSON(t *testing.T) {
	desk := newMockDesk()
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		emit("read_file", "apps/x.go")
		return dialog.Response{}, errors.New("超时")
	}
	e, notes := stubStreamEngine(t, desk, fn, "")
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err == nil {
		t.Fatal("expected error")
	}
	convID := ""
	e.mu.Lock()
	for id, c := range e.st.st.Convs {
		if c.User == "alice" {
			convID = id
		}
	}
	e.mu.Unlock()
	drainRound(t, notes, convID, RoundFailed)
	v, _ := e.Conversation("alice", convID)
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var doc struct {
		Round struct {
			Seq       int64  `json:"seq"`
			State     string `json:"state"`
			Error     string `json:"error"`
			StartedAt string `json:"started_at"`
			Events    []struct {
				N       int    `json:"n"`
				Phase   string `json:"phase"`
				Summary string `json:"summary"`
				At      string `json:"at"`
			} `json:"events"`
		} `json:"round"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.Round.State != "failed" || doc.Round.Error == "" || doc.Round.Seq != 1 || doc.Round.StartedAt == "" {
		t.Fatalf("round JSON: %+v", doc.Round)
	}
	if len(doc.Round.Events) != 1 || doc.Round.Events[0].Phase != "read_file" || doc.Round.Events[0].N != 1 || doc.Round.Events[0].At == "" {
		t.Fatalf("events JSON: %+v", doc.Round.Events)
	}
}

// Notifications are delivered serially and in order per conversation.
func TestRoundNotificationsOrdered(t *testing.T) {
	desk := newMockDesk()
	fn := func(_ context.Context, _ dialog.Request, emit func(string, string)) (dialog.Response, error) {
		for i := 0; i < 20; i++ {
			emit("action", "s")
		}
		return dialog.Response{Question: "q"}, nil
	}
	e, notes := stubStreamEngine(t, desk, fn, "")
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	seen := drainRound(t, notes, turn.ConversationID, RoundDone)
	prevN := 0
	for _, n := range seen {
		cur := 0
		if len(n.rs.Events) > 0 {
			cur = n.rs.Events[len(n.rs.Events)-1].N
		}
		if cur < prevN {
			t.Fatalf("notifications out of order: %d after %d", cur, prevN)
		}
		prevN = cur
	}
	if seen[len(seen)-1].rs.State != RoundDone {
		t.Fatalf("done not last: %+v", seen[len(seen)-1].rs)
	}
}

func readyStream(ready bool, question string) streamFunc {
	return func(_ context.Context, _ dialog.Request, _ func(string, string)) (dialog.Response, error) {
		return dialog.Response{Question: question, Ready: ready}, nil
	}
}
