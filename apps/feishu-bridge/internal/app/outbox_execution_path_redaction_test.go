package app

import (
	"context"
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
// deliver their paths, options and search terms verbatim. Credential
// redaction runs before every clip or fold and covers legacy replay and
// repeated rendering.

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
// real SSE → Bridge → outbox → Feishu-fake pipeline and returns every card
// request body the fake observed for the issue's anchor, JSON-unescaped to
// the card's own text.
// executionScenarioNow anchors every scenario timestamp.
var executionScenarioNow = time.Date(2026, 12, 6, 1, 2, 3, 0, time.UTC)

func executionRedactionHarness(t *testing.T, issue string, wantPatches int, frames func(seq *int, send func(kind string, payload any), rawProgress func(fields string)), mid ...func(send func(kind string, payload any), rawProgress func(fields string))) []string {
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
	rawProgress := func(fields string) {
		t.Helper()
		seq++
		h.daemon.sse <- fmt.Sprintf("id: %d\nevent: run.progress\ndata: "+
			`{"task_id":"t1","run_id":8,"role":"worker","actor_id":"w-old","attempt":1,"ts":%q,%s}`+"\n\n",
			seq, now.Add(time.Duration(seq)*time.Second).Format(time.RFC3339), fields)
	}
	frames(&seq, send, rawProgress)
	waitFor(t, "execution SSE cursor", func() bool {
		cursor, err := h.db.Cursor(ctx, testNodeID)
		return err == nil && cursor == strconv.Itoa(seq)
	})
	advance.Store(int64(45 * time.Second))
	// Deliver the anchor first, then wait for a PATCH of the detail burst.
	h.pollOutbox(t, ctx)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		h.pollOutbox(t, ctx)
		h.feishu.mu.Lock()
		patches := 0
		for _, card := range h.feishu.cards {
			if card.method == http.MethodPatch {
				patches++
			}
		}
		h.feishu.mu.Unlock()
		if patches >= wantPatches {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, after := range mid {
		// A second frame batch after the first flush: an immediate run
		// lifecycle event would otherwise discard the coalescing window.
		after(send, rawProgress)
		waitFor(t, "post-mid SSE cursor", func() bool {
			cursor, err := h.db.Cursor(ctx, testNodeID)
			return err == nil && cursor == strconv.Itoa(seq)
		})
		advance.Add(int64(45 * time.Second))
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			h.pollOutbox(t, ctx)
			h.feishu.mu.Lock()
			patches := 0
			for _, card := range h.feishu.cards {
				if card.method == http.MethodPatch {
					patches++
				}
			}
			h.feishu.mu.Unlock()
			if patches >= wantPatches {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	h.feishu.mu.Lock()
	defer h.feishu.mu.Unlock()
	var bodies []string
	for _, card := range h.feishu.cards {
		bodies = append(bodies, strings.ReplaceAll(card.content, `\"`, `"`))
	}
	if len(bodies) == 0 {
		t.Fatalf("no card requests delivered for %s", issue)
	}
	return bodies
}

// TestExecutionCardAbsoluteSearchSamplesRedactedE2E replays the issue #484
// search samples (ls / find / grep / rg) carrying old absolute worktree
// paths through run.progress to the final Feishu PATCH request: every
// unproven absolute path arrives masked, every credential is masked even
// though the quoted assignment sits mid-command, and the tool names,
// options and relative operands of mixed commands stay readable.
func TestExecutionCardAbsoluteSearchSamplesRedactedE2E(t *testing.T) {
	const absolute = "/home/daming/work/clickvibe"
	bodies := executionRedactionHarness(t, testRepo+"#484", 1, func(seq *int, send func(kind string, payload any), rawProgress func(fields string)) {
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
			ActorID: "w-old", Attempt: 1, Label: "旧路径回放", StartedAt: executionScenarioNow})
		rawProgress(`"type":"bash","action":"bash ls -la ` + absolute + `/apps/daemon"`)
		rawProgress(`"type":"bash","action":"bash find ` + absolute + ` -name '*.go' -maxdepth 3"`)
		rawProgress(`"type":"bash","action":"bash grep -rn \"API_KEY = \\\"sk-live-abc123\\\"\" ` + absolute + `/apps"`)
		rawProgress(`"type":"bash","action":"bash rg -n 'Bearer liveBearerToken123' apps/web /tmp/private/notes.md"`)
	})
	joined := strings.Join(bodies, "\n---\n")
	for _, forbidden := range []string{absolute, "sk-live-abc123", "liveBearerToken123", "/tmp/private"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("final Feishu request leaks %q:\n%s", forbidden, joined)
		}
	}
	for _, want := range []string{
		"查找项目文件 · ls -la [REDACTED]",
		"find [REDACTED]",
		"-name '*.go' -maxdepth 3",
		`grep -rn "[REDACTED]`,
		"rg -n 'Bearer [REDACTED]' apps/web [REDACTED]",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("final Feishu request missing %q:\n%s", want, joined)
		}
	}
}

// TestExecutionCardNormalizedRelativePathsDeliveredE2E verifies that new
// normalized run.progress payloads — repo-relative search paths, "." for
// the actor root and diagnostic file:line:column references — deliver
// their paths, options and search terms verbatim to the final Feishu
// request, with the worker row and the unified timeline agreeing.
func TestExecutionCardNormalizedRelativePathsDeliveredE2E(t *testing.T) {
	bodies := executionRedactionHarness(t, testRepo+"#486", 1, func(seq *int, send func(kind string, payload any), rawProgress func(fields string)) {
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
			ActorID: "w-old", Attempt: 1, Label: "规范化路径", StartedAt: executionScenarioNow})
		rawProgress(`"type":"bash","action":"bash rg -n 'onOpenAutoFocus|Drawer' apps/web/src -A 3"`)
		rawProgress(`"type":"bash","action":"bash ls apps/daemon/internal/runner"`)
		rawProgress(`"type":"bash","action":"bash ls ."`)
		rawProgress(`"type":"bash","action":"bash grep -n \"parse config\" internal/runner/runner.go:42"`)
		rawProgress(`"type":"error","action":"apps/web/vite.config.ts:42:7 error TS2304: cannot find name 'Drawer'"`)
	})
	joined := strings.Join(bodies, "\n---\n")
	for _, want := range []string{
		"查找项目文件 · rg -n 'onOpenAutoFocus|Drawer' apps/web/src -A 3",
		"ls apps/daemon/internal/runner",
		"查找项目文件 · ls .",
		`grep -n "parse config" internal/runner/runner.go:42`,
		"apps/web/vite.config.ts:42:7 error TS2304: cannot find name 'Drawer'",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("final Feishu request missing normalized detail %q:\n%s", want, joined)
		}
	}
	for _, forbidden := range []string{"[REDACTED]", "/home/"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("normalized payload over-redacted with %q:\n%s", forbidden, joined)
		}
	}
}

// TestExecutionCardFailedRunDiagnosticRedactedE2E covers a failed build/test
// phase: the file:line:column cause stays readable without an absolute
// prefix, and every credential class in the summary (token, password,
// Authorization header, Cookie, PEM) is masked before any clip or fold,
// with nearby safe fragments retained. The worker row and the timeline
// carry the same redacted cause.
func TestExecutionCardFailedRunDiagnosticRedactedE2E(t *testing.T) {
	token := "ghp_" + strings.Repeat("y", 30)
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKlivepemMaterial\n-----END RSA PRIVATE KEY-----"
	summary := "exit 1: cannot find module at apps/web/src/app.tsx:42:7" +
		"; token " + token + " rejected; password=hunter2secret9" +
		"; Authorization: Bearer liveBearerValue77; Cookie: session=liveCookieValue88 retained tail"
	bodies := executionRedactionHarness(t, testRepo+"#485", 2, func(seq *int, send func(kind string, payload any), rawProgress func(fields string)) {
		send("run.started", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
			ActorID: "w-old", Attempt: 1, Label: "失败诊断", StartedAt: executionScenarioNow})
		// A stderr diagnostic carries a folded PEM block; redaction must run
		// before the fold so no key material survives the flatten, and the
		// safe fragments stay readable.
		rawProgress(`"type":"error","action":"key material ` +
			strings.ReplaceAll(pem, "\n", "\\n") + ` retained tail"`)
	}, func(send func(kind string, payload any), rawProgress func(fields string)) {
		send("run.finished", daemonclient.RunLifecycle{TaskID: "t1", Role: "worker", RunID: 8,
			ActorID: "w-old", Attempt: 1, Label: "失败诊断", Status: "failed", Summary: summary,
			StartedAt: executionScenarioNow, FinishedAt: executionScenarioNow.Add(time.Second)})
	})
	joined := strings.Join(bodies, "\n---\n")
	for _, forbidden := range []string{token, "hunter2secret9", "liveBearerValue77", "liveCookieValue88",
		"MIIEpAIBAAKlivepemMaterial", "BEGIN RSA PRIVATE KEY", "/home/"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("final Feishu request leaks %q:\n%s", forbidden, joined)
		}
	}
	for _, want := range []string{"apps/web/src/app.tsx:42:7", "未完成", "[REDACTED]",
		"key material [REDACTED] retained tail"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("final Feishu request missing %q:\n%s", want, joined)
		}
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
	for _, want := range []string{"grep -rn \"API_KEY = [REDACTED] [REDACTED]", "ls -la [REDACTED]", "[REDACTED] rejected"} {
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
