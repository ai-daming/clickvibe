package app

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Dispatch-gate fixture for the informational wait notice (issue #455
// release hardening): a pending row in a real store, a fake Feishu
// transport recording every send UUID, and a fake daemon detail endpoint
// carrying the agreed external_wait_episode projection.
type waitNoticeGateHarness struct {
	app *App
	db  *store.Store

	daemonMu sync.Mutex
	detail   string // raw task detail JSON served by the fake daemon

	failNext    atomic.Int32 // reply calls that must answer 500 first
	refuseNext  atomic.Int32 // reply calls Feishu definitively refuses (4xx)
	tornNext    atomic.Int32 // reply calls whose response is lost after acceptance
	feishuMu    sync.Mutex
	sends       []string // recorded reply UUIDs (accepted attempts included)
}

const (
	gateNode    = "daming-ubuntu"
	gateTask    = "t1"
	gateIssue   = "1b-coach/mr-1b#7"
	gateRoot    = "om_gate_root"
	gateChat    = "oc_gate"
	gateBotName = "main-bot"
)

func newWaitNoticeGateHarness(t *testing.T) *waitNoticeGateHarness {
	t.Helper()
	db, err := store.Open(t.TempDir() + "/gate.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	h := &waitNoticeGateHarness{db: db}
	h.setDetail(`{"first_failed_at":"2026-12-11T08:00:00Z"}`, "queued")
	// The bound topic is the delivery authority the gate validates against.
	if _, err := db.ReserveExternalBinding(t.Context(), store.Binding{
		IssueKey: gateIssue, TaskID: gateTask, DaemonNodeID: gateNode,
		Bot: gateBotName, ChatID: gateChat, RootMessageID: gateRoot, ThreadID: "ot_gate",
	}, store.Outbox{Key: "root:" + gateIssue, Payload: []byte(`{"text":"root"}`)}); err != nil {
		t.Fatal(err)
	}

	daemonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/tasks/"+gateTask {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		h.daemonMu.Lock()
		body := h.detail
		h.daemonMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(daemonSrv.Close)

	feSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":"tk","expire":7200}`)
		case r.URL.Path == "/open-apis/im/v1/messages/"+gateRoot+"/reply":
			var reply struct {
				UUID string `json:"uuid"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reply)
			// Record every attempted UUID, including ambiguous failures: the
			// single-POST proof counts exactly these attempts.
			h.feishuMu.Lock()
			h.sends = append(h.sends, reply.UUID)
			h.feishuMu.Unlock()
			if h.refuseNext.Add(-1) >= 0 {
				// A definite refusal: Feishu processed and rejected this
				// message — proven absent, deterministic on retry, parked
				// with the truthful cause.
				w.Header().Set("Content-Length", "200")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"code":230002}`)
				return
			}
			if h.failNext.Add(-1) >= 0 {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(w, `{"code":99991668,"msg":"ambiguous"}`)
				return
			}
			if h.tornNext.Add(-1) >= 0 {
				// The message was ACCEPTED and stays visible, but the
				// response is lost mid-read: the bridge's outcome is
				// unknown, which is exactly the parking case.
				w.Header().Set("Content-Length", "200")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, `{"code":0}`)
				return
			}
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":"om_sent_%d"}}`, len(h.sends))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(feSrv.Close)

	route := config.Route{
		Bot: gateBotName, ChatID: gateChat, Repo: "1b-coach/mr-1b",
		GHConfigDir: "/etc/gh", NotifyMode: "compact", AllowIntake: true,
		MergeApprovers: []string{"ou_admin"},
	}
	cfg := &config.Config{Routes: []config.Route{route}, Bots: map[string]config.Bot{
		gateBotName: {AppID: "cli", AppSecret: "s", Domain: feSrv.URL, OpenID: "ou_bot"},
	}}
	owner := daemonclient.New(gateNode, daemonSrv.URL, "t", nil)
	a := &App{
		Config: cfg,
		Store:  db,
		Bridge: &bridge.Service{
			Config: cfg, Store: db,
			Owners: map[string]*daemonclient.Client{"1b-coach/mr-1b": owner},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
		Bots: map[string]*feishu.Client{
			gateBotName: feishu.New(feishu.Options{
				AppID: "cli", AppSecret: "s", Domain: feSrv.URL, OpenID: "ou_bot",
			}),
		},
		Routing: map[string]*daemonclient.Client{"1b-coach/mr-1b": owner},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	h.app = a
	return h
}

// setDetail rewrites the fake daemon's task detail. episodeJSON is the raw
// external_wait_episode value ("", "{}" or a full object); an empty value
// means an older daemon wire.
func (h *waitNoticeGateHarness) setDetail(episodeJSON, state string) {
	episode := ""
	if episodeJSON != "" {
		episode = `"external_wait_episode":` + episodeJSON + `,`
	}
	h.daemonMu.Lock()
	h.detail = fmt.Sprintf(`{"id":%q,"issue_key":%q,"repo":"1b-coach/mr-1b","issue_number":7,%s"state":%q}`,
		gateTask, gateIssue, episode, state)
	h.daemonMu.Unlock()
}

// setDetailWithOverlay renders the older-daemon wire: no episode projection,
// the parked overlay carrying the same episode identity.
func (h *waitNoticeGateHarness) setDetailWithOverlay(state string) {
	h.daemonMu.Lock()
	h.detail = fmt.Sprintf(`{"id":%q,"issue_key":%q,"repo":"1b-coach/mr-1b","issue_number":7,"state":%q,
		"external_wait":{"phase":"running","class":"waitable","reason":"timed out","attempts":2,
		"first_failed_at":"2026-12-11T08:00:00Z","next_attempt_at":"2026-12-11T08:05:00Z"}}`,
		gateTask, gateIssue, state)
	h.daemonMu.Unlock()
}

func (h *waitNoticeGateHarness) seedNotice(t *testing.T, firstFailed time.Time, dispatching bool) string {
	t.Helper()
	payload := store.OutboundPayload{
		Text:   "⏳ Issue #7 已自动等待 65 分钟。不需要操作，恢复后自动继续。",
		ReplyTo: gateRoot,
		WaitNotice: &store.WaitNoticeJournal{
			NodeID:           gateNode,
			TaskID:           gateTask,
			IssueKey:         gateIssue,
			EpisodeStartedAt: firstFailed.UTC().Format(time.RFC3339Nano),
		},
		WaitNoticeDispatching: dispatching,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	key := "wait-notice:" + gateIssue + ":" + gateNode + ":" + gateTask + ":" +
		fmt.Sprint(firstFailed.UnixNano())
	if _, err := h.db.EnqueueOutbox(t.Context(), store.Outbox{
		Key: key, Bot: gateBotName, ChatID: gateChat, ThreadID: "ot_gate",
		RootMessageID: gateRoot, IssueKey: gateIssue, Payload: encoded,
	}); err != nil {
		t.Fatal(err)
	}
	return key
}

func (h *waitNoticeGateHarness) sendsSoFar() []string {
	h.feishuMu.Lock()
	defer h.feishuMu.Unlock()
	return append([]string{}, h.sends...)
}

func (h *waitNoticeGateHarness) deliverOnce(t *testing.T, key string) {
	t.Helper()
	item, err := h.db.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatalf("outbox %s: %v", key, err)
	}
	h.app.deliver(t.Context(), item)
}

func (h *waitNoticeGateHarness) rowStatus(t *testing.T, key string) string {
	t.Helper()
	item, err := h.db.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatalf("outbox %s: %v", key, err)
	}
	return item.Status
}

var gateEpisodeStart = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

// TestWaitNoticeDispatchGate verifies the first-send boundary of the
// informational wait notice: exact episode identity right before the only
// send, honest parking on undecided evidence, and the generic replay
// policy past the first attempt (same UUID, no gate re-run).
func TestWaitNoticeDispatchGate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		episode       string // raw external_wait_episode value ("" = older daemon)
		state         string
		overlay       bool // older-daemon wire: detail carries the parked overlay
		dispatching   bool
		refusal       bool // Feishu definitively refuses the POST (4xx)
		wantSends     int
		wantStatus    string
		wantMarkerSet bool
	}{
		{name: "live matching episode delivers", episode: `{"first_failed_at":"2026-12-11T08:00:00Z"}`, state: "queued", wantSends: 1, wantStatus: store.OutboxSent, wantMarkerSet: true},
		{name: "active attempt with live episode delivers", episode: `{"first_failed_at":"2026-12-11T08:00:00Z"}`, state: "running", wantSends: 1, wantStatus: store.OutboxSent, wantMarkerSet: true},
		{name: "ended episode cancels", episode: `{}`, state: "running", wantSends: 0, wantStatus: store.OutboxSent},
		{name: "later episode cancels", episode: `{"first_failed_at":"2026-12-11T10:00:00Z"}`, state: "queued", wantSends: 0, wantStatus: store.OutboxSent},
		{name: "terminal state cancels", episode: "", state: "merged", wantSends: 0, wantStatus: store.OutboxSent},
		{name: "reconcile cancels", episode: "", state: "reconcile", wantSends: 0, wantStatus: store.OutboxSent},
		{name: "older daemon matching overlay delivers", episode: "", overlay: true, state: "queued", wantSends: 1, wantStatus: store.OutboxSent, wantMarkerSet: true},
		{name: "restart with prior checkpoint parks", episode: `{}`, state: "running", dispatching: true, wantSends: 0, wantStatus: store.OutboxParked},
		{name: "definite refusal parks with the truth", episode: `{"first_failed_at":"2026-12-11T08:00:00Z"}`, state: "queued", refusal: true, wantSends: 1, wantStatus: store.OutboxParked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newWaitNoticeGateHarness(t)
			if tc.overlay {
				h.setDetailWithOverlay(tc.state)
			} else {
				h.setDetail(tc.episode, tc.state)
			}
			if tc.refusal {
				h.failNext.Store(1)
				h.refuseNext.Store(1)
			}
			key := h.seedNotice(t, gateEpisodeStart, tc.dispatching)
			h.deliverOnce(t, key)
			if got := h.rowStatus(t, key); got != tc.wantStatus {
				t.Fatalf("row status = %q, want %q", got, tc.wantStatus)
			}
			if got := len(h.sendsSoFar()); got != tc.wantSends {
				t.Fatalf("feishu sends = %d, want %d", got, tc.wantSends)
			}
			if !tc.wantMarkerSet {
				return
			}
			item, err := h.db.OutboxItem(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			var payload store.OutboundPayload
			if json.Unmarshal(item.Payload, &payload) != nil || !payload.WaitNoticeDispatching {
				t.Fatalf("dispatching marker missing after send: %+v", payload)
			}
		})
	}
}

// TestWaitNoticeDispatchGateUndecidedKeepsRow: a failed freshness read is
// undecided — the row stays pending under the existing retry deadline and
// nothing is posted after an indeterminate check.
func TestWaitNoticeDispatchGateUndecidedKeepsRow(t *testing.T) {
	h := newWaitNoticeGateHarness(t)
	// Point the owner at a dead daemon so the bounded gate read fails.
	dead := daemonclient.New(gateNode, "http://127.0.0.1:1", "t", nil)
	h.app.Bridge.Owners["1b-coach/mr-1b"] = dead
	h.app.Routing["1b-coach/mr-1b"] = dead
	key := h.seedNotice(t, gateEpisodeStart, false)
	h.deliverOnce(t, key)
	if got := h.rowStatus(t, key); got != store.OutboxPending {
		t.Fatalf("undecided gate parked the row: %q", got)
	}
	if got := len(h.sendsSoFar()); got != 0 {
		t.Fatalf("undecided gate sent %d messages", got)
	}
}

// TestWaitNoticeLostResponseParksWithSinglePost proves the single-dispatch
// checkpoint against the worst case: Feishu ACCEPTS the message (it is
// visible) but the response is lost. The claimed checkpoint plus the
// ambiguous outcome park the row locally — exactly one POST, exactly one
// visible notification, and a restart/replay never produces a second write.
func TestWaitNoticeLostResponseParksWithSinglePost(t *testing.T) {
	h := newWaitNoticeGateHarness(t)
	h.tornNext.Store(1)
	key := h.seedNotice(t, gateEpisodeStart, false)
	h.deliverOnce(t, key)
	if got := h.rowStatus(t, key); got != store.OutboxParked {
		t.Fatalf("lost response must park the row: %q", got)
	}
	sends := h.sendsSoFar()
	if len(sends) != 1 || sends[0] == "" {
		t.Fatalf("accepted posts = %q, want exactly one", sends)
	}
	// Restart/replay: the parked row never re-enters delivery; a direct
	// dispatch of the same row is also refused by its checkpoint.
	item, err := h.db.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	h.app.deliver(t.Context(), item)
	if got := len(h.sendsSoFar()); got != 1 {
		t.Fatalf("replay produced a second remote write: %d posts", got)
	}
	if got := h.rowStatus(t, key); got != store.OutboxParked {
		t.Fatalf("replay disturbed the parked row: %q", got)
	}
}

// TestWaitGroupNoticeSingleDispatch applies the same proof to the
// actionable group notification path: acceptance with a lost response
// parks after exactly one POST, and replays stay inert.
func TestWaitGroupNoticeSingleDispatch(t *testing.T) {
	h := newWaitNoticeGateHarness(t)
	h.tornNext.Store(1)
	payload := store.OutboundPayload{
		Text:           "⚠️ 外部依赖需要人工处理：凭据失效。受影响任务：#7（共 1 个）。",
		ReplyTo:        gateRoot,
		MentionOpenIDs: []string{"ou_admin"},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Join([]string{"wait-group", gateNode, "g1", "200", gateBotName, gateChat}, ":")
	if _, err := h.db.EnqueueOutbox(t.Context(), store.Outbox{
		Key: key, Bot: gateBotName, ChatID: gateChat, ThreadID: "ot_gate",
		RootMessageID: gateRoot, IssueKey: gateIssue, Payload: encoded,
	}); err != nil {
		t.Fatal(err)
	}
	h.deliverOnce(t, key)
	if got := h.rowStatus(t, key); got != store.OutboxParked {
		t.Fatalf("group notice lost response must park: %q", got)
	}
	if got := len(h.sendsSoFar()); got != 1 {
		t.Fatalf("group notice posts = %d, want exactly one", got)
	}
	item, err := h.db.OutboxItem(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	h.app.deliver(t.Context(), item)
	if got := len(h.sendsSoFar()); got != 1 {
		t.Fatalf("group replay produced a second remote write: %d posts", got)
	}
}
