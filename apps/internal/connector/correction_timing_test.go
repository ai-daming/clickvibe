package connector

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// correctionScript drafts from any prompt that lacks the correction marker
// and answers in prose once the marker is present. The branch on the marker
// doubles as proof that the correction actually reached the model: a round
// that never saw it would draft again.
func correctionScript() []string {
	return []string{"/bin/sh", "-c", `cat > prompt.txt
case $(cat prompt.txt) in
  *改成手动扩容*) echo "已按更正后的说法继续讨论，暂不建单。";;
  *) curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
     curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_draft","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
     echo 草稿已交给你确认。;;
esac`, "draft", testDraftJSON}
}

// Reproduction: a draft produced before the proposer's correction must never
// be created afterwards. The correction message itself invalidates the
// confirmable version, and the follow-up round sees the corrected wording.
func TestCorrectionAfterDraftInvalidatesStaleConfirm(t *testing.T) {
	desk := newMockDesk()
	e := mustEngine(t, desk, correctionScript(), "")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "我们要自动扩容"})
	if err != nil || turn.Draft == nil || turn.Draft.Version != 1 {
		t.Fatalf("initial draft %+v %v", turn, err)
	}
	turn2, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "更正：不要自动扩容，改成手动扩容，之前说的自动作废"})
	if err != nil || turn2.Draft != nil || !strings.Contains(turn2.Reply, "更正") {
		t.Fatalf("correction round %+v %v", turn2, err)
	}
	if _, err := e.Confirm(ctx, "alice", turn.ConversationID, 1, nil); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("stale confirm must be refused as expired, got %v", err)
	}
	if _, err := e.Confirm(ctx, "alice", turn.ConversationID, 2, nil); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("never-issued version must be refused too, got %v", err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("stale conclusion must never reach the desk: %+v", desk.created)
	}
}

// waitUntil polls cond (which must take its own locks) until it holds or the
// deadline passes.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

// Reproduction: a correction that lands while a round is analysing is still an
// authorized event of the same session. It is persisted (with its own request
// id) before the round closes, so the stale round can neither publish its
// draft nor create; the correction's own round then runs over the latest
// messages. No busy refusal, no re-send, no duplicate parse.
func TestConcurrentCorrectionJoinsSessionAndInvalidatesStaleRound(t *testing.T) {
	desk := newMockDesk()
	var mu sync.Mutex
	var requests []string
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(b))
		first := len(requests) == 1
		mu.Unlock()
		if !first {
			io.WriteString(w, `{"Question":"已按更正后的说法继续讨论，暂不建单。"}`)
			return
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		io.WriteString(w, `{"Draft":{"request_id":"r1","version":1,"title":"draft","body":"goal"}}`)
	}))
	// LIFO defers: the failure path releases the slow server before closing it.
	defer slow.Close()
	defer unblock()
	e := mustEngine(t, desk, nil, "")
	e.cfg.Token = "test-intake"
	e.cfg.Registry = intakeapi.NewRegistry(e.cfg.Token)
	e.cfg.Intake = Endpoint{URL: slow.URL, Timeout: 5}
	ctx := context.Background()
	done := make(chan struct{})
	var first Turn
	var firstErr error
	go func() {
		first, firstErr = e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "第一条：我们要自动扩容"})
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("intake request did not start")
	}
	correction := "更正：不要自动扩容，改成手动扩容"
	vs := e.Conversations("alice")
	if len(vs) != 1 {
		t.Fatal("conversation not visible while model runs")
	}
	id := vs[0].ID
	cdone := make(chan struct{})
	var queued Turn
	go func() {
		queued, _ = e.Talk(ctx, TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: correction})
		close(cdone)
	}()
	// The correction is journaled into the same session while the round runs,
	// without merging into the in-flight request and without a second parse.
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		c := e.st.st.Convs[id]
		return len(c.Messages) == 2 && c.Messages[1].Text == correction && c.Messages[1].RequestID != ""
	})
	mu.Lock()
	if len(requests) != 1 || !strings.Contains(requests[0], "第一条") || strings.Contains(requests[0], "手动扩容") {
		mu.Unlock()
		t.Fatalf("in-flight requests wrong: %q", requests)
	}
	mu.Unlock()
	unblock()
	<-done
	<-cdone
	// The stale round's derived draft is discarded, not published or confirmable.
	if firstErr == nil || !strings.Contains(firstErr.Error(), "已过期") {
		t.Fatalf("stale round must be discarded as expired, got %v", firstErr)
	}
	if first.Draft != nil {
		t.Fatalf("stale draft must not be published: %+v", first.Draft)
	}
	// The queued round ran once over the latest messages, correction included.
	mu.Lock()
	if len(requests) != 2 || !strings.Contains(requests[1], "手动扩容") {
		mu.Unlock()
		t.Fatalf("follow-up requests wrong: %d %q", len(requests), requests)
	}
	mu.Unlock()
	if queued.Question == "" {
		t.Fatalf("correction round must answer, got %+v", queued)
	}
	e.mu.Lock()
	c := e.st.st.Convs[id]
	replies := 0
	for _, m := range c.Messages {
		if m.Role != "user" {
			replies++
		}
	}
	e.mu.Unlock()
	if replies != 1 {
		t.Fatalf("stale round must stay silent, got %d non-user messages", replies)
	}
	if _, err := e.Confirm(ctx, "alice", id, 1, nil); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("stale draft must stay unconfirmable, got %v", err)
	}
	if len(desk.created) != 0 {
		t.Fatalf("stale conclusion must never reach the desk: %+v", desk.created)
	}
}

// Reproduction: a correction queued while a round runs must survive the
// process dying before the waiter returns. The journalled event and the
// invalidated confirmable version persist; after a restart no stale version
// confirms, and the next round sees the correction.
func TestQueuedCorrectionSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	ctx := context.Background()
	e := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "我们要自动扩容"})
	if err != nil || turn.Draft == nil {
		t.Fatalf("initial draft %+v %v", turn, err)
	}
	id := turn.ConversationID
	var mu sync.Mutex
	started, release := make(chan struct{}), make(chan struct{})
	startedOnce := sync.OnceFunc(func() { close(started) }) // a retry must not panic here
	unblock := sync.OnceFunc(func() { close(release) })
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		startedOnce()
		<-release
		io.WriteString(w, `{"Draft":{"request_id":"r2","version":2,"title":"draft","body":"goal"}}`)
	}))
	defer slow.Close()
	defer unblock()
	e.cfg.Token = "test-intake"
	e.cfg.Registry = intakeapi.NewRegistry(e.cfg.Token)
	e.cfg.Intake = Endpoint{URL: slow.URL, Timeout: 30} // only stop() ends the round in time
	gone, stop := context.WithCancel(ctx)
	defer stop()
	rdone := make(chan struct{})
	var staleErr error
	go func() {
		_, staleErr = e.Talk(gone, TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "补充：还有性能要求"})
		close(rdone)
	}()
	<-started
	cdone := make(chan struct{})
	var queuedErr error
	go func() {
		_, queuedErr = e.Talk(gone, TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "更正：改成手动扩容"})
		close(cdone)
	}()
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		c := e.st.st.Convs[id]
		// Four messages: the first user line, its draft reply, the in-flight
		// follow-up (journalled at round start) and the queued correction.
		// Anything lower catches the window before the correction is durable.
		return len(c.Messages) == 4 && c.Confirmable == 0
	})
	// The process dies before the queued waiter returns; the event stays
	// journalled and the running round's result must not survive either.
	stop()
	<-cdone // the cancelled waiter reports the journalled event deterministically
	unblock()
	<-rdone
	if queuedErr == nil || !strings.Contains(queuedErr.Error(), "已记录") {
		t.Fatalf("cancelled waiter must report the journalled event, got %v", queuedErr)
	}
	if staleErr == nil || !strings.Contains(staleErr.Error(), "已过期") {
		t.Fatalf("in-flight round must be discarded after the queued event, got %v", staleErr)
	}
	e2 := mustEngine(t, desk, nil, dir)
	e2.cfg.Token = "test-intake"
	e2.cfg.Registry = intakeapi.NewRegistry(e2.cfg.Token)
	var seen []string
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, string(b))
		mu.Unlock()
		io.WriteString(w, `{"Question":"已按更正后的说法继续讨论，暂不建单。"}`)
	}))
	defer plain.Close()
	e2.cfg.Intake = Endpoint{URL: plain.URL, Timeout: 5}
	if _, err := e2.Confirm(ctx, "alice", id, 1, nil); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("stale version must stay unconfirmable after restart, got %v", err)
	}
	if _, err := e2.Confirm(ctx, "alice", id, 2, nil); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("never-issued version must stay unconfirmable, got %v", err)
	}
	// The next round runs over the journalled correction: the request carries
	// the correction text, and the answer stays a question (no stale draft).
	turn2, err := e2.Talk(ctx, TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "继续"})
	if err != nil || turn2.Question == "" {
		t.Fatalf("restart round: %+v %v", turn2, err)
	}
	mu.Lock()
	ok := len(seen) == 1 && strings.Contains(seen[0], "改成手动扩容") && strings.Contains(seen[0], "补充：还有性能要求")
	mu.Unlock()
	if !ok {
		t.Fatalf("restart round must see the journalled events: %q", seen)
	}
	if len(desk.created) != 0 {
		t.Fatalf("stale conclusions must never reach the desk: %+v", desk.created)
	}
}

// Reproduction: a late transcript (an attachment landing after the correction,
// while the correction round is already analysing) is another queued event of
// the same session. The derived readback of the correction round is discarded,
// and the follow-up round sees the correction before the transcript, once.
func TestLateTranscriptQueuedBehindCorrectionKeepsOrder(t *testing.T) {
	desk := newMockDesk()
	var mu sync.Mutex
	var requests []string
	started, release1 := make(chan struct{}), make(chan struct{})
	started2, release2 := make(chan struct{}), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, string(b))
		n := len(requests)
		mu.Unlock()
		switch n {
		case 1:
			close(started)
			<-release1
			io.WriteString(w, `{"Draft":{"request_id":"r1","version":1,"title":"draft","body":"goal"}}`)
		case 2:
			close(started2)
			<-release2
			io.WriteString(w, `{"Question":"已按更正后的说法继续讨论。"}`)
		default:
			io.WriteString(w, `{"Question":"转写已合并，继续讨论。"}`)
		}
	}))
	defer slow.Close()
	let1 := sync.OnceFunc(func() { close(release1) })
	let2 := sync.OnceFunc(func() { close(release2) })
	defer let1()
	defer let2()
	e := mustEngine(t, desk, nil, "")
	e.cfg.Token = "test-intake"
	e.cfg.Registry = intakeapi.NewRegistry(e.cfg.Token)
	e.cfg.Intake = Endpoint{URL: slow.URL, Timeout: 5}
	ctx := context.Background()
	done := make(chan struct{})
	var firstErr error
	go func() {
		_, firstErr = e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "第一条：我们要自动扩容"})
		close(done)
	}()
	<-started
	vs := e.Conversations("alice")
	id := vs[0].ID
	cdone := make(chan struct{})
	go func() {
		e.Talk(ctx, TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "更正：改成手动扩容"})
		close(cdone)
	}()
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.st.st.Convs[id].Messages) == 2
	})
	let1()
	<-done
	if firstErr == nil || !strings.Contains(firstErr.Error(), "已过期") {
		t.Fatalf("pre-correction round must be discarded, got %v", firstErr)
	}
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) >= 2 && strings.Contains(requests[1], "手动扩容")
	})
	// The transcript lands while the correction round is analysing.
	done2 := make(chan struct{})
	var late Turn
	go func() {
		late, _ = e.Talk(ctx, TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "补充语音转写：说的是手动扩容",
			Attachments: []Attachment{{Name: "transcript.txt", Ref: "t1", ContentType: "text/plain", Size: 12, Data: []byte("手动扩容说")}}})
		close(done2)
	}()
	waitUntil(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		c := e.st.st.Convs[id]
		return len(c.Messages) == 3 && c.Messages[2].RequestID != ""
	})
	let2()
	<-done2
	<-cdone // the correction round ends superseded
	// The correction round's derived readback is discarded; the transcript
	// round sees correction before transcript, each exactly once.
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("expected three rounds, got %d: %q", len(requests), requests)
	}
	ci, ti := strings.Index(requests[2], "更正：改成手动扩容"), strings.Index(requests[2], "补充语音转写")
	if ci < 0 || ti < 0 || ci > ti {
		t.Fatalf("follow-up order wrong: %s", requests[2])
	}
	if late.Question == "" {
		t.Fatalf("transcript round must answer: %+v", late)
	}
	if len(desk.created) != 0 {
		t.Fatalf("nothing stale may reach the desk: %+v", desk.created)
	}
}

// Reproduction: a create result that arrives after its round has closed (a
// late callback from an analysis that already answered) must not commit. The
// one-turn callback gate and the released scope both refuse it.
func TestLateCreateCallbackAfterRoundCannotCommit(t *testing.T) {
	desk := newMockDesk()
	script := []string{"/bin/sh", "-c", `( sleep 1; curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_create_issue","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null 2>&1 ) &
cat >/dev/null
echo 讨论继续，结论稍后给你。`, "late", testDraftJSON}
	e := mustEngine(t, desk, script, "")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "先聊聊方案"})
	if err != nil || turn.Draft != nil {
		t.Fatalf("discussion round %+v %v", turn, err)
	}
	time.Sleep(1500 * time.Millisecond)
	if len(desk.created) != 0 {
		t.Fatalf("late callback must not create: %+v", desk.created)
	}
	// The conversation must not stay busy behind the late attempt.
	if _, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "继续"}); err != nil {
		t.Fatalf("next round blocked by late callback: %v", err)
	}
}

// Reproduction: after a restart the persisted draft, its confirmable version
// and the confirm receipts must survive; a retransmitted confirm is
// idempotent, a stale version is refused, and a fresh round issues the next
// version.
func TestConfirmRetransmissionAndStaleVersionAfterRestart(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	ctx := context.Background()
	e := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil || turn.Draft == nil {
		t.Fatalf("talk: %+v %v", turn, err)
	}
	id := turn.ConversationID
	issue, err := e.Confirm(ctx, "alice", id, 1, nil)
	if err != nil || issue.ID == "" {
		t.Fatalf("confirm: %v", err)
	}
	e2 := mustEngine(t, desk, draftScript(testDraftJSON), dir)
	if again, err := e2.Confirm(ctx, "alice", id, 1, nil); err != nil || again.ID != issue.ID {
		t.Fatalf("retransmitted confirm after restart must return the same issue: %+v %v", again, err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("retransmitted confirm must not create again: %+v", desk.created)
	}
	if _, err := e2.Confirm(ctx, "alice", id, 2, nil); err == nil || !strings.Contains(err.Error(), "已过期") {
		t.Fatalf("stale version after restart must be refused, got %v", err)
	}
	if len(desk.created) != 1 {
		t.Fatalf("expected exactly one create: %+v", desk.created)
	}
}
