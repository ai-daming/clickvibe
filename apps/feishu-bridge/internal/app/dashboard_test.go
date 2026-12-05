package app

// Offline dispatch tests for the durable group attention dashboard (issue
// #243): local httptest servers stand in for Feishu and the daemon node,
// and every assertion runs against recorded HTTP exchanges plus the durable
// SQLite row. Covers the create + one-shot pin happy path, unchanged
// suppression, in-place updates, the green empty view, degraded reads that
// preserve the last good view, uncertain creates across restarts,
// ambiguous-PATCH reconciliation by read-only GET with proven remote
// equality, the replacement authorization (exact documented code only),
// crash-leftover quarantine, SQLite close+reopen durability, and the
// signal-driven loop (async triggers and signals arriving during a
// refresh).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	dashboardChat   = "oc_dash_chat"
	dashboardNode   = "node1"
	dashboardCardID = "om_dash_%d"
)

// dashboardWrite is one recorded Feishu write (create or patch body).
type dashboardWrite struct {
	id      string // create: ""; patch: the patched message id
	uuid    string
	msgType string
	content string
}

// patchOutcome scripts one PATCH response (status 0 = success).
type patchOutcome struct {
	status int
	code   int
}

// dashboardFeishu records every create/PATCH/pin and answers per script.
type dashboardFeishu struct {
	mu                       sync.Mutex
	creates                  []dashboardWrite
	patches                  []dashboardWrite
	pins                     []string
	unpins                   []string
	gets                     []string
	operations               []string
	unpinStatus, unpinCode   int
	getOutcomes              map[string]patchOutcome
	createStatus, createCode int // 0 = success
	createDelay              time.Duration
	authBarrier              *dashboardRequestBarrier
	createBarrier            *dashboardRequestBarrier
	patchBarrier             *dashboardRequestBarrier
	pinsStatus, pinsCode     int // 0 = success
	patchOutcomes            map[string]patchOutcome
	remote                   map[string]string // message id -> current card content
	srv                      *httptest.Server
}

type dashboardRequestBarrier struct {
	reached chan struct{}
	release chan struct{}
}

func (b *dashboardRequestBarrier) wait(ctx context.Context) bool {
	if b == nil {
		return true
	}
	close(b.reached)
	select {
	case <-b.release:
		return true
	case <-ctx.Done():
		return false
	}
}

func newDashboardFeishu(t *testing.T) *dashboardFeishu {
	t.Helper()
	f := &dashboardFeishu{patchOutcomes: map[string]patchOutcome{}, remote: map[string]string{}, getOutcomes: map[string]patchOutcome{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		barrier := f.authBarrier
		f.mu.Unlock()
		if !barrier.wait(r.Context()) {
			return
		}
		respondDashboardJSON(w, http.StatusOK, `{"code":0,"tenant_access_token":"t-dashboard","expire":7200}`)
	})
	mux.HandleFunc("/open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if r.Method != http.MethodPost {
			t.Errorf("create endpoint must only receive POST, got %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			MsgType string `json:"msg_type"`
			Content string `json:"content"`
			UUID    string `json:"uuid"`
		}
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		index := len(f.creates)
		f.operations = append(f.operations, "create")
		f.creates = append(f.creates, dashboardWrite{uuid: body.UUID, msgType: body.MsgType, content: body.Content})
		status, code, delay := f.createStatus, f.createCode, f.createDelay
		barrier := f.createBarrier
		f.mu.Unlock()
		if !barrier.wait(r.Context()) {
			return
		}
		if delay > 0 {
			// Hold the request open so a short caller deadline cuts the
			// exchange mid-flight (a genuine request timeout).
			time.Sleep(delay)
		}
		w.Header().Set("Content-Type", "application/json")
		if status == 0 {
			id := fmt.Sprintf(dashboardCardID, index+1)
			f.mu.Lock()
			f.remote[id] = body.Content
			f.mu.Unlock()
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
			return
		}
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"code":%d,"msg":"private-refusal"}`, code)
	})
	mux.HandleFunc("/open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/")
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		switch r.Method {
		case http.MethodPatch:
			var body struct {
				Content string `json:"content"`
			}
			_ = json.Unmarshal(raw, &body)
			f.mu.Lock()
			f.patches = append(f.patches, dashboardWrite{id: id, content: body.Content})
			outcome, ok := f.patchOutcomes[id]
			barrier := f.patchBarrier
			f.mu.Unlock()
			if !barrier.wait(r.Context()) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if !ok || outcome.status == 0 {
				f.mu.Lock()
				f.remote[id] = body.Content
				f.mu.Unlock()
				fmt.Fprint(w, `{"code":0,"msg":"success"}`)
				return
			}
			// An ambiguous outcome never mutates the remote view: the write
			// may or may not have landed, and the fixture keeps the old one.
			w.WriteHeader(outcome.status)
			fmt.Fprintf(w, `{"code":%d,"msg":"private-refusal"}`, outcome.code)
		case http.MethodGet:
			f.mu.Lock()
			f.gets = append(f.gets, id)
			content, ok := f.remote[id]
			outcome := f.getOutcomes[id]
			f.mu.Unlock()
			if outcome.status != 0 {
				respondDashboardJSON(w, outcome.status, fmt.Sprintf(`{"code":%d,"msg":"private-refusal"}`, outcome.code))
				return
			}
			if !ok {
				respondDashboardJSON(w, http.StatusNotFound, `{"code":230002,"msg":"private-refusal"}`)
				return
			}
			payload := map[string]any{
				"code": 0,
				"data": map[string]any{"items": []map[string]any{{
					"message_id": id, "msg_type": "interactive",
					"body": map[string]string{"content": content},
				}}},
			}
			encoded, _ := json.Marshal(payload)
			respondDashboardJSON(w, http.StatusOK, string(encoded))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/open-apis/im/v1/pins", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body struct {
			MessageID string `json:"message_id"`
		}
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.pins = append(f.pins, body.MessageID)
		f.operations = append(f.operations, "pin")
		pinsStatus, pinsCode := f.pinsStatus, f.pinsCode
		f.mu.Unlock()
		if pinsStatus == 0 {
			respondDashboardJSON(w, http.StatusOK, `{"code":0,"data":{}}`)
			return
		}
		respondDashboardJSON(w, pinsStatus, fmt.Sprintf(`{"code":%d,"msg":"private-refusal"}`, pinsCode))
	})
	mux.HandleFunc("DELETE /open-apis/im/v1/pins/{message_id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.unpins = append(f.unpins, r.PathValue("message_id"))
		f.operations = append(f.operations, "unpin")
		status, code := f.unpinStatus, f.unpinCode
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		respondDashboardJSON(w, status, fmt.Sprintf(`{"code":%d,"msg":"private-refusal"}`, code))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func respondDashboardJSON(w http.ResponseWriter, status int, payload string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, payload)
}

func (f *dashboardFeishu) recordedCreates() []dashboardWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]dashboardWrite(nil), f.creates...)
}

func (f *dashboardFeishu) recordedPatches() []dashboardWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]dashboardWrite(nil), f.patches...)
}

func (f *dashboardFeishu) recordedPins() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pins...)
}

func (f *dashboardFeishu) recordedGets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.gets...)
}

func (f *dashboardFeishu) scriptPatch(id string, outcome patchOutcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patchOutcomes[id] = outcome
}

func (f *dashboardFeishu) scriptCreate(status, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createStatus, f.createCode = status, code
}

func (f *dashboardFeishu) scriptCreateDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createDelay = d
}

func (f *dashboardFeishu) scriptPins(status, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pinsStatus, f.pinsCode = status, code
}

func (f *dashboardFeishu) setRemote(id, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remote[id] = content
}

// dashboardTaskJSON renders one task row with an optional pending effect.
func dashboardTaskJSON(id, issueKey, repo, state, prURL, pendingEffect string, issueNumber int, depends []string) string {
	dependsJSON, _ := json.Marshal(depends)
	effect := ""
	if pendingEffect != "" {
		effect = fmt.Sprintf(`,"pending_effect":%q`, pendingEffect)
	}
	return fmt.Sprintf(`{"id":%q,"issue_key":%q,"repo":%q,"title":"摘要任务","state":%q,"pr_url":%q%s,
		"issue_number":%d,"review_rounds":1,"revision":9,"created_at":"2025-01-01T00:00:00Z",
		"updated_at":"2025-01-01T00:00:00Z","depends_on":%s,"steering":[]}`,
		id, issueKey, repo, state, prURL, effect, issueNumber, dependsJSON)
}

// dashboardEnv assembles one offline dashboard world.
type dashboardEnv struct {
	fe     *dashboardFeishu
	daemon *digestDaemon
	cfg    config.Config
	db     *store.Store
	app    *App
	bridge *bridge.Service
	log    *digestLog
}

func newDashboardEnv(t *testing.T) *dashboardEnv {
	t.Helper()
	fe := newDashboardFeishu(t)
	da := newDigestDaemon(t, dashboardNode)
	raw := fmt.Sprintf(`{
		"database": %q,
		"bots": {"main-bot": {"app_id": "cli_dash", "app_secret_env": "DASH_BOT_SECRET",
		         "open_id": "ou_bot", "domain": %q}},
		"daemons": [{"node_id": %q, "base_url": %q, "token_env": "DASH_DAEMON_TOKEN"}],
		"routes": [{"bot": "main-bot", "chat_id": %q, "repo": "octo/demo",
		            "gh_config_dir": "/tmp/gh-dash", "notify_mode": "compact",
		            "attention_dashboard": true, "merge_approvers": [%q]}]
	}`,
		filepath.ToSlash(filepath.Join(t.TempDir(), "bridge.sqlite")), fe.srv.URL,
		dashboardNode, da.srv.URL, dashboardChat, digestApprover)
	t.Setenv("DASH_BOT_SECRET", "s")
	t.Setenv("DASH_DAEMON_TOKEN", "daemon-token-node1")
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse dashboard config: %v", err)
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
			AppID: "cli_dash", AppSecret: "s", Domain: fe.srv.URL,
			OpenID: "ou_bot", HTTPClient: fe.srv.Client(),
		}),
	}
	nodes := map[string]*daemonclient.Client{
		dashboardNode: daemonclient.New(dashboardNode, da.srv.URL, "daemon-token-node1", nil),
	}
	routing := map[string]*daemonclient.Client{
		"octo/demo": nodes[dashboardNode],
	}
	bridgeSvc := &bridge.Service{
		Config: &cfg, Store: db, Owners: routing, Logger: logger,
	}
	app := &App{
		Config: &cfg, Store: db, Bots: bots, Nodes: nodes, Routing: routing,
		Bridge: bridgeSvc, Logger: logger,
	}
	return &dashboardEnv{fe: fe, daemon: da, cfg: cfg, db: db, app: app, bridge: bridgeSvc, log: capture}
}

// setTasks replaces the daemon snapshot and detail fixtures.
func (e *dashboardEnv) setTasks(snapshot []string, details map[string]string) {
	e.daemon.mu.Lock()
	e.daemon.snapshot = digestSnapshotJSON(snapshot...)
	for id, detail := range details {
		e.daemon.details[id] = detail
	}
	e.daemon.mu.Unlock()
}

func (e *dashboardEnv) failSnapshot(status int) {
	e.daemon.mu.Lock()
	e.daemon.snapshotStatus = status
	e.daemon.mu.Unlock()
}

func (e *dashboardEnv) failDetail(id string, status int) {
	e.daemon.mu.Lock()
	e.daemon.failDetails[id] = status
	e.daemon.mu.Unlock()
}

func (e *dashboardEnv) pass(t *testing.T) {
	t.Helper()
	e.app.dashboardPass(context.Background(), context.Background(), nil)
}

func (e *dashboardEnv) card(t *testing.T) *store.DashboardCard {
	t.Helper()
	card, err := e.db.DashboardCard(context.Background(), "main-bot", dashboardChat)
	if err != nil {
		t.Fatalf("dashboard card lookup: %v", err)
	}
	return card
}

// dashboardBlockedFixtures builds the actionable fixture: one needs_input
// task plus one waiting_deps downstream task depending on it, and one
// reconcile task carrying a trusted pending effect.
func dashboardBlockedFixtures() (snapshot []string, details map[string]string) {
	needsInput := dashboardTaskJSON("t1", digestRepo+"#243", digestRepo, "needs_input",
		"https://github.com/octo/demo/pull/320", "", 243, nil)
	needsInputDetail := digestDetailJSON(needsInput, digestAttentionJSON(41, "t1", "needs_input", digestFixtureClock))
	downstream := dashboardTaskJSON("t2", digestRepo+"#240", digestRepo, "waiting_deps", "", "", 240,
		[]string{digestRepo + "#243"})
	reconcile := dashboardTaskJSON("t3", digestRepo+"#235", digestRepo, "reconcile", "", "merge:abc1234", 235, nil)
	reconcileDetail := digestDetailJSON(reconcile, digestAttentionJSON(42, "t3", "reconcile_required", digestFixtureClock))
	return []string{needsInput, downstream, reconcile}, map[string]string{
		"t1": needsInputDetail,
		"t3": reconcileDetail,
	}
}

// reopenDashboardEnv closes the store and reopens it on the same file,
// simulating a restart with a fresh App around the same durable world.
func (e *dashboardEnv) reopen(t *testing.T) {
	t.Helper()
	if err := e.db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	db, err := store.Open(e.cfg.Database)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	// The enabled worker initializes the dashboard table once on startup;
	// exercise that same existing-v2 initialization path here.
	if err := db.EnsureDashboardSchema(context.Background()); err != nil {
		t.Fatalf("ensure dashboard schema on reopen: %v", err)
	}
	logger, capture := newDigestLogger()
	e.db = db
	e.log = capture
	e.app = &App{
		Config: &e.cfg, Store: db, Bots: e.app.Bots, Nodes: e.app.Nodes,
		Routing: e.app.Routing, Bridge: e.bridge, Logger: logger,
	}
	e.bridge.Store = db
	e.bridge.Logger = logger
}

// TestDashboardCreatePinHappyPath pins the golden path: one create POST with
// the stable UUID, one best-effort pin POST, the durable receipt (message id
// + successful content hash), then full suppression while nothing changes —
// no second create, no second pin, no PATCH.
func TestDashboardCreatePinHappyPath(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)

	// No actionable work → no card is created.
	env.daemon.mu.Lock()
	env.daemon.snapshot = digestSnapshotJSON()
	env.daemon.mu.Unlock()
	env.pass(t)
	if card := env.card(t); card != nil {
		t.Fatalf("empty route must not create a card: %+v", card)
	}
	if posts := env.fe.recordedCreates(); len(posts) != 0 {
		t.Fatalf("create-only-for-actionable-work violated: %d posts", len(posts))
	}

	env.setTasks(snapshot, details)
	env.pass(t)
	creates := env.fe.recordedCreates()
	if len(creates) != 1 {
		t.Fatalf("creates=%d want exactly one", len(creates))
	}
	if creates[0].msgType != "interactive" ||
		creates[0].uuid != digestExpectedUUID("dashboard:main-bot:"+dashboardChat) {
		t.Fatalf("create identity wrong: %+v", creates[0])
	}
	var card struct {
		Schema string `json:"schema"`
		Header struct {
			Template string `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(creates[0].content), &card); err != nil || card.Schema != "2.0" || card.Header.Template != "orange" {
		t.Fatalf("create content invalid: %v %s", err, creates[0].content)
	}
	if pins := env.fe.recordedPins(); len(pins) != 1 || pins[0] != "om_dash_1" {
		t.Fatalf("pins=%v want exactly the created card", env.fe.recordedPins())
	}
	row := env.card(t)
	if row == nil || row.State != store.DashboardLive || row.MessageID != "om_dash_1" || row.ContentHash == "" {
		t.Fatalf("receipt row wrong: %+v", row)
	}

	// Nothing changed: the guarded fingerprint suppresses every write.
	env.pass(t)
	env.pass(t)
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("creates after unchanged passes=%d", n)
	}
	if n := len(env.fe.recordedPatches()); n != 0 {
		t.Fatalf("unchanged state must not PATCH: %d", n)
	}
	if n := len(env.fe.recordedPins()); n != 1 {
		t.Fatalf("pins after unchanged passes=%d: the pin is one-shot", n)
	}
	// The rendered rows carry stable IDs, human stages, the safe reason and
	// the exact downstream dependent IDs.
	content := creates[0].content
	for _, want := range []string{
		"octo/demo#243", "等待输入", "下游阻塞 1 个：octo/demo#240",
		"octo/demo#235", "对账核查", "核对原因：待确认合并结果",
		"[查看 Issue](https://github.com/octo/demo/issues/243)",
		"[查看 PR](https://github.com/octo/demo/pull/320)",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("card lost %q:\n%s", want, content)
		}
	}
}

// TestDashboardUpdateGreenEmptyAndUpdateBack pins the in-place lifecycle:
// resolution PATCHes the same card to the green empty view, and a new
// actionable attention PATCHes back — never a second card.
func TestDashboardUpdateGreenEmptyAndUpdateBack(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.pass(t)
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("creates=%d", n)
	}

	// All work resolves: the same card PATCHes to the green empty view.
	env.setTasks(nil, nil)
	env.pass(t)
	patches := env.fe.recordedPatches()
	if len(patches) != 1 || patches[0].id != "om_dash_1" {
		t.Fatalf("patches=%v want exactly the green empty PATCH on om_dash_1", patches)
	}
	var card struct {
		Header struct {
			Title    map[string]string `json:"title"`
			Template string            `json:"template"`
		} `json:"header"`
	}
	if err := json.Unmarshal([]byte(patches[0].content), &card); err != nil || card.Header.Template != "green" ||
		card.Header.Title["content"] != "无需人工介入" {
		t.Fatalf("green empty patch wrong: %v %s", err, patches[0].content)
	}
	if row := env.card(t); row.State != store.DashboardLive || row.ContentHash == "" {
		t.Fatalf("row after green empty: %+v", row)
	}

	// A new actionable attention PATCHes the same card back to orange.
	env.setTasks(snapshot, details)
	env.pass(t)
	patches = env.fe.recordedPatches()
	if len(patches) != 2 {
		t.Fatalf("patches=%d want the actionable update", len(patches))
	}
	if err := json.Unmarshal([]byte(patches[1].content), &card); err != nil || card.Header.Template != "orange" {
		t.Fatalf("actionable patch wrong: %s", patches[1].content)
	}
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("resolution must never create a second card: %d creates", n)
	}
}

// TestDashboardDegradedReadsPreserveLastGoodView pins that incomplete
// required reads never refresh the card: no false green and no incomplete
// list — the last good view survives and the failure is logged redacted.
func TestDashboardDegradedReadsPreserveLastGoodView(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.pass(t)
	if len(env.fe.recordedCreates()) != 1 {
		t.Fatal("setup: create expected")
	}

	// The route's node snapshot fails: the card must NOT go green even
	// though nothing confirms the items anymore.
	env.failSnapshot(http.StatusInternalServerError)
	env.setTasks(nil, nil) // would be green if the reads were trusted
	env.pass(t)
	if n := len(env.fe.recordedPatches()); n != 0 {
		t.Fatalf("degraded snapshot must not PATCH (false green): %d", n)
	}
	if !strings.Contains(env.log.text(), "keeping the last good view") {
		t.Fatalf("degraded pass must disclose the gap: %s", env.log.text())
	}
	if strings.Contains(env.log.text(), "private-refusal") {
		t.Fatalf("unredacted daemon failure surfaced: %s", env.log.text())
	}

	// A failing detail GET also keeps the last good view.
	env.daemon.mu.Lock()
	env.daemon.snapshotStatus = 0
	env.daemon.mu.Unlock()
	env.setTasks(snapshot, details)
	env.failDetail("t1", http.StatusInternalServerError)
	env.pass(t)
	if n := len(env.fe.recordedPatches()); n != 0 {
		t.Fatalf("degraded detail must not PATCH: %d", n)
	}

	// Reads recover with a CHANGED view (the reconcile task is gone): the
	// card updates again. (Recovering the identical view would correctly
	// stay suppressed by the unchanged fingerprint.)
	env.daemon.mu.Lock()
	delete(env.daemon.failDetails, "t1")
	env.daemon.mu.Unlock()
	partial := dashboardTaskJSON("t1", digestRepo+"#243", digestRepo, "needs_input",
		"https://github.com/octo/demo/pull/320", "", 243, nil)
	env.setTasks([]string{partial, snapshot[1]}, map[string]string{"t1": details["t1"]})
	env.pass(t)
	patches := env.fe.recordedPatches()
	if len(patches) == 0 {
		t.Fatal("recovered reads with a changed view must PATCH again")
	}
	if strings.Contains(patches[len(patches)-1].content, "octo/demo#235") {
		t.Fatalf("recovered view must reflect the changed items:\n%s", patches[len(patches)-1].content)
	}

	// A malformed snapshot candidate (omitted identity fields) also keeps
	// the last good view: the card must never go green on a malformed list.
	malformed := strings.Replace(partial, `"issue_key":"`+digestRepo+`#243"`, `"issue_key":null`, 1)
	env.setTasks([]string{malformed}, map[string]string{"t1": details["t1"]})
	env.pass(t)
	if n := len(env.fe.recordedPatches()); n != len(patches) {
		t.Fatalf("malformed candidate must not PATCH: %d extra patches", n-len(patches))
	}
	env.daemon.mu.Lock()
	env.daemon.snapshot = `{"tasks":null,"stream_cursor":"0"}`
	env.daemon.mu.Unlock()
	env.pass(t)
	if n := len(env.fe.recordedPatches()); n != len(patches) {
		t.Fatalf("null task list must not PATCH: %d extra patches", n-len(patches))
	}
	wrongDetail := strings.Replace(details["t1"], `"id":"t1"`, `"id":"t99"`, 1)
	env.setTasks([]string{partial}, map[string]string{"t1": wrongDetail})
	env.pass(t)
	if n := len(env.fe.recordedPatches()); n != len(patches) {
		t.Fatalf("mismatched detail must not PATCH: %d extra patches", n-len(patches))
	}
	if !strings.Contains(env.log.text(), "keeping the last good view") {
		t.Fatalf("malformed pass must disclose the gap: %s", env.log.text())
	}
}

// TestDashboardCreateQuarantineAcrossRestart pins the uncertain-create
// contract: an ambiguous create (5xx) quarantines durably, the quarantine
// survives SQLite close+reopen, and neither a restart nor the pass ever
// re-creates or replaces — the same UUID is never replayed.
func TestDashboardCreateQuarantineAcrossRestart(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.fe.scriptCreate(http.StatusBadGateway, 99991679)

	env.pass(t)
	creates := env.fe.recordedCreates()
	if len(creates) != 1 {
		t.Fatalf("creates=%d", len(creates))
	}
	row := env.card(t)
	if row == nil || row.State != store.DashboardQuarantined || row.MessageID != "" ||
		row.PendingHash == "" || row.PendingContent == "" || row.Cause == "" {
		t.Fatalf("quarantined row wrong: %+v", row)
	}
	if pins := env.fe.recordedPins(); len(pins) != 0 {
		t.Fatalf("uncertain create must never pin: %v", pins)
	}

	// Restart: the quarantine holds; the pass must not create (or replace).
	env.reopen(t)
	env.fe.scriptCreate(0, 0) // Feishu healthy again — still no retry
	env.pass(t)
	env.pass(t)
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("quarantine must hold across restart and replacement: %d creates", n)
	}
	if row := env.card(t); row.State != store.DashboardQuarantined {
		t.Fatalf("row after restart passes: %+v", row)
	}
	if !strings.Contains(env.log.text(), "human reconciliation") {
		t.Fatalf("quarantined create must ask for human action: %s", env.log.text())
	}
}

// TestDashboardAmbiguousPatchReconciliation pins the read-only GET
// reconciliation: a quarantined PATCH is released only on proven remote
// equality with the intended content. An old or different view cannot
// rule out a delayed PATCH.
func TestDashboardAmbiguousPatchReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		remote      string // "pending" | "old" | "garbage"
		wantRelease bool
	}{
		{name: "patch landed remotely", remote: "pending", wantRelease: true},
		{name: "old view cannot prove the write will never land", remote: "old"},
		{name: "unknown remote content keeps quarantine", remote: "garbage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			env.pass(t)

			// The PATCH result is ambiguous: durable quarantine with the
			// pending content preserved.
			env.fe.scriptPatch("om_dash_1", patchOutcome{status: http.StatusBadGateway, code: 99991679})
			env.setTasks(nil, nil) // the refresh would be green if trusted
			env.pass(t)
			if len(env.fe.recordedPatches()) != 1 {
				t.Fatalf("patches=%d", len(env.fe.recordedPatches()))
			}
			row := env.card(t)
			if row.State != store.DashboardQuarantined || row.PendingHash == "" || row.PendingContent == "" ||
				row.ContentHash == "" || row.Content == "" || row.MessageID != "om_dash_1" {
				t.Fatalf("quarantined patch row: %+v", row)
			}
			pending, old := row.PendingContent, row.Content

			// Restart, then reconcile by read-only GET.
			env.reopen(t)
			switch tc.remote {
			case "pending":
				env.fe.setRemote("om_dash_1", pending)
			case "old":
				env.fe.setRemote("om_dash_1", old)
			default:
				env.fe.setRemote("om_dash_1", `{"schema":"2.0","body":{"elements":[]}}`)
			}
			env.pass(t)
			row = env.card(t)
			if !tc.wantRelease {
				if row.State != store.DashboardQuarantined {
					t.Fatalf("unknown remote content must keep the quarantine: %+v", row)
				}
				return
			}
			if row.State != store.DashboardLive || row.MessageID != "om_dash_1" {
				t.Fatalf("proven equality must release: %+v", row)
			}
			if tc.remote == "pending" {
				if row.ContentHash == "" || row.Content != pending {
					t.Fatalf("released row must carry the proven view: %+v", row)
				}
				// The card is current: the next pass must not re-PATCH.
				env.setTasks(nil, nil)
				env.pass(t)
				if n := len(env.fe.recordedPatches()); n != 1 {
					t.Fatalf("released card must be stable: %d patches", n)
				}
				return
			}
			// An old (or unknown) remote view can never prove the timed-out
			// write will not land later: the quarantine holds with exactly
			// one PATCH ever sent.
			if row.State != store.DashboardQuarantined {
				t.Fatalf("non-pending remote view must keep the quarantine: %+v", row)
			}
			env.setTasks(nil, nil)
			env.pass(t)
			if n := len(env.fe.recordedPatches()); n != 1 {
				t.Fatalf("quarantine must hold without further PATCHes: %d", n)
			}
		})
	}
}

// TestDashboardPatchRefusalStaysOperable pins the definite-refusal path: the
// card is not applied, the row returns to live with the acknowledged view,
// and the next pass retries the PATCH — the card remains operable.
func TestDashboardPatchRefusalStaysOperable(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.pass(t)

	env.fe.scriptPatch("om_dash_1", patchOutcome{status: http.StatusBadRequest, code: 230001})
	env.setTasks(nil, nil) // would be green
	env.pass(t)
	row := env.card(t)
	if row.State != store.DashboardLive || row.Content == "" || row.PendingHash != "" {
		t.Fatalf("refused patch must release the old view: %+v", row)
	}
	if !strings.Contains(env.log.text(), "dashboard patch refused") {
		t.Fatalf("refusal must be disclosed: %s", env.log.text())
	}
	// The next pass retries (the view still differs) — same card, no create.
	env.pass(t)
	patches := env.fe.recordedPatches()
	if len(patches) != 2 || patches[0].content != patches[1].content {
		t.Fatalf("retry patches: %+v", patches)
	}
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("refusals must never create a replacement: %d creates", n)
	}
}

// TestDashboardReplacementExactCodeOnly pins the replacement authorization:
// only the exact documented missing/recalled response (code at HTTP 400)
// releases a replacement — and the replacement creates a fresh card with a
// distinct UUID lineage in the same pass. Generic 404/403/429/5xx/malformed
// never do.
func TestDashboardReplacementExactCodeOnly(t *testing.T) {
	t.Run("documented missing or recalled authorizes replacement", func(t *testing.T) {
		env := newDashboardEnv(t)
		snapshot, details := dashboardBlockedFixtures()
		env.setTasks(snapshot, details)
		env.pass(t)
		// Change the view first (the reconcile item resolves): the refresh
		// PATCH carries a new, still nonempty view — and Feishu answers with
		// the official recalled code, proving the card is gone.
		env.daemon.mu.Lock()
		env.daemon.snapshot = digestSnapshotJSON(snapshot[0], snapshot[1])
		delete(env.daemon.details, "t3")
		env.daemon.mu.Unlock()
		env.fe.scriptPatch("om_dash_1", patchOutcome{status: http.StatusBadRequest, code: 230011})
		env.pass(t)
		creates := env.fe.recordedCreates()
		if len(creates) != 2 {
			t.Fatalf("replacement must create the fresh card in-pass: %d creates", len(creates))
		}
		if creates[1].uuid == creates[0].uuid {
			t.Fatal("replacement create must carry a distinct UUID lineage")
		}
		row := env.card(t)
		if row.State != store.DashboardLive || row.MessageID != "om_dash_2" {
			t.Fatalf("row after replacement: %+v", row)
		}
		if pins := env.fe.recordedPins(); len(pins) != 2 || pins[1] != "om_dash_2" {
			t.Fatalf("replacement card must be pinned: %v", pins)
		}
		// The replacement view is the changed nonempty content.
		if !strings.Contains(env.fe.recordedCreates()[1].content, "octo/demo#243") ||
			strings.Contains(env.fe.recordedCreates()[1].content, "octo/demo#235") {
			t.Fatalf("replacement must carry the changed nonempty view")
		}
	})
	for _, tc := range []struct {
		name           string
		outcome        patchOutcome
		wantQuarantine bool
	}{
		{name: "generic 404 never authorizes replacement", outcome: patchOutcome{status: http.StatusNotFound, code: 230002}},
		{name: "403 refusal keeps the card operable", outcome: patchOutcome{status: http.StatusForbidden, code: 99991672}},
		{name: "429 stays ambiguous", outcome: patchOutcome{status: http.StatusTooManyRequests, code: 99991400}, wantQuarantine: true},
		{name: "5xx stays ambiguous", outcome: patchOutcome{status: http.StatusBadGateway, code: 99991679}, wantQuarantine: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			env.pass(t)
			// Change the view so the guarded PATCH actually fires.
			env.daemon.mu.Lock()
			env.daemon.snapshot = digestSnapshotJSON(snapshot[0], snapshot[1])
			delete(env.daemon.details, "t3")
			env.daemon.mu.Unlock()
			env.fe.scriptPatch("om_dash_1", tc.outcome)
			env.pass(t)
			if n := len(env.fe.recordedCreates()); n != 1 {
				t.Fatalf("disallowed error must never replace: %d creates", n)
			}
			row := env.card(t)
			if tc.wantQuarantine {
				if row.State != store.DashboardQuarantined {
					t.Fatalf("ambiguous outcome must quarantine: %+v", row)
				}
				return
			}
			if row.State != store.DashboardLive || row.MessageID != "om_dash_1" {
				t.Fatalf("definite refusal must keep the card operable: %+v", row)
			}
		})
	}
}

// TestDashboardCrashLeftoverQuarantine pins the restart-safety rule: a row
// observed in an in-flight state is a previous run's leftover, its outcome
// is unknown, and the pass quarantines it before any dispatch.
func TestDashboardCrashLeftoverQuarantine(t *testing.T) {
	for _, tc := range []struct{ name, state string }{
		{name: "leftover creating", state: store.DashboardCreating},
		{name: "leftover patching", state: store.DashboardPatching},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			// Simulate a crash mid-dispatch: claim the durable marker and
			// abandon it.
			gen, acquired, err := env.db.BeginDashboardCreate(context.Background(), "main-bot", dashboardChat, "hash", "content")
			if err != nil || !acquired {
				t.Fatalf("seed in-flight: %v %v", acquired, err)
			}
			if tc.state == store.DashboardPatching {
				// Move the row to live first, then claim a patch and abandon.
				if err := env.db.CompleteDashboardCreate(context.Background(), "main-bot", dashboardChat, gen, "om_left"); err != nil {
					t.Fatal(err)
				}
				if _, acquired, err = env.db.BeginDashboardPatch(context.Background(), "main-bot", dashboardChat, "om_left", "hash", "hash2", "content2"); err != nil || !acquired {
					t.Fatalf("seed in-flight patch: %v %v", acquired, err)
				}
			}
			before := len(env.fe.recordedCreates())
			env.pass(t)
			row := env.card(t)
			if row.State != store.DashboardQuarantined {
				t.Fatalf("leftover must quarantine: %+v", row)
			}
			if n := len(env.fe.recordedCreates()); n != before {
				t.Fatalf("leftover pass must not dispatch: %d creates", n)
			}
			if n := len(env.fe.recordedPatches()); n != 0 {
				t.Fatalf("leftover pass must not PATCH: %d", n)
			}
		})
	}
}

// TestDashboardSQLiteCloseReopenDurability pins that the durable state
// (message id, acknowledged fingerprint, pin marker) survives SQLite
// close+reopen and keeps suppressing writes: no duplicate create, no
// replayed pin, no redundant PATCH.
func TestDashboardSQLiteCloseReopenDurability(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.pass(t)
	before := env.card(t)

	env.reopen(t)
	row := env.card(t)
	if row.State != store.DashboardLive || row.MessageID != before.MessageID ||
		row.ContentHash != before.ContentHash || row.PinState != store.DashboardPinPinned {
		t.Fatalf("durable state lost across reopen: %+v want %+v", row, before)
	}
	env.pass(t)
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("reopen must not re-create: %d", n)
	}
	if n := len(env.fe.recordedPins()); n != 1 {
		t.Fatalf("reopen must not re-pin: %d", n)
	}
	if n := len(env.fe.recordedPatches()); n != 0 {
		t.Fatalf("reopen with unchanged content must not PATCH: %d", n)
	}
}

// TestDashboardLoopSignals pins the supervised loop end to end: the loop
// reacts to async signals (a state change becomes a PATCH without any
// polling) and preserves a signal that arrives during an in-flight refresh
// as one further pass.
func TestDashboardLoopSignals(t *testing.T) {
	origDebounce := dashboardDebounce
	dashboardDebounce = 20 * time.Millisecond
	t.Cleanup(func() { dashboardDebounce = origDebounce })

	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)

	drain, cancelDrain := context.WithCancel(context.Background())
	t.Cleanup(cancelDrain)
	done := make(chan error, 1)
	go func() { done <- env.app.runAttentionDashboard(drain, drain) }()
	t.Cleanup(func() {
		cancelDrain()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("dashboard loop did not stop after drain")
		}
	})

	// The startup pass creates and pins the card without any signal.
	waitForDashboard(t, func() bool {
		return len(env.fe.recordedPins()) == 1
	}, "startup create+pin")

	// An async signal (what task.updated / attention.changed fire through
	// the bridge) drives the green empty update.
	resolved := dashboardTaskJSON("t1", digestRepo+"#243", digestRepo, "needs_input", "", "", 243, nil)
	env.daemon.mu.Lock()
	env.daemon.snapshot = digestSnapshotJSON(dashboardTaskJSON("t2", digestRepo+"#240", digestRepo, "waiting_deps", "", "", 240, []string{digestRepo + "#243"}))
	env.daemon.details["t1"] = digestDetailJSON(resolved, `{"id":41,"task_id":"t1","kind":"needs_input","revision":5,"prompt_text":"x","status":"resolved","created_at":"2026-06-08T02:30:00Z"}`)
	env.daemon.mu.Unlock()
	env.bridge.NotifyDashboardRefresh()
	waitForDashboard(t, func() bool {
		patches := env.fe.recordedPatches()
		return len(patches) > 0 && strings.Contains(patches[len(patches)-1].content, "无需人工介入")
	}, "async green empty update")

	// A signal arriving during an in-flight refresh is preserved: hold one
	// pass with a slow snapshot, signal again mid-pass, and require one more
	// pass afterwards (the snapshot GET count grows beyond the held pass).
	env.daemon.mu.Lock()
	env.daemon.snapshotDelay = 300 * time.Millisecond
	snapshotsBefore := env.daemon.snapshotsGET
	env.daemon.mu.Unlock()
	env.bridge.NotifyDashboardRefresh()
	waitForDashboard(t, func() bool {
		return env.daemon.snapshotsGetTotal() > snapshotsBefore
	}, "refresh in flight")
	env.bridge.NotifyDashboardRefresh() // arrives while the pass is running
	waitForDashboard(t, func() bool {
		return env.daemon.snapshotsGetTotal() >= snapshotsBefore+2
	}, "preserved signal drives one more pass")
}

// snapshotsGetTotal reads the monotonic snapshot counter.
func (d *digestDaemon) snapshotsGetTotal() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshotsGET
}

// waitForDashboard polls cond without touching the store cursor.
func waitForDashboard(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", msg)
}

// TestDashboardCardQAExport pins the opt-in QA export: when
// CLICKVIBE_DASHBOARD_EXPORT_DIR is set, a test writes the actual captured
// HTTP content of a blocked create (blocked.json) and of the green empty
// patch (empty.json) to that directory. All fixtures are fake data; product
// code never exports anything.
func TestDashboardCardQAExport(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()

	// Blocked create: Feishu definitively refuses the card create; the
	// captured request body is the QA export.
	env.setTasks(snapshot, details)
	env.fe.scriptCreate(http.StatusBadRequest, 230001)
	env.pass(t)
	creates := env.fe.recordedCreates()
	if len(creates) != 1 {
		t.Fatalf("blocked create fixtures: %d creates", len(creates))
	}
	var blockedCard map[string]any
	if err := json.Unmarshal([]byte(creates[0].content), &blockedCard); err != nil {
		t.Fatalf("blocked content invalid: %v", err)
	}

	// Green empty patch: create successfully first, then resolve and
	// capture the PATCH body.
	env2 := newDashboardEnv(t)
	env2.setTasks(snapshot, details)
	env2.pass(t)
	env2.setTasks(nil, nil)
	env2.pass(t)
	patches := env2.fe.recordedPatches()
	if len(patches) == 0 {
		t.Fatal("green empty patch fixture missing")
	}
	var emptyCard map[string]any
	if err := json.Unmarshal([]byte(patches[len(patches)-1].content), &emptyCard); err != nil {
		t.Fatalf("empty patch content invalid: %v", err)
	}
	if emptyCard["schema"] != "2.0" {
		t.Fatalf("schema=%v want 2.0", emptyCard["schema"])
	}

	dir := os.Getenv("CLICKVIBE_DASHBOARD_EXPORT_DIR")
	if dir == "" {
		t.Log("CLICKVIBE_DASHBOARD_EXPORT_DIR not set; skipping file export")
		return
	}
	if err := os.WriteFile(filepath.Join(dir, "blocked.json"), []byte(creates[0].content), 0600); err != nil {
		t.Fatalf("export blocked payload: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.json"), []byte(patches[len(patches)-1].content), 0600); err != nil {
		t.Fatalf("export empty payload: %v", err)
	}
	t.Logf("exported QA payloads to %s", dir)
}

// TestDashboardCreateTimeoutAcrossRestart pins a genuine in-flight create
// timeout: the request is cut short mid-flight, the outcome is unknown, the
// row quarantines, and the quarantine holds across a restart — the same
// UUID is never replayed and no replacement is created. The same holds for
// a replacement create whose POST times out.
func TestDashboardCreateTimeoutAcrossRestart(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.fe.scriptCreateDelay(2 * time.Second)
	env.fe.srv.Client().Timeout = 400 * time.Millisecond
	env.pass(t)
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("creates=%d: the POST must actually fire before the cut", n)
	}
	row := env.card(t)
	if row.State != store.DashboardQuarantined || row.MessageID != "" {
		t.Fatalf("timed-out create must quarantine: %+v", row)
	}
	if pins := env.fe.recordedPins(); len(pins) != 0 {
		t.Fatalf("unknown create must never pin: %v", pins)
	}

	// Restart: quarantine holds; a healthy Feishu is still never re-tried.
	env.reopen(t)
	env.fe.mu.Lock()
	env.fe.createDelay = 0
	env.fe.mu.Unlock()
	env.pass(t)
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("quarantine must hold across restart: %d creates", n)
	}
	if row := env.card(t); row.State != store.DashboardQuarantined {
		t.Fatalf("row after restart: %+v", row)
	}

	// Replacement create uncertainty: a live card recalled (official code)
	// whose replacement create times out leaves the row quarantined.
	env2 := newDashboardEnv(t)
	env2.setTasks(snapshot, details)
	env2.pass(t)
	// Change the view so the guarded PATCH fires, then let the replacement
	// create time out mid-flight.
	env2.daemon.mu.Lock()
	env2.daemon.snapshot = digestSnapshotJSON(snapshot[0], snapshot[1])
	delete(env2.daemon.details, "t3")
	env2.daemon.mu.Unlock()
	env2.fe.scriptPatch("om_dash_1", patchOutcome{status: http.StatusBadRequest, code: 230011})
	env2.fe.scriptCreateDelay(2 * time.Second)
	env2.fe.srv.Client().Timeout = 400 * time.Millisecond
	env2.pass(t)
	creates := env2.fe.recordedCreates()
	if len(creates) != 2 {
		t.Fatalf("replacement attempt must POST: %d creates", len(creates))
	}
	if row := env2.card(t); row.State != store.DashboardQuarantined {
		t.Fatalf("uncertain replacement create must quarantine: %+v", row)
	}
	if pins := env2.fe.recordedPins(); len(pins) != 1 {
		t.Fatalf("the dead card's pin is the only one: %v", pins)
	}
	env2.reopen(t)
	env2.fe.scriptCreateDelay(0)
	env2.pass(t)
	if n := len(env2.fe.recordedCreates()); n != 2 {
		t.Fatalf("uncertain replacement must not create again after restart: %d creates", n)
	}
}

// TestDashboardPinRefusalKeepsCardOperable pins the one-shot pin failure
// path: the refusal surfaces as a sanitized warning (no raw remote text),
// the pin is never retried, and the card stays fully operable — a later
// content change still PATCHes.
func TestDashboardPinRefusalKeepsCardOperable(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.fe.scriptPins(http.StatusForbidden, 99991672)
	env.pass(t)
	if n := len(env.fe.recordedCreates()); n != 1 {
		t.Fatalf("creates=%d", n)
	}
	if pins := env.fe.recordedPins(); len(pins) != 1 {
		t.Fatalf("the pin must be attempted exactly once: %v", pins)
	}
	if row := env.card(t); row.PinState != store.DashboardPinRefused {
		t.Fatalf("failed pin row: %+v", row)
	}
	if !strings.Contains(env.log.text(), "dashboard pin failed; card remains operable") {
		t.Fatalf("pin refusal must be disclosed: %s", env.log.text())
	}
	if strings.Contains(env.log.text(), "private-refusal") {
		t.Fatalf("unredacted pin failure surfaced: %s", env.log.text())
	}

	// No retry on further passes.
	env.pass(t)
	if n := len(env.fe.recordedPins()); n != 1 {
		t.Fatalf("failed pin must never retry: %d", n)
	}

	// The card remains operable: a changed view still PATCHes.
	env.daemon.mu.Lock()
	env.daemon.snapshot = digestSnapshotJSON(snapshot[0], snapshot[1])
	delete(env.daemon.details, "t3")
	env.daemon.mu.Unlock()
	env.pass(t)
	patches := env.fe.recordedPatches()
	if len(patches) != 1 || !strings.Contains(patches[0].content, "octo/demo#243") {
		t.Fatalf("card must stay operable after a pin failure: %+v", patches)
	}
	if row := env.card(t); row.State != store.DashboardLive {
		t.Fatalf("row after patch with failed pin: %+v", row)
	}
}

// TestDashboardPinCatchUpAfterReceiptCrash pins the first-pin window: a
// crash between the create receipt and the pin leaves pin_state=pending —
// the next pass attempts that first pin exactly once. A pinning marker left
// by a mid-pin crash is terminal: never repeated.
func TestDashboardPinCatchUpAfterReceiptCrash(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)

	// Simulate the crash: commit the create receipt and abandon before any
	// pin attempt.
	gen, acquired, err := env.db.BeginDashboardCreate(context.Background(), "main-bot", dashboardChat, "hash", "content")
	if err != nil || !acquired {
		t.Fatalf("seed create: %v %v", acquired, err)
	}
	if err := env.db.CompleteDashboardCreate(context.Background(), "main-bot", dashboardChat, gen, "om_dash_1"); err != nil {
		t.Fatal(err)
	}
	env.fe.setRemote("om_dash_1", "content")
	env.pass(t)
	if pins := env.fe.recordedPins(); len(pins) != 1 || pins[0] != "om_dash_1" {
		t.Fatalf("the first pending pin must be attempted: %v", pins)
	}
	if row := env.card(t); row.PinState != store.DashboardPinPinned {
		t.Fatalf("pin row after catch-up: %+v", row)
	}
	env.pass(t)
	if n := len(env.fe.recordedPins()); n != 1 {
		t.Fatalf("the pin must stay single-fire: %d", n)
	}

	// A mid-pin crash (pinning marker) is terminal for the pin.
	env2 := newDashboardEnv(t)
	snapshot2, details2 := dashboardBlockedFixtures()
	env2.setTasks(snapshot2, details2)
	gen, _, err = env2.db.BeginDashboardCreate(context.Background(), "main-bot", dashboardChat, "hash", "content")
	if err != nil {
		t.Fatal(err)
	}
	if err := env2.db.CompleteDashboardCreate(context.Background(), "main-bot", dashboardChat, gen, "om_dash_1"); err != nil {
		t.Fatal(err)
	}
	if acquired, err := env2.db.BeginDashboardPin(context.Background(), "main-bot", dashboardChat, "om_dash_1"); err != nil || !acquired {
		t.Fatalf("seed pinning marker: %v %v", acquired, err)
	}
	env2.pass(t)
	if n := len(env2.fe.recordedPins()); n != 0 {
		t.Fatalf("a pinning marker left by a crash must never retry: %d", n)
	}
}

// TestDashboardItemLineDownstreamOverflow pins the inline downstream
// disclosure: the exact count always renders, the 「等 N 个」 overflow
// suffix survives even with the longest legal issue identifiers, and the
// line stays inside its budget.
func TestDashboardItemLineDownstreamOverflow(t *testing.T) {
	longKey := func(n int) string {
		return "very-long-organization-name/" + strings.Repeat("r", 90) + "-" + strconv.Itoa(n) + "#" + strconv.Itoa(n)
	}
	ids := make([]string, 0, 40)
	for i := 1; i <= 40; i++ {
		ids = append(ids, longKey(i))
	}
	line := dashboardItemLine(dashboardItemView{
		key:           longKey(0),
		stage:         "等待输入",
		reason:        "原因：需要人工答复或补充信息",
		downstreamIDs: ids,
	})
	if !strings.Contains(line, "下游阻塞 40 个") {
		t.Fatalf("exact count lost: %s", line)
	}
	if !strings.Contains(line, "等 40 个") {
		t.Fatalf("inline overflow suffix lost: %s", line)
	}
	if utf8.RuneCountInString(line) > 600 {
		t.Fatalf("line exceeds the renderer bound: %d runes", utf8.RuneCountInString(line))
	}
	// Small lists render every identifier without an overflow suffix.
	short := dashboardItemLine(dashboardItemView{
		key: digestRepo + "#243", stage: "等待输入",
		downstreamIDs: []string{digestRepo + "#240", digestRepo + "#241"},
	})
	if !strings.Contains(short, "下游阻塞 2 个："+digestRepo+"#240、"+digestRepo+"#241") ||
		strings.Contains(short, "等 2 个") {
		t.Fatalf("small list must render verbatim: %s", short)
	}
	zero := dashboardItemLine(dashboardItemView{key: digestRepo + "#1", stage: "待批准合并"})
	if !strings.Contains(zero, "下游阻塞 0 个") {
		t.Fatalf("zero count must render: %s", zero)
	}
}

func TestDashboardExpiredRotation(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		pinStatus, pinCode     int
		unpinStatus, unpinCode int
		wantUnpin, wantPark    bool
	}{
		{name: "confirmed unpin preserves history", wantUnpin: true},
		{name: "definitive pin refusal needs no unpin", pinStatus: 403, pinCode: 99991672},
		{name: "uncertain pin needs unpin", pinStatus: 502, pinCode: 230046, wantUnpin: true},
		{name: "uncertain unpin parks across restart", unpinStatus: 502, unpinCode: 230046, wantUnpin: true, wantPark: true},
		{name: "unpin permission refusal parks", unpinStatus: 400, unpinCode: 230046, wantUnpin: true, wantPark: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			env.fe.scriptPins(tc.pinStatus, tc.pinCode)
			env.pass(t)
			env.fe.scriptPins(0, 0)
			env.fe.mu.Lock()
			env.fe.unpinStatus, env.fe.unpinCode = tc.unpinStatus, tc.unpinCode
			env.fe.mu.Unlock()
			env.fe.scriptPatch("om_dash_1", patchOutcome{status: http.StatusBadRequest, code: 230031})
			env.setTasks(nil, nil)
			env.pass(t)

			if tc.wantPark {
				if row := env.card(t); row.State != store.DashboardUnpinning || row.MessageID != "om_dash_1" {
					t.Fatalf("uncertain retirement must keep old identity: %+v", row)
				}
				env.reopen(t)
				env.fe.mu.Lock()
				env.fe.getOutcomes["om_dash_1"] = patchOutcome{status: http.StatusForbidden, code: 230110}
				env.fe.mu.Unlock()
				env.pass(t)
				env.fe.mu.Lock()
				unpins := len(env.fe.unpins)
				env.fe.mu.Unlock()
				if len(env.fe.recordedCreates()) != 1 || unpins != 1 {
					t.Fatal("restart must neither resend unpin nor create, even on a misleading permission response")
				}
				if log := env.log.text(); !strings.Contains(log, "recall the old dashboard") || strings.Contains(log, "private-refusal") {
					t.Fatal("missing actionable redacted retirement warning")
				}
				env.fe.mu.Lock()
				env.fe.getOutcomes["om_dash_1"] = patchOutcome{status: http.StatusBadRequest, code: 230110}
				env.fe.mu.Unlock()
				env.pass(t)
			}
			want := "create,pin,create,pin"
			if tc.wantUnpin {
				want = "create,pin,unpin,create,pin"
			}
			env.fe.mu.Lock()
			got := strings.Join(env.fe.operations, ",")
			_, oldCardExists := env.fe.remote["om_dash_1"]
			env.fe.mu.Unlock()
			if got != want {
				t.Fatalf("operations=%s, want %s", got, want)
			}
			if row := env.card(t); row.State != store.DashboardLive || row.MessageID != "om_dash_2" || !strings.Contains(row.Content, "无需人工介入") {
				t.Fatalf("expected a green replacement: %+v", row)
			}
			if !oldCardExists {
				t.Fatal("rotation must preserve the old card in chat history")
			}
		})
	}
}

func TestDashboardCrashPatchReconcilesOnFirstPass(t *testing.T) {
	for _, tc := range []struct {
		name string
		read patchOutcome
		want string
	}{
		{name: "pending body", want: store.DashboardLive},
		{name: "documented disappearance", read: patchOutcome{status: 400, code: 230110}, want: store.DashboardLive},
		{name: "generic not found", read: patchOutcome{status: 404, code: 230110}, want: store.DashboardQuarantined},
		{name: "permission refusal", read: patchOutcome{status: 400, code: 230050}, want: store.DashboardQuarantined},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			env.pass(t)
			card := env.card(t)
			green, err := feishu.RenderDashboardCard(feishu.DashboardCardContent{})
			if err != nil {
				t.Fatal(err)
			}
			if _, acquired, err := env.db.BeginDashboardPatch(context.Background(), "main-bot", dashboardChat, card.MessageID, card.ContentHash, dashboardFingerprint(green), green); err != nil || !acquired {
				t.Fatalf("seed patch marker: acquired=%v err=%v", acquired, err)
			}
			env.fe.setRemote(card.MessageID, green)
			env.fe.mu.Lock()
			env.fe.getOutcomes[card.MessageID] = tc.read
			env.fe.mu.Unlock()
			env.reopen(t)
			env.setTasks(nil, nil)
			env.pass(t)
			if row := env.card(t); row.State != tc.want {
				t.Fatalf("first pass left row in %s, want %s", row.State, tc.want)
			}
			wantCreates := 1
			if tc.read.status == 400 && tc.read.code == 230110 {
				wantCreates++
			}
			if len(env.fe.recordedCreates()) != wantCreates || len(env.fe.recordedPatches()) != 0 {
				t.Fatal("unexpected write after reconciliation")
			}
		})
	}
}

func TestDashboardReadRecoveryWithoutAnotherEvent(t *testing.T) {
	original := dashboardReadRecovery
	dashboardReadRecovery = 25 * time.Millisecond
	t.Cleanup(func() { dashboardReadRecovery = original })

	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.failSnapshot(http.StatusServiceUnavailable)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- env.app.runAttentionDashboard(ctx, ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitForDashboard(t, func() bool { return env.daemon.snapshotsGetTotal() > 0 }, "startup failed snapshot")
	env.failSnapshot(0)
	waitForDashboard(t, func() bool { return len(env.fe.recordedCreates()) == 1 }, "recovered startup creates")
	env.failDetail("t1", http.StatusServiceUnavailable)
	snapshot = snapshot[:2]
	env.setTasks(snapshot, details)
	snapshotCalls := env.daemon.snapshotsGetTotal()
	env.bridge.NotifyDashboardRefresh()
	waitForDashboard(t, func() bool { return env.daemon.snapshotsGetTotal() >= snapshotCalls+2 }, "idle recovery probes after failed event")
	if len(env.fe.recordedPatches()) != 0 {
		t.Fatal("incomplete detail reads must preserve the last good view")
	}
	env.failDetail("t1", 0)
	waitForDashboard(t, func() bool { return len(env.fe.recordedPatches()) == 1 }, "recovered detail refreshes")
}

func TestDashboardWriteRefusalDoesNotScheduleReadRecovery(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.pass(t)
	env.fe.scriptPatch("om_dash_1", patchOutcome{status: http.StatusForbidden, code: 99991672})
	env.setTasks(nil, nil)
	if incomplete := env.app.dashboardPass(context.Background(), context.Background(), nil); len(incomplete) != 0 {
		t.Fatal("a write refusal must not schedule automatic refresh")
	}
	if n := len(env.fe.recordedPatches()); n != 1 {
		t.Fatalf("patches=%d, want a single refused write", n)
	}
}

func TestDashboardCandidateOverflowDoesNotStarveRoute(t *testing.T) {
	env := newDashboardEnv(t)
	var snapshot []string
	details := make(map[string]string)
	for i := 1; i <= maxDigestDetailFetches+3; i++ {
		id := fmt.Sprintf("task%d", i)
		task := dashboardTaskJSON(id, fmt.Sprintf("%s#%d", digestRepo, i), digestRepo, "needs_input", "", "", i, nil)
		snapshot = append(snapshot, task)
		details[id] = digestDetailJSON(task, digestAttentionJSON(int64(i), id, "needs_input", digestFixtureClock))
	}
	env.setTasks(snapshot, details)
	env.pass(t)
	creates := env.fe.recordedCreates()
	if len(creates) != 1 || !strings.Contains(creates[0].content, "另有 3 个候选任务未逐项核对") ||
		strings.Contains(creates[0].content, "无需人工介入") {
		t.Fatal("a capped scan must publish its confirmed work with a visible overflow notice")
	}
}

func TestDashboardCredentialRefusalReleasesClaim(t *testing.T) {
	for _, operation := range []string{"create", "replacement", "patch"} {
		t.Run(operation, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			var previous *store.DashboardCard
			if operation != "create" {
				env.pass(t)
				previous = env.card(t)
				env.setTasks(nil, nil)
			}

			const invalidCredential = 99991663
			wantCreates, wantPatches := 1, 0
			switch operation {
			case "create":
				env.fe.scriptCreate(http.StatusOK, invalidCredential)
			case "replacement":
				wantCreates, wantPatches = 2, 1
				env.fe.scriptPatch(previous.MessageID, patchOutcome{status: http.StatusBadRequest, code: 230110})
				env.fe.scriptCreate(http.StatusOK, invalidCredential)
			case "patch":
				wantPatches = 1
				env.fe.scriptPatch(previous.MessageID, patchOutcome{status: http.StatusOK, code: invalidCredential})
			}
			env.pass(t)
			rejected := env.card(t)
			if rejected.Generation != "" || rejected.PendingHash != "" || rejected.PendingContent != "" {
				t.Fatalf("refusal left a durable claim: %+v", rejected)
			}
			if operation == "patch" {
				if rejected.State != store.DashboardLive || rejected.MessageID != previous.MessageID || rejected.ContentHash != previous.ContentHash {
					t.Fatalf("PATCH refusal changed acknowledged card: %+v", rejected)
				}
			} else {
				if rejected.State != store.DashboardAbsent {
					t.Fatalf("create refusal left card in %s", rejected.State)
				}
				if operation == "replacement" && rejected.Cause != store.DashboardReplacedCausePrefix+previous.MessageID {
					t.Fatalf("replacement lineage = %q", rejected.Cause)
				}
			}
			creates := env.fe.recordedCreates()
			if len(creates) != wantCreates || len(env.fe.recordedPatches()) != wantPatches {
				t.Fatal("credential refusal replayed a write inline")
			}

			env.fe.scriptCreate(0, 0)
			if previous != nil {
				env.fe.scriptPatch(previous.MessageID, patchOutcome{})
			}
			env.reopen(t)
			env.pass(t)
			recovered := env.card(t)
			if recovered.State != store.DashboardLive || recovered.MessageID == "" {
				t.Fatalf("independent startup refresh did not recover: %+v", recovered)
			}
			if operation == "patch" {
				if recovered.MessageID != previous.MessageID || recovered.ContentHash == previous.ContentHash ||
					len(env.fe.recordedPatches()) != 2 || len(env.fe.recordedCreates()) != 1 {
					t.Fatalf("PATCH recovery did not update the same card: %+v", recovered)
				}
			} else {
				retried := env.fe.recordedCreates()
				if len(retried) != wantCreates+1 || retried[wantCreates].uuid != creates[wantCreates-1].uuid {
					t.Fatal("create recovery did not reuse the refused create UUID")
				}
			}
		})
	}
}

func TestDashboardDrainWriteAdmission(t *testing.T) {
	for _, test := range []struct {
		name       string
		beforeGate bool
		expire     bool
	}{
		{name: "admitted receipt survives and pin stays pending"},
		{name: "token preparation stops before gate", beforeGate: true},
		{name: "operation expiry quarantines admitted create", expire: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			barrier := &dashboardRequestBarrier{reached: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(barrier.release) })
			defer release()
			env.fe.mu.Lock()
			if test.beforeGate {
				env.fe.authBarrier = barrier
			} else {
				env.fe.createBarrier = barrier
			}
			env.fe.mu.Unlock()

			drain, stop := context.WithCancel(context.Background())
			defer stop()
			operation, expire := context.WithCancelCause(context.Background())
			defer expire(context.Canceled)
			done := make(chan error, 1)
			go func() { done <- env.app.runAttentionDashboard(drain, operation) }()
			select {
			case <-barrier.reached:
			case <-time.After(4 * time.Second):
				t.Fatal("dashboard did not reach the request barrier")
			}
			stop()
			env.bridge.NotifyDashboardRefresh()
			if test.expire {
				expire(context.DeadlineExceeded)
			} else if !test.beforeGate {
				release()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("dashboard did not finish draining")
			}

			if len(env.fe.recordedPins()) != 0 {
				t.Fatal("draining dashboard dispatched a pin")
			}
			if test.beforeGate {
				row, err := env.db.DashboardCard(context.Background(), "main-bot", dashboardChat)
				if err != nil || row != nil || len(env.fe.recordedCreates()) != 0 {
					t.Fatalf("dashboard acquired or dispatched during drain: row=%+v err=%v", row, err)
				}
				return
			}
			if len(env.fe.recordedCreates()) != 1 {
				t.Fatal("dashboard did not dispatch exactly the admitted create")
			}
			row := env.card(t)
			if test.expire {
				if row.State != store.DashboardQuarantined || row.MessageID != "" {
					t.Fatalf("expired operation lost uncertainty: %+v", row)
				}
			} else if row.State != store.DashboardLive || row.MessageID != "om_dash_1" || row.PinState != store.DashboardPinPending {
				t.Fatalf("admitted receipt did not survive drain: %+v", row)
			}
		})
	}
}

func TestDashboardIdlePatchReconciliation(t *testing.T) {
	original := dashboardReadRecovery
	dashboardReadRecovery = 35 * time.Millisecond
	t.Cleanup(func() { dashboardReadRecovery = original })

	for _, name := range []string{"same refresh", "startup rehydration", "receipt persistence failure", "desired changed before proof"} {
		t.Run(name, func(t *testing.T) {
			env := newDashboardEnv(t)
			snapshot, details := dashboardBlockedFixtures()
			env.setTasks(snapshot, details)
			env.pass(t)
			initial := env.card(t)
			env.setTasks(nil, nil)

			if name == "receipt persistence failure" {
				err := env.db.Change(context.Background(), func(tx *store.Tx) error {
					_, err := tx.Exec(`CREATE TRIGGER reject_dashboard_patch_receipt
						BEFORE UPDATE ON dashboard_cards
						WHEN OLD.state='patching' AND NEW.state='live'
						BEGIN SELECT RAISE(FAIL, 'offline receipt failure'); END`)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				env.fe.scriptPatch(initial.MessageID, patchOutcome{status: http.StatusBadGateway, code: 99991663})
			}
			if name == "startup rehydration" {
				env.pass(t)
				env.reopen(t)
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- env.app.runAttentionDashboard(ctx, ctx) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()

			if name != "receipt persistence failure" {
				waitForDashboard(t, func() bool {
					return len(env.fe.recordedGets()) >= 1
				}, "idle GET of the old view")
				parked := env.card(t)
				if parked.State != store.DashboardQuarantined || parked.ContentHash != initial.ContentHash {
					t.Fatalf("old view changed the acknowledged card: %+v", parked)
				}
				if name == "desired changed before proof" {
					env.setTasks(snapshot, details)
					waitForDashboard(t, func() bool { return len(env.fe.recordedGets()) >= 2 }, "another old view after desired state changed")
					if len(env.fe.recordedPatches()) != 1 {
						t.Fatal("changed work caused a write before proof")
					}
					env.fe.scriptPatch(initial.MessageID, patchOutcome{})
					env.fe.setRemote(initial.MessageID, parked.PendingContent)
					waitForDashboard(t, func() bool {
						row := env.card(t)
						return len(env.fe.recordedPatches()) == 2 && row.State == store.DashboardLive &&
							row.MessageID == initial.MessageID && row.ContentHash == initial.ContentHash
					}, "new desired view to replace the proven update")
					return
				}
				env.fe.setRemote(initial.MessageID, parked.PendingContent)
			}
			waitForDashboard(t, func() bool {
				row := env.card(t)
				return row.State == store.DashboardLive && row.ContentHash != initial.ContentHash
			}, "idle reconciliation of the intended PATCH")
			if row := env.card(t); row.MessageID != initial.MessageID || row.PendingHash != "" {
				t.Fatalf("idle GET changed message identity or left the claim: %+v", row)
			}
			if gets := env.fe.recordedGets(); len(gets) == 0 || (name != "receipt persistence failure" && len(gets) < 2) {
				t.Fatalf("reconciliation GETs = %v", gets)
			}
			if len(env.fe.recordedPatches()) != 1 || len(env.fe.recordedCreates()) != 1 {
				t.Fatal("idle reconciliation replayed a write")
			}
		})
	}
}

func TestDashboardIdlePatchBudgetAndGuidance(t *testing.T) {
	original := dashboardReadRecovery
	dashboardReadRecovery = 25 * time.Millisecond
	t.Cleanup(func() { dashboardReadRecovery = original })
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.pass(t)
	initial := env.card(t)
	env.setTasks(nil, nil)
	env.fe.scriptPatch(initial.MessageID, patchOutcome{status: http.StatusBadGateway, code: 99991663})
	other := env.cfg.Routes[0]
	other.ChatID = "oc_other_chat"
	env.app.Config.Routes = append(env.app.Config.Routes, other)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- env.app.runAttentionDashboard(ctx, ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	waitForDashboard(t, func() bool { return len(env.fe.recordedGets()) >= 1 }, "first read of the old view")
	// A GET failure with a deletion-looking body must leave the exact card
	// parked. Changed desired work would create on the unrelated route.
	env.fe.mu.Lock()
	env.fe.getOutcomes[initial.MessageID] = patchOutcome{status: http.StatusBadGateway, code: 230110}
	env.fe.mu.Unlock()
	env.setTasks(snapshot, details)
	waitForDashboard(t, func() bool {
		return len(env.fe.recordedGets()) >= dashboardReconcileAttempts
	}, "idle GET budget")
	time.Sleep(3 * dashboardReadRecovery)
	if gets := env.fe.recordedGets(); len(gets) != dashboardReconcileAttempts {
		t.Fatalf("GET budget was not bounded: %v", gets)
	}
	if row := env.card(t); row.State != store.DashboardQuarantined || row.ContentHash != initial.ContentHash {
		t.Fatalf("old view or failed GET released the claim: %+v", row)
	}
	if len(env.fe.recordedCreates()) != 1 || len(env.fe.recordedPatches()) != 1 || env.daemon.snapshotsGetTotal() != 2 {
		t.Fatal("idle PATCH recovery scanned tasks, dispatched a write, or refreshed an unrelated route")
	}
	logged := env.log.text()
	for _, want := range []string{"dashboard PATCH quarantined", "ask a chat administrator", "restart the bridge", initial.MessageID, "status=502 code=230110"} {
		if !strings.Contains(logged, want) {
			t.Errorf("recovery warning missing %q: %s", want, logged)
		}
	}
	if strings.Contains(logged, "private-refusal") {
		t.Fatal("Feishu response body leaked into recovery warning")
	}
}

func TestDashboardDrainDefersAuthorizedReplacement(t *testing.T) {
	env := newDashboardEnv(t)
	snapshot, details := dashboardBlockedFixtures()
	env.setTasks(snapshot, details)
	env.pass(t)
	initial := env.card(t)
	env.setTasks(nil, nil)
	env.fe.scriptPatch(initial.MessageID, patchOutcome{status: http.StatusBadRequest, code: 230110})
	barrier := &dashboardRequestBarrier{reached: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(barrier.release) })
	defer release()
	env.fe.mu.Lock()
	env.fe.patchBarrier = barrier
	env.fe.mu.Unlock()

	drain, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- env.app.runAttentionDashboard(drain, context.Background()) }()
	select {
	case <-barrier.reached:
	case <-time.After(4 * time.Second):
		t.Fatal("dashboard did not send the PATCH")
	}
	stop()
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("dashboard did not drain")
	}
	row := env.card(t)
	if row.State != store.DashboardAbsent || row.Cause != store.DashboardReplacedCausePrefix+initial.MessageID {
		t.Fatalf("admitted PATCH lost its disappearance receipt: %+v", row)
	}
	if len(env.fe.recordedCreates()) != 1 || len(env.fe.recordedPins()) != 1 {
		t.Fatal("dashboard dispatched the replacement during drain")
	}

	env.pass(t)
	replacement := env.card(t)
	if replacement.State != store.DashboardLive || replacement.MessageID == initial.MessageID || len(env.fe.recordedCreates()) != 2 {
		t.Fatalf("independent refresh did not use authorized replacement: %+v", replacement)
	}
}
