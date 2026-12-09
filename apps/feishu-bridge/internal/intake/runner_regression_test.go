package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

type progressTestAgent struct {
	fakeAgent
	stages <-chan agentProgress
}

func (a *progressTestAgent) Intake(_ context.Context, req Request) (Result, error) {
	for stage := range a.stages {
		req.reportProgress(stage)
	}
	return Result{Intent: IntentSupplement, Reply: "最终回复"}, nil
}

// TestIntakeProgressCarriesPhaseUntilCompletion: every publish snapshot —
// the final fold included — renders an unfinished card carrying the "intake"
// phase; only the separate Finished completion card stays phase-free.
func TestIntakeProgressCarriesPhaseUntilCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stages := make(chan agentProgress)
		defer func() {
			if stages != nil {
				close(stages)
			}
		}()
		fs := newFakeStore()
		s := New(Options{backend: fs, Agent: &progressTestAgent{stages: stages}})
		in := &store.Intake{ID: "phase", Bot: "bot", ChatID: "oc_chat", ThreadID: "thread", RootMessageID: "om_root"}
		done := make(chan Result, 1)
		go func() {
			result, _, _ := s.intakeWithProgress(t.Context(), in, "om_latest", Request{}, 1)
			done <- result
		}()
		stages <- progressAnalyzing
		time.Sleep(19 * time.Second)
		synctest.Wait()
		if notices := fs.notices(); len(notices) != 0 {
			t.Fatalf("progress sent before the delay: %v", notices)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		notices := fs.notices()
		var first store.OutboundPayload
		if len(notices) != 1 || unmarshalPayload(notices[0].Payload, &first) != nil || first.IntakeCard == nil ||
			first.IntakeCard.Phase != "intake" {
			t.Fatalf("first progress card = %+v", first)
		}
		stages <- toolProgress("read", "web/src/App.tsx", false, false)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		notices = fs.notices()
		var second store.OutboundPayload
		if len(notices) != 2 || unmarshalPayload(notices[1].Payload, &second) != nil || second.IntakeCard == nil ||
			second.IntakeCard.Phase != "intake" || second.IntakeCard.Finished {
			t.Fatalf("second progress card = %+v", second)
		}
		// The last progress snapshot retains the analysis header until completion.
		stages <- toolProgress("write", "web/src/App.tsx", false, false)
		close(stages)
		stages = nil
		if got := <-done; got.Reply != "最终回复" {
			t.Fatalf("final reply = %+v", got)
		}
		notices = fs.notices()
		if len(notices) != 3 {
			t.Fatalf("final snapshot must fold pending progress: %v", notices)
		}
		var final store.OutboundPayload
		if unmarshalPayload(notices[2].Payload, &final) != nil || final.IntakeCard == nil ||
			final.IntakeCard.Phase != "intake" || final.IntakeCard.Finished {
			t.Fatalf("final snapshot = %+v", final)
		}
		s.finishIntakeCard(context.Background(), in, "om_latest", "hold", "已暂停这轮讨论。")
		completed, err := fs.OutboxItem(context.Background(), "notice:intake:phase:card:om_latest/hold")
		if err != nil {
			t.Fatal(err)
		}
		var finished store.OutboundPayload
		if unmarshalPayload(completed.Payload, &finished) != nil || finished.IntakeCard == nil ||
			!finished.IntakeCard.Finished || finished.IntakeCard.Phase != "" {
			t.Fatalf("completion card = %+v", finished)
		}
	})
}

func TestIntakeReportsSlowProgressInOriginalTopic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stages := make(chan agentProgress)
		defer func() {
			if stages != nil {
				close(stages)
			}
		}()
		fs := newFakeStore()
		s := New(Options{backend: fs, Agent: &progressTestAgent{stages: stages}})
		in := &store.Intake{ID: "slow", Bot: "bot", ChatID: "oc_chat", ThreadID: "thread", RootMessageID: "om_root"}
		done := make(chan Result, 1)
		go func() {
			result, _, _ := s.intakeWithProgress(t.Context(), in, "om_latest", Request{}, 1)
			done <- result
		}()
		stages <- progressAnalyzing
		time.Sleep(19 * time.Second)
		synctest.Wait()
		if notices := fs.notices(); len(notices) != 0 {
			t.Fatalf("progress sent before the delay: %v", notices)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		notices := fs.notices()
		var first store.OutboundPayload
		if len(notices) != 1 || unmarshalPayload(notices[0].Payload, &first) != nil || first.IntakeCard == nil ||
			first.IntakeCard.Anchor != notices[0].Key || !strings.Contains(strings.Join(first.IntakeCard.Timeline, "\n"), "正在分析这条需求") {
			t.Fatalf("first card = %+v", first)
		}
		stages <- toolProgress("read", "web/src/App.tsx", false, false)
		stages <- toolProgress("read", "", true, false)
		stages <- progressAnalyzing
		time.Sleep(2 * time.Second)
		synctest.Wait()
		notices = fs.notices()
		if len(notices) != 2 || notices[1].Key != "notice:intake:slow:card:om_latest/update/1" || notices[1].ChatID != in.ChatID || notices[1].ThreadID != in.ThreadID {
			t.Fatalf("second progress has wrong destination or key: %v", notices)
		}
		var payload store.OutboundPayload
		if err := unmarshalPayload(notices[1].Payload, &payload); err != nil || payload.ReplyTo != in.RootMessageID || payload.IntakeCard == nil || payload.IntakeCard.Anchor != first.IntakeCard.Anchor || !strings.Contains(strings.Join(payload.IntakeCard.Timeline, "\n"), "正在读取文件 web/src/App.tsx\n读取文件完成") {
			t.Fatalf("second progress payload = %+v, %v", payload, err)
		}
		close(stages)
		stages = nil
		if got := <-done; got.Reply != "最终回复" {
			t.Fatalf("final reply = %+v", got)
		}
	})
}

// Regression: Store.Messages already returns rows in admission (ORDER BY id)
// sequence. Runner must not re-sort by (CreatedAt, MessageID): two messages
// with the same millisecond timestamp and reverse-lexical MessageIDs must
// keep their append/arrival order in history turns and the unhandled batch.
func TestRegressionSameMsReverseLexicalMessageIDsPreserveArrivalOrder(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{}
	gh := &fakeGH{}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := store.Intake{
		ID: "intake-ord", Bot: "main-bot", ChatID: "oc_chat",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-time.Second) // older than the debounce window
	msgs := []store.Message{
		{IntakeID: in.ID, MessageID: "om_99", SenderOpenID: "ou_req", Role: RoleUser, Text: "first arrived, lexically larger", CreatedAt: ts},
		{IntakeID: in.ID, MessageID: "om_11", SenderOpenID: "ou_req", Role: RoleUser, Text: "second arrived, lexically smaller", CreatedAt: ts},
	}
	for _, m := range msgs {
		if _, err := fs.AddMessage(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}

	svc.processIntake(context.Background(), in)

	if ag.callCount() != 1 {
		t.Fatalf("intake calls = %d, want 1", ag.callCount())
	}
	req := ag.calls[0]
	if len(req.Turns) != 2 {
		t.Fatalf("turns = %d, want 2", len(req.Turns))
	}
	// Arrival order must be preserved, not re-sorted by MessageID.
	if req.Turns[0].MessageID != "om_99" || req.Turns[1].MessageID != "om_11" {
		t.Fatalf("turn order = [%s, %s], want [om_99, om_11]",
			req.Turns[0].MessageID, req.Turns[1].MessageID)
	}
	// The unhandled batch's last row (the debounce watermark) must be the
	// later-arrived message with the lexically smaller ID.
	handled := 0
	fs.mu.Lock()
	for _, m := range fs.msgs {
		if m.IntakeID == in.ID && m.Role == RoleUser && m.Handled {
			handled++
		}
	}
	fs.mu.Unlock()
	if handled != 2 {
		t.Fatalf("handled user rows = %d, want 2", handled)
	}
}

// Regression: processIntake must not unconditionally clear the failure
// backoff at the end of the switch; a Dedupe failure inside handleComplete
// must leave the backoff active with no CreateIssue attempt.
func TestRegressionDedupeFailureKeepsBackoffAndSkipsCreateIssue(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent:            IntentComplete,
		Draft:             &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "a"},
		DecisionMessageID: "om_done", DecisionSenderOpenID: "ou_req",
	}}}
	ag.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
		return DedupeResult{}, errors.New("dedupe down\nAuthorization: Bearer secret-fixture")
	}
	gh := &fakeGH{issues: []IssueRef{{Number: 7, Title: "similar", URL: "https://github.com/1b-coach/mr-1b/issues/7"}}}
	svc, _, _ := newTestService(t, fs, ag, gh)

	in := store.Intake{
		ID: "intake-dup", Bot: "main-bot", ChatID: "oc_chat",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root2",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	const direct = "请新建 Issue：修复登录按钮无效"
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: in.ID, MessageID: "om_done", SenderOpenID: "ou_req",
		Role: RoleUser, Text: direct, CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	anchor := intakeCardKey(in.ID, "om_done")
	if err := svc.enqueueIntakeCard(t.Context(), &in, anchor, "", store.IntakeCard{Anchor: anchor}); err != nil {
		t.Fatal(err)
	}

	svc.processIntake(context.Background(), in)

	svc.mu.Lock()
	until, active := svc.failureBackoff[in.ID]
	svc.mu.Unlock()
	if !active || time.Now().After(until) {
		t.Fatalf("failureBackoff not active: now=%v until=%v active=%v", time.Now(), until, active)
	}
	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0", n)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
	item, err := fs.OutboxItem(t.Context(), anchor+"/dedupe-retry")
	var payload store.OutboundPayload
	if err != nil || json.Unmarshal(item.Payload, &payload) != nil ||
		!strings.Contains(payload.Text, "相似 Issue 核对未完成（dedupe down") ||
		strings.ContainsAny(payload.Text, "\r\n") || strings.Contains(payload.Text, "secret-fixture") {
		t.Fatalf("unsafe or missing dedupe cause: %q err=%v", payload.Text, err)
	}
	pfAddUser(t, fs, in.ID, "repeat", in.RequesterOpenID, direct, false)
	svc.processIntake(t.Context(), in)
	if ag.callCount() != 2 || ag.calls[1].phase != phaseDiscussion || gh.attempts != 0 {
		t.Fatalf("dedupe failure authorized a summary retry: calls=%+v attempts=%d", ag.calls, gh.attempts)
	}
}

// failingDupStore embeds fakeStore but always fails SetDuplicate, simulating
// a persistence failure after a validated duplicate was found.
type failingDupStore struct {
	*fakeStore
}

func (f *failingDupStore) SetDuplicate(ctx context.Context, id, key string) error {
	return errors.New("store down")
}

// Regression: when handleComplete finds a validated existing issue but
// SetDuplicate fails, it must NOT fall through to createIssue — the
// proposer's reuse/new choice is mandatory. The failure must leave the
// backoff active with the batch unhandled and state collecting.
func TestRegressionSetDuplicateFailureKeepsBackoffAndSkipsCreateIssue(t *testing.T) {
	fs := newFakeStore()
	ag := &fakeAgent{results: []Result{{
		Intent:            IntentComplete,
		Draft:             &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "a"},
		DecisionMessageID: "om_done", DecisionSenderOpenID: "ou_req",
	}}}
	ag.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
		return DedupeResult{DuplicateIssue: 7}, nil
	}
	gh := &fakeGH{issues: []IssueRef{{Number: 7, Title: "similar", URL: "https://github.com/1b-coach/mr-1b/issues/7"}}}
	be := &failingDupStore{fakeStore: fs}
	svc, _, _ := newTestService(t, be, ag, gh)

	in := store.Intake{
		ID: "intake-dupfail", Bot: "main-bot", ChatID: "oc_chat",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root3",
		RequesterOpenID: "ou_req", State: StateCollecting,
	}
	if _, err := fs.CreateIntake(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.AddMessage(context.Background(), store.Message{
		IntakeID: in.ID, MessageID: "om_done", SenderOpenID: "ou_req",
		Role: RoleUser, Text: "请新建 Issue：修复登录按钮无效", CreatedAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	svc.processIntake(context.Background(), in)

	if n := gh.createCount(); n != 0 {
		t.Fatalf("CreateIssue calls = %d, want 0", n)
	}
	svc.mu.Lock()
	until, active := svc.failureBackoff[in.ID]
	svc.mu.Unlock()
	if !active || time.Now().After(until) {
		t.Fatalf("failureBackoff not active: now=%v until=%v active=%v", time.Now(), until, active)
	}
	got, err := fs.IntakeByID(context.Background(), in.ID)
	if err != nil || got.State != StateCollecting {
		t.Fatalf("intake state = %v (err=%v), want collecting", got, err)
	}
}

func TestScopeRestatementReplyAndRequesterPromotion(t *testing.T) {
	const restatement = "本次给看板加图片导出，不包含 PDF 和定时报表。"
	const reply = "可以按这个范围建单吗？"
	for _, tc := range []struct {
		name, field, want string
	}{
		{"present", `,"scope_restatement":"  ` + restatement + `  "`, restatement + "\n\n" + reply},
		{"omitted", "", reply},
		{"null", `,"scope_restatement":null`, reply},
		{"blank", `,"scope_restatement":" \t "`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"intent":"supplement","reply":"` + reply + `","issue_draft":null` + tc.field + "}"
			var first Result
			if err := parseBoundedJSON([]byte(input), &first); err != nil {
				t.Fatal(err)
			}

			fs, gh := newFakeStore(), &fakeGH{}
			ag := &fakeAgent{results: []Result{first, {
				Intent: IntentComplete, DecisionMessageID: "om_confirm", DecisionSenderOpenID: "ou_req",
				Draft: &Draft{
					Title: "看板导出图片", Goal: "支持下载看板的 PNG 图片",
					NonGoals: "PDF 和定时报表", ProblemEvidence: "Requester reported the current behavior", AcceptanceCriteria: "导出按钮可下载 PNG",
				},
			}}}
			svc, _, _ := newTestService(t, fs, ag, gh)
			ctx := t.Context()
			in := store.Intake{
				ID: "scope", Bot: testRoute.Bot, ChatID: testRoute.ChatID, Repo: testRoute.Repo,
				RootMessageID: "om_scope", RequesterOpenID: "ou_req", State: StateCollecting,
			}
			if _, err := fs.CreateIntake(ctx, in); err != nil {
				t.Fatal(err)
			}
			addTurn := func(id, text string) {
				t.Helper()
				if _, err := fs.AddMessage(ctx, store.Message{
					IntakeID: in.ID, MessageID: id, SenderOpenID: in.RequesterOpenID,
					Role: RoleUser, Text: text, CreatedAt: time.Now().Add(-time.Second), SentAt: time.Now().Add(-2 * time.Second),
				}); err != nil {
					t.Fatal(err)
				}
			}
			addTurn(in.RootMessageID, "请加一个看板图片导出功能")
			svc.processIntake(ctx, in)

			notices := fs.notices()
			keySuffix := "reply:om_scope"
			if tc.name == "blank" {
				keySuffix = "analysis-retry:om_scope"
			}
			if tc.name == "present" {
				keySuffix = "scope:om_scope"
				tc.want = scopeReplyText(first)
			}
			if len(notices) != 1 || notices[0].Key != "notice:intake:scope:"+keySuffix {
				t.Fatalf("expected one confirmation notice, got %+v", notices)
			}
			var card store.OutboundPayload
			if err := unmarshalPayload(notices[0].Payload, &card); err != nil {
				t.Fatal(err)
			}
			if tc.name == "blank" {
				if !strings.Contains(card.Text, "invalid scope restatement") {
					t.Fatalf("missing validation notice: %+v", card)
				}
				return
			}
			if card.Text != tc.want || card.ReplyTo != in.RootMessageID || (card.IntakeCard == nil) != (tc.name == "present") {
				t.Fatalf("confirmation card = %+v, want %q in the original topic", card, tc.want)
			}
			rows, err := fs.Messages(ctx, in.ID)
			if err != nil || len(rows) != 2 || !rows[0].Handled || rows[1].Role != RoleAssistant || rows[1].Text != card.Text {
				t.Fatalf("history = %+v, err=%v, want handled turn and assistant text %q", rows, err, card.Text)
			}
			current, err := fs.IntakeByID(ctx, in.ID)
			if err != nil || current.State != StateCollecting || gh.attempts != 0 {
				t.Fatalf("expected collecting before confirmation, got %+v, err=%v, attempts=%d", current, err, gh.attempts)
			}

			if tc.name == "present" {
				deliverFakeScopeByRoot(t, fs, in.RootMessageID, "om_scope")
			}
			addTurn("om_confirm", confirmIssueText)
			svc.processIntake(ctx, in)
			if tc.name != "present" {
				if gh.createCount() != 0 || ag.calls[1].phase != phaseDiscussion {
					t.Fatal("an unstructured acknowledgment authorized summary")
				}
				return
			}
			current, err = fs.IntakeByID(ctx, in.ID)
			if err != nil || current.State != StatePromoted || gh.createCount() != 1 {
				t.Fatalf("expected one promotion, got %+v, err=%v, creates=%d", current, err, gh.createCount())
			}
			if body := gh.created[0].Body; !strings.Contains(body, "支持下载看板的 PNG 图片") ||
				!strings.Contains(body, "## Non-goals\n\nPDF 和定时报表") || strings.Contains(body, restatement) {
				t.Fatalf("unexpected issue body: %q", body)
			}
		})
	}
}

func TestHistoricalIntakeCardSupersession(t *testing.T) {
	e := newPromotionEnv(t)
	e.svc.opts.Debounce = 0
	ctx := t.Context()
	e.addUserMessage("msg_1", "第一条需求")
	anchor := intakeCardKey(e.intake.ID, "msg_1")
	if err := e.svc.enqueueIntakeCard(ctx, &e.intake, anchor, "", store.IntakeCard{Anchor: anchor, Phase: "intake"}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.CompleteOutbox(ctx, anchor, "om_old"); err != nil {
		t.Fatal(err)
	}
	e.addUserMessage("msg_2", "补充需求")
	e.ag.results = []Result{{Intent: IntentHold}}
	e.svc.processIntake(ctx, e.intake)
	rows, err := e.db.Messages(ctx, e.intake.ID)
	if err != nil || len(unhandledUserRows(rows)) != 0 {
		t.Fatalf("batch B left unhandled: %v, %v", rows, err)
	}
	final, err := e.db.OutboxItem(ctx, anchor+"/recovery-close")
	if err != nil {
		t.Fatalf("batch A has no durable closure: %v", err)
	}
	var payload store.OutboundPayload
	if err := json.Unmarshal(final.Payload, &payload); err != nil || payload.IntakeCard == nil ||
		payload.IntakeCard.Anchor != anchor || !payload.IntakeCard.Finished || !payload.IntakeCard.CardOnly {
		t.Fatalf("batch A closure = %s, %v", final.Payload, err)
	}
}

type stoppedCardAgent struct {
	fakeAgent
	started chan struct{}
	release chan struct{}
	err     error
}

func (a *stoppedCardAgent) Intake(ctx context.Context, _ Request) (Result, error) {
	if a.started == nil {
		return Result{}, a.err
	}
	close(a.started)
	select {
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-a.release:
		return Result{Intent: IntentHold}, nil
	}
}

func TestIntakeTerminalPathsRetireCurrentAndHistoricalCards(t *testing.T) {
	for _, mode := range []string{"hold", "cancel", "failure", "graceful drain", "operation canceled"} {
		t.Run(mode, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			ctx := t.Context()
			current := "补充导出需求"
			wantFinal := intakeCardKey(e.intake.ID, "msg_2") + "/hold"
			switch mode {
			case "cancel":
				current = "取消"
				e.ag.results = []Result{{Intent: IntentCancel, DecisionMessageID: "msg_2", DecisionSenderOpenID: attRequester}}
				wantFinal = "notice:intake:" + e.intake.ID + ":reply:msg_2"
			case "failure":
				e.svc.opts.Agent = &stoppedCardAgent{err: errors.New("analysis unavailable")}
				wantFinal = intakeAnalysisFailureKey(e.intake.ID, "msg_2")
			default:
				e.ag.results = []Result{{Intent: IntentHold}}
			}
			e.addUserMessage("msg_1", "导出需求")
			e.addUserMessage("msg_2", current)
			for _, through := range []string{"msg_1", "msg_2"} {
				anchor := intakeCardKey(e.intake.ID, through)
				if err := e.svc.enqueueIntakeCard(ctx, &e.intake, anchor, "",
					store.IntakeCard{Anchor: anchor, Phase: "intake"}); err != nil {
					t.Fatal(err)
				}
				if err := e.db.CompleteOutbox(ctx, anchor, "om_"+through); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "graceful drain" || mode == "operation canceled" {
				agent := &stoppedCardAgent{started: make(chan struct{}), release: make(chan struct{})}
				e.svc.opts.Agent = agent
				drain, stopDrain := context.WithCancel(ctx)
				defer stopDrain()
				op, stopOp := context.WithCancel(ctx)
				defer stopOp()
				done := make(chan error, 1)
				go func() { done <- e.svc.RunDrain(drain, op) }()
				select {
				case <-agent.started:
				case <-time.After(5 * time.Second):
					t.Fatal("agent was never admitted")
				}
				stopDrain()
				if mode == "operation canceled" {
					stopOp()
					wantFinal = intakeCardKey(e.intake.ID, "msg_2") + "/recovery-close"
				} else {
					close(agent.release)
				}
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("runner did not settle after drain")
				}
			} else {
				e.svc.processIntake(ctx, e.intake)
			}
			for _, key := range []string{intakeCardKey(e.intake.ID, "msg_1") + "/recovery-close", wantFinal} {
				row, err := e.db.OutboxItem(ctx, key)
				var p store.OutboundPayload
				if err != nil || json.Unmarshal(row.Payload, &p) != nil || p.IntakeCard == nil || !p.IntakeCard.Finished {
					t.Fatalf("final %s = %s, %v", key, row.Payload, err)
				}
			}
			if mode == "failure" {
				e.svc.processIntake(ctx, e.intake)
				if _, err := e.db.OutboxItem(ctx, intakeCardKey(e.intake.ID, "msg_2")+"/recovery-close"); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("same-through retry added a redundant final: %v", err)
				}
			}
		})
	}
}

func TestRetryBackoffExpiredDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := newFakeStore()
		svc := New(Options{backend: fs})
		ctx := t.Context()
		in := store.Intake{ID: "intake-backoff", State: StateCollecting}
		if _, err := fs.CreateIntake(ctx, in); err != nil {
			t.Fatal(err)
		}
		const through = "om_latest"
		if _, err := fs.AddMessage(ctx, store.Message{
			IntakeID: in.ID, MessageID: through, Role: RoleUser,
		}); err != nil {
			t.Fatal(err)
		}
		wantSeconds := []int{5, 10, 20, 40, 60, 60}
		for i, seconds := range wantSeconds {
			svc.deferFailure(in.ID)
			if got, want := time.Until(svc.failureBackoff[in.ID]), time.Duration(seconds)*time.Second; got != want {
				t.Errorf("failure %d: backoff = %v, want %v", i+1, got, want)
			}
			svc.failureBackoff[in.ID] = time.Now().Add(-time.Second)
		}
		svc.deferFailure("different-intake")
		if got := time.Until(svc.failureBackoff["different-intake"]); got != 5*time.Second {
			t.Errorf("unrelated intake's first backoff = %v, want 5s", got)
		}
		if !svc.recordAssistantAndAdvance(ctx, &in, "", through) {
			t.Fatal("watermark did not advance")
		}
		if _, ok := svc.failureBackoff[in.ID]; ok {
			t.Fatal("watermark advancement left a retry deadline")
		}
		svc.deferFailure(in.ID)
		if got := time.Until(svc.failureBackoff[in.ID]); got != 5*time.Second {
			t.Errorf("first backoff after watermark advancement = %v, want 5s", got)
		}
	})
}

type failingRetryFinalStore struct {
	*fakeStore
	failKey  string
	failures int
}

func (f *failingRetryFinalStore) EnqueueOutbox(ctx context.Context, item store.Outbox) (bool, error) {
	if item.Key == f.failKey {
		f.failures++
		return false, errors.New("insert failed\nAuthorization: Bearer final-secret-fixture\r\n" + strings.Repeat("driver detail ", 100))
	}
	return f.fakeStore.EnqueueOutbox(ctx, item)
}

func TestRetryFinalEnqueueDiagnostic(t *testing.T) {
	const through = "om_done"
	in := store.Intake{
		ID: "final-enqueue", Bot: "main-bot", ChatID: "oc_chat", RootMessageID: "om_root",
		Repo: "1b-coach/mr-1b", RequesterOpenID: "ou_req", State: StateCollecting,
	}
	anchor := intakeCardKey(in.ID, through)
	fs := &failingRetryFinalStore{fakeStore: newFakeStore(), failKey: anchor + "/dedupe-retry"}
	ag := &fakeAgent{results: []Result{{
		Intent:            IntentComplete,
		Draft:             &Draft{Title: "t", Goal: "g", ProblemEvidence: "Requester reported the current behavior", NonGoals: "No changes outside the requested behavior", AcceptanceCriteria: "a"},
		DecisionMessageID: through, DecisionSenderOpenID: in.RequesterOpenID,
	}}, dedupeFn: func(DedupeRequest) (DedupeResult, error) {
		return DedupeResult{}, errors.New("dedupe unavailable")
	}}
	gh := &fakeGH{issues: []IssueRef{{Number: 7, Title: "similar"}}}
	svc, _, _ := newTestService(t, fs, ag, gh)
	ctx := t.Context()
	if _, err := fs.CreateIntake(ctx, in); err != nil {
		t.Fatal(err)
	}
	pfAddUser(t, fs.fakeStore, in.ID, through, in.RequesterOpenID, "请新建 Issue：修复登录按钮无效", false)
	if err := svc.enqueueIntakeCard(ctx, &in, anchor, "", store.IntakeCard{Anchor: anchor, Phase: "intake"}); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	svc.processIntake(ctx, in)

	current, err := fs.IntakeByID(ctx, in.ID)
	if err != nil || current == nil || current.State != StateCollecting {
		t.Fatalf("intake = %+v, err=%v, want collecting", current, err)
	}
	rows, err := fs.Messages(ctx, in.ID)
	batch := unhandledUserRows(rows)
	if err != nil || len(batch) != 1 || batch[0].MessageID != through || gh.createCount() != 0 || fs.failures != 1 {
		t.Fatalf("batch=%+v err=%v creates=%d failed enqueues=%d", batch, err, gh.createCount(), fs.failures)
	}
	svc.mu.Lock()
	deadline := svc.failureBackoff[in.ID]
	svc.mu.Unlock()
	if !deadline.After(time.Now()) {
		t.Fatal("retry deadline is inactive")
	}
	if _, err := fs.OutboxItem(ctx, fs.failKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("failed final exists: %v", err)
	}
	var entry struct {
		Phase string
		Cause string
	}
	if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
		t.Fatalf("expected one structured log entry: %v", err)
	}
	if entry.Phase != "intake:finalize" || entry.Cause != "unknown persistence failure" ||
		bytes.Count(logs.Bytes(), []byte("\n")) != 1 ||
		strings.Contains(logs.String(), "final-secret-fixture") || strings.Contains(logs.String(), "driver detail") {
		t.Fatalf("unsafe final enqueue diagnostic: phase=%q cause=%q log bytes=%d",
			entry.Phase, entry.Cause, logs.Len())
	}
}

type sameCardRetryAgent struct {
	fakeAgent
	runs        int
	completeNow bool
}

func (a *sameCardRetryAgent) Intake(_ context.Context, req Request) (Result, error) {
	a.runs++
	req.reportProgress(progressAnalyzing)
	if a.runs == 2 && a.completeNow {
		return Result{Intent: IntentHold}, nil
	}
	time.Sleep(21 * time.Second)
	return Result{}, errors.New("analysis unavailable")
}

func TestIntakeRetryFinalEnqueueSQLiteRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		in := store.Intake{
			ID: "in_244", Bot: "main-bot", ChatID: "oc_chat", RootMessageID: "om_root",
			Repo: "1b-coach/mr-1b", RequesterOpenID: "ou_req", State: StateCollecting,
		}
		// These keys also exercise real PATCH targets and receipts in app's
		// TestIntakeSameCardRetryDelivery.
		const through = "om_user"
		const anchor = "notice:intake:in_244:card:om_user"
		const first = "notice:intake:in_244:analysis-retry:om_user"
		const heartbeat = anchor + "/update/attempt/2/0"
		const final = first + "/attempt/2"
		const target = "om_intake_card"
		if _, err := db.CreateIntake(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := db.AddMessage(ctx, store.Message{
			IntakeID: in.ID, MessageID: through, Role: RoleUser, SenderOpenID: in.RequesterOpenID,
			Text: "调整登录按钮", CreatedAt: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		agent := &sameCardRetryAgent{}
		svc := New(Options{backend: storeAdapter{db}, Agent: agent, GitHub: &fakeGH{}, DefaultBranch: fixtureDefaultBranch})
		svc.opts.Debounce = 0
		if err := svc.enqueueIntakeCard(ctx, &in, anchor, "", store.IntakeCard{Anchor: anchor, Phase: "intake"}); err != nil {
			t.Fatal(err)
		}
		if err := svc.enqueueIntakeCard(ctx, &in, first, "第一轮分析未完成。", store.IntakeCard{Anchor: anchor, Finished: true}); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{anchor, first} {
			if err := db.CompleteOutbox(ctx, key, target); err != nil {
				t.Fatal(err)
			}
		}
		execSQL := func(sql string) {
			t.Helper()
			if err := db.Change(ctx, func(tx *store.Tx) error {
				_, err := tx.Exec(sql)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		const triggerSecret = "sqlite-fake-credential"
		execSQL("CREATE TRIGGER reject_round_two_final BEFORE INSERT ON outbox WHEN NEW.key='" +
			final + "' BEGIN SELECT RAISE(ABORT, 'round two final insert failed\r\nAuthorization: Bearer " +
			triggerSecret + "\n" + strings.Repeat("driver detail ", 100) + "'); END")

		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(previous)
		svc.processIntake(ctx, in)
		if agent.runs != 1 {
			t.Fatalf("model calls after injected failure = %d, want 1", agent.runs)
		}
		checkCard := func(key string, finished bool, timing string) {
			t.Helper()
			row, err := db.OutboxItem(ctx, key)
			var p store.OutboundPayload
			if err != nil || row.Status != store.OutboxPending || row.RootMessageID != in.RootMessageID ||
				json.Unmarshal(row.Payload, &p) != nil || p.ReplyTo != in.RootMessageID ||
				p.IntakeCard == nil || p.IntakeCard.Anchor != anchor || p.IntakeCard.Finished != finished ||
				!slices.Contains(p.IntakeCard.Timeline, "第 2 轮分析") || !slices.Contains(p.IntakeCard.Timeline, timing) {
				t.Fatalf("stored card %s = %s %s, err=%v", key, row.Status, row.Payload, err)
			}
		}
		checkCard(heartbeat, false, "已用时 20 秒")
		if _, err := db.OutboxItem(ctx, final); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("terminal row after rejected INSERT: %v", err)
		}
		checkUnhandled := func() {
			t.Helper()
			current, err := db.IntakeByID(ctx, in.ID)
			if err != nil || current == nil || current.State != StateCollecting {
				t.Fatalf("intake = %+v, err=%v, want collecting", current, err)
			}
			rows, err := db.Messages(ctx, in.ID)
			batch := unhandledUserRows(rows)
			if err != nil || len(batch) != 1 || batch[0].MessageID != through {
				t.Fatalf("unhandled batch = %+v, err=%v", batch, err)
			}
		}
		checkUnhandled()
		remaining := time.Until(svc.failureBackoff[in.ID])
		if remaining != backoffStep {
			t.Fatalf("backoff remaining = %v, want %v", remaining, backoffStep)
		}
		var enqueueLogs int
		for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
			var entry struct{ Msg, Phase, Error string }
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatal(err)
			}
			if entry.Msg != "could not enqueue intake analysis feedback" {
				continue
			}
			enqueueLogs++
			if entry.Phase != "intake:analysis" || !strings.Contains(entry.Error, "round two final insert failed") ||
				!strings.Contains(entry.Error, "[REDACTED]") || strings.Contains(entry.Error, triggerSecret) ||
				strings.ContainsAny(entry.Error, "\r\n") || utf8.RuneCountInString(entry.Error) > 241 {
				t.Fatal("unsafe or missing terminal INSERT diagnostic")
			}
		}
		if enqueueLogs != 1 {
			t.Fatalf("terminal enqueue diagnostic count = %d, want 1", enqueueLogs)
		}

		execSQL("DROP TRIGGER reject_round_two_final")
		time.Sleep(remaining)
		svc.processIntake(ctx, in)
		if agent.runs != 2 {
			t.Fatalf("model calls after storage recovery and backoff expiry = %d, want 2", agent.runs)
		}
		checkUnhandled()
		checkCard(final, true, "已用时 21 秒")
		if _, err := db.OutboxItem(ctx, anchor+"/recovery-close"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("retry staged a recovery closure: %v", err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			var count int
			if err := tx.QueryRow(`SELECT count(*) FROM outbox WHERE key != ?
				AND json_extract(payload, '$.intake_card.anchor') = ?
				AND json_extract(payload, '$.intake_card.finished') = 1`, first, anchor).Scan(&count); err != nil {
				return err
			}
			if count != 1 {
				t.Errorf("new Finished rows on the original anchor = %d, want 1", count)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func setRetryTestReceipt(t *testing.T, ctx context.Context, fs *fakeStore, key string, status, receipt string) {
	t.Helper()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for i := range fs.outbox {
		if fs.outbox[i].Key == key {
			fs.outbox[i].Status, fs.outbox[i].MessageID = status, receipt
			return
		}
	}
	t.Fatalf("no outbox row for %s", key)
}

func TestRunDrainRechecksRoundWhenReceiptChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const poll = closurePoll
		const through, receipt = "om_user", "om_card"
		ctx := t.Context()
		fs := &cleanupCountingStore{fakeStore: newFakeStore()}
		stages := make(chan agentProgress, 1)
		stages <- toolProgress("read", "web/src/App.tsx", false, false)
		svc := newCardCleanupRunner(t, fs, &progressTestAgent{stages: stages})
		in := store.Intake{
			ID: "in_receipt_change", Bot: "bot", ChatID: "chat", RootMessageID: "om_root",
			Repo: "owner/repo", RequesterOpenID: "ou_req", State: StateCollecting,
		}
		if _, err := fs.CreateIntake(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.AddMessage(ctx, store.Message{
			IntakeID: in.ID, MessageID: through, Role: RoleUser, SenderOpenID: in.RequesterOpenID,
			Text: "你好", CreatedAt: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		anchor := intakeCardKey(in.ID, through)
		if err := svc.enqueueIntakeCard(ctx, &in, anchor, "", store.IntakeCard{Anchor: anchor, Phase: "intake"}); err != nil {
			t.Fatal(err)
		}
		setRetryTestReceipt(t, ctx, fs.fakeStore, anchor, store.OutboxSent, receipt)
		firstRound := intakeAnalysisRoundKey(in.ID, through, 1)
		if err := svc.enqueueIntakeCard(ctx, &in, firstRound, "分析未完成", store.IntakeCard{
			Anchor: anchor, Finished: true,
		}); err != nil {
			t.Fatal(err)
		}
		drain, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- svc.RunDrain(drain, ctx) }()
		defer func() {
			if stages != nil {
				close(stages)
			}
			stop()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("RunDrain = %v, want context.Canceled", err)
			}
		}()

		time.Sleep(5*poll + poll/2)
		synctest.Wait()
		if got := fs.closeCount(); got != 2 {
			t.Fatalf("closure calls while the failure receipt is pending = %d, want 2", got)
		}
		setRetryTestReceipt(t, ctx, fs.fakeStore, firstRound, store.OutboxSent, receipt)
		time.Sleep(2*time.Second + poll)
		synctest.Wait()
		if _, err := fs.OutboxItem(ctx, anchor+"/update/attempt/2/0"); err != nil {
			t.Fatalf("new receipt for the unchanged message did not reopen round 2 progress: %v", err)
		}
		if got := fs.closeCount(); got != 2 {
			t.Fatalf("closure calls with round 2 still in flight = %d, want 2", got)
		}
		close(stages)
		stages = nil
		time.Sleep(4 * poll)
		synctest.Wait()
		if got := fs.closeCount(); got != 3 {
			t.Fatalf("closure calls after round 2 settles = %d, want supersession, idle sweep and final sweep", got)
		}
	})
}

type terminalCleanupFailureStore struct {
	*cleanupCountingStore
	failFinal bool
}

func (f *terminalCleanupFailureStore) CloseIntakeCards(ctx context.Context, id, keepThrough, text string) error {
	err := f.cleanupCountingStore.CloseIntakeCards(ctx, id, keepThrough, text)
	if keepThrough == "" && f.failFinal {
		f.failFinal = false
		return errors.New("injected terminal close failure")
	}
	return err
}

func TestRunDrainRetriesFailedTerminalCardCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const poll = closurePoll
		const through = "om_cancel"
		ctx := t.Context()
		fs := &terminalCleanupFailureStore{
			cleanupCountingStore: &cleanupCountingStore{fakeStore: newFakeStore()}, failFinal: true,
		}
		in := store.Intake{
			ID: "in_terminal_close", Bot: "bot", ChatID: "chat", RootMessageID: "om_root",
			Repo: "owner/repo", RequesterOpenID: "ou_req", State: StateCollecting,
		}
		if _, err := fs.CreateIntake(ctx, in); err != nil {
			t.Fatal(err)
		}
		if _, err := fs.AddMessage(ctx, store.Message{
			IntakeID: in.ID, MessageID: through, Role: RoleUser, SenderOpenID: in.RequesterOpenID,
			Text: "取消", CreatedAt: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		agent := &fakeAgent{results: []Result{{
			Intent: IntentCancel, DecisionMessageID: through, DecisionSenderOpenID: in.RequesterOpenID,
		}}}
		svc := newCardCleanupRunner(t, fs, agent)
		drain, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- svc.RunDrain(drain, ctx) }()
		defer func() {
			stop()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("RunDrain = %v, want context.Canceled", err)
			}
		}()
		time.Sleep(5*poll + poll/2)
		synctest.Wait()
		pending, err := fs.ListPendingIntakes(ctx)
		if err != nil || len(pending) != 0 {
			t.Fatalf("pending list after committed cancellation = %v, %v", pending, err)
		}
		if got := fs.closeCount(); got != 2 {
			t.Fatalf("closure calls during terminal cleanup backoff = %d, want 2", got)
		}
		time.Sleep(backoffStep)
		synctest.Wait()
		if got := fs.closeCount(); got != 3 {
			t.Fatalf("closure calls after terminal cleanup recovery = %d, want 3", got)
		}
		if got := agent.callCount(); got != 1 {
			t.Fatalf("analysis calls after terminal cleanup recovery = %d, want 1", got)
		}
		svc.mu.Lock()
		retained := svc.cardCleanup[in.ID] != nil || svc.failureCount[in.ID] != 0
		svc.mu.Unlock()
		if retained {
			t.Fatal("completed intake retained card cleanup or failure state")
		}
	})
}

func TestIntakeRunnerSameCardRetryRounds(t *testing.T) {
	for _, mode := range []string{"confirmed", "permanently parked", "legacy text feedback", "final enqueue error", "fast completion"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				const through = "om_user"
				const receipt = "om_intake_card"
				in := store.Intake{
					ID: "in_244", Bot: "main-bot", ChatID: "oc_chat", RootMessageID: "om_root",
					Repo: "1b-coach/mr-1b", RequesterOpenID: "ou_req", State: StateCollecting,
				}
				const anchor = "notice:intake:in_244:card:om_user"
				const first = "notice:intake:in_244:analysis-retry:om_user"
				const beat = anchor + "/update/attempt/2/0"
				const final = first + "/attempt/2"
				fs := newFakeStore()
				agent := &sameCardRetryAgent{completeNow: mode == "fast completion"}
				be := &failingRetryFinalStore{fakeStore: fs}
				var diagnostics bytes.Buffer
				if mode == "final enqueue error" {
					be.failKey = final
					previous := slog.Default()
					slog.SetDefault(slog.New(slog.NewJSONHandler(&diagnostics, nil)))
					defer slog.SetDefault(previous)
				}
				s, _, _ := newTestService(t, be, agent, &fakeGH{})
				if _, err := fs.CreateIntake(ctx, in); err != nil {
					t.Fatal(err)
				}
				pfAddUser(t, fs, in.ID, through, in.RequesterOpenID, "调整登录按钮", false)
				s.processIntake(ctx, in)
				setRetryTestReceipt(t, ctx, fs, anchor, store.OutboxSent, receipt)
				switch mode {
				case "permanently parked":
					setRetryTestReceipt(t, ctx, fs, first, store.OutboxParked, "")
				case "legacy text feedback":
					setRetryTestReceipt(t, ctx, fs, first, store.OutboxSent, "om_plain_feedback")
				default:
					setRetryTestReceipt(t, ctx, fs, first, store.OutboxSent, receipt)
				}
				priorAnchor, _ := fs.OutboxItem(ctx, anchor)
				priorFinal, _ := fs.OutboxItem(ctx, first)
				time.Sleep(time.Minute)
				// New service on the same durable history has no in-memory
				// retry count. The first heartbeat still comes at 20s.
				restarted, _, _ := newTestService(t, be, agent, &fakeGH{})
				done := make(chan struct{})
				go func() {
					restarted.processIntake(ctx, in)
					close(done)
				}()
				time.Sleep(19 * time.Second)
				synctest.Wait()
				if _, err := fs.OutboxItem(ctx, beat); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("heartbeat scheduled from batch age: %v", err)
				}
				<-done
				caseRuns := 2
				if mode == "permanently parked" || mode == "legacy text feedback" {
					caseRuns = 1
				}
				if agent.runs != caseRuns {
					t.Fatalf("agent runs=%d, want %d", agent.runs, caseRuns)
				}
				if caseRuns == 1 {
					if _, err := fs.OutboxItem(ctx, beat); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("parked batch produced progress: %v", err)
					}
					return
				}
				if mode == "fast completion" {
					item, err := fs.OutboxItem(ctx, anchor+"/hold")
					var p store.OutboundPayload
					if err != nil || json.Unmarshal(item.Payload, &p) != nil || p.IntakeCard == nil ||
						!p.IntakeCard.Finished || !p.IntakeCard.CardOnly || p.IntakeCard.Anchor != anchor ||
						!strings.Contains(strings.Join(p.IntakeCard.Timeline, "\n"), "第 2 轮分析") {
						t.Fatalf("fast retry completion lost its round: %s %v", item.Payload, err)
					}
					if _, err := fs.OutboxItem(ctx, beat); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("fast retry scheduled an unnecessary heartbeat: %v", err)
					}
					return
				}
				check := func(key string, finished bool, timing string) {
					t.Helper()
					item, err := fs.OutboxItem(ctx, key)
					var p store.OutboundPayload
					if err != nil || json.Unmarshal(item.Payload, &p) != nil || p.IntakeCard == nil ||
						p.IntakeCard.Anchor != anchor || p.IntakeCard.Finished != finished {
						t.Fatalf("row %s: %s, %v", key, item.Payload, err)
					}
					timeline := strings.Join(p.IntakeCard.Timeline, "\n")
					if !strings.Contains(timeline, "第 2 轮分析") || !strings.Contains(timeline, timing) {
						t.Fatalf("%s timeline=%q", key, timeline)
					}
					if finished && !strings.Contains(p.Text, "请补充信息或重新发送需求。") {
						t.Fatalf("invalid recovery guidance %q", p.Text)
					}
				}
				check(beat, false, "已用时 20 秒")
				if mode == "final enqueue error" {
					if _, err := fs.OutboxItem(ctx, final); !errors.Is(err, store.ErrNotFound) || be.failures != 1 {
						t.Fatalf("failed terminal err=%v attempts=%d", err, be.failures)
					}
					restarted.mu.Lock()
					deadline := restarted.failureBackoff[in.ID]
					restarted.mu.Unlock()
					if !deadline.After(time.Now()) {
						t.Fatal("failed retry final lost its backoff")
					}
					var found bool
					for _, line := range bytes.Split(bytes.TrimSpace(diagnostics.Bytes()), []byte("\n")) {
						var entry struct {
							Message string `json:"msg"`
							Phase   string
							Error   string
						}
						if err := json.Unmarshal(line, &entry); err != nil {
							t.Fatal(err)
						}
						if entry.Message == "could not enqueue intake analysis feedback" {
							found = true
							if entry.Phase != "intake:analysis" || len([]rune(entry.Error)) > 300 ||
								!strings.Contains(entry.Error, "[REDACTED]") ||
								strings.Contains(entry.Error, "final-secret-fixture") || strings.ContainsAny(entry.Error, "\r\n") {
								t.Fatalf("unsafe retry final diagnostic: phase=%q error=%q", entry.Phase, entry.Error)
							}
						}
					}
					if !found {
						t.Fatal("missing retry final enqueue diagnostic")
					}
					// With the same durable history and no closure, replay
					// the unfinished round. The existing heartbeat dedupes.
					be.failKey = ""
					restarted.processIntake(ctx, in)
					check(beat, false, "已用时 20 秒")
				}
				check(final, true, "已用时 21 秒")
				if mode == "confirmed" {
					// Pending final blocks another model call until a
					// durable receipt arrives.
					restarted.processIntake(ctx, in)
					if agent.runs != 2 {
						t.Fatalf("pending retry terminal permitted another call: %d", agent.runs)
					}
					setRetryTestReceipt(t, ctx, fs, final, store.OutboxSent, receipt)
					restarted.processIntake(ctx, in)
					if _, err := fs.OutboxItem(ctx, first+"/attempt/3"); err != nil {
						t.Fatalf("third round lost durable history: %v", err)
					}
				}
				for _, prior := range []store.Outbox{priorAnchor, priorFinal} {
					after, err := fs.OutboxItem(ctx, prior.Key)
					if err != nil || after.Status != prior.Status || after.MessageID != prior.MessageID ||
						!bytes.Equal(after.Payload, prior.Payload) {
						t.Fatalf("historical row %s modified: %+v, %v", prior.Key, after, err)
					}
				}
			})
		})
	}
}

type retryExitAgent struct {
	fakeAgent
	runs       int
	result     Result
	err        error
	beforeExit func() error
}

func (a *retryExitAgent) Intake(_ context.Context, req Request) (Result, error) {
	a.runs++
	req.reportProgress(progressAnalyzing)
	time.Sleep(21 * time.Second)
	if a.beforeExit != nil {
		if err := a.beforeExit(); err != nil {
			return Result{}, err
		}
	}
	return a.result, a.err
}

func TestIntakeRetryBatchExitSQLite(t *testing.T) {
	for _, mode := range []string{"supplement", "branch_failure", "scope_replay", "hold", "silent", "dedupe", "claim", "durable_final", "superseded", "cancelled", "handled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				db, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				in := store.Intake{
					ID: "in_244", Bot: "main-bot", ChatID: "oc_chat", RootMessageID: "om_root",
					Repo: "1b-coach/mr-1b", RequesterOpenID: "ou_req", State: StateCollecting,
				}
				const through = "om_user"
				const target = "om_intake_card"
				const supplement = "还需要确认登录按钮的位置。"
				anchor := intakeCardKey(in.ID, through)
				first := intakeAnalysisRoundKey(in.ID, through, 1)
				beat := anchor + "/update/attempt/2/0"
				reply := "notice:intake:" + in.ID + ":reply:" + through
				final, rejected, wantText := reply, reply, supplement
				input := "调整登录按钮，目标分支 release"
				agent := &retryExitAgent{result: Result{Intent: IntentSupplement, Reply: supplement}}
				gh := &fakeGH{}
				switch mode {
				case "branch_failure":
					agent.err = &branchPreparationError{branch: "release", cause: errors.New("reference could not be checked")}
					wantText = targetBranchCorrection
				case "scope_replay":
					agent.result.ScopeRestatement = "只调整登录按钮。"
					final, rejected, wantText = anchor+"/scope", "notice:intake:"+in.ID+":scope:"+through, ""
				case "hold", "handled":
					agent.result = Result{Intent: IntentHold}
					final, rejected, wantText = anchor+"/hold", anchor+"/hold", "已暂停这轮讨论。"
				case "silent":
					agent.result = Result{Intent: IntentUnclear}
					final, rejected, wantText = anchor+"/silent", anchor+"/silent", ""
				case "dedupe", "claim":
					input = "请新建 Issue：修复登录按钮无效"
					agent.result = Result{
						Intent:            IntentComplete,
						Draft:             &Draft{Title: "t", Goal: "g", ProblemEvidence: "The login button fails", NonGoals: "Other buttons", AcceptanceCriteria: "The login button works"},
						DecisionMessageID: through, DecisionSenderOpenID: in.RequesterOpenID,
					}
					agent.dedupeFn = func(DedupeRequest) (DedupeResult, error) {
						return DedupeResult{}, errors.New("dedupe unavailable")
					}
					if mode == "dedupe" {
						gh.issues = []IssueRef{{Number: 7, Title: "similar"}}
						rejected = anchor + "/dedupe-retry"
					}
					wantText = "建单摘要需要补充信息"
				case "durable_final":
					rejected = anchor + "/unused"
				}
				if _, err := db.CreateIntake(ctx, in); err != nil {
					t.Fatal(err)
				}
				addUser := func(id, text string) error {
					_, err := db.AddMessage(ctx, store.Message{
						IntakeID: in.ID, MessageID: id, Role: RoleUser, SenderOpenID: in.RequesterOpenID,
						Text: text, CreatedAt: time.Now().Add(-time.Minute),
					})
					return err
				}
				if err := addUser(through, input); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "superseded":
					agent.beforeExit = func() error { return addUser("om_newer", "补充最新范围") }
				case "cancelled":
					agent.beforeExit = func() error {
						return db.TransitionIntake(ctx, in.ID, StateCollecting, StateCancelled)
					}
				}
				svc := New(Options{backend: storeAdapter{db}, Agent: agent, GitHub: gh, DefaultBranch: fixtureDefaultBranch})
				svc.opts.Debounce = 0
				for key, card := range map[string]store.IntakeCard{
					anchor: {Anchor: anchor, Phase: "intake"},
					first:  {Anchor: anchor, Finished: true},
				} {
					if err := svc.enqueueIntakeCard(ctx, &in, key, "", card); err != nil {
						t.Fatal(err)
					}
					if err := db.CompleteOutbox(ctx, key, target); err != nil {
						t.Fatal(err)
					}
				}
				execSQL := func(sql string) {
					t.Helper()
					if err := db.Change(ctx, func(tx *store.Tx) error {
						_, err := tx.Exec(sql)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				const secret = "retry-reply-sqlite-secret"
				execSQL("CREATE TRIGGER reject_retry_exit BEFORE INSERT ON outbox WHEN NEW.key='" +
					rejected + "' BEGIN SELECT RAISE(ABORT, 'retry exit insert failed\r\nAuthorization: Bearer " +
					secret + "\n" + strings.Repeat("driver detail ", 100) + "'); END")
				if mode == "claim" {
					execSQL("CREATE TRIGGER reject_retry_claim BEFORE UPDATE OF state ON intakes WHEN NEW.state='promoting' " +
						"BEGIN SELECT RAISE(ABORT, 'retry claim update failed'); END")
				}
				if mode == "hold" || mode == "silent" || mode == "durable_final" {
					execSQL("CREATE TRIGGER reject_retry_watermark BEFORE UPDATE OF handled ON intake_messages " +
						"BEGIN SELECT RAISE(ABORT, 'retry watermark update failed'); END")
				}
				var logs bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
				defer slog.SetDefault(previous)

				checkMissing := func(key string) {
					t.Helper()
					if _, err := db.OutboxItem(ctx, key); !errors.Is(err, store.ErrNotFound) {
						t.Fatalf("expected no %s row, got %v", key, err)
					}
				}
				checkCard := func(key, text string, finished bool) {
					t.Helper()
					row, err := db.OutboxItem(ctx, key)
					var p store.OutboundPayload
					if err != nil || row.Status != store.OutboxPending || row.RootMessageID != in.RootMessageID ||
						json.Unmarshal(row.Payload, &p) != nil || p.ReplyTo != in.RootMessageID ||
						p.IntakeCard == nil || p.IntakeCard.Anchor != anchor || p.IntakeCard.Finished != finished ||
						!strings.Contains(p.Text, text) {
						t.Fatalf("card %s = %s %s, err=%v", key, row.Status, row.Payload, err)
					}
					if key == beat || key == reply {
						elapsed := "已用时 20 秒"
						if finished {
							elapsed = "已用时 21 秒"
						}
						if !slices.Contains(p.IntakeCard.Timeline, "第 2 轮分析") ||
							!slices.Contains(p.IntakeCard.Timeline, elapsed) {
							t.Fatalf("retry timeline lost: %+v", p.IntakeCard.Timeline)
						}
					}
				}
				unhandled := func() []store.Message {
					t.Helper()
					rows, err := db.Messages(ctx, in.ID)
					if err != nil {
						t.Fatal(err)
					}
					return unhandledUserRows(rows)
				}
				checkBackoff := func() {
					t.Helper()
					remaining := time.Until(svc.failureBackoff[in.ID])
					if remaining <= 0 || remaining > backoffMax {
						t.Fatalf("inactive or unbounded backoff: %v", remaining)
					}
					pending := unhandled()
					if len(pending) != 1 || pending[0].MessageID != through {
						t.Fatalf("pending batch = %+v", pending)
					}
				}

				svc.processIntake(ctx, in)
				checkCard(beat, "", false)
				checkMissing(rejected)
				if agent.runs != 1 {
					t.Fatalf("agent calls after injected failure = %d", agent.runs)
				}
				if mode == "superseded" || mode == "cancelled" || mode == "handled" {
					if mode != "handled" && !svc.failureBackoff[in.ID].After(time.Now()) {
						t.Fatal("expected a local enqueue failure before abandoning the batch")
					}
					checkCard(anchor+"/recovery-close", "", true)
					if mode == "handled" && len(unhandled()) != 0 {
						t.Fatal("handled hold did not advance its watermark")
					}
					return
				}
				checkBackoff()
				checkMissing(anchor + "/recovery-close")
				if mode == "supplement" || mode == "branch_failure" {
					count := 0
					for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
						var entry struct{ Phase, Error string }
						if err := json.Unmarshal(line, &entry); err != nil {
							t.Fatal(err)
						}
						if entry.Phase != "intake:reply" {
							continue
						}
						count++
						if !strings.Contains(entry.Error, "retry exit insert failed") ||
							!strings.Contains(entry.Error, "[REDACTED]") || strings.Contains(entry.Error, secret) ||
							strings.ContainsAny(entry.Error, "\r\n") || utf8.RuneCountInString(entry.Error) > 241 {
							t.Fatal("unsafe or missing reply INSERT diagnostic")
						}
					}
					if count != 1 {
						t.Fatalf("reply enqueue diagnostics = %d, want 1", count)
					}
				}
				if mode == "durable_final" {
					checkCard(final, wantText, true)
				}
				if mode == "scope_replay" {
					// A second local failure is reached via the persisted
					// scope replay, before the normal round selection.
					time.Sleep(time.Until(svc.failureBackoff[in.ID]))
					svc.processIntake(ctx, in)
					checkBackoff()
					checkMissing(anchor + "/recovery-close")
					checkMissing(rejected)
				}
				execSQL("DROP TRIGGER reject_retry_exit")
				if mode == "hold" || mode == "silent" || mode == "durable_final" {
					execSQL("DROP TRIGGER reject_retry_watermark")
				}
				if mode == "claim" {
					execSQL("DROP TRIGGER reject_retry_claim")
					checkMissing(anchor + "/superseded")
				}
				if mode == "dedupe" || mode == "claim" {
					agent.result = Result{Intent: IntentUnclear, Reply: supplement}
				}
				time.Sleep(time.Until(svc.failureBackoff[in.ID]))
				svc.processIntake(ctx, in)
				wantCalls := 2
				if mode == "scope_replay" {
					wantCalls = 1
					if row, err := db.OutboxItem(ctx, rejected); err != nil || row.Status != store.OutboxPending {
						t.Fatalf("scope delivery not durably staged: %+v, %v", row, err)
					}
				}
				if agent.runs != wantCalls || len(unhandled()) != 0 || gh.createCount() != 0 {
					t.Fatalf("after recovery: agent calls=%d (want %d), unhandled=%d, writes=%d", agent.runs, wantCalls, len(unhandled()), gh.createCount())
				}
				checkCard(final, wantText, true)
				checkMissing(anchor + "/recovery-close")
				checkMissing(anchor + "/superseded")
				due, err := db.PendingOutbox(ctx, 100)
				if err != nil {
					t.Fatal(err)
				}
				finals := 0
				for _, item := range due {
					var p store.OutboundPayload
					if json.Unmarshal(item.Payload, &p) == nil && p.IntakeCard != nil &&
						p.IntakeCard.Anchor == anchor && p.IntakeCard.Finished {
						finals++
					}
				}
				if finals != 1 {
					t.Fatalf("effective terminal rows after recovery = %d, want 1", finals)
				}
			})
		})
	}
}
