package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func TestExecutionHeartbeatPatchRedactsPathsAfterColons(t *testing.T) {
	fx := &execCardFixture{}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)

	const readablePrefix = "读取配置：[REDACTED] 完成 "
	const activityLimit = 200
	wantClipped := readablePrefix + strings.Repeat("续", activityLimit-len([]rune(readablePrefix))) + "…"
	payload, err := json.Marshal(store.OutboundPayload{
		ExecutionTaskID: "t1",
		ReplyTo:         "om_root1",
		IntakeCard: &store.IntakeCard{
			Anchor: execCardAnchor, Phase: "reviewing", CardOnly: true, Heartbeat: true,
			Groups: []store.ExecutionGroup{
				{Role: "reviewer", Title: "Review", Events: []store.ExecutionStep{{Text: "读取配置：/home/agent/private-unix-cn/credentials.json 完成 " + strings.Repeat("续", 200) + "尾部截断哨兵"}}},
				{Role: "worker", ActorID: "w-2", RunID: 2, Title: "Worker", Events: []store.ExecutionStep{{Text: `Read:/srv/private-unix-en/build.log, drive:C:\Users\private-drive\vault.log，UNC：\\private-filer\share\plan.ini 已处理`}}},
				{Role: "lead", Title: "Lead", Events: []store.ExecutionStep{{Text: "查看 docs/notes/relative.md 及 https://example.test:8443/docs/label:/public"}}},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	heartbeat := execCardAnchor + "/update/30"
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: heartbeat, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)

	status, receipt, marker := execCardRowState(t, ctx, h, heartbeat)
	if status != store.OutboxSent || receipt != execCardMessage || marker != execCardMessage || fx.patches.Load() != 1 ||
		fx.cardReplies.Load() != 0 || fx.textReplies.Load() != 0 || fx.reads.Load() != 0 {
		t.Fatalf("heartbeat %q/%q/%q with PATCHes=%d card replies=%d text replies=%d GETs=%d",
			status, receipt, marker, fx.patches.Load(), fx.cardReplies.Load(), fx.textReplies.Load(), fx.reads.Load())
	}
	card := fx.lastPatchContent()
	for _, private := range []string{
		"private-unix-cn", "credentials.json", "private-unix-en", "build.log", "private-drive",
		"vault.log", "private-filer", "plan.ini", "尾部截断哨兵",
	} {
		if strings.Contains(card, private) {
			t.Errorf("PATCH exposed fixture value %q", private)
		}
	}
	for _, want := range []string{
		wantClipped,
		"Read:[REDACTED], drive:[REDACTED]，UNC：[REDACTED] 已处理",
		"查看 docs/notes/relative.md 及 https://example.test:8443/docs/label:/public",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("PATCH missing %q: %s", want, card)
		}
	}
	if size := feishu.CardWireBytes(card); size > feishu.MaxCardWireBytes-feishu.CardWireHeadroom {
		t.Errorf("PATCH exceeds wire budget: %d bytes", size)
	}
}

func TestExecutionHeartbeatPatchRedactsPathQuoteAndSchemeVariants(t *testing.T) {
	const publicURL = "https://console.example.test:8443/tasks/label:/public"
	const tail = "尾部截断哨兵"
	for _, tc := range []struct {
		name, action, want string
		canaries           []string
	}{
		{"double-quoted Windows path",
			`读取配置："C:\Program Files\Private App\canary-win.exe" 完成`,
			`读取配置："[REDACTED]" 完成`, []string{"Private App", "canary-win.exe"}},
		{"local file URI and localhost authority",
			"检查 file:///srv/private-file-posix/canary-uri.bin 及 FILE://localhost/C:/Users/private-host/canary-host.ini 完成",
			"检查 [REDACTED] 及 [REDACTED] 完成", []string{"private-file-posix", "canary-uri.bin", "private-host", "canary-host.ini"}},
		{"quoted web URL followed by prose and private path",
			"参见“" + publicURL + "”读取配置：/home/private-cn/canary-quote.xml 完成",
			"参见“" + publicURL + "”读取配置：[REDACTED] 完成", []string{"private-cn", "canary-quote.xml"}},
		{"path immediately after a closing quote",
			"参见「" + publicURL + "」/home/private-joined/canary-join.xml 完成",
			"参见「" + publicURL + "」[REDACTED] 完成", []string{"private-joined", "canary-join.xml"}},
		{"quoted POSIX and UNC",
			`同步 '/srv/private dir/canary-posix.pem' 及 UNC：『\\fixture-nas\private share\canary-unc.xml』及 ./docs/notes.md`,
			"同步 '[REDACTED]' 及 UNC：『[REDACTED]』及 ./docs/notes.md",
			[]string{"private dir", "canary-posix.pem", "fixture-nas", "private share", "canary-unc.xml"}},
		{"remote file authority and malformed web URL",
			"检查 FiLe://fixture-host/share/canary-remote.txt 及 https://C:/private-web/canary-malformed.txt 完成",
			"检查 [REDACTED] 及 [REDACTED] 完成", []string{"fixture-host", "canary-remote.txt", "private-web", "canary-malformed.txt"}},
		{"path in legacy credential assignment",
			"检查 token: “/var/private dir/canary-key.txt” 完成",
			"检查 token: [REDACTED] 完成", []string{"private dir", "canary-key.txt"}},
		{"shell escaped POSIX path",
			"open /srv/private-legacy\\ legacy-file.pem " + publicURL,
			"open [REDACTED] " + publicURL,
			[]string{"private-legacy", "legacy-file.pem"}},
		{"already projected activity",
			"参见“" + publicURL + "”读取配置：[REDACTED] 完成",
			"参见“" + publicURL + "”读取配置：[REDACTED] 完成", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)

			const activityLimit = 200
			padding := strings.Repeat("续", 200)
			action := tc.action + " " + padding + tail
			wantClipped := tc.want + " " + strings.Repeat("续", activityLimit-len([]rune(tc.want+" "))) + "…"
			wantWire, err := json.Marshal("🛠️ Worker · " + wantClipped)
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(store.OutboundPayload{
				ExecutionTaskID: "t1",
				ReplyTo:         "om_root1",
				IntakeCard: &store.IntakeCard{
					Anchor: execCardAnchor, Phase: "reviewing", CardOnly: true, Heartbeat: true,
					Groups: []store.ExecutionGroup{
						{Role: "worker", ActorID: "w-1", RunID: 1, Title: "Worker", Events: []store.ExecutionStep{{Text: action}}},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			heartbeat := execCardAnchor + "/update/30"
			if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: heartbeat, Bot: testBotName, ChatID: testChatID,
				RootMessageID: "om_root1", Payload: payload}); err != nil {
				t.Fatal(err)
			}
			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)

			status, receipt, marker := execCardRowState(t, ctx, h, heartbeat)
			if status != store.OutboxSent || receipt != execCardMessage || marker != execCardMessage || fx.patches.Load() != 1 ||
				fx.cardReplies.Load() != 0 || fx.textReplies.Load() != 0 || fx.reads.Load() != 0 {
				t.Fatalf("heartbeat %q/%q/%q with PATCHes=%d card replies=%d text replies=%d GETs=%d",
					status, receipt, marker, fx.patches.Load(), fx.cardReplies.Load(), fx.textReplies.Load(), fx.reads.Load())
			}
			card := fx.lastPatchContent()
			for _, private := range append(tc.canaries, tail) {
				if strings.Contains(card, private) {
					t.Errorf("PATCH exposed fixture value %q", private)
				}
			}
			if !strings.Contains(card, string(wantWire)) {
				t.Errorf("PATCH missing bounded activity %q: %s", wantClipped, card)
			}
			if size := feishu.CardWireBytes(card); size > feishu.MaxCardWireBytes-feishu.CardWireHeadroom {
				t.Errorf("PATCH exceeds wire budget: %d bytes", size)
			}
		})
	}
}

func TestExecutionHeartbeatPatchRedactsShellEscapedPathFromSSE(t *testing.T) {
	fx := &execCardFixture{patchAccept: "正在思考"}
	h := newExecCardHarness(t, fx)
	start := time.Now()
	var advance atomic.Int64
	h.app.Bridge.Now = func() time.Time { return start.Add(time.Duration(advance.Load())) }
	ctx := t.Context()
	running := daemonclient.Task{
		ID: testTaskID, Repo: testRepo, IssueKey: testRepo + "#17", IssueNumber: 17,
		State: "running", Revision: 1, Title: "交付验证", UpdatedAt: start,
	}
	const rootKey = "fixture-shell-escaped-execution-topic"
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: running.IssueKey, TaskID: running.ID, DaemonNodeID: testNodeID,
		Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1",
	}, store.Outbox{Key: rootKey, Bot: testBotName, ChatID: testChatID}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.CompleteOutbox(ctx, rootKey, "om_root1"); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- h.app.Bridge.RunNode(runCtx, h.app.Nodes[testNodeID]) }()
	defer func() { cancel(); <-done }()
	send := func(id, event string, frame any) {
		t.Helper()
		body, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		h.daemon.sse <- "id: " + id + "\nevent: " + event + "\ndata: " + string(body) + "\n\n"
		waitFor(t, "execution SSE "+id, func() bool {
			cursor, err := h.db.Cursor(ctx, testNodeID)
			return err == nil && cursor == id
		})
	}
	h.daemon.sendTaskUpdated(t, "1", running)
	send("2", "run.started", daemonclient.RunLifecycle{
		TaskID: running.ID, RunID: 8, ActorID: "worker-a", Role: "worker", Attempt: 1, StartedAt: start,
	})
	h.pollOutbox(t, ctx)
	if fx.cardReplies.Load() != 1 || fx.patches.Load() != 0 {
		t.Fatal("expected one initial card reply")
	}
	initialTextReplies := fx.textReplies.Load()

	const pathPrefix = "/srv/private-sse/"
	const privateFile = "private-escaped-sse.pem"
	const publicURL = "https://example.test:8443/docs/label:/public"
	const tail = "尾部截断哨兵"
	const summaryLimit = 160
	const readable = "读取配置：([REDACTED]) 完成 " + publicURL + " "
	rawPath := pathPrefix + strings.Repeat("隐", 180) + `\ ` + privateFile
	send("3", "run.progress", daemonclient.Progress{
		TaskID: running.ID, RunID: 8, ActorID: "worker-a", Role: "worker", Attempt: 1,
		Type: "thinking", Action: "thinking", TS: start.Add(time.Second), ElapsedMS: 1000,
		AnalysisSummary: "读取配置：(" + rawPath + ")\n完成 " + publicURL + " " + strings.Repeat("续", 200) + tail,
	})
	advance.Store(int64(store.ExecutionHeartbeatInterval))
	heartbeat := execCardAnchor + "/update/3"
	waitFor(t, "coalesced execution heartbeat", func() bool {
		_, err := h.db.OutboxItem(ctx, heartbeat)
		return err == nil
	})
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)

	status, receipt, marker := execCardRowState(t, ctx, h, heartbeat)
	if status != store.OutboxSent || receipt != execCardMessage || marker != execCardMessage ||
		fx.patches.Load() != 1 || fx.cardReplies.Load() != 1 || fx.textReplies.Load() != initialTextReplies || fx.reads.Load() != 0 {
		t.Fatalf("heartbeat %q/%q/%q with PATCHes=%d card replies=%d text replies=%d GETs=%d",
			status, receipt, marker, fx.patches.Load(), fx.cardReplies.Load(), fx.textReplies.Load(), fx.reads.Load())
	}
	card := fx.lastPatchContent()
	for _, hidden := range []string{pathPrefix, "private-escaped-sse", ".pem", tail} {
		if strings.Contains(card, hidden) {
			t.Errorf("PATCH exposed fixture value %q", hidden)
		}
	}
	want := "正在思考 · " + readable + strings.Repeat("续", summaryLimit-len([]rune(readable))) + "…"
	if !strings.Contains(card, want) {
		t.Errorf("PATCH missing bounded one-line activity %q: %s", want, card)
	}
	if size := feishu.CardWireBytes(card); size > feishu.MaxCardWireBytes-feishu.CardWireHeadroom {
		t.Errorf("PATCH exceeds wire budget: %d bytes", size)
	}
}

func TestExecutionHeartbeatPatchFailuresStillDeliverTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, cause, status string
		httpStatus          int
		timeout             bool
		body                string
	}{
		{"confirmed refusal", "status=403", store.OutboxSent, http.StatusForbidden, false, ""},
		{"unconfirmed 429", "status=429", store.OutboxParked, http.StatusTooManyRequests, false, ""},
		{"confirmed 429", "status=429 code=99991400", store.OutboxSent, http.StatusTooManyRequests, false,
			`{"code":99991400,"msg":"token=secret-fixture\nprivate-body"}`},
		{"server failure", "status=503", store.OutboxParked, http.StatusServiceUnavailable, false, ""},
		{"timeout", "timeout", store.OutboxParked, 0, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{firstPatchStatus: tc.httpStatus, firstPatchTimeout: tc.timeout,
				firstPatchBody: tc.body, allowTerminal: true}
			h := newExecCardHarness(t, fx)
			ctx := t.Context()
			heartbeat := execCardAnchor + "/update/20"
			queueExecCardRow(t, ctx, h, heartbeat, "", true, true)
			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)
			status, receipt, marker := execCardRowState(t, ctx, h, heartbeat)
			if status != tc.status || receipt != "" || marker != execCardMessage || fx.patches.Load() != 1 {
				t.Fatalf("heartbeat state %q/%q/%q, PATCHes %d", status, receipt, marker, fx.patches.Load())
			}
			log := strings.TrimSpace(fx.logs.String())
			if len(log) > 640 || strings.ContainsAny(log, "\r\n") || strings.Contains(log, "secret-fixture") ||
				strings.Contains(log, "private-body") || !strings.Contains(log, "phase=reviewing") ||
				!strings.Contains(log, tc.cause) {
				t.Fatalf("unsafe or incomplete diagnostic %q", log)
			}

			current := execCardAnchor + "/update/21"
			queueExecCardRow(t, ctx, h, current, "", true, true)
			h.pollOutbox(t, ctx)
			if status, _, marker := execCardRowState(t, ctx, h, current); status != store.OutboxPending ||
				marker != "" || fx.patches.Load() != 1 {
				t.Fatalf("failure did not enforce cooldown: status=%s marker=%q PATCHes=%d", status, marker, fx.patches.Load())
			}
			expireHeartbeatCooldown(t, h, heartbeat, current)
			h.pollOutbox(t, ctx)
			status, receipt, marker = execCardRowState(t, ctx, h, current)
			if status != store.OutboxSent || receipt != execCardMessage || marker != execCardMessage || fx.patches.Load() != 2 {
				t.Fatalf("current heartbeat state %q/%q/%q, PATCHes %d", status, receipt, marker, fx.patches.Load())
			}
			terminal := execCardAnchor + "/update/state/cancelled/3"
			queueHeartbeatTerminal(t, h, terminal)
			h.pollOutbox(t, ctx)
			h.pollOutbox(t, ctx)
			status, receipt, marker = execCardRowState(t, ctx, h, terminal)
			if status != store.OutboxSent || receipt != execCardMessage || marker != execCardMessage ||
				fx.patches.Load() != 3 || fx.cardReplies.Load() != 0 || fx.textReplies.Load() != 0 || fx.reads.Load() != 0 ||
				!strings.Contains(fx.lastPatchContent(), "本轮处理结束") {
				t.Fatalf("terminal state %q/%q/%q, PATCHes %d, card replies %d, text replies %d, GETs %d",
					status, receipt, marker, fx.patches.Load(), fx.cardReplies.Load(), fx.textReplies.Load(), fx.reads.Load())
			}
		})
	}
}

func expireHeartbeatCooldown(t *testing.T, h *harness, claimed, deferred string) {
	t.Helper()
	raw, err := sql.Open("sqlite", h.app.Config.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Move the durable dispatch and its deferred poll together. Exact
	// midpoint and boundary checks use the store's injected clock.
	if _, err := raw.ExecContext(t.Context(), `UPDATE outbox SET payload=CASE WHEN key=?
		THEN json_set(CAST(payload AS TEXT), '$.execution_heartbeat_dispatch_ms', ?)
		ELSE json_remove(CAST(payload AS TEXT), '$.execution_heartbeat_not_before_ms') END
		WHERE key IN (?, ?)`, claimed, time.Now().Add(-store.ExecutionHeartbeatInterval).UnixMilli(),
		claimed, deferred); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionHeartbeatQueuedBeforeTerminalPatchesOnlyTerminal(t *testing.T) {
	fx := &execCardFixture{allowTerminal: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	heartbeat := execCardAnchor + "/update/20"
	queueExecCardRow(t, ctx, h, heartbeat, "", true, true)
	terminal := execCardAnchor + "/update/state/cancelled/3"
	queueHeartbeatTerminal(t, h, terminal)
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	status, receipt, marker := execCardRowState(t, ctx, h, heartbeat)
	if status != store.OutboxSent || receipt != "" || marker != "" ||
		fx.patches.Load() != 1 || fx.textReplies.Load() != 0 || fx.cardReplies.Load() != 0 ||
		!strings.Contains(fx.lastPatchContent(), "本轮处理结束") {
		t.Fatalf("obsolete heartbeat %q/%q/%q, PATCHes %d, content %q",
			status, receipt, marker, fx.patches.Load(), fx.lastPatchContent())
	}
}

func queueHeartbeatTerminal(t *testing.T, h *harness, key string) {
	t.Helper()
	payload, err := json.Marshal(store.OutboundPayload{ReplyTo: "om_root1",
		IntakeCard: &store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "cancelled", Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.EnqueueOutbox(t.Context(), store.Outbox{Key: key, Bot: testBotName, ChatID: testChatID,
		RootMessageID: "om_root1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionCardLogsLinkUsesConfiguredTaskTarget(t *testing.T) {
	for _, tc := range []struct{ name, base, task, want string }{
		{"absent base", "", "t1", ""},
		{"HTTPS origin", "https://console.example.test:8443/", "t1", "https://console.example.test:8443/tasks/t1?tab=logs"},
		{"HTTP origin", "http://console.example.test", "t1", "http://console.example.test/tasks/t1?tab=logs"},
		{"unsupported prefix", "https://console.example.test/ui/", "t1", ""},
		{"legacy snapshot", "https://console.example.test", "", ""},
		{"invalid task", "https://console.example.test", "../private", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &execCardFixture{}
			h := newExecCardHarness(t, fx)
			h.app.Config.WebConsoleBaseURL = tc.base
			ctx := t.Context()
			queueExecCardRow(t, ctx, h, execCardUpdateKey, "", true)
			payload, err := json.Marshal(store.OutboundPayload{
				ExecutionTaskID: tc.task,
				ReplyTo:         "om_root1",
				IntakeCard:      &store.IntakeCard{Anchor: execCardAnchor, CardOnly: true, Phase: "reviewing"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{Key: execCardAnchor + "/update/25",
				Bot: testBotName, ChatID: testChatID, RootMessageID: "om_root1", Payload: payload}); err != nil {
				t.Fatal(err)
			}
			h.pollOutbox(t, ctx)
			card := fx.lastPatchContent()
			if fx.patches.Load() != 1 || strings.Contains(card, "查看实时日志") != (tc.want != "") ||
				strings.Contains(card, `"default_url":`) != (tc.want != "") ||
				(tc.want != "" && !strings.Contains(card, `"default_url":"`+tc.want+`"`)) {
				t.Fatalf("unexpected card %s, PATCHes %d", card, fx.patches.Load())
			}
		})
	}
}

// TestExecutionWorkerSummaryShowsObservedStartModelAndTokens pins the
// issue #440 Worker rows: the per-round counts stay, the standalone
// active-run summary is gone, and every displayed Worker shows its
// actually observed start (Beijing time), status/action, actual model and
// separate in/out counters. Unknown values render as —, a worker observed
// queued without any observed start shows 未开始, and observed zero
// counters stay zero while unknown counters never render as 0.
func TestExecutionWorkerSummaryShowsObservedStartModelAndTokens(t *testing.T) {
	started := time.Date(2025, 6, 1, 10, 0, 2, 0, time.UTC) // 18:00:02 Beijing
	card := &store.IntakeCard{
		Anchor: execCardAnchor, Phase: "running",
		Workers: []store.ExecutionWorker{
			{RunID: 9, ActorID: "w-1", Title: "🛠️ 组件接入", Status: "running", Activity: "正在分析", UpdatedAt: started.Add(time.Minute)},
			{RunID: 10, ActorID: "w-2", Title: "🛠️ 场景补充", Status: "running"},
			{RunID: 11, ActorID: "w-3", Title: "🛠️ 遗留行", Status: "done"},
			{RunID: 12, ActorID: "w-4", Title: "🛠️ 计数行", Status: "done"},
			{RunID: 13, ActorID: "w-5", Title: "🛠️ 零值行", Status: "done"},
		},
		ActiveRuns: []store.ExecutionRun{
			{Role: "worker", RunID: 9, ActorID: "w-1", StartedAt: started, LastObservedAt: started.Add(time.Minute)},
			// A stale run-only duplicate of the same exact run never wins
			// over the actor's latest entry, and a wrong-run fallback is
			// impossible: starts come only from the matched entry.
			{Role: "worker", RunID: 9, StartedAt: started.Add(-time.Hour)},
			{Role: "worker", RunID: 10, LastObservedAt: started}, // observed, never started
		},
		RunUsage: map[int64]store.RunUsage{
			9: {Role: "worker", ActorID: "w-1", Model: "glm-4.6", TokensIn: new(int64(1200)), TokensOut: new(int64(300))},
			// Partial counters: only the observed side renders.
			12: {Role: "worker", ActorID: "w-4", Model: "glm-4.6", TokensOut: new(int64(300))},
			// Observed zero stays zero beside the positive counterpart.
			13: {Role: "worker", ActorID: "w-5", Model: "glm-4.6", TokensIn: new(int64(1200)), TokensOut: new(int64(0))},
		},
	}
	lines := cardSummaryLines(card)
	want := []string{
		"本轮已派发 5 个 Worker · 执行中 2 · 已完成 3 · 未完成 0",
		"🛠️ 组件接入 · 18:00:02 开始 · 正在分析 · （glm-4.6，入 1.2K / 出 300）",
		"🛠️ 场景补充 · 未开始 · 已派发 · —",
		"🛠️ 遗留行 · — · 已完成 · —",
		"🛠️ 计数行 · — · 已完成 · （glm-4.6，出 300）",
		"🛠️ 零值行 · — · 已完成 · （glm-4.6，入 1.2K / 出 0）",
	}
	if len(lines) != len(want) {
		t.Fatalf("summary lines = %q, want %q", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("summary line %d = %q, want %q", i, lines[i], want[i])
		}
	}
	// The standalone active-run summary no longer renders: a ledger without
	// worker rows contributes no lines, and Lead/Review runs never appear.
	ledgerOnly := &store.IntakeCard{Anchor: execCardAnchor, Phase: "running", ActiveRuns: []store.ExecutionRun{
		{Role: "lead", Title: "Lead run", StartedAt: started, LastObservedAt: started.Add(time.Minute)},
		{Role: "reviewer", Title: "Review pass", LastObservedAt: started.Add(time.Minute)},
	}}
	if lines := cardSummaryLines(ledgerOnly); lines != nil {
		t.Fatalf("standalone active-run lines still render: %q", lines)
	}
}

// TestExecutionWorkerSummaryGuardsLegacyAndOversizedMetadata keeps the
// legacy-row defenses: oversized multiline activity and legacy worker
// titles stay bounded and sanitized on one line, and a start that was
// never observed renders — instead of a guessed time.
func TestExecutionWorkerSummaryGuardsLegacyAndOversizedMetadata(t *testing.T) {
	oversized := "api_key=hidden-fixture token=private-token /private/file C:\\private\\file \n" + strings.Repeat("content ", 400) + "\nsecond line"
	card := &store.IntakeCard{Anchor: execCardAnchor, Phase: "reviewing", Workers: []store.ExecutionWorker{
		{RunID: 7, Title: oversized, Status: "running", Activity: oversized},
	}}
	lines := cardSummaryLines(card)
	if len(lines) != 2 {
		t.Fatalf("expected counts plus one worker line, got %q", lines)
	}
	if strings.ContainsAny(lines[1], "\r\n") || strings.Contains(lines[1], "hidden-fixture") || strings.Contains(lines[1], "private-token") || strings.Contains(lines[1], "/private/file") || strings.Contains(lines[1], `C:\private\file`) {
		t.Fatalf("oversized multiline metadata not bounded/sanitized: %q", lines[1])
	}
	if !strings.Contains(lines[1], " · — · ") || !strings.HasSuffix(lines[1], " · —") {
		t.Fatalf("unknown start/usage must render as —: %q", lines[1])
	}
	if got := executionWorkerStart(card, card.Workers[0]); got != "—" {
		t.Fatalf("legacy running worker without dispatch evidence = %q, want —", got)
	}
	// Legacy "Worker #<id>…" titles keep rendering through the compat path.
	legacy := &store.IntakeCard{Anchor: execCardAnchor, Phase: "running", Workers: []store.ExecutionWorker{
		{RunID: 8, Title: "Worker #8（组件接入） · 正在分析", Status: "running", Activity: "正在分析"},
	}, ActiveRuns: []store.ExecutionRun{
		{Role: "worker", RunID: 8, StartedAt: time.Date(2025, 6, 1, 2, 3, 4, 0, time.UTC)},
	}}
	lines = cardSummaryLines(legacy)
	if !strings.Contains(lines[1], "🛠️ 组件接入 · 正在分析 · 10:03:04 开始 · 正在分析 · —") {
		t.Fatalf("legacy worker row = %q", lines[1])
	}
}

func TestExecutionHeartbeatDelayedDeliveryRespectsPatchCadence(t *testing.T) {
	fx := &execCardFixture{allowTerminal: true}
	h := newExecCardHarness(t, fx)
	ctx := t.Context()
	first, second := execCardAnchor+"/update/20", execCardAnchor+"/update/21"
	queueExecCardRow(t, ctx, h, first, "", true, true)
	// Age the enqueued snapshot without advancing the dispatch clock. The
	// next enqueue is at the producer's cadence boundary.
	raw, err := sql.Open("sqlite", h.app.Config.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, "UPDATE outbox SET created_at=? WHERE key=?",
		time.Now().Add(-store.ExecutionHeartbeatInterval).UnixMilli(), first); err != nil {
		t.Fatal(err)
	}
	h.pollOutbox(t, ctx)
	if fx.patches.Load() != 1 {
		t.Fatalf("first delayed PATCH count = %d", fx.patches.Load())
	}
	queueExecCardRow(t, ctx, h, second, "", true, true)
	h.pollOutbox(t, ctx)
	h.pollOutbox(t, ctx)
	if status, _, marker := execCardRowState(t, ctx, h, second); fx.patches.Load() != 1 ||
		status != store.OutboxPending || marker != "" {
		t.Fatalf("second heartbeat escaped cooldown: PATCHes=%d, status=%s marker=%q", fx.patches.Load(), status, marker)
	}
	terminal := execCardAnchor + "/update/state/cancelled/3"
	queueHeartbeatTerminal(t, h, terminal)
	h.pollOutbox(t, ctx)
	if status, receipt, _ := execCardRowState(t, ctx, h, terminal); fx.patches.Load() != 2 ||
		status != store.OutboxSent || receipt != execCardMessage || fx.cardReplies.Load() != 0 || fx.textReplies.Load() != 0 {
		t.Fatalf("terminal was blocked: PATCHes=%d, status=%s receipt=%q", fx.patches.Load(), status, receipt)
	}
}
