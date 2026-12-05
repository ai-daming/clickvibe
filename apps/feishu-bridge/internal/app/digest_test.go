package app

// Offline dispatch tests for the scheduled attention digest (issue #242):
// local httptest servers stand in for Feishu and the daemon nodes, and the
// scheduler runs on a FIXED injected clock (never wall time), so tests that
// touch window boundaries — including a real clock change between the card
// POST and the fallback gate — are deterministic. The full flow runs
// end-to-end without any external write: insert-once claim, single gated
// POST per write, refusal-only distinct-UUID text fallback in the same call,
// and permanent suppression of every uncertain outcome.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// digestFixtureClock is the fixed test clock: 2026-06-08 10:30 Asia/Shanghai
// (a Monday morning comfortably inside the always-on test window). A test
// that touches midnight or a window boundary moves this clock explicitly;
// nothing reads wall time.
var digestFixtureClock = time.Date(2026, 6, 8, 10, 30, 0, 0, time.FixedZone("Asia/Shanghai", 8*3600))

// digestWindowConfig is an always-active reminder policy: every day is a
// working day and the window spans the local day from 00:01, so any fixture
// instant after 00:01 sits inside the same dispatch window.
func digestWindowConfig(minAgeMinutes int) string {
	return digestWindowConfigTriggers(minAgeMinutes, `["00:01"]`)
}

func digestWindowConfigTriggers(minAgeMinutes int, triggers string) string {
	return fmt.Sprintf(`{"enabled": true, "timezone": "Asia/Shanghai",
		"workdays": [1,2,3,4,5,6,7],
		"window_start": "00:01", "window_end": "23:59",
		"trigger_times": %s,
		"min_age_minutes": %d}`, triggers, minAgeMinutes)
}

// digestCreate is one recorded Feishu create POST.
type digestCreate struct{ uuid, msgType, content string }

// digestFeishu records create POSTs and answers per configured script.
type digestFeishu struct {
	mu       sync.Mutex
	creates  []digestCreate
	statuses []int // per POST index; 0 = success
	codes    []int
	reset    string
	// onPost, when set, runs after a POST is recorded and before the
	// response is written — the hook tests use to move the fixture clock
	// between the card POST and the fallback gate.
	onPost func(index int)
	srv    *httptest.Server
}

func (f *digestFeishu) record(c digestCreate) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, c)
	return len(f.creates) - 1
}

func (f *digestFeishu) posts() []digestCreate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]digestCreate(nil), f.creates...)
}

func newDigestFeishu(t *testing.T, onPost func(index int)) *digestFeishu {
	t.Helper()
	f := &digestFeishu{onPost: onPost}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"digest-test-token","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			t.Error(err)
			return
		}
		var body struct {
			MsgType string `json:"msg_type"`
			Content string `json:"content"`
			UUID    string `json:"uuid"`
		}
		_ = json.Unmarshal(raw, &body)
		index := f.record(digestCreate{body.UUID, body.MsgType, body.Content})
		f.mu.Lock()
		var status, code int
		if index < len(f.statuses) {
			status, code = f.statuses[index], f.codes[index]
		}
		reset := f.reset
		hook := f.onPost
		f.mu.Unlock()
		if hook != nil {
			hook(index)
		}
		w.Header().Set("Content-Type", "application/json")
		if status == http.StatusTooManyRequests {
			w.Header().Set("x-ogw-ratelimit-reset", reset)
		}
		if status == 0 {
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":"om_digest_%d","thread_id":"omt_digest_%d"}}`, index+1, index+1)
			return
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"code":%d,"msg":"private"}`, code)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// digestDaemon serves one node's snapshot and per-task details.
type digestDaemon struct {
	name string
	mu   sync.Mutex
	// snapshotDelay holds each snapshot GET before answering, so tests can
	// pin that slow nodes are read in parallel and cannot serialize healthy
	// routes.
	snapshotDelay  time.Duration
	beforeSnapshot func(context.Context)
	beforeDetail   func(context.Context)
	snapshot       string
	details        map[string]string
	// snapshotStatus 0 = success; anything else fails the whole node.
	snapshotStatus int
	// failDetails marks task ids whose detail GET fails with that status.
	failDetails  map[string]int
	snapshotsGET int
	srv          *httptest.Server
}

func newDigestDaemon(t *testing.T, name string) *digestDaemon {
	t.Helper()
	d := &digestDaemon{name: name, details: map[string]string{}, failDetails: map[string]int{}}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/node/info":
			fmt.Fprintf(w, `{"node_id":%q,"healthy":true,"repos":["octo/demo","other/repo"]}`, d.name)
		case r.URL.Path == "/api/v1/tasks":
			d.mu.Lock()
			status, snapshot, delay, gets := d.snapshotStatus, d.snapshot, d.snapshotDelay, d.snapshotsGET
			beforeSnapshot := d.beforeSnapshot
			d.snapshotsGET = gets + 1
			d.mu.Unlock()
			if beforeSnapshot != nil {
				beforeSnapshot(r.Context())
			}
			if delay > 0 {
				time.Sleep(delay)
			}
			if status != 0 {
				w.WriteHeader(status)
				// A misbehaving daemon echoes its own token back; the client
				// must redact it in every surfaced diagnostic.
				fmt.Fprintf(w, `{"error":{"code":"http_error","message":"upstream auth failed with %s"}}`, "daemon-token-"+d.name)
				return
			}
			fmt.Fprint(w, snapshot)
		case strings.HasPrefix(r.URL.Path, "/api/v1/tasks/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
			d.mu.Lock()
			fail, detail, beforeDetail := d.failDetails[id], d.details[id], d.beforeDetail
			d.mu.Unlock()
			if beforeDetail != nil {
				beforeDetail(r.Context())
			}
			if fail != 0 {
				w.WriteHeader(fail)
				fmt.Fprintf(w, `{"error":{"code":"boom","message":"detail exploded with %s"}}`, "daemon-token-"+d.name)
				return
			}
			if detail == "" {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":"not_found","message":"missing"}}`)
				return
			}
			fmt.Fprint(w, detail)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

// digestLog captures structured log lines for redaction assertions.
type digestLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *digestLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(p)
	return len(p), nil
}

func (l *digestLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newDigestLogger() (*slog.Logger, *digestLog) {
	capture := &digestLog{}
	logger := slog.New(slog.NewTextHandler(capture, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return logger, capture
}

// digestRouteSpec is one route row of the digest test config.
type digestRouteSpec struct{ chatID, repo string }

// digestEnv assembles one offline digest world on the fixed fixture clock.
type digestEnv struct {
	fe      *digestFeishu
	daemons map[string]*digestDaemon
	cfg     config.Config
	db      *store.Store
	app     *App
	sched   *digestSchedule
	log     *digestLog

	clockMu     sync.Mutex
	clock       time.Time
	clockScript []time.Time // non-empty: popped per clock read, last sticks
}

func newDigestEnv(t *testing.T, reminder string, routes []digestRouteSpec, daemonNames []string) *digestEnv {
	t.Helper()
	env := &digestEnv{clock: digestFixtureClock}
	fe := newDigestFeishu(t, nil)
	env.fe = fe
	daemons := make(map[string]*digestDaemon, len(daemonNames))
	urls := make(map[string]string, len(daemonNames))
	for _, name := range daemonNames {
		da := newDigestDaemon(t, name)
		daemons[name] = da
		urls[name] = da.srv.URL
	}
	env.daemons = daemons
	var routesJSON strings.Builder
	for i, r := range routes {
		if i > 0 {
			routesJSON.WriteString(",")
		}
		fmt.Fprintf(&routesJSON, `{"bot": "main-bot", "chat_id": %q, "repo": %q,
			"gh_config_dir": "/tmp/gh-%d", "notify_mode": "compact",
			"merge_approvers": ["%s"]}`, r.chatID, r.repo, i, digestApprover)
	}
	raw := fmt.Sprintf(`{
		"database": %q,
		"bots": {"main-bot": {"app_id": "cli_digest", "app_secret_env": "DIGEST_BOT_SECRET",
		         "open_id": "ou_bot", "domain": %q}},
		"daemons": [%s],
		"routes": [%s],
		"attention_reminder": %s
	}`,
		filepath.ToSlash(filepath.Join(t.TempDir(), "bridge.sqlite")), fe.srv.URL,
		daemonEntries(urls), routesJSON.String(), reminder)
	t.Setenv("DIGEST_BOT_SECRET", "s")
	t.Setenv("DIGEST_DAEMON_TOKEN_1", "daemon-token-node1")
	t.Setenv("DIGEST_DAEMON_TOKEN_2", "daemon-token-node2")
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse digest config: %v", err)
	}
	cfg, err = cfg.ResolveSecrets()
	if err != nil {
		t.Fatalf("resolve secrets: %v", err)
	}
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	logger, capture := newDigestLogger()
	bots := map[string]*feishu.Client{
		"main-bot": feishu.New(feishu.Options{
			AppID: "cli_digest", AppSecret: "s", Domain: fe.srv.URL,
			OpenID: "ou_bot", HTTPClient: fe.srv.Client(),
		}),
	}
	nodes := make(map[string]*daemonclient.Client, len(daemons))
	for name, da := range daemons {
		nodes[name] = daemonclient.New(name, da.srv.URL, "daemon-token-"+name, nil)
	}
	routing := make(map[string]*daemonclient.Client, len(routes))
	for _, r := range routes {
		if strings.HasPrefix(r.repo, "other/") {
			routing[strings.ToLower(r.repo)] = nodes["node2"]
			continue
		}
		routing[strings.ToLower(r.repo)] = nodes["node1"]
	}
	env.cfg, env.db, env.log = cfg, db, capture
	env.app = &App{
		Config: &cfg, Store: db, Bots: bots, Nodes: nodes, Routing: routing,
		Logger: logger, nowFn: env.clockNow,
	}
	sched, err := newDigestSchedule(*cfg.AttentionReminder)
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	env.sched = sched
	return env
}

func daemonEntries(urls map[string]string) string {
	var out []string
	for _, name := range []string{"node1", "node2"} {
		if url, ok := urls[name]; ok {
			out = append(out, fmt.Sprintf(`{"node_id": %q, "base_url": %q, "token_env": "DIGEST_DAEMON_TOKEN_%s"}`,
				name, url, strings.TrimPrefix(name, "node")))
		}
	}
	return strings.Join(out, ",")
}

// clockNow is the injected scheduler clock: scripted instants are consumed
// one per read (the last one sticks), otherwise the fixed clock returns.
func (e *digestEnv) clockNow() time.Time {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	if len(e.clockScript) > 0 {
		e.clock = e.clockScript[0]
		e.clockScript = e.clockScript[1:]
	}
	return e.clock
}

// setClock moves the fixture clock for every later read.
func (e *digestEnv) setClock(t time.Time) {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	e.clock, e.clockScript = t, nil
}

// scriptClock pins the instants consumed by the next clock reads; the last
// instant sticks.
func (e *digestEnv) scriptClock(instants ...time.Time) {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	e.clockScript = append([]time.Time(nil), instants...)
}

// quietClock is a silent wall minute of the fixture day (00:00:30 is before
// the always-on window start of 00:01).
func quietClock() time.Time {
	return time.Date(2026, 6, 8, 0, 0, 30, 0, digestFixtureClock.Location())
}

// laterWindowClock is 13:00 of the fixture day — inside the second trigger's
// window for a two-trigger policy.
func laterWindowClock() time.Time {
	return time.Date(2026, 6, 8, 13, 0, 0, 0, digestFixtureClock.Location())
}

func (e *digestEnv) pass(t *testing.T) {
	t.Helper()
	e.app.digestPassAt(context.Background(), e.sched)
}

// windowKey derives the deterministic claim key for the window active at
// `at`, plus the idempotency-key string behind its Feishu UUID. The
// reference clock is explicit so assertions stay correct even when the
// fixture clock has been scripted elsewhere.
func (e *digestEnv) windowKey(t *testing.T, chatID, repo string, at time.Time) (store.DigestKey, string) {
	t.Helper()
	win, ok := e.sched.activeWindow(at)
	if !ok {
		t.Fatal("digest window must be active for the always-on test policy")
	}
	key := store.DigestKey{Bot: "main-bot", ChatID: chatID, Repo: strings.ToLower(repo), WindowStart: win.identity()}
	return key, digestUUIDKey(key)
}

func (e *digestEnv) claimed(t *testing.T, key store.DigestKey) bool {
	t.Helper()
	exists, err := e.db.DigestClaimExists(context.Background(), key)
	if err != nil {
		t.Fatalf("claim lookup: %v", err)
	}
	return exists
}

// digestExpectedUUID derives the Feishu client UUID the transport hashes
// from an idempotency key (SHA-256 hex, truncated to 50 chars).
func digestExpectedUUID(idempotencyKey string) string {
	sum := sha256.Sum256([]byte(idempotencyKey))
	return hex.EncodeToString(sum[:])[:50]
}

// digestAttentionJSON renders one open attention payload.
func digestAttentionJSON(id int64, taskID, kind string, createdAt time.Time) string {
	return fmt.Sprintf(`{"id":%d,"task_id":%q,"kind":%q,"revision":5,"prompt_text":"需要确认","status":"open","created_at":%q}`,
		id, taskID, kind, createdAt.UTC().Format(time.RFC3339))
}

// digestTaskJSON renders one task for snapshot and detail payloads.
func digestTaskJSON(id, issueKey, repo, state, prURL string, issueNumber int, depends []string) string {
	dependsJSON, _ := json.Marshal(depends)
	return fmt.Sprintf(`{"id":%q,"issue_key":%q,"repo":%q,"title":"摘要任务","state":%q,"pr_url":%q,
		"issue_number":%d,"review_rounds":1,"revision":9,"created_at":"2025-01-01T00:00:00Z",
		"updated_at":"2025-01-01T00:00:00Z","depends_on":%s,"steering":[]}`,
		id, issueKey, repo, state, prURL, issueNumber, dependsJSON)
}

func digestDetailJSON(taskJSON, attentionJSON string) string {
	return fmt.Sprintf(`%s,"attention":%s,"runs":[]}`, strings.TrimSuffix(taskJSON, "}"), attentionJSON)
}

func digestSnapshotJSON(tasks ...string) string {
	return `{"tasks":[` + strings.Join(tasks, ",") + `],"stream_cursor":"0"}`
}

func seedDigestBinding(t *testing.T, db *store.Store, issueKey, bot, chatID, requester, taskID, nodeID string) {
	t.Helper()
	// The production reserve path: canonicalizes the key, binds bot/chat and
	// requester, and enqueues the (never-polled) root notification. The
	// task/node binding may be empty (externally discovered issue) or point
	// at the live task/node.
	_, err := db.ReserveExternalBinding(context.Background(), store.Binding{
		IssueKey: issueKey, DaemonNodeID: nodeID, TaskID: taskID,
		Bot: bot, ChatID: chatID, RootMessageID: "om_root_" + strings.ReplaceAll(issueKey, "#", "_"),
		RequesterOpenID: requester,
	}, store.Outbox{Key: "digest-test:notify:" + issueKey})
	if err != nil {
		t.Fatalf("seed binding: %v", err)
	}
}

const (
	digestChat             = "oc_digest_chat"
	digestRepo             = "octo/demo"
	digestApprover         = "ou_0123456789abcdef0123456789abcdef"
	digestRequester        = "ou_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestForeignRequester = "ou_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func digestBlockedTask(created time.Time, state, kind string) (task, detail string) {
	taskJSON := digestTaskJSON("t1", digestRepo+"#242", digestRepo, state, "", 242, nil)
	attention := digestAttentionJSON(31, "t1", kind, created)
	return taskJSON, digestDetailJSON(taskJSON, attention)
}

// digestCardElementTexts decodes a dispatched card payload's markdown
// elements.
func digestCardElementTexts(t *testing.T, payload string) []string {
	t.Helper()
	var card struct {
		Schema string `json:"schema"`
		Body   struct {
			Elements []struct {
				Tag     string `json:"tag"`
				Content string `json:"content"`
			} `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(payload), &card); err != nil {
		t.Fatalf("card payload invalid: %v", err)
	}
	if card.Schema != "2.0" {
		t.Fatalf("schema=%v", card.Schema)
	}
	var texts []string
	for _, el := range card.Body.Elements {
		if el.Tag == "markdown" {
			texts = append(texts, el.Content)
		}
	}
	return texts
}

func digestCardText(t *testing.T, payload string) string {
	t.Helper()
	return strings.Join(digestCardElementTexts(t, payload), "\n")
}

// TestDigestDispatchHappyPathAndWindowDedupe pins the golden path: one
// bounded scan, one insert-once claim, one interactive create POST per
// bot/chat/repo/window with a stable UUID, both safe links, the zero and
// non-zero downstream counts, the scoped requester mention and the closing
// task/topic direction; the second pass of the same window never writes
// again.
func TestDigestDispatchHappyPathAndWindowDedupe(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	// #242: no dependents (count 0), PR from the matching repo.
	blocked := digestTaskJSON("t1", digestRepo+"#242", digestRepo, "needs_input",
		"https://github.com/octo/demo/pull/311", 242, nil)
	blockedDetail := digestDetailJSON(blocked, digestAttentionJSON(31, "t1", "needs_input", created))
	// #250: two distinct dependents, including one from another repository.
	mergeTask := digestTaskJSON("t2", digestRepo+"#250", digestRepo, "ready_to_merge", "", 250, nil)
	mergeDetail := digestDetailJSON(mergeTask, digestAttentionJSON(33, "t2", "ready_to_merge", created))
	dependent1 := digestTaskJSON("d1", digestRepo+"#300", digestRepo, "waiting_deps", "", 300, []string{digestRepo + "#250"})
	dependent2 := digestTaskJSON("d2", "other/repo#7", "other/repo", "waiting_deps", "", 7, []string{"octo/demo#250"})
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(blocked, mergeTask, dependent1, dependent2)
	env.daemons["node1"].details["t1"] = blockedDetail
	env.daemons["node1"].details["t2"] = mergeDetail
	env.daemons["node1"].mu.Unlock()
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")

	env.pass(t)

	posts := env.fe.posts()
	if len(posts) != 1 {
		t.Fatalf("creates=%d want 1:\n%+v", len(posts), posts)
	}
	if posts[0].msgType != "interactive" {
		t.Fatalf("msg_type=%q want interactive", posts[0].msgType)
	}
	_, wantKey := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if posts[0].uuid != digestExpectedUUID(wantKey) {
		t.Fatalf("uuid=%q is not the stable window hash", posts[0].uuid)
	}
	content := digestCardText(t, posts[0].content)
	for _, want := range []string{
		"octo/demo#242", "等待输入",
		"[查看 Issue](https://github.com/octo/demo/issues/242)",
		"[查看 PR](https://github.com/octo/demo/pull/311)",
		"octo/demo#250", "待批准合并", "下游 2 个",
		"<at id=" + digestRequester + ">", "<at id=" + digestApprover + ">",
		"待人工介入汇总 · 2 项", feishu.DigestFooter,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("card content lost %q:\n%s", want, content)
		}
	}
	// Zero counts render too, and no mutation commands appear anywhere.
	if !strings.Contains(content, "octo/demo#242 · 等待输入 · 滞留 2小时00分 · 下游 0 个") &&
		!strings.Contains(content, "下游 0 个") {
		t.Fatalf("zero downstream count missing:\n%s", content)
	}
	for _, forbidden := range []string{"approve_merge", "/resolve-unmerged"} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("digest carries a mutation hint %q:\n%s", forbidden, content)
		}
	}
	key, _ := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if !env.claimed(t, key) {
		t.Fatal("window claim missing after dispatch")
	}

	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 1 {
		t.Fatalf("second pass re-sent: creates=%d", len(posts))
	}
}

// TestDigestCardRejectedThenDistinctTextUUID pins the confirmed-rejection
// path: exactly one text fallback POST in the same call with a UUID distinct
// from the refused card, carrying the rows, both links and the direction;
// then the claim suppresses every later pass.
func TestDigestCardRejectedThenDistinctTextUUID(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")
	env.fe.mu.Lock()
	env.fe.statuses = []int{400} // first (card) POST definitively refused
	env.fe.codes = []int{230001}
	env.fe.mu.Unlock()

	env.pass(t)

	posts := env.fe.posts()
	if len(posts) != 2 || posts[0].msgType != "interactive" || posts[1].msgType != "text" {
		t.Fatalf("creates=%+v", posts)
	}
	if posts[0].uuid == posts[1].uuid {
		t.Fatal("text fallback must carry a distinct UUID")
	}
	_, cardKey := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if posts[0].uuid != digestExpectedUUID(cardKey) {
		t.Fatalf("card uuid=%q", posts[0].uuid)
	}
	if posts[1].uuid != digestExpectedUUID(cardKey+"/text-fallback") {
		t.Fatalf("text uuid=%q", posts[1].uuid)
	}
	var text struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(posts[1].content), &text); err != nil {
		t.Fatalf("text content invalid: %v", err)
	}
	for _, want := range []string{"octo/demo#242", "等待输入", "下游 0 个",
		"https://github.com/octo/demo/issues/242",
		"<at user_id=\"" + digestRequester + "\">", feishu.DigestFooter} {
		if !strings.Contains(text.Text, want) {
			t.Fatalf("text fallback lost %q:\n%s", want, text.Text)
		}
	}
	key, _ := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if !env.claimed(t, key) {
		t.Fatal("window claim missing after fallback")
	}
	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 2 {
		t.Fatalf("later pass re-sent: creates=%d", len(posts))
	}
}

// TestDigestClockChangeAfterCardPostSuppressesFallback pins the actual clock
// change between the card POST and the fallback gate: the fixture clock
// moves to a quiet minute while the card POST is in flight (Feishu then
// refuses it), and the fallback gate's window recheck suppresses the text —
// the physical POST is restricted to its own active window.
func TestDigestClockChangeAfterCardPostSuppressesFallback(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")
	env.fe.mu.Lock()
	env.fe.statuses = []int{400}
	env.fe.codes = []int{230001}
	// The clock actually changes while the card POST is being answered.
	env.fe.onPost = func(int) { env.setClock(quietClock()) }
	env.fe.mu.Unlock()

	env.pass(t)

	posts := env.fe.posts()
	if len(posts) != 1 || posts[0].msgType != "interactive" {
		t.Fatalf("creates=%+v — the fallback must not POST after the clock change", posts)
	}
	key, _ := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if !env.claimed(t, key) {
		t.Fatal("window claim missing")
	}
	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 1 {
		t.Fatalf("later pass re-sent: creates=%d", len(posts))
	}
}

// TestDigestClockChangeAtCardGateSuppressesPost pins the recheck after
// claiming: the clock moves from the first trigger's window into a later
// trigger's window between the pass start and the card gate — the POST must
// never go out, and the claim suppresses the window from then on.
func TestDigestClockChangeAtCardGateSuppressesPost(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfigTriggers(60, `["00:01", "12:00"]`),
		[]digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()

	// Keep the pass start and first gate check in the
	// original window, then advance the clock after the claim.
	env.scriptClock(digestFixtureClock, digestFixtureClock, laterWindowClock())
	env.pass(t)

	if posts := env.fe.posts(); len(posts) != 0 {
		t.Fatalf("creates=%d — a POST outside its own window must never fire", len(posts))
	}
	key, _ := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if !env.claimed(t, key) {
		t.Fatal("the failed recheck must leave the claim in place")
	}
	// And the window stays suppressed on later passes.
	env.setClock(digestFixtureClock)
	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 0 {
		t.Fatalf("suppressed window re-sent: creates=%d", len(posts))
	}
}

// TestDigestUncertainOutcomeSuppressesForever pins that an ambiguous card
// acknowledgement leaves the claim in place: no text fallback, and no later
// pass ever dispatches that window again.
func TestDigestUncertainOutcomeSuppressesForever(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	env.fe.mu.Lock()
	env.fe.statuses = []int{502}
	env.fe.codes = []int{99991679}
	env.fe.mu.Unlock()

	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 1 {
		t.Fatalf("creates=%d want exactly the ambiguous card POST", len(posts))
	}
	key, _ := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if !env.claimed(t, key) {
		t.Fatal("claim missing after uncertain outcome")
	}
	env.pass(t)
	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 1 {
		t.Fatalf("suppressed window replayed: creates=%d", len(posts))
	}
}

// TestDigestRestartedClaimSuppressesWithoutWrite pins restart safety: a
// window claimed by a previous process (crashed before or after its POST) is
// never dispatched, never fallen back to text.
func TestDigestRestartedClaimSuppressesWithoutWrite(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	key, _ := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if first, err := env.db.ClaimDigest(context.Background(), key); err != nil || !first {
		t.Fatalf("seed claim: first=%v err=%v", first, err)
	}
	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 0 {
		t.Fatalf("claimed window dispatched: creates=%d", len(posts))
	}
}

// TestDigestThrottleSuppressesWindow pins the throttle handling: a confirmed
// throttle is not a delivery and grants no fallback or retry — the claim
// stays and the window is spent.
func TestDigestThrottleSuppressesWindow(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	env.fe.mu.Lock()
	env.fe.statuses = []int{429}
	env.fe.codes = []int{99991400}
	env.fe.reset = "3600"
	env.fe.mu.Unlock()

	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 1 {
		t.Fatalf("creates=%d", len(posts))
	}
	key, _ := env.windowKey(t, digestChat, digestRepo, digestFixtureClock)
	if !env.claimed(t, key) {
		t.Fatal("claim missing after throttle")
	}
	env.pass(t)
	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 1 {
		t.Fatalf("throttled window retried: creates=%d", len(posts))
	}
}

// TestDigestDaemonFailureIsolatedAndRedacted pins failure isolation across
// routes: one node failing its snapshot only removes that node, the other
// route's digest still ships, and every diagnostic is a single redacted line
// that never echoes the daemon token.
func TestDigestDaemonFailureIsolatedAndRedacted(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60),
		[]digestRouteSpec{{digestChat, digestRepo}, {"oc_other_chat", "other/repo"}},
		[]string{"node1", "node2"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")
	env.daemons["node2"].mu.Lock()
	env.daemons["node2"].snapshotStatus = http.StatusUnauthorized
	env.daemons["node2"].mu.Unlock()
	otherTask := digestTaskJSON("t9", "other/repo#7", "other/repo", "needs_input", "", 7, nil)
	otherDetail := digestDetailJSON(otherTask, digestAttentionJSON(9, "t9", "needs_input", created))
	env.daemons["node2"].mu.Lock()
	env.daemons["node2"].details["t9"] = otherDetail
	env.daemons["node2"].mu.Unlock()
	seedDigestBinding(t, env.db, "other/repo#7", "main-bot", "oc_other_chat", digestRequester, "t9", "node2")

	env.pass(t)

	posts := env.fe.posts()
	if len(posts) != 1 || !strings.Contains(posts[0].content, "octo/demo#242") {
		t.Fatalf("healthy route must still ship one digest: %+v", posts)
	}
	logs := env.log.text()
	if !strings.Contains(logs, "digest snapshot failed") || !strings.Contains(logs, "node2") {
		t.Fatalf("failure not logged with the node id:\n%s", logs)
	}
	if strings.Contains(logs, "daemon-token-node2") {
		t.Fatalf("daemon token leaked into diagnostics:\n%s", logs)
	}
	if strings.ContainsAny(logs, "\r") {
		t.Fatalf("diagnostics must stay single-line:\n%s", logs)
	}
}

// TestDigestSlowNodesReadInParallel requires both snapshot requests to
// reach their handlers before either handler returns a response.
func TestDigestSlowNodesReadInParallel(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60),
		[]digestRouteSpec{{digestChat, digestRepo}, {"oc_other_chat", "other/repo"}},
		[]string{"node1", "node2"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	waitForRelease := func(ctx context.Context) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].beforeSnapshot = waitForRelease
	env.daemons["node1"].mu.Unlock()
	otherTask := digestTaskJSON("t9", "other/repo#7", "other/repo", "needs_input", "", 7, nil)
	otherDetail := digestDetailJSON(otherTask, digestAttentionJSON(9, "t9", "needs_input", created))
	env.daemons["node2"].mu.Lock()
	env.daemons["node2"].snapshot = digestSnapshotJSON(otherTask)
	env.daemons["node2"].details["t9"] = otherDetail
	env.daemons["node2"].beforeSnapshot = waitForRelease
	env.daemons["node2"].mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.app.digestPassAt(ctx, env.sched)
	}()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			close(release)
			<-done
			t.Fatal("both snapshot requests must start before either response")
		}
	}
	close(release)
	<-done
	if posts := env.fe.posts(); len(posts) != 2 {
		t.Fatalf("both routes must ship: creates=%d", len(posts))
	}
}

func TestDigestSlowDetailDoesNotHoldHealthyRoute(t *testing.T) {
	release := make(chan struct{})
	env := newDigestEnv(t, digestWindowConfig(60),
		[]digestRouteSpec{{digestChat, digestRepo}, {"oc_other_chat", "other/repo"}},
		[]string{"node1", "node2"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	slowTask, _ := digestBlockedTask(created, "needs_input", "needs_input")
	slow := env.daemons["node1"]
	slow.mu.Lock()
	slow.snapshot = digestSnapshotJSON(slowTask)
	slow.failDetails["t1"] = http.StatusBadGateway
	slow.beforeDetail = func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	slow.mu.Unlock()

	healthyTask := digestTaskJSON("t9", "other/repo#7", "other/repo", "needs_input", "", 7, nil)
	healthy := env.daemons["node2"]
	healthy.mu.Lock()
	healthy.snapshot = digestSnapshotJSON(healthyTask)
	healthy.details["t9"] = digestDetailJSON(healthyTask, digestAttentionJSON(9, "t9", "needs_input", created))
	healthy.mu.Unlock()
	env.fe.mu.Lock()
	env.fe.onPost = func(int) { close(release) }
	env.fe.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	env.app.digestPassAt(ctx, env.sched)
	if posts := env.fe.posts(); len(posts) != 1 || !strings.Contains(posts[0].content, "other/repo#7") {
		t.Fatalf("healthy route could not deliver while the other route was waiting: %+v", posts)
	}
}

// TestDigestDetailFailurePartialDisclosures pins the bounded detail reads
// and the two distinct disclosures: a failing detail GET skips that task and
// yields the task-details-incomplete notice, separate from the snapshot node
// visibility notice — both appear when both apply.
func TestDigestDetailFailurePartialDisclosures(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60),
		[]digestRouteSpec{{digestChat, digestRepo}, {"oc_other_chat", "other/repo"}},
		[]string{"node1", "node2"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task1, detail1 := digestBlockedTask(created, "needs_input", "needs_input")
	task2 := digestTaskJSON("t2", digestRepo+"#243", digestRepo, "reconcile", "", 243, nil)
	detail2 := digestDetailJSON(task2, digestAttentionJSON(32, "t2", "reconcile_required", created))
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task1, task2)
	env.daemons["node1"].details["t1"] = detail1
	env.daemons["node1"].details["t2"] = detail2
	env.daemons["node1"].failDetails["t2"] = http.StatusInternalServerError
	env.daemons["node1"].mu.Unlock()
	// node2 fails its snapshot: node visibility must be disclosed too.
	env.daemons["node2"].mu.Lock()
	env.daemons["node2"].snapshotStatus = http.StatusInternalServerError
	env.daemons["node2"].mu.Unlock()
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")

	env.pass(t)
	posts := env.fe.posts()
	if len(posts) != 1 {
		t.Fatalf("creates=%d", len(posts))
	}
	content := digestCardText(t, posts[0].content)
	if strings.Contains(content, "#243") {
		t.Fatal("unconfirmed task must not be listed")
	}
	for _, want := range []string{
		"octo/demo#242",
		"任务明细核对不完整（1 个任务未能逐项核对）",
		"部分 daemon 节点不可见（1 个）",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("digest lost %q:\n%s", want, content)
		}
	}
	logs := env.log.text()
	if !strings.Contains(logs, "digest detail failed") {
		t.Fatalf("detail failure not logged:\n%s", logs)
	}
	if strings.Contains(logs, "daemon-token-node1") {
		t.Fatalf("daemon token leaked into diagnostics:\n%s", logs)
	}
}

// TestDigestMinAgeFilters pins the minimum-age gate against the live
// attention CreatedAt: a fresh attention is not listed, an aged one is.
func TestDigestMinAgeFilters(t *testing.T) {
	created := digestFixtureClock.Add(-30 * time.Minute)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	run := func(minAge int) []digestCreate {
		env := newDigestEnv(t, digestWindowConfig(minAge), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
		env.daemons["node1"].mu.Lock()
		env.daemons["node1"].snapshot = digestSnapshotJSON(task)
		env.daemons["node1"].details["t1"] = detail
		env.daemons["node1"].mu.Unlock()
		seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")
		env.pass(t)
		return env.fe.posts()
	}
	if posts := run(60); len(posts) != 0 {
		t.Fatalf("fresh attention must stay quiet: creates=%d", len(posts))
	}
	if posts := run(15); len(posts) != 1 || !strings.Contains(posts[0].content, "octo/demo#242") {
		t.Fatalf("aged attention must ship: %+v", posts)
	}
}

// TestDigestMentionsPerItemFallbackAndInjection pins mention sourcing: the
// requester of a binding that matches bot/chat/repo (and the bound task/node
// when populated) is mentioned; approvals always page the route approvers;
// an item that resolves no valid requester falls back to the approvers for
// that item; invalid open ids and foreign-chat bindings never leak; and no
// untrusted material ever becomes native at-markup.
func TestDigestMentionsPerItemFallbackAndInjection(t *testing.T) {
	created := digestFixtureClock.Add(-2 * time.Hour)
	needsTask, needsDetail := digestBlockedTask(created, "needs_input", "needs_input")
	mergeTask := digestTaskJSON("t2", digestRepo+"#250", digestRepo, "ready_to_merge",
		"", 250, nil)
	mergeDetail := digestDetailJSON(mergeTask, digestAttentionJSON(33, "t2", "ready_to_merge", created))
	foreignTask := digestTaskJSON("t3", digestRepo+"#251", digestRepo, "needs_input", "", 251, nil)
	foreignDetail := digestDetailJSON(foreignTask, digestAttentionJSON(34, "t3", "needs_input", created))
	mismatchTask := digestTaskJSON("t4", digestRepo+"#252", digestRepo, "needs_input", "", 252, nil)
	mismatchDetail := digestDetailJSON(mismatchTask, digestAttentionJSON(35, "t4", "needs_input", created))

	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(needsTask, mergeTask, foreignTask, mismatchTask)
	env.daemons["node1"].details["t1"] = needsDetail
	env.daemons["node1"].details["t2"] = mergeDetail
	env.daemons["node1"].details["t3"] = foreignDetail
	env.daemons["node1"].details["t4"] = mismatchDetail
	env.daemons["node1"].mu.Unlock()
	// #242: scoped requester (matching bot/chat AND the seeded task/node).
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")
	// #251: binding in ANOTHER chat — its requester must not be mentioned
	// here; the per-item fallback pages the approvers instead.
	seedDigestBinding(t, env.db, digestRepo+"#251", "main-bot", "oc_foreign_chat", digestForeignRequester, "t3", "node1")
	// #252: same chat but the populated task binding points at another task
	// — out of scope; per-item fallback approvers.
	// #252: same chat but the populated task binding points at another task
	// (filled from empty via the store API) — out of scope; per-item
	// fallback approvers.
	seedDigestBinding(t, env.db, digestRepo+"#252", "main-bot", digestChat, digestRequester, "", "")
	if err := env.db.UpdateBindingTask(context.Background(), digestRepo+"#252", "node1", "t-other"); err != nil {
		t.Fatalf("fill mismatch binding: %v", err)
	}

	env.pass(t)
	posts := env.fe.posts()
	if len(posts) != 1 {
		t.Fatalf("creates=%d", len(posts))
	}
	content := digestCardText(t, posts[0].content)
	if !strings.Contains(content, "<at id="+digestApprover+">") {
		t.Fatalf("approvers must be mentioned (approvals + per-item fallback):\n%s", content)
	}
	if !strings.Contains(content, "<at id="+digestRequester+">") {
		t.Fatalf("scoped requester must be mentioned:\n%s", content)
	}
	for _, want := range []string{"#250", "#251", "#252", "待批准合并"} {
		if !strings.Contains(content, want) {
			t.Fatalf("digest lost %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "<at id="+digestForeignRequester+">") {
		t.Fatalf("foreign-chat requester must not be mentioned here:\n%s", content)
	}
	if strings.Contains(content, `<at user_id=`) || strings.Contains(content, "<script>") {
		t.Fatalf("forged at-markup must never reach the card:\n%s", content)
	}
}

// TestDigestDownstreamCounting pins the downstream index: distinct direct
// waiting_deps dependents by canonical DependsOn key across all visible
// nodes, relative "#N" resolved against the dependent's own repo,
// non-waiting states ignored, and the count (always, including zero)
// rendered into each row.
func TestDigestDownstreamCounting(t *testing.T) {
	snapshots := &digestSnapshots{byNode: map[string]*digestSnapshot{
		"node1": {nodeID: "node1", tasks: []daemonclient.Task{
			{ID: "d1", IssueKey: "octo/demo#20", Repo: "octo/demo", State: "waiting_deps",
				DependsOn: []string{"#10", "octo/demo#10", " OCTO/DEMO#10 "}},
			{ID: "d2", IssueKey: "octo/demo#21", Repo: "octo/demo", State: "waiting_deps",
				DependsOn: []string{"octo/demo#10"}},
			{ID: "q", IssueKey: "octo/demo#22", Repo: "octo/demo", State: "queued",
				DependsOn: []string{"octo/demo#10"}}, // not waiting_deps: ignored
			{ID: "bad", IssueKey: "octo/demo#23", Repo: "octo/demo", State: "waiting_deps",
				DependsOn: []string{"#10"}}, // a relative key is malformed on the wire
			{ID: "self", IssueKey: "octo/demo#10", Repo: "octo/demo", State: "waiting_deps",
				DependsOn: []string{"octo/demo#10"}}, // a task is never its own downstream
		}},
		"node2": {nodeID: "node2", tasks: []daemonclient.Task{
			{ID: "x", IssueKey: "other/repo#30", Repo: "other/repo", State: "waiting_deps",
				DependsOn: []string{"octo/demo#10"}}, // cross-repo direction
		}},
	}}
	downstream := digestDownstream(snapshots)
	if got := downstream["octo/demo#10"]; got != 3 {
		t.Fatalf("downstream=%d want 3 distinct dependents", got)
	}
	if _, ok := downstream["octo/demo#22"]; ok {
		t.Fatal("queued tasks are neither blockers nor dependents")
	}
	// Count zero renders exactly like any other count.
	line := digestItemLine(digestItemView{key: "octo/demo#10", stage: "等待输入", age: "5分钟"})
	if line != "octo/demo#10 · 等待输入 · 滞留 5分钟 · 下游 0 个" {
		t.Fatalf("line=%q", line)
	}
}

// TestDigestUUIDKeyCannotCollide pins the injectivity of the UUID preimage:
// bot names carry no colon, canonical repos carry none, and the identity is
// decimal digits, so the key parses uniquely right-to-left and distinct
// (bot, chat, repo, window) tuples — including colon-carrying chat ids that
// could alias under naive concatenation — never share a UUID.
func TestDigestUUIDKeyCannotCollide(t *testing.T) {
	identity := digestWindowIdentityUTC(2026, 6, 8, 0, 1)
	keys := []store.DigestKey{
		{Bot: "main-bot", ChatID: "oc:chat:x", Repo: "octo/demo", WindowStart: identity},
		{Bot: "main-bot", ChatID: "oc:chat", Repo: "octo/demo", WindowStart: identity},
		{Bot: "main-bot", ChatID: "oc", Repo: "octo/demo", WindowStart: identity},
		{Bot: "main-bot", ChatID: "chat:octo:demo", Repo: "octo/demo", WindowStart: identity},
		{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo", WindowStart: identity},
		{Bot: "main-bot", ChatID: "oc_chat", Repo: "octo/demo",
			WindowStart: digestWindowIdentityUTC(2026, 6, 8, 12, 0)},
	}
	seen := make(map[string]string, len(keys))
	for i, key := range keys {
		id := digestExpectedUUID(digestUUIDKey(key))
		if prev, dup := seen[id]; dup {
			t.Fatalf("keys %d (%v) and %s collide on %q", i, key, prev, id)
		}
		seen[id] = fmt.Sprintf("%d", i)
	}
	// And the fallback key is always distinct from its card key.
	card := digestUUIDKey(keys[0])
	if card == digestTextUUIDKey(keys[0]) {
		t.Fatal("text UUID must differ from the card UUID")
	}
}

// digestWindowIdentityUTC mirrors the scheduler's identity encoding for
// tests.
func digestWindowIdentityUTC(y int, m time.Month, d, hour, minute int) time.Time {
	return time.Date(y, m, d, hour, minute, 0, 0, time.UTC)
}

// TestDigestTextFallbackBudget pins the text fallback budgets: rows drop
// whole with an explicit overflow row, notices and the closing direction
// always survive, and every shown row keeps both of its links.
func TestDigestTextFallbackBudget(t *testing.T) {
	var items []digestItemView
	for i := 1; i <= 60; i++ {
		items = append(items, digestItemView{
			key:        fmt.Sprintf("octo/demo#%d", i),
			stage:      "等待输入",
			age:        "1小时03分",
			issueLink:  fmt.Sprintf("https://github.com/octo/demo/issues/%d", i),
			prLink:     fmt.Sprintf("https://github.com/octo/demo/pull/%d", i),
			downstream: 1,
		})
	}
	payload := digestPayload{
		heading: "待人工介入汇总 · 60 项 · 触发 10:00（Asia/Shanghai）",
		items:   items,
		notices: []string{"任务明细核对不完整（1 个任务未能逐项核对），统计可能不完整"},
	}
	text := digestTextFromPayload(payload, 2)
	if runes := len([]rune(text)); runes > feishu.PlainOutgoingBudget(2) {
		t.Fatalf("text exceeds the outgoing budget: %d", runes)
	}
	if !strings.Contains(text, "另有") || !strings.Contains(text, "项未展示") {
		t.Fatal("overflow must be explicit")
	}
	for _, must := range []string{"待人工介入汇总", "未能逐项核对", feishu.DigestFooter} {
		if !strings.Contains(text, must) {
			t.Fatalf("heading/notices/direction must survive overflow: %q", must)
		}
	}
	if strings.Contains(text, "octo/demo#60") {
		t.Fatal("dropped row must not render")
	}
	shown := strings.Count(text, "· 等待输入 ·")
	if shown <= 0 || shown >= 60 {
		t.Fatalf("shown=%d", shown)
	}
	if strings.Count(text, "https://github.com/octo/demo/issues/") != shown ||
		strings.Count(text, "https://github.com/octo/demo/pull/") != shown {
		t.Fatal("every shown row must keep both links")
	}
	want := fmt.Sprintf("另有 %d 项未展示（共 %d 项）。", 60-shown, 60)
	if !strings.Contains(text, want) {
		t.Fatalf("overflow row %q missing:\n%s", want, text)
	}
}

// TestDigestQuietWindowNeverPolls pins the quiet behavior at the stage
// level: outside an active window the pass performs no daemon reads, no
// Feishu writes and no claims — the SQLite poll is skipped entirely.
func TestDigestQuietWindowNeverPolls(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")

	env.setClock(quietClock())
	env.pass(t)
	if posts := env.fe.posts(); len(posts) != 0 {
		t.Fatalf("quiet window wrote: creates=%d", len(posts))
	}
	if gets := env.daemons["node1"].snapshotsGET; gets != 0 {
		t.Fatalf("quiet window read the daemon: snapshots=%d", gets)
	}
}

// TestDigestQAExport pins the opt-in QA export path: with
// CLICKVIBE_DIGEST_EXPORT_DIR set, the test writes the actual generated
// Schema 2.0 payload produced by a live dispatch pass to that directory for
// QA inspection. Product code never exports; without the env the payload is
// only validated in memory.
func TestDigestQAExport(t *testing.T) {
	env := newDigestEnv(t, digestWindowConfig(60), []digestRouteSpec{{digestChat, digestRepo}}, []string{"node1"})
	created := digestFixtureClock.Add(-2 * time.Hour)
	task, detail := digestBlockedTask(created, "needs_input", "needs_input")
	env.daemons["node1"].mu.Lock()
	env.daemons["node1"].snapshot = digestSnapshotJSON(task)
	env.daemons["node1"].details["t1"] = detail
	env.daemons["node1"].mu.Unlock()
	seedDigestBinding(t, env.db, digestRepo+"#242", "main-bot", digestChat, digestRequester, "t1", "node1")
	env.pass(t)
	posts := env.fe.posts()
	if len(posts) != 1 {
		t.Fatalf("creates=%d", len(posts))
	}
	var card map[string]any
	if err := json.Unmarshal([]byte(posts[0].content), &card); err != nil {
		t.Fatalf("dispatched payload invalid: %v", err)
	}
	if card["schema"] != "2.0" {
		t.Fatalf("schema=%v", card["schema"])
	}
	dir := os.Getenv("CLICKVIBE_DIGEST_EXPORT_DIR")
	if dir == "" {
		t.Log("CLICKVIBE_DIGEST_EXPORT_DIR not set; skipping file export")
		return
	}
	path := filepath.Join(dir, "attention-digest-card.schema2.json")
	if err := os.WriteFile(path, []byte(posts[0].content), 0600); err != nil {
		t.Fatalf("export digest payload: %v", err)
	}
	t.Logf("exported QA payload to %s", path)
}
