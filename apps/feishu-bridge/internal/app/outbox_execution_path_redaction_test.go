package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Issue #486: run.progress paths — old absolute fixtures must reach the
// final Feishu request conservatively masked (the Bridge never sees or
// infers the worktree root), while new normalized repo-relative payloads
// (including "." for the root and diagnostic line/column suffixes) must
// deliver their paths, options and search terms verbatim. Every request is
// asserted separately (POST anchor vs each PATCH), the Worker row and the
// unified timeline must agree field-by-field, and credential redaction runs
// before every clip or fold across legacy replay and repeated rendering.

// executionScenarioNow anchors every scenario timestamp.
var executionScenarioNow = time.Date(2026, 12, 6, 1, 2, 3, 0, time.UTC)

// executionFrames drives one scenario batch against the harness's SSE feed.
type executionFrames func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string))

// executionMid is one post-anchor batch: its frames and the total number of
// PATCHes that must have been delivered once it settles. A queued older
// PATCH is silently superseded by a newer one (the delivery-time coalescing
// contract), so each batch drains before the next one opens.
type executionMid struct {
	batch       executionFrames
	wantPatches int
}

// executionRedactionConfig is newHarness's config with realistic-length
// configured secrets: the shared harness's one-letter test secrets would
// themselves be literal-redacted inside every fixture (the configured
// secret pass is a plain substring replace), drowning the cases under test.
func executionRedactionConfig(t *testing.T, feishuURL, daemonURL string) config.Config {
	t.Helper()
	feishuSecret, daemonToken := "feishu-app-secret-for-path-redaction-tests", "daemon-token-for-path-redaction-tests"
	t.Setenv("TEST_REDACTION_FEISHU_SECRET", feishuSecret)
	t.Setenv("TEST_REDACTION_DAEMON_TOKEN", daemonToken)
	raw := `{
      "database": "` + t.TempDir() + `/bridge.sqlite",
      "bots": {"` + testBotName + `": {"app_id": "cli_test", "app_secret_env": "TEST_REDACTION_FEISHU_SECRET",
               "open_id": "ou_bot", "domain": "` + feishuURL + `"}},
      "daemons": [{"node_id": "` + testNodeID + `", "base_url": "` + daemonURL + `", "token_env": "TEST_REDACTION_DAEMON_TOKEN"}],
      "routes": [{"bot": "` + testBotName + `", "chat_id": "` + testChatID + `", "repo": "` + testRepo + `",
                  "allow_intake": true, "merge_approvers": ["` + testApprover + `"]}]
    }`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	cfg, err = cfg.ResolveSecrets()
	if err != nil {
		t.Fatalf("resolve secrets: %v", err)
	}
	return cfg
}

// executionRedactionHarness drives one execution card scenario through the
// real SSE → Bridge → store → outbox → Feishu-fake pipeline and returns the
// card requests in delivery order. Polling stops only at exactly the
// batch's required PATCH count; a shortfall fails immediately.
func executionRedactionHarness(t *testing.T, issue string, mid []executionMid, frames executionFrames) []testCardWrite {
	t.Helper()
	fe := newFeishuFake(t)
	da := newDaemonFake(t)
	cfg := executionRedactionConfig(t, fe.srv.URL, da.srv.URL)
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	daemonClient := daemonclient.New(testNodeID, da.srv.URL, "daemon-token-for-path-redaction-tests", nil)
	routing := map[string]*daemonclient.Client{testRepo: daemonClient}
	bridgeSvc := &bridge.Service{Config: &cfg, Store: db, Owners: routing, Logger: testLogger()}
	a := &App{
		Config:  &cfg,
		Store:   db,
		Bridge:  bridgeSvc,
		Bots:    map[string]*feishu.Client{testBotName: feishu.New(feishu.Options{AppID: "cli_test", AppSecret: "feishu-app-secret-for-path-redaction-tests", Domain: fe.srv.URL, OpenID: "ou_bot"})},
		Nodes:   map[string]*daemonclient.Client{testNodeID: daemonClient},
		Routing: routing,
		Logger:  testLogger(),
	}
	h := &harness{app: a, db: db, feishu: fe, daemon: da}
	// One raw connection with a busy timeout: the store keeps its own pool,
	// so unmanaged writers would trip SQLITE_BUSY against it.
	rawDB, err := sql.Open("sqlite", "file:"+cfg.Database+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rawDB.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	var advance atomic.Int64
	now := executionScenarioNow
	h.app.Bridge.Now = func() time.Time { return now.Add(time.Duration(advance.Load())) }
	var issueNumber int
	if _, num, ok := strings.Cut(issue, "#"); ok {
		issueNumber, _ = strconv.Atoi(num)
	}
	task := daemonclient.Task{ID: "t1", Repo: testRepo, IssueKey: issue, IssueNumber: issueNumber,
		State: "running", Revision: 1, Title: "Path redaction replay", UpdatedAt: now}
	h.daemon.setDetail(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(task)
	})
	done := make(chan error, 1)
	go func() { done <- h.app.Bridge.RunNode(ctx, h.app.Nodes[testNodeID]) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	h.daemon.sendTaskUpdated(t, "1", task)
	seq := 1
	send := func(kind string, payload any) {
		t.Helper()
		seq++
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		h.daemon.sse <- fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", seq, kind, data)
	}
	progress := func(role, actor string, runID int64, fields string) {
		t.Helper()
		seq++
		ts := now.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)
		h.daemon.sse <- fmt.Sprintf("id: %d\nevent: run.progress\ndata: "+
			`{"task_id":"t1","run_id":%d,"role":%q,"actor_id":%q,"attempt":1,"ts":%q,%s}`+"\n\n",
			seq, runID, role, actor, ts, fields)
	}
	// expireExecutionCooldown moves the durable heartbeat dispatch stamps
	// into the past so a queued execution PATCH is dispatchable immediately
	// despite earlier PATCHes having started the real-time 45s cooldown.
	expireCooldown := func() {
		t.Helper()
		if _, err := rawDB.ExecContext(ctx, `UPDATE outbox SET payload=json_set(
			CAST(payload AS TEXT), '$.execution_heartbeat_dispatch_ms', ?,
			'$.execution_heartbeat_not_before_ms', 0)
			WHERE json_valid(CAST(payload AS TEXT)) AND json_extract(CAST(payload AS TEXT), '$.execution_task_id') IS NOT NULL`,
			time.Now().Add(-store.ExecutionHeartbeatInterval).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	pendingRows := func() int {
		t.Helper()
		var pending int
		if err := rawDB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM outbox WHERE status='pending' AND key LIKE 'execution-card:%'`,
		).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		return pending
	}
	deliverUntil := func(want int) {
		t.Helper()
		// The coalescing window flushes on the coordinator tick after the
		// simulated clock advance; keep polling outbox dispatch meanwhile.
		// A transient flush failure (a busy store read) resets the window's
		// cadence anchor, so the advance must cover a second full interval.
		advance.Add(int64(2 * store.ExecutionHeartbeatInterval))
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			h.pollOutbox(t, ctx)
			// Expire only once a queued row actually exists, so the raw
			// write cannot contend with the Bridge's own flush writes.
			if pendingRows() > 0 {
				expireCooldown()
			}
			h.feishu.mu.Lock()
			delivered := 0
			for _, card := range h.feishu.cards {
				if card.method == http.MethodPatch {
					delivered++
				}
			}
			h.feishu.mu.Unlock()
			if delivered >= want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		if item, err := h.db.LatestExecutionCardProgress(ctx, "execution-card:"+issue); err == nil {
			t.Logf("flush state: key=%s payload=%s", item.Key, item.Payload)
		}
		t.Fatalf("polling exhausted at %d delivered PATCHes, want %d", deliveredCount(t, fe), want)
	}
	// drain delivers every phase-1 PATCH before the mid batches open: the
	// delivery-time coalescing would otherwise silently supersede a queued
	// older PATCH and make the delivered PATCH count non-deterministic.
	drain := func() {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			expireCooldown()
			h.pollOutbox(t, ctx)
			if pendingRows() == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("phase-1 outbox rows never drained")
	}
	frames(send, progress)
	waitFor(t, "execution SSE cursor", func() bool {
		cursor, err := h.db.Cursor(ctx, testNodeID)
		return err == nil && cursor == strconv.Itoa(seq)
	})
	h.pollOutbox(t, ctx) // anchor create
	drain()
	for _, stage := range mid {
		stage.batch(send, progress)
		waitFor(t, "mid SSE cursor", func() bool {
			cursor, err := h.db.Cursor(ctx, testNodeID)
			return err == nil && cursor == strconv.Itoa(seq)
		})
		deliverUntil(stage.wantPatches)
	}
	h.feishu.mu.Lock()
	defer h.feishu.mu.Unlock()
	cards := append([]testCardWrite(nil), h.feishu.cards...)
	for i := range cards {
		// Unescape the transport JSON once so assertions read the card's own
		// text the way Feishu receives it.
		cards[i].content = strings.ReplaceAll(cards[i].content, `\"`, `"`)
	}
	return cards
}

func deliveredCount(t *testing.T, fe *feishuFake) int {
	t.Helper()
	fe.mu.Lock()
	defer fe.mu.Unlock()
	delivered := 0
	for _, card := range fe.cards {
		if card.method == http.MethodPatch {
			delivered++
		}
	}
	return delivered
}

// cardTexts groups the delivered requests into the anchor POST and the
// PATCH bodies so each request is asserted separately.
func cardTexts(t *testing.T, cards []testCardWrite) (post string, patches []string) {
	t.Helper()
	for _, card := range cards {
		switch card.method {
		case http.MethodPost:
			if post != "" {
				t.Fatalf("unexpected second POST create: %s", card.content)
			}
			post = card.content
		case http.MethodPatch:
			patches = append(patches, card.content)
		default:
			t.Fatalf("unexpected card method %s", card.method)
		}
	}
	if post == "" || len(patches) == 0 {
		t.Fatalf("missing card requests: hasPost=%v patches=%d", post != "", len(patches))
	}
	return post, patches
}

// require asserts every fragment on every given body.
func require(t *testing.T, what string, bodies []string, want, forbidden []string) {
	t.Helper()
	joined := strings.Join(bodies, "\n---\n")
	for _, bad := range forbidden {
		if strings.Contains(joined, bad) {
			t.Fatalf("%s leaks %q:\n%s", what, bad, joined)
		}
	}
	for _, good := range want {
		if !strings.Contains(joined, good) {
			t.Fatalf("%s missing %q:\n%s", what, good, joined)
		}
	}
}

// The issue #484 replay samples: the three search commands with their actual
// arguments, carried by an old producer with absolute worktree paths.
var issue484Samples = []string{
	`bash ls -la /home/daming/work/clickvibe/apps/daemon`,
	`bash find /home/daming/work/clickvibe -name '*.go' -maxdepth 3`,
	`bash grep -rn "API_KEY = \"sk-live-abc123\"" /home/daming/work/clickvibe/apps`,
}

// TestExecutionCardAbsoluteSearchSamplesRedactedE2E replays those samples
// through run.progress to the final Feishu requests: the anchor POST stays
// clean, the PATCH masks every unproven absolute path and credential while
// keeping the tool names, options and relative operands readable.
func TestExecutionCardAbsoluteSearchSamplesRedactedE2E(t *testing.T) {
	cards := executionRedactionHarness(t, testRepo+"#484", []executionMid{{
		wantPatches: 1,
		batch: func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string)) {
			for _, sample := range issue484Samples {
				send("run.progress", daemonclient.Progress{TaskID: "t1", RunID: 8, Role: "worker",
					ActorID: "w-old", Attempt: 1, Type: "bash", Action: sample})
			}
		},
	}}, func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string)) {
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
			ActorID: "w-old", Attempt: 1, Label: "旧路径回放", StartedAt: executionScenarioNow})
	})
	post, patches := cardTexts(t, cards)
	require(t, "anchor POST", []string{post}, []string{"已派发"}, issue484Forbidden())
	require(t, "search PATCH", patches, []string{
		"查找项目文件 · ls -la [REDACTED]",
		"查找项目文件 · find [REDACTED] -name '*.go' -maxdepth 3",
		`查找项目文件 · grep -rn "[REDACTED] [REDACTED]`,
	}, issue484Forbidden())
}

func issue484Forbidden() []string {
	return []string{"/home/daming", "sk-live-abc123"}
}

// TestExecutionCardNormalizedRolesTimelineAgreeE2E covers the new normalized
// payloads with Lead, Worker and Review roles: the Issue table's three
// search samples with different targets (quoted, spaced, dotted root,
// multiple paths plus one adjacent unknown absolute root), the field-by-
// field agreement between the Worker row's latest action and its expanded
// timeline entry, and each role's latest action on the timeline.
func TestExecutionCardNormalizedRolesTimelineAgreeE2E(t *testing.T) {
	const (
		unknownRoot = "/home/unknown-root/elsewhere"
		workerLast  = `查找项目文件 · grep -rn "todo" apps/web "dir with space" [REDACTED]`
		leadLast    = `查找项目文件 · rg -n "DrawTarget" apps`
		reviewLast  = `查找项目文件 · ls apps/web/src/components`
		workerDiag  = "apps/web/vite.config.ts:42:7 error TS2304: cannot find name 'Drawer'"
	)
	cards := executionRedactionHarness(t, testRepo+"#486", []executionMid{{
		wantPatches: 2,
		batch: func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string)) {
			// The Issue table's ls/find/grep trio, with quoted and spaced
			// targets, the "." root and a diagnostic line/column suffix.
			progress("worker", "w-old", 8, `"type":"bash","action":"bash ls -la \"apps/daemon/internal/runner\""`)
			progress("worker", "w-old", 8, `"type":"bash","action":"bash ls -la \"dir with space\" ."`)
			progress("worker", "w-old", 8, `"type":"bash","action":"bash find apps/web -name '*.tsx' -maxdepth 2"`)
			progress("worker", "w-old", 8, `"type":"bash","action":"bash grep -n \"parse config\" internal/runner/runner.go:42"`)
			// Multiple paths, one of them an adjacent unknown absolute root.
			progress("worker", "w-old", 8, `"type":"bash","action":"bash grep -rn \"todo\" apps/web \"dir with space\" `+unknownRoot+`"`)
			progress("lead", "lead", 2, `"type":"bash","action":"bash rg -n \"DrawTarget\" apps"`)
			progress("reviewer", "review", 3, `"type":"bash","action":"bash ls apps/web/src/components"`)
			progress("worker", "w-old", 8, `"type":"error","action":"`+workerDiag+`"`)
		},
	}}, func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string)) {
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
			ActorID: "w-old", Attempt: 1, Label: "规范化路径", StartedAt: executionScenarioNow})
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "lead", RunID: 2,
			StartedAt: executionScenarioNow})
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "reviewer", RunID: 3,
			StartedAt: executionScenarioNow})
	})
	post, patches := cardTexts(t, cards)
	require(t, "anchor POST", []string{post}, []string{"已派发"},
		[]string{"查找项目文件", unknownRoot})
	require(t, "role PATCH", patches, []string{
		// Normalized targets arrive verbatim: quoted, spaced, "." root,
		// line/column suffix.
		`查找项目文件 · ls -la "apps/daemon/internal/runner"`,
		`查找项目文件 · ls -la "dir with space" .`,
		"查找项目文件 · find apps/web -name '*.tsx' -maxdepth 2",
		`grep -n "parse config" internal/runner/runner.go:42`,
		workerDiag,
		// The adjacent unknown absolute root is masked; the relative paths
		// next to it stay readable.
		workerLast,
		// Each role's latest action lands on the timeline under its role.
		"🧑‍✈️ Lead · " + leadLast,
		"🔍 Review · " + reviewLast,
	}, []string{unknownRoot, "[REDACTED] ", "/home/"})

	// Field-by-field: the Worker row's latest action segment is exactly the
	// timeline entry's action segment.
	patch := patches[len(patches)-1]
	workerLine := exactWorkerLine(t, patch, "规范化路径")
	timelineLine := exactTimelineLine(t, patch, "🛠️ 规范化路径")
	workerAction := segment(t, workerLine, "09:02:03 开始 · ", " · —")
	timelineAction := segment(t, timelineLine, " · 🛠️ 规范化路径 · ", `","tag`)
	if workerAction != timelineAction || timelineAction != workerDiag {
		t.Fatalf("worker row action %q / timeline action %q, want %q", workerAction, timelineAction, workerDiag)
	}
}

// exactWorkerLine returns the rendered Worker summary row whose title label
// matches.
func exactWorkerLine(t *testing.T, body, label string) string {
	t.Helper()
	for _, line := range strings.Split(body, "\\n") {
		if strings.HasPrefix(line, "🛠️ "+label+" · ") && strings.Contains(line, " 开始 · ") {
			return line
		}
	}
	t.Fatalf("no worker row for %q in:\n%s", label, body)
	return ""
}

// exactTimelineLine returns the expanded timeline entry whose actor title
// matches.
func exactTimelineLine(t *testing.T, body, title string) string {
	t.Helper()
	var found string
	for _, line := range strings.Split(body, "\\n") {
		if strings.Contains(line, " · "+title+" · ") {
			found = line // the expanded timeline keeps the latest action last
		}
	}
	if found != "" {
		return found
	}
	t.Fatalf("no timeline entry for %q in:\n%s", title, body)
	return ""
}

// segment extracts the text between two markers, failing loudly.
func segment(t *testing.T, line, before, after string) string {
	t.Helper()
	_, rest, ok := strings.Cut(line, before)
	if !ok {
		t.Fatalf("line %q lacks marker %q", line, before)
	}
	if after == "" {
		return rest
	}
	got, _, ok := strings.Cut(rest, after)
	if !ok {
		t.Fatalf("line %q lacks end marker %q", line, after)
	}
	return got
}

// TestExecutionCardFailedRunDiagnosticRedactedE2E covers a failed build/test
// phase: the header keeps the running phase, the Worker row and the timeline
// carry the same concrete cause with the file:line:column readable, every
// credential class is masked before any clip or fold with the neighbouring
// readable words intact, and a later batch proves developer identifiers
// (SHA, branch, Issue, plain PR link) and folded synthetic credentials in
// the final body.
func TestExecutionCardFailedRunDiagnosticRedactedE2E(t *testing.T) {
	const prLink = "https://github.com/octo/demo/pull/486"
	var (
		token   = "ghp_" + strings.Repeat("y", 30)
		summary = "exit 1: cannot find module at apps/web/src/app.tsx:42:7" +
			"; token " + token + " rejected; password=hunter2secret9" +
			"; Authorization: Bearer liveBearerValue77 retained cause tail"
		pem  = "-----BEGIN RSA PRIVATE KEY-----\nMIIElive\n-----END RSA PRIVATE KEY-----"
		fold = strings.ReplaceAll(`api_key = "foldHead-part\nfoldTail-part"`, "\n", "\\n")
		diag = "key material " + pem + " retained tail; " + fold + " end"
	)
	cards := executionRedactionHarness(t, testRepo+"#485", []executionMid{
		{
			wantPatches: 2,
			batch: func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string)) {
				send("run.finished", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
					ActorID: "w-old", Attempt: 1, Label: "失败诊断", Status: "failed", Summary: summary,
					StartedAt: executionScenarioNow, FinishedAt: executionScenarioNow.Add(time.Second)})
			},
		},
		{
			wantPatches: 3,
			batch: func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string)) {
				progress("lead", "lead", 2, `"type":"thinking","analysis_summary":"302506c1a6a984551a6db58ba99aec6e88af729c on feature/486-redaction #486 `+prLink+`"`)
				send("run.progress", daemonclient.Progress{TaskID: "t1", RunID: 3, Role: "reviewer",
					ActorID: "review", Attempt: 1, Type: "thinking", AnalysisSummary: diag})
			},
		},
	}, func(send func(kind string, payload any), progress func(role, actor string, runID int64, fields string)) {
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
			ActorID: "w-old", Attempt: 1, Label: "失败诊断", StartedAt: executionScenarioNow})
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "lead", RunID: 2,
			StartedAt: executionScenarioNow})
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "reviewer", RunID: 3,
			StartedAt: executionScenarioNow})
	})
	post, patches := cardTexts(t, cards)
	require(t, "anchor POST", []string{post}, []string{"已派发"},
		[]string{"未完成 ·", "cannot find module"})
	// Failure PATCH: running phase header, concrete cause, redacted credential
	// classes with the readable neighbours beside them.
	require(t, "failure PATCH", patches[1:2], []string{
		"点点正在开发中",
		"未完成 · exit 1: cannot find module at apps/web/src/app.tsx:42:7",
		"token [REDACTED] rejected",
		"; [REDACTED]; Authorization: Bearer [REDACTED]",
	}, []string{token, "hunter2secret9", "liveBearerValue77", "/home/"})
	// Later PATCH: identifiers and folded credentials, redacted before the fold.
	require(t, "identifiers PATCH", patches[2:], []string{
		"正在思考 · 302506c1a6a984551a6db58ba99aec6e88af729c on feature/486-redaction #486 " + prLink,
		"key material [REDACTED] retained tail",
		"api_key = \"[REDACTED]\" end",
	}, []string{"MIIElive", "BEGIN RSA PRIVATE KEY", "foldHead-part", "foldTail-part",
		token, "hunter2secret9", "liveBearerValue77"})

	// Field-by-field: the Worker row's failure segment is exactly the
	// timeline entry's failure segment.
	const failure = "未完成 · exit 1: cannot find module at apps/web/src/app.tsx:42:7" +
		"; token [REDACTED] rejected"
	patch := patches[1]
	workerLine := exactWorkerLine(t, patch, "失败诊断")
	timelineLine := exactTimelineLine(t, patch, "🛠️ 失败诊断")
	if !strings.Contains(workerLine, " · "+failure) || !strings.Contains(timelineLine, failure) {
		t.Fatalf("worker row %q and timeline %q disagree on %q", workerLine, timelineLine, failure)
	}
}

// TestLegacySnapshotPathRedactionRenderStable proves the legacy-replay and
// repeated-rendering defense at the render layer: a snapshot recorded by an
// older Bridge (raw absolute paths and credentials in timeline steps and
// worker rows) renders fully redacted, and rendering twice — current card
// vs the unified timeline path — yields identical safe text.
func TestLegacySnapshotPathRedactionRenderStable(t *testing.T) {
	const absolute = "/home/daming/work/clickvibe"
	token := "ghp_" + strings.Repeat("z", 30)
	card := &store.IntakeCard{Anchor: "execution-card:" + testRepo + "#288", Phase: "running",
		ExecutionSteps: []store.ExecutionStep{
			{Text: "🛠️ 旧快照 · 查找项目文件 · grep -rn \"API_KEY = \\\"sk-legacy-abc123\\\"\" " + absolute + "/apps"},
			{Text: "🛠️ 旧快照 · 读取 /home/daming/other/private/plan.md 失败 · token " + token + " rejected"},
		},
		Workers: []store.ExecutionWorker{{RunID: 8, ActorID: "w-legacy",
			Title: "🛠️ 旧快照", Status: "running",
			Activity: "查找项目文件 · ls -la " + absolute + "/internal; password=hunter2legacy88"}},
	}
	lines := cardTimeline(card)
	joined := strings.Join(lines, "\n") + "\n" + strings.Join(cardWorkerSummary(card), "\n")
	for _, forbidden := range []string{absolute, "sk-legacy-abc123", token, "hunter2legacy88"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("legacy snapshot render leaks %q:\n%s", forbidden, joined)
		}
	}
	for _, want := range []string{"grep -rn \"API_KEY = [REDACTED]\" [REDACTED]", "ls -la [REDACTED]", "[REDACTED] rejected"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("legacy snapshot render missing %q:\n%s", want, joined)
		}
	}
	// Repeated rendering of the already-safe text is a fixed point: no
	// second pass may eat retained fragments or grow the output.
	for _, line := range append([]string(nil), lines...) {
		if again := safeExecutionCardText(line); again != line {
			t.Fatalf("repeated rendering changed %q into %q", line, again)
		}
	}
}
