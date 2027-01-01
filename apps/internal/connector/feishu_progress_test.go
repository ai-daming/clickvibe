package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// progressReq is one observed Feishu card request: the first send POSTs into
// the topic root, every later update PATCHes the persisted message in place.
type progressReq struct {
	kind string // "post", "patch" or "delete"
	id   string // topic root for posts, card message id for patches/deletes
	uuid string // the dedup uuid the client put in the request body
	body []byte
}

// progressFeishu is the fake Feishu endpoint with synchronous request
// capture. Hooks answer inline; requests land on reqs before the response,
// so a synchronous emit always leaves its request observable.
type progressFeishu struct {
	mu         sync.Mutex
	seq        int
	dedup      bool                        // when set, a repeated uuid returns the original message id, like the provider
	seen       map[string]string           // uuid -> first message id, only with dedup
	postHook   func(seq int) (int, string) // HTTP status + message id; nil = succeed
	patchHook  func() (int, int)           // HTTP status + Feishu code; nil = succeed
	patchDrop  bool                        // apply nothing, hijack and close the connection: a lost answer (unknown outcome)
	deleteHook func() (int, int)           // HTTP status + Feishu code for recalls; nil = succeed
	blockFor   string                      // when set, the PATCH to this message id waits
	block      chan struct{}               // closed to release the held PATCH
	reqs       chan progressReq
	posts      atomic.Int64
	patches    atomic.Int64
	deletes    atomic.Int64
	server     *httptest.Server
}

func newProgressFeishu(t *testing.T) *progressFeishu {
	t.Helper()
	pf := &progressFeishu{reqs: make(chan progressReq, 64)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+fsTokenPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"tok-fs-prog","expire":3600}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		root := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[4]
		var env struct {
			UUID string `json:"uuid"`
		}
		_ = json.Unmarshal(raw, &env)
		pf.mu.Lock()
		pf.posts.Add(1)
		pf.seq++
		seq, hook := pf.seq, pf.postHook
		pf.mu.Unlock()
		pf.reqs <- progressReq{kind: "post", id: root, uuid: env.UUID, body: raw}
		status, id := http.StatusOK, fmt.Sprintf("om_prog_%d", seq)
		if hook != nil {
			status, id = hook(seq)
		}
		pf.mu.Lock()
		if pf.dedup {
			if pf.seen == nil {
				pf.seen = map[string]string{}
			}
			if prev, ok := pf.seen[env.UUID]; ok && status == http.StatusOK {
				// Provider dedup: the uuid is already spent, no new message is
				// created and the original message id comes back.
				pf.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, prev)
				return
			}
			pf.seen[env.UUID] = id
		}
		pf.mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
	})
	// The real anchor POST targets the collection endpoint without a
	// trailing slash (receive_id_type=chat_id); the reply subtree below
	// never matches it, so the anchor rides this handler.
	mux.HandleFunc("POST /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("receive_id_type") != "chat_id" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var env struct {
			UUID      string `json:"uuid"`
			ReceiveID string `json:"receive_id"`
		}
		_ = json.Unmarshal(raw, &env)
		pf.mu.Lock()
		pf.posts.Add(1)
		pf.seq++
		seq, hook := pf.seq, pf.postHook
		pf.mu.Unlock()
		pf.reqs <- progressReq{kind: "post", id: env.ReceiveID, uuid: env.UUID, body: raw}
		status, id := http.StatusOK, fmt.Sprintf("om_prog_%d", seq)
		if hook != nil {
			status, id = hook(seq)
		}
		pf.mu.Lock()
		if pf.dedup {
			if pf.seen == nil {
				pf.seen = map[string]string{}
			}
			if prev, ok := pf.seen[env.UUID]; ok && status == http.StatusOK {
				pf.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, prev)
				return
			}
			pf.seen[env.UUID] = id
		}
		pf.mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
	})
	mux.HandleFunc("PATCH /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		id := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[4]
		pf.mu.Lock()
		pf.patches.Add(1)
		hook, drop, held, block := pf.patchHook, pf.patchDrop, pf.blockFor, pf.block
		pf.mu.Unlock()
		pf.reqs <- progressReq{kind: "patch", id: id, body: raw}
		if id == held && block != nil {
			<-block
		}
		if drop {
			// The provider never answers: the connection just closes. The
			// client sees a transport error, the exact fsOutcomeUnknown case.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		status, code := http.StatusOK, 0
		if hook != nil {
			status, code = hook()
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
		}
		msg := "fake"
		if status != http.StatusOK || code != 0 {
			// Failure payloads carry the tenant credentials so the redaction
			// assertions on logged diagnostics are real, not vacuous.
			msg = "fake tenant tok-fs-prog app s3cret-app"
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":%d,"msg":%q}`, code, msg)
	})
	mux.HandleFunc("DELETE /open-apis/im/v1/messages/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[4]
		pf.mu.Lock()
		pf.deletes.Add(1)
		hook := pf.deleteHook
		pf.mu.Unlock()
		pf.reqs <- progressReq{kind: "delete", id: id}
		status, code := http.StatusOK, 0
		if hook != nil {
			status, code = hook()
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
		}
		msg := "fake"
		if status != http.StatusOK || code != 0 {
			msg = "fake tenant tok-fs-prog app s3cret-app"
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":%d,"msg":%q}`, code, msg)
	})
	pf.server = httptest.NewServer(mux)
	t.Cleanup(pf.server.Close)
	return pf
}

// progressClock is the single test clock: the store's now reads it, so the
// throttle window advances only when the test advances it.
type progressClock struct{ at atomic.Int64 }

func newProgressClock() *progressClock {
	c := &progressClock{}
	c.at.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	return c
}

func (c *progressClock) Now() time.Time      { return time.Unix(0, c.at.Load()) }
func (c *progressClock) Add(d time.Duration) { c.at.Add(int64(d)) }

type progressTest struct {
	t      *testing.T
	desk   *mockDesk
	feishu *progressFeishu
	eng    *Engine
	hub    *feishuHub
	clock  *progressClock
}

// newProgressTest builds one engine + hub pair against the fake Feishu
// endpoint. dataDir "" keeps the store in memory; reuse pf and the same dir
// to simulate a restart against the same Feishu tenant with fresh process
// state.
func newProgressTest(t *testing.T, dataDir string, pf *progressFeishu) *progressTest {
	t.Helper()
	if pf == nil {
		pf = newProgressFeishu(t)
	}
	clock := newProgressClock()
	cfg := Config{DataDir: dataDir, Feishu: FeishuConfig{
		BaseURL:           pf.server.URL,
		AppID:             "cli_x",
		AppSecret:         "s3cret-app",
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a"},
	}}
	eng, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	eng.st.now = clock.Now
	hub := newFeishuHub(eng, cfg.Feishu)
	return &progressTest{t: t, desk: eng.desk.(*mockDesk), feishu: pf, eng: eng, hub: hub, clock: clock}
}

// bindConv binds the issue's dedicated auto topic conversation (#1142) with
// a known bound root: progress and every execution-time notice land there,
// never in the original demand topic. The chat and reused parameters keep
// the helper's shape; the auto identity carries no proposer, so group
// membership is the permission boundary.
func (pt *progressTest) bindConv(project, issue, chat, root, openID string, reused bool) *conversation {
	pt.t.Helper()
	pt.eng.mu.Lock()
	defer pt.eng.mu.Unlock()
	c := fsOwnedConv(pt.eng, fsAutoUser, project, chat)
	c.Auto, c.Root, c.IssueID, c.Reused = true, root, issue, reused
	if err := pt.eng.st.save(); err != nil {
		pt.t.Fatalf("persist binding: %v", err)
	}
	return c
}

func (pt *progressTest) conv(id string) *conversation {
	pt.t.Helper()
	pt.eng.mu.Lock()
	defer pt.eng.mu.Unlock()
	return pt.eng.st.st.Convs[id]
}

// emit fires one progress tick exactly as the Server would: one
// synchronous, per-issue serialized call outside every lock.
func (pt *progressTest) emit(project, issue string, s protocol.ProgressSummary, started bool) {
	pt.t.Helper()
	pt.desk.emitProgress(project, issue, s, started)
}

func (pt *progressTest) waitReq() progressReq {
	pt.t.Helper()
	select {
	case r := <-pt.feishu.reqs:
		return r
	case <-time.After(5 * time.Second):
		pt.t.Fatal("timed out waiting for a Feishu card request")
		return progressReq{}
	}
}

// assertNoReq is deterministic: the callback runs synchronously, so once an
// emit returned, no further request can appear for it.
func (pt *progressTest) assertNoReq() {
	pt.t.Helper()
	select {
	case r := <-pt.feishu.reqs:
		pt.t.Fatalf("unexpected Feishu card request: %s %s %s", r.kind, r.id, r.body)
	default:
	}
}

func progressCardOf(t *testing.T, r progressReq) map[string]any {
	t.Helper()
	var env struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(r.body, &env); err != nil || env.Content == "" {
		t.Fatalf("card envelope: %v (%s)", err, r.body)
	}
	var card map[string]any
	if err := json.Unmarshal([]byte(env.Content), &card); err != nil {
		t.Fatalf("card content: %v (%s)", err, env.Content)
	}
	return card
}

func cardText(t *testing.T, card map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	return string(raw)
}

func cardMarkdown(t *testing.T, card map[string]any) string {
	t.Helper()
	body, _ := card["body"].(map[string]any)
	elems, _ := body["elements"].([]any)
	var out string
	for _, el := range elems {
		m, _ := el.(map[string]any)
		if m["tag"] == "markdown" {
			out += m["content"].(string) + "\n"
		}
	}
	return out
}

func cardHeaderTemplate(t *testing.T, card map[string]any) any {
	t.Helper()
	header, _ := card["header"].(map[string]any)
	return header["template"]
}

// captureProgressLogs redirects one hub's log sink into the returned
// buffer; the process-wide logger stays untouched so parallel tests
// never race on shared log state.
func captureProgressLogs(t *testing.T, h *feishuHub) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := h.logf
	h.logf = func(format string, args ...any) { fmt.Fprintf(&buf, format, args...) }
	t.Cleanup(func() { h.logf = prev })
	return &buf
}

// ---- first card, in-place updates, key changes bypass the throttle ----

func TestFeishuProgressFirstCardThenPatch(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)

	// started=true confirms the start: exactly one card, posted into the
	// original topic root.
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "收集需求", NeedsAction: true}, true)
	first := pt.waitReq()
	if first.kind != "post" || first.id != "om_r1" {
		t.Fatalf("first event must POST into the original root, got %s %s", first.kind, first.id)
	}
	card := progressCardOf(t, first)
	if card["schema"] != "2.0" {
		t.Fatalf("card schema: %v", card["schema"])
	}
	if cfg, _ := card["config"].(map[string]any); cfg["update_multi"] != true {
		t.Fatalf("card must allow in-place updates: %v", card["config"])
	}
	if text := cardText(t, card); strings.Contains(text, "button") {
		t.Fatalf("progress card must have no buttons: %s", text)
	}
	header, _ := card["header"].(map[string]any)
	title, _ := header["title"].(map[string]any)
	if title["content"] != "#demo-1 开发进展" || header["template"] != "orange" {
		t.Fatalf("unexpected header: %v %v", title["content"], header["template"])
	}
	if md := cardMarkdown(t, card); !strings.Contains(md, "阶段：requirements") ||
		!strings.Contains(md, "收集需求") || !strings.Contains(md, "需要你拍板") {
		t.Fatalf("card must show the safe facts and the fixed copy: %q", md)
	}
	if got := pt.conv(c.ID).ProgressCardID; got != "om_prog_1" {
		t.Fatalf("first-send message id must persist, got %q", got)
	}

	// A stage change bypasses the throttle and updates the same card in
	// place — never a second card.
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "正在实现"}, false)
	patch := pt.waitReq()
	if patch.kind != "patch" || patch.id != "om_prog_1" {
		t.Fatalf("stage change must PATCH the persisted card, got %s %s", patch.kind, patch.id)
	}
	card = progressCardOf(t, patch)
	if md := cardMarkdown(t, card); !strings.Contains(md, "阶段：development") ||
		!strings.Contains(md, "当前无需你操作") {
		t.Fatalf("update must carry stage and no-action copy: %q", md)
	}
	if tmpl := cardHeaderTemplate(t, card); tmpl != "blue" {
		t.Fatalf("no-action card must be blue, got %v", tmpl)
	}
	pt.assertNoReq()
	if n := pt.feishu.posts.Load(); n != 1 {
		t.Fatalf("exactly one card must exist, got %d posts", n)
	}
}

// ---- throttle window, identical-summary skip, NeedsAction flip ----

func TestFeishuProgressThrottleAndIdenticalSkip(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "开始"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first event must post, got %s", r.kind)
	}

	// Same stage and action inside the throttle window: nothing is sent.
	pt.clock.Add(5 * time.Second)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进中"}, false)
	pt.assertNoReq()

	// Past the window "推进中" was never sent (the throttled tick stored
	// nothing): it renders in place.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进中"}, false)
	r := pt.waitReq()
	if r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("a pulse never sent before must render past the window, got %s %s", r.kind, r.id)
	}
	if md := cardMarkdown(t, progressCardOf(t, r)); !strings.Contains(md, "推进中") {
		t.Fatalf("patch must carry the new pulse: %q", md)
	}

	// Only 31s later the identical summary matches the last sent one: the
	// identical-content skip, not the throttle, keeps it silent.
	pt.clock.Add(31 * time.Second)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进中"}, false)
	pt.assertNoReq()

	// A NeedsAction flip is a key change: it bypasses the throttle and must
	// update immediately.
	pt.clock.Add(5 * time.Second)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进中", NeedsAction: true}, false)
	r = pt.waitReq()
	if r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("NeedsAction change must update immediately, got %s %s", r.kind, r.id)
	}
	if md := cardMarkdown(t, progressCardOf(t, r)); !strings.Contains(md, "需要你拍板") {
		t.Fatalf("action copy missing: %q", md)
	}

	// A new pulse past the window renders once, in place.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "接近完成", NeedsAction: true}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("pulse change after the window must render, got %s %s", r.kind, r.id)
	} else if md := cardMarkdown(t, progressCardOf(t, r)); !strings.Contains(md, "接近完成") {
		t.Fatalf("throttled pulse must render at the next event: %q", md)
	}
	pt.assertNoReq()
}

// ---- failure, 429 and non-updatable message: bounded, redacted, no loop ----

// A failed PATCH never records its summary as rendered: progLast keeps the
// content the card actually shows, so the next authoritative tick — even
// with the identical summary — recovers the card in place after the throttle
// spacing, while a decision-relevant proposal change re-renders at once.
func TestFeishuProgressPatchFailureRecoversInPlace(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	logs := captureProgressLogs(t, pt.hub)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first event must post, got %s", r.kind)
	}

	// HTTP 429 on the first in-place update.
	pf.mu.Lock()
	pf.patchHook = func() (int, int) { return http.StatusTooManyRequests, 99991672 }
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	failed := protocol.ProgressSummary{Stage: "development", Pulse: "进展一"}
	pt.emit("demo", "demo-1", failed, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("expected one in-place attempt, got %s %s", r.kind, r.id)
	}

	// The identical summary inside the throttle window is not re-attempted:
	// the spacing bounds the retries.
	pt.emit("demo", "demo-1", failed, false)
	pt.assertNoReq()

	// After the spacing, the very same summary — unchanged since the
	// failure — retries and recovers in place: the failed summary was never
	// recorded as rendered.
	pf.mu.Lock()
	pf.patchHook = nil
	pf.mu.Unlock()
	pt.clock.Add(fsProgressThrottle + time.Second)
	pt.emit("demo", "demo-1", failed, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("the identical post-failure summary must recover in place, got %s %s", r.kind, r.id)
	}

	// Success resumes the normal skip: identical content renders nothing.
	pt.emit("demo", "demo-1", failed, false)
	pt.assertNoReq()

	// A business error code (the message can no longer be updated) fails
	// again; the same bounded shape applies — spacing-gated retries, never a
	// replacement card.
	pf.mu.Lock()
	pf.patchHook = func() (int, int) { return http.StatusOK, 230001 }
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "待审"}, false)
	if r := pt.waitReq(); r.id != "om_prog_1" {
		t.Fatalf("stage change retries in place, got %s", r.id)
	}
	pt.clock.Add(31 * time.Second)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "待审"}, false)
	if r := pt.waitReq(); r.kind != "patch" {
		t.Fatalf("the identical post-failure summary retries after the spacing, got %s", r.kind)
	}
	pt.assertNoReq()

	// A decision-relevant proposal replacement re-renders at once — even
	// after a failure and inside any window: the throttle key includes the
	// proposal brief, so a replaced proposal is never swallowed while other
	// todos coexist.
	pt.clock.Add(time.Second)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "待审", NeedsAction: true,
		Proposal: &protocol.ProgressProposal{ID: "dg9", Status: "needs_input", Title: "新提案", Body: "正文"}}, false)
	if r := pt.waitReq(); r.kind != "patch" {
		t.Fatalf("a proposal replacement must re-render immediately despite the failure, got %s", r.kind)
	}
	pt.assertNoReq()

	if n := pf.posts.Load(); n != 1 {
		t.Fatalf("failures must never spawn a replacement card, posts=%d", n)
	}
	logged := logs.String()
	if strings.TrimSpace(logged) == "" {
		t.Fatal("failure diagnostics must be logged")
	}
	if !strings.Contains(logged, "429") || !strings.Contains(logged, "230001") {
		t.Fatalf("diagnostics must carry both the 429 and the 230001 failures: %q", logged)
	}
	for _, l := range strings.Split(strings.TrimSpace(logged), "\n") {
		if strings.Contains(l, "s3cret-app") || strings.Contains(l, "tok-fs-prog") {
			t.Fatalf("diagnostic leaks a secret: %q", l)
		}
		if len([]rune(l)) > maxCauseRunes*4 {
			t.Fatalf("diagnostic must stay bounded and single-line: %q", l)
		}
	}
}

// ---- an applied patch with a lost answer: the latest authoritative summary corrects the card in place ----

// A patch whose outcome the provider never confirmed (fsOutcomeUnknown) may
// still have landed on Feishu: the stale progShown cannot vouch for the card.
// While uncertain, only an identical re-attempt inside the throttle window is
// skipped; the authoritative summary that replaced the attempted one — even
// identical to the stale progShown, even within 30s of the lost attempt —
// re-renders in place, never spawns a card and never repeats a business
// decision; a confirmed render ends the uncertainty.
func TestFeishuProgressUnknownOutcomeRecoversLatestAuthority(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	logs := captureProgressLogs(t, pt.hub)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	base := protocol.ProgressSummary{Stage: "development", Pulse: "进展一"}
	pt.emit("demo", "demo-1", base, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first event must post, got %s", r.kind)
	}
	withProposal := protocol.ProgressSummary{Stage: "development", Pulse: "进展一", NeedsAction: true,
		Proposal: &protocol.ProgressProposal{ID: "dg1", Status: "needs_input", Title: "提案", Body: "正文"}}

	// The provider applies the proposal patch but drops the answer: the
	// outcome is unknown, and the card actually carries the proposal buttons.
	pf.mu.Lock()
	pf.patchDrop = true
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", withProposal, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("expected one in-place attempt, got %s %s", r.kind, r.id)
	}

	// The identical summary inside the throttle window is not re-attempted:
	// the spacing still bounds the retries while uncertain.
	pt.emit("demo", "demo-1", withProposal, false)
	pt.assertNoReq()

	// The proposal ends through another entry and the authoritative summary
	// returns to the earlier shape within 30s of the lost attempt: the stale
	// progShown must not swallow it — the card still carries the proposal's
	// buttons, so it re-renders in place without them.
	pf.mu.Lock()
	pf.patchDrop = false
	pf.mu.Unlock()
	cleared := base
	cleared.Pulse = "提案已处理，进展二"
	pt.emit("demo", "demo-1", cleared, false)
	r := pt.waitReq()
	if r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("the authoritative summary must correct the card in place, got %s %s", r.kind, r.id)
	}
	if md := cardMarkdown(t, progressCardOf(t, r)); strings.Contains(md, "adopt_body") || strings.Contains(md, "reject_body") || strings.Contains(md, "正文修改提案待确认") {
		t.Fatalf("the corrected card must carry no decision entry: %q", md)
	}

	// The confirmed render ends the uncertainty: the identical summary is
	// silent again, and the uncertainty never spawned a replacement card.
	pt.emit("demo", "demo-1", cleared, false)
	pt.assertNoReq()
	if n := pf.posts.Load(); n != 1 {
		t.Fatalf("an unknown patch outcome must never spawn a replacement card, posts=%d", n)
	}
	unconfirmed, confirmed := false, false
	for _, ev := range pt.desk.auditSnapshot() {
		if ev.Audit == nil || ev.Audit.Entry != auditEntryProgressEdit || ev.Audit.RequestID != "progress-om_r1/demo-1" {
			continue
		}
		switch ev.Audit.Outcome {
		case auditUnconfirmed:
			unconfirmed = true
		case auditConfirmed:
			confirmed = true
		}
	}
	if !unconfirmed || !confirmed {
		t.Fatalf("update audit must record the lost answer as unconfirmed and the recovery as confirmed: %+v", pt.desk.auditSnapshot())
	}
	logged := logs.String()
	if !strings.Contains(logged, "未确认") {
		t.Fatalf("the lost answer must be logged as unconfirmed: %q", logged)
	}
}

// The consecutive-failure chain: the provider applies proposal B but loses
// the answer (unknown), the authoritative summary returns to the earlier
// shape A, and the FIRST correction patch for A is then explicitly rejected
// by Feishu (a definite failure). That rejection must not restore trust in
// the stale progShown: Feishu's real content is still unknown, so the same
// authority A must still correct the card in place after the throttle
// spacing and strip B's buttons, bounded, in place, never a new card and
// never a repeated body decision.
func TestFeishuProgressUnknownThenRejectedCorrectionKeepsUncertainty(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	base := protocol.ProgressSummary{Stage: "development", Pulse: "进展一"}
	pt.emit("demo", "demo-1", base, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first event must post, got %s", r.kind)
	}
	withProposal := protocol.ProgressSummary{Stage: "development", Pulse: "进展一", NeedsAction: true,
		Proposal: &protocol.ProgressProposal{ID: "dg1", Status: "needs_input", Title: "提案", Body: "正文"}}

	// Phase 1: the provider applies B but never answers — unknown outcome.
	pf.mu.Lock()
	pf.patchDrop = true
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", withProposal, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("expected the proposal patch, got %s %s", r.kind, r.id)
	}

	// Phase 2: the proposal ends through another entry, authority returns to
	// A, and the first correction patch is explicitly rejected by Feishu
	// (definite failure, e.g. a rejected card schema or permission denial).
	pf.mu.Lock()
	pf.patchDrop = false
	pf.patchHook = func() (int, int) { return http.StatusBadRequest, 230001 }
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	// The authority returns to exactly the earlier shape A — the summary the
	// stale progShown still vouches for. Only the preserved uncertainty can
	// keep this from being swallowed by the identical-summary skip.
	cleared := base
	pt.emit("demo", "demo-1", cleared, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("the first correction must still be attempted in place, got %s %s", r.kind, r.id)
	}

	// The definite rejection must not endorse the stale progShown: inside
	// the throttle window the identical authority is still bounded to one
	// spacing, but it must not be swallowed forever.
	pt.emit("demo", "demo-1", cleared, false)
	pt.assertNoReq()

	// Phase 3: the same authority A refreshes after the spacing — the card
	// still carries B's buttons on the provider, so it must correct in place
	// and remove them.
	pf.mu.Lock()
	pf.patchHook = nil
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", cleared, false)
	r := pt.waitReq()
	if r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("the same authority must correct the card in place after a rejected correction, got %s %s", r.kind, r.id)
	}
	if md := cardMarkdown(t, progressCardOf(t, r)); strings.Contains(md, "adopt_body") || strings.Contains(md, "reject_body") || strings.Contains(md, "正文修改提案待确认") {
		t.Fatalf("the corrected card must strip B's decision buttons: %q", md)
	}

	// Convergence: the confirmed render ends the uncertainty, the identical
	// summary is silent again, and no replacement card was ever sent.
	pt.emit("demo", "demo-1", cleared, false)
	pt.assertNoReq()
	if n := pf.posts.Load(); n != 1 {
		t.Fatalf("the whole chain must stay on the same card, posts=%d", n)
	}
	unconfirmed, failed, confirmed := false, false, false
	for _, ev := range pt.desk.auditSnapshot() {
		if ev.Audit == nil || ev.Audit.Entry != auditEntryProgressEdit || ev.Audit.RequestID != "progress-om_r1/demo-1" {
			continue
		}
		switch ev.Audit.Outcome {
		case auditUnconfirmed:
			unconfirmed = true
		case auditFailed:
			failed = true
			if ev.Audit.Outcome == auditUnconfirmed {
				t.Fatal("a definitely rejected patch must not be audited as unconfirmed")
			}
		case auditConfirmed:
			confirmed = true
		}
	}
	if !unconfirmed || !failed || !confirmed {
		t.Fatalf("audit must keep the three outcomes apart — lost answer unconfirmed, rejected correction failed, recovery confirmed: %+v", pt.desk.auditSnapshot())
	}
}

// ---- a broken first send keeps the sentinel: never a second card ----

func TestFeishuProgressFirstSendFailureNeverReposts(t *testing.T) {
	cases := []struct {
		name string
		id   string
		fail bool
	}{
		{"post fails", "", true},
		{"empty id", "", false},
		{"illegal id", "om_x/om_y", false},
		{"root id", "om_r1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pf := newProgressFeishu(t)
			pf.mu.Lock()
			if tc.fail {
				pf.postHook = func(int) (int, string) { return http.StatusInternalServerError, tc.id }
			} else {
				pf.postHook = func(int) (int, string) { return http.StatusOK, tc.id }
			}
			pf.mu.Unlock()
			pt := newProgressTest(t, dir, pf)
			c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
			pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
			if r := pt.waitReq(); r.kind != "post" {
				t.Fatalf("expected the first POST attempt, got %s", r.kind)
			}
			if got := pt.conv(c.ID).ProgressCardID; got != fsProgressSentinel {
				t.Fatalf("a broken first send must keep the sentinel, got %q", got)
			}
			// No later tick, whatever its stage, retries the POST.
			pt.clock.Add(time.Hour)
			pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进"}, true)
			pt.assertNoReq()

			// A restart loads the sentinel from disk and still never reposts.
			pt2 := newProgressTest(t, dir, pf)
			if got := pt2.conv(c.ID).ProgressCardID; got != fsProgressSentinel {
				t.Fatalf("restart must load the sentinel, got %q", got)
			}
			pt2.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "再推进"}, true)
			pt2.assertNoReq()
			if n := pf.posts.Load(); n != 1 {
				t.Fatalf("a broken first send must never POST again, posts=%d", n)
			}
		})
	}
}

// ---- a store write failure cancels the first send before any network ----

func TestFeishuProgressPersistFailureSkipsSend(t *testing.T) {
	dir := t.TempDir()
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, dir, pf)
	c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)

	good := filepath.Join(dir, "connector-state.json")
	pt.eng.st.path = filepath.Join(dir, "missing", "connector-state.json")
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
	pt.assertNoReq() // the sentinel did not persist: nothing may be sent
	if got := pt.conv(c.ID).ProgressCardID; got != "" {
		t.Fatalf("persist failure must roll back to not-sent, got %q", got)
	}

	// Nothing was sent, so a later tick with a working store may try again.
	pt.eng.st.path = good
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
	if r := pt.waitReq(); r.kind != "post" || r.id != "om_r1" {
		t.Fatalf("recovered store must allow exactly one first send, got %s %s", r.kind, r.id)
	}
	if got := pt.conv(c.ID).ProgressCardID; got != "om_prog_1" {
		t.Fatalf("first-send message id must persist, got %q", got)
	}
	pt.assertNoReq()
}

// ---- restart: the persisted card id forbids a duplicate first send ----

func TestFeishuProgressRestartUsesPersistedCard(t *testing.T) {
	dir := t.TempDir()
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, dir, pf)
	c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first event must post, got %s", r.kind)
	}

	// Restart: same data dir, same Feishu tenant, fresh process state.
	pt2 := newProgressTest(t, dir, pf)
	if c2 := pt2.conv(c.ID); c2 == nil || c2.ProgressCardID != "om_prog_1" {
		t.Fatalf("restart must load the persisted card id, got %+v", c2)
	}
	// Even a confirmed-start tick patches the existing card instead of posting.
	pt2.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
	if r := pt2.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("restart with existing card must patch in place, got %s %s", r.kind, r.id)
	}
	pt2.clock.Add(time.Hour)
	pt2.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "继续"}, true)
	if r := pt2.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("started tick with existing card must patch, got %s %s", r.kind, r.id)
	}
	pt2.assertNoReq()
	if n := pf.posts.Load(); n != 1 {
		t.Fatalf("restart must never duplicate the first card, posts=%d", n)
	}

	// Without a persisted card id, started=false alone never creates the card.
	pt3 := newProgressTest(t, t.TempDir(), pf)
	pt3.bindConv("demo", "demo-2", "oc9", "om_r9", "ou_a", false)
	pt3.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, false)
	pt3.assertNoReq()
}

// ---- slow requests hold neither the engine nor the delivery lock ----

func TestFeishuProgressDoesNotHoldLocksDuringSlowHTTP(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.bindConv("demo", "demo-2", "oc2", "om_r2", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "requirements", Pulse: "启动"}, true)
	for range 2 {
		if r := pt.waitReq(); r.kind != "post" {
			t.Fatalf("first event must post, got %s", r.kind)
		}
	}

	// demo-1's PATCH hangs; every other request answers normally. release
	// is idempotent: the deferred call also frees the hung handler on any
	// Fatal path, so server.Close can never wait on it forever.
	block := make(chan struct{})
	release := sync.OnceFunc(func() { close(block) })
	defer release()
	pf.mu.Lock()
	pf.blockFor = "om_prog_1"
	pf.block = block
	pf.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "慢"}, false)
	}()
	// The slow PATCH reached the server; consume it here instead of a second
	// assertion later, so every receive stays bounded via waitReq.
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("the slow patch must be observed first, got %s %s", r.kind, r.id)
	}

	// Another issue renders while demo-1 hangs: no connector-wide ordering.
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "development", Pulse: "快"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_2" {
		t.Fatalf("another issue must not wait for the hung card, got %s %s", r.kind, r.id)
	}

	// The in-flight request holds neither the engine nor the delivery lock.
	free := make(chan struct{})
	go func() {
		pt.eng.mu.Lock()
		pt.eng.mu.Unlock()
		pt.hub.delivery.Lock()
		pt.hub.delivery.Unlock()
		close(free)
	}()
	select {
	case <-free:
	case <-time.After(2 * time.Second):
		t.Fatal("a blocked HTTP request is holding a shared lock")
	}

	release() // free the held PATCH; the deferred release covers failure paths
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow emit never returned after release")
	}
	pf.mu.Lock()
	pf.blockFor, pf.block = "", nil
	pf.mu.Unlock()
	pt.assertNoReq()
}

// ---- isolation: one card, one dedicated topic, one project (#1142) ----

func TestFeishuProgressIsolation(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)

	// A reused conversation record is not an execution target (#1142): the
	// dedicated topic is anchored per issue, and without a resolvable bound
	// group the hub stays silent instead of writing into a reused topic.
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", true)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	pt.assertNoReq()

	// A foreign project never renders in this hub.
	pt.bindConv("demo", "demo-0", "oc0", "om_r0", "ou_a", false)
	pt.emit("other", "demo-0", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	pt.assertNoReq()

	// An issue with no Feishu presence has no group to host a dedicated
	// topic: the hub stays silent.
	pt.emit("demo", "demo-99", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	pt.assertNoReq()

	// The bound group hosts the dedicated topic (#1142): the anchor text
	// opens there and the progress card gathers in its thread.
	pt.hub.cfg.socketChat = "oc_elsewhere"
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	anchor := pt.waitReq()
	if anchor.kind != "post" || anchor.id != "oc_elsewhere" || anchor.uuid == "" ||
		strings.Contains(string(anchor.body), "interactive") {
		t.Fatalf("the dedicated topic must anchor in the bound group, got %s %s %s", anchor.kind, anchor.id, anchor.body)
	}
	card := pt.waitReq()
	if card.kind != "post" || card.id == "oc_elsewhere" || !strings.Contains(string(card.body), "interactive") {
		t.Fatalf("the progress card must gather under the anchor, got %s %s", card.kind, card.id)
	}
	autoRoot := card.id
	pt.hub.cfg.socketChat = ""

	// The dedicated conversation keeps exactly one card per issue; later
	// ticks patch that card in place.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "review", Pulse: "y"}, false)
	slot := ""
	pt.eng.mu.Lock()
	for _, c := range pt.eng.st.st.Convs {
		if c.Auto && c.IssueID == "demo-2" && c.Root == autoRoot {
			slot = c.progressCardIDFor("demo-2")
		}
	}
	pt.eng.mu.Unlock()
	if slot == "" || slot == fsProgressSentinel {
		t.Fatalf("the card message id must be bound on the dedicated conversation, got %q", slot)
	}
	if r := pt.waitReq(); r.kind != "patch" || r.id != slot {
		t.Fatalf("later ticks must patch the dedicated card in place, got %s %s want patch %s", r.kind, r.id, slot)
	}
	pt.assertNoReq()
}

// ---- existing operational cards keep working alongside progress cards ----

func TestFeishuProgressOperationalCardsStillWork(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进"}, true)
	if r := pt.waitReq(); r.kind != "post" || r.id != "om_r1" {
		t.Fatalf("progress card must land in the topic, got %s %s", r.kind, r.id)
	}

	// The signed needs-input action card for the same issue still posts into
	// the same topic, untouched by the progress flow.
	item := protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "demo-1"}, Status: "needs_input"}
	if _, err := pt.hub.sendActions(context.Background(), "om_r1", "req-1", item); err != nil {
		t.Fatalf("sendActions: %v", err)
	}
	r := pt.waitReq()
	if r.kind != "post" || r.id != "om_r1" || !strings.Contains(cardText(t, progressCardOf(t, r)), "button") {
		t.Fatalf("operational card must still carry its buttons: %s %s", r.kind, r.id)
	}

	// Replacing the clicked operational card still patches that message only.
	pt.hub.updateCard(cardBind{Root: "om_r1", Issue: "demo-1"}, "om_action_9", "evt-9",
		cardResult{title: "#demo-1 已提交补充要求", body: "请在原话题查看后续进展。", color: "green"})
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_action_9" {
		t.Fatalf("operational card patch must target its own message, got %s %s", r.kind, r.id)
	}
	if n := pf.posts.Load(); n != 2 {
		t.Fatalf("progress flow must not interfere with card flows, posts=%d", n)
	}
	pt.assertNoReq()
}

// ---- member detail: per-member rows, bounded folding, links, fallback ----

func TestFeishuProgressMemberRowsAndLinks(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	s := protocol.ProgressSummary{
		Stage: "方案与开发验证", Pulse: "团队正在执行任务，最近活跃于 14:52。",
		IssueURL: "https://github.com/ai-daming/clickvibe/issues/617",
		PRURL:    "https://github.com/ai-daming/clickvibe/pull/42",
		Members: []protocol.MemberProgress{
			{Role: "lead", ID: "lead", State: "running", Activity: "go test", ElapsedSeconds: 95},
			{Role: "worker", ID: "dev-a", State: "queued"},
			{Role: "worker", ID: "dev-b", State: "running", Activity: "git diff", ElapsedSeconds: 45},
			{Role: "reviewer", ID: "rev", State: "idle"},
		},
	}
	pt.emit("demo", "demo-1", s, true)
	card := progressCardOf(t, pt.waitReq())
	md := cardMarkdown(t, card)
	for _, want := range []string{
		"成员动态：",
		"负责 · lead · 进行中 · go test · 1分35秒",
		"排队中", "dev-a",
		"dev-b · 进行中 · git diff · 45秒",
		"审查 · rev · 等待中",
		"[查看工单](https://github.com/ai-daming/clickvibe/issues/617)",
		"[查看 PR](https://github.com/ai-daming/clickvibe/pull/42)",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("card must expand %q per member, got %q", want, md)
		}
	}
	if strings.Contains(md, "Worker ×") || strings.Contains(md, "UTC+") {
		t.Fatalf("members must not merge and times must stay compact: %q", md)
	}

	// Identical content skips; a member change inside the throttle window is
	// a same-stage pulse and stays throttled; past the window it renders in
	// place — never a second card.
	pt.clock.Add(5 * time.Second)
	pt.emit("demo", "demo-1", s, false)
	pt.assertNoReq()
	pt.clock.Add(31 * time.Second)
	s.Members[2].Activity = "go build"
	pt.emit("demo", "demo-1", s, false)
	r := pt.waitReq()
	if r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("a member change past the window must patch in place, got %s %s", r.kind, r.id)
	}
	if md := cardMarkdown(t, progressCardOf(t, r)); !strings.Contains(md, "go build") {
		t.Fatalf("member change must render: %q", md)
	}
	pt.assertNoReq()
	if n := pt.feishu.posts.Load(); n != 1 {
		t.Fatalf("member detail must stay on the one card, posts=%d", n)
	}
}

func TestFeishuProgressMembersBoundedFold(t *testing.T) {
	members := []protocol.MemberProgress{
		{Role: "worker", ID: "active-1", State: "running", Activity: "go test", ElapsedSeconds: 10},
		{Role: "worker", ID: "active-2", State: "idle"},
	}
	for i := range 16 {
		members = append(members, protocol.MemberProgress{Role: "worker", ID: fmt.Sprintf("done-%d", i), State: "stopped"})
	}
	md := progressMembersTestView(t, protocol.ProgressSummary{Stage: "x", Members: members})
	for _, want := range []string{"active-1", "active-2", "…另有 4 人已结束"} {
		if !strings.Contains(md, want) {
			t.Fatalf("active members must show fully and ended members fold: %q", md)
		}
	}
	for i := 12; i < 16; i++ {
		if strings.Contains(md, fmt.Sprintf("done-%d", i)) {
			t.Fatalf("folded ended members must not render: %q", md)
		}
	}
	// The ended history stops at fsProgressEndedLines; every active row is
	// above the cap and renders whole.
	if got := strings.Count(md, "done-"); got != fsProgressEndedLines {
		t.Fatalf("exactly the capped ended members must show, got %d", got)
	}
}

// TestFeishuProgressQueuedMembersRenderFully: the issue requires every
// active member, queued included, to render individually. Twenty queued
// workers — far beyond the producing team's worker capacity — all appear
// on the card, with no folding of active rows, and the whole card payload
// stays within the provider's measured budget.
func TestFeishuProgressQueuedMembersRenderFully(t *testing.T) {
	var members []protocol.MemberProgress
	for i := range 20 {
		members = append(members, protocol.MemberProgress{
			Role: "worker", ID: fmt.Sprintf("queued-%02d", i), State: "queued"})
	}
	card := progressCard("demo-1", protocol.ProgressSummary{Stage: "x", Members: members})
	md := cardMarkdown(t, card)
	for i := range 20 {
		if !strings.Contains(md, fmt.Sprintf("queued-%02d", i)) {
			t.Fatalf("queued member %d must render individually: %q", i, md)
		}
	}
	if strings.Contains(md, "未展示") || strings.Contains(md, "已结束") {
		t.Fatalf("a representable active roster must not fold: %q", md)
	}
	assertCardWithinBudget(t, card)
}

// TestFeishuProgressQueuedAndEndedHistory: twenty queued workers plus a
// large ended history: every active row renders, the ended history stops
// at its cap and folds into one remaining-count line, and the card stays
// within the provider budget.
func TestFeishuProgressQueuedAndEndedHistory(t *testing.T) {
	var members []protocol.MemberProgress
	for i := range 20 {
		members = append(members, protocol.MemberProgress{
			Role: "worker", ID: fmt.Sprintf("queued-%02d", i), State: "queued"})
	}
	for i := range 40 {
		members = append(members, protocol.MemberProgress{
			Role: "worker", ID: fmt.Sprintf("done-%02d", i), State: "stopped"})
	}
	card := progressCard("demo-1", protocol.ProgressSummary{Stage: "x", Members: members})
	md := cardMarkdown(t, card)
	for i := range 20 {
		if !strings.Contains(md, fmt.Sprintf("queued-%02d", i)) {
			t.Fatalf("queued member %d must render while history folds: %q", i, md)
		}
	}
	if !strings.Contains(md, "…另有 28 人已结束") {
		t.Fatalf("the ended history must fold into a count line: %q", md)
	}
	if got := strings.Count(md, "done-"); got != fsProgressEndedLines {
		t.Fatalf("exactly the capped ended members must show, got %d", got)
	}
	if strings.Contains(md, "done-12") {
		t.Fatalf("a folded ended member must not render: %q", md)
	}
	assertCardWithinBudget(t, card)
}

// TestFeishuProgressImpossibleOverflowFoldsActiveLast: only a roster that
// is physically unrepresentable within the provider's card payload budget
// folds at all, and it folds ended rows first — active rows are the very
// last resort. The delivered card always stays within the measured limit.
func TestFeishuProgressImpossibleOverflowFoldsActiveLast(t *testing.T) {
	var members []protocol.MemberProgress
	for i := range 60 {
		members = append(members, protocol.MemberProgress{
			Role: "worker", ID: fmt.Sprintf("done-%02d", i), State: "stopped"})
	}
	for i := range 900 {
		members = append(members, protocol.MemberProgress{
			Role: "worker", ID: fmt.Sprintf("queued-%03d", i), State: "queued"})
	}
	card := progressCard("demo-1", protocol.ProgressSummary{Stage: "x", Members: members})
	md := cardMarkdown(t, card)
	assertCardWithinBudget(t, card)
	if !strings.Contains(md, "成员动态：") {
		t.Fatalf("the member block must survive the overflow: %q", md)
	}
	// Ended rows fold first: active rows only fold once no ended row is
	// left, so any rendered active row must be the lowest-numbered ones.
	if !strings.Contains(md, "queued-000") {
		t.Fatalf("the first active members render before any folding: %q", md)
	}
	activeRendered := strings.Count(md, "queued-")
	if activeRendered >= 900 || activeRendered == 0 {
		t.Fatalf("the active overflow must fold partially, got %d rows", activeRendered)
	}
	for i := activeRendered; i < 900; i++ {
		if strings.Contains(md, fmt.Sprintf("queued-%03d", i)) {
			t.Fatalf("a folded active member must not render: %q", md)
		}
	}
	if !strings.Contains(md, "…另有") {
		t.Fatalf("the overflow must name its remaining count: %q", md)
	}
}

// assertCardWithinBudget measures the exact JSON the connector would hand
// to the provider and holds it below the documented card budget.
func assertCardWithinBudget(t *testing.T, card map[string]any) {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("card must marshal: %v", err)
	}
	if len(raw) > fsProgressCardBytes {
		t.Fatalf("card payload %d exceeds the provider budget %d", len(raw), fsProgressCardBytes)
	}
}

// TestFeishuProgressIDRenderingPreservesDistinctIDs: safe rendering keeps
// identifier characters verbatim, so underscore and non-underscore ids
// never collapse into the same line, while markdown structure, path
// separators and schemes still cannot survive into the card.
func TestFeishuProgressIDRenderingPreservesDistinctIDs(t *testing.T) {
	members := []protocol.MemberProgress{
		{Role: "worker", ID: "worker_1", State: "running"},
		{Role: "worker", ID: "worker1", State: "running"},
		{Role: "lead", ID: "", State: "running"},
		{Role: "cupbearer", ID: "/home/daming/secret-env", State: "running"},
	}
	md := progressMembersTestView(t, protocol.ProgressSummary{Stage: "x", Members: members})
	if !strings.Contains(md, "worker_1") || !strings.Contains(md, "worker1") {
		t.Fatalf("distinct ids must render verbatim: %q", md)
	}
	if strings.Count(md, "worker_1 · ") != 1 || strings.Count(md, "· worker1") != 1 {
		t.Fatalf("the two ids must stay distinguishable: %q", md)
	}
	if !strings.Contains(md, "成员 · ") {
		t.Fatalf("an unknown role must use the fixed neutral label: %q", md)
	}
	for _, banned := range []string{"/home", "daming", "secret-env", "https://"} {
		if strings.Contains(md, banned) {
			t.Fatalf("a path-like id must not leak its path: %q contains %q", md, banned)
		}
	}
}

// progressCard is the test shim over the hub method for cards without a
// proposal: no signing is needed when the summary carries no proposal brief.
func progressCard(issue string, s protocol.ProgressSummary) map[string]any {
	return (&feishuHub{cfg: FeishuConfig{}}).progressCard(issue, s, "")
}

func progressMembersTestView(t *testing.T, s protocol.ProgressSummary) string {
	t.Helper()
	card := progressCard("demo-1", s)
	return cardMarkdown(t, card)
}

// ---- hostile member fields degrade safely and never leak into the card ----

func TestFeishuProgressHostileMemberFieldsDegrade(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	logs := captureProgressLogs(t, pt.hub)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	s := protocol.ProgressSummary{
		Stage: "方案与开发验证", Pulse: "推进",
		Members: []protocol.MemberProgress{
			{Role: "worker", ID: "dev[ok](https://evil.example) *bad*", State: "running",
				Activity: "curl https://internal.example.com -H secret", ElapsedSeconds: -5},
			{Role: "lead", ID: strings.Repeat("长", 80), State: "stopped", ElapsedSeconds: 3700},
		},
	}
	pt.emit("demo", "demo-1", s, true)
	card := progressCardOf(t, pt.waitReq())
	text := cardText(t, card)
	for _, banned := range []string{"[ok]", "https://evil.example", "internal.example.com", "-H", "secret", "```", "\n\n\n"} {
		if strings.Contains(text, banned) {
			t.Fatalf("hostile member field leaked %q into the card: %s", banned, text)
		}
	}
	// A URL-like id never renders verbatim, not even separator-free; the
	// ordinary long id clips and the elapsed time still renders.
	if md := cardMarkdown(t, card); !strings.Contains(md, "- 开发 · 成员 · 进行中") ||
		!strings.Contains(md, strings.Repeat("长", 40)) || !strings.Contains(md, "1小时01分") {
		t.Fatalf("safe ids and the elapsed time must still render: %q", md)
	}

	// The render still respects the failure contract: a patch failure stays
	// bounded, redacted and suppressed, with the members on the same card.
	pf.mu.Lock()
	pf.patchHook = func() (int, int) { return http.StatusTooManyRequests, 99991672 }
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	s.Members[0].State = "idle"
	pt.emit("demo", "demo-1", s, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("expected one in-place attempt, got %s %s", r.kind, r.id)
	}
	// The identical summary is spacing-gated: inside the throttle window it
	// is never re-attempted, after the window it recovers in place.
	pt.emit("demo", "demo-1", s, false)
	pt.assertNoReq()
	pt.clock.Add(fsProgressThrottle + time.Second)
	pt.emit("demo", "demo-1", s, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("the post-failure identical summary must recover in place, got %s %s", r.kind, r.id)
	}
	pt.emit("demo", "demo-1", s, false)
	pt.assertNoReq()
	if n := pf.posts.Load(); n != 1 {
		t.Fatalf("failures must never spawn a replacement card, posts=%d", n)
	}
	if logged := logs.String(); strings.Contains(logged, "secret") || strings.Contains(logged, "s3cret-app") {
		t.Fatalf("failure diagnostics must stay redacted: %q", logged)
	}
}

// ---- an empty team degrades to the basic card ----

func TestFeishuProgressWithoutMembersDegrades(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{
		Stage: "待领取", Pulse: "任务已就绪，等待团队领取，最近进展时间未知。",
		IssueURL: "https://github.com/ai-daming/clickvibe/issues/617",
	}, true)
	card := progressCardOf(t, pt.waitReq())
	md := cardMarkdown(t, card)
	if strings.Contains(md, "成员动态") {
		t.Fatalf("no members means no member block: %q", md)
	}
	if !strings.Contains(md, "阶段：待领取") || !strings.Contains(md, "[查看工单](https://github.com/ai-daming/clickvibe/issues/617)") {
		t.Fatalf("the degraded card must keep the stage and the link: %q", md)
	}
}

// TestFeishuProgressEmptyAndNilMembersSkipIdentically: the one authoritative
// equality treats an empty and an absent member list as the same content,
// so a caller that switches representation never re-renders the card.
func TestFeishuProgressEmptyAndNilMembersSkipIdentically(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	first := protocol.ProgressSummary{Stage: "开发", Pulse: "推进",
		Members: []protocol.MemberProgress{}}
	pt.emit("demo", "demo-1", first, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("the first tick must post, got %s", r.kind)
	}
	pt.clock.Add(time.Hour)
	second := first
	second.Members = nil
	pt.emit("demo", "demo-1", second, false)
	pt.assertNoReq()
}

// TestFeishuProgressNearLimitCardMeasuredToEdge: a fixed, oversized roster
// — 264 active members (lead, two queued workers, an idle reviewer and
// 260 uniformly rendered running workers) plus 40 ended workers — is
// folded deterministically against the exact marshaled card JSON until it
// fits the provider budget. The folded card must stay at or under the
// 30 KB documented limit yet within one uniform member row of the edge,
// keep every active row that still fits with an exact remaining count,
// fold the ended history first into its own exact remaining count, and
// keep the issue/PR links last on the card.
func TestFeishuProgressNearLimitCardMeasuredToEdge(t *testing.T) {
	stage, pulse := strings.Repeat("阶", 32), strings.Repeat("测", 300)
	issueURL := "https://github.com/ai-daming/clickvibe/issues/617"
	prURL := "https://github.com/ai-daming/clickvibe/pull/617"
	const activeWorkers, endedWorkers = 3000, 40
	members := make([]protocol.MemberProgress, 0, 4+activeWorkers+endedWorkers)
	members = append(members,
		protocol.MemberProgress{Role: "lead", ID: "lead-1", State: "running", Activity: "review", ElapsedSeconds: 90},
		protocol.MemberProgress{Role: "worker", ID: "live-1", State: "queued"},
		protocol.MemberProgress{Role: "worker", ID: "live-2", State: "queued"},
		protocol.MemberProgress{Role: "reviewer", ID: "rev-1", State: "idle", Activity: "cv_review", ElapsedSeconds: 30})
	for i := 0; i < activeWorkers; i++ {
		members = append(members, protocol.MemberProgress{
			Role: "worker", ID: fmt.Sprintf("worker-%04d", i), State: "running", Activity: "go test", ElapsedSeconds: 30})
	}
	for i := 0; i < endedWorkers; i++ {
		members = append(members, protocol.MemberProgress{
			Role: "worker", ID: fmt.Sprintf("done-%04d", i), State: "stopped", Activity: "go test", ElapsedSeconds: 30})
	}
	summary := protocol.ProgressSummary{
		Stage: stage, Pulse: pulse, ActiveAt: "14:52", NeedsAction: true,
		Members: members, IssueURL: issueURL, PRURL: prURL}

	card := progressCard("demo-1", summary)
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("card must marshal: %v", err)
	}
	if size := len(raw); size > fsProgressCardBytes {
		t.Fatalf("near-limit card payload %d exceeds the provider budget %d", size, fsProgressCardBytes)
	}
	// The exact-fit and one-byte-over boundaries are covered
	// deterministically by TestFeishuProgressSizingMatchesExactEncodedFit;
	// this fixture holds the bounded content invariants at production
	// scale.
	if again, err := json.Marshal(progressCard("demo-1", summary)); err != nil || len(again) != len(raw) {
		t.Fatalf("the fixture must fold deterministically: %d then %d (%v)", len(raw), len(again), err)
	}

	md := cardMarkdown(t, card)
	for _, id := range []string{"lead-1", "live-1", "live-2", "rev-1"} {
		if !strings.Contains(md, id) {
			t.Fatalf("an active member must survive near-limit folding: %q", md)
		}
	}
	// The roster folds from the tail: every shown worker id renders in
	// order, the first dropped worker id renders nowhere, and the two
	// omission notices carry the exact remaining counts.
	activeHidden := activeOmissionCount(t, md)
	endedShown := strings.Count(md, " · 已结束 · ")
	if endedShown > fsProgressEndedLines {
		t.Fatalf("the ended history must stay within its display bound %d: %q", fsProgressEndedLines, md)
	}
	endedHidden := endedOmissionCount(t, md)
	if activeHidden+endedHidden == 0 {
		t.Fatalf("an oversized roster must fold: %q", md)
	}
	activeShown := 4 + activeWorkers - activeHidden
	for i := 0; i < activeShown-4; i++ {
		if !strings.Contains(md, fmt.Sprintf("worker-%04d", i)) {
			t.Fatalf("fitting active row worker-%04d must render: %q", i, md)
		}
	}
	if activeHidden < activeWorkers && strings.Contains(md, fmt.Sprintf("worker-%04d", activeShown-4)) {
		t.Fatalf("dropped active row worker-%04d must not render: %q", activeShown-4, md)
	}
	if activeHidden > 0 && !strings.Contains(md, fmt.Sprintf("…另有 %d 名活跃成员未展示", activeHidden)) {
		t.Fatalf("the active omission notice must carry the exact remaining count %d: %q", activeHidden, md)
	}
	if endedShown > 0 && endedHidden != endedWorkers-endedShown {
		t.Fatalf("the ended omission notice must carry the exact remaining count %d: %q", endedWorkers-endedShown, md)
	}
	if endedShown == 0 && endedHidden != endedWorkers {
		t.Fatalf("the ended history must fold first on an oversized active roster: got %d hidden, want %d: %q", endedHidden, endedWorkers, md)
	}
	if !strings.Contains(md, fmt.Sprintf("…另有 %d 人已结束", endedWorkers)) {
		t.Fatalf("the ended omission notice must carry the exact remaining count %d: %q", endedWorkers, md)
	}
	trimmed := strings.TrimRight(md, " \n")
	if !strings.HasSuffix(trimmed, "]("+prURL+")") {
		t.Fatalf("the PR link must render last on the card: %q", md)
	}
}

// activeOmissionCount reads the exact count from the active-members
// omission notice; a missing notice means zero hidden active members.
func activeOmissionCount(t *testing.T, md string) int {
	t.Helper()
	return omissionCount(t, md, "名活跃成员未展示")
}

// endedOmissionCount reads the exact count from the ended-history
// omission notice; a missing notice means zero hidden ended members.
func endedOmissionCount(t *testing.T, md string) int {
	t.Helper()
	return omissionCount(t, md, "人已结束")
}

// omissionCount parses the exact remaining count from the notice
// "…另有 N" + marker.
func omissionCount(t *testing.T, md, marker string) int {
	t.Helper()
	end := strings.Index(md, marker)
	if end < 0 {
		return 0
	}
	prefix := "…另有 "
	start := strings.LastIndex(md[:end], prefix)
	if start < 0 {
		t.Fatalf("malformed omission notice in %q", md)
	}
	n, err := strconv.Atoi(strings.TrimSpace(md[start+len(prefix) : end]))
	if err != nil {
		t.Fatalf("unreadable omission count in %q: %v", md, err)
	}
	return n
}

// memberBlockHarness builds the production composition — the same shape
// progressCard assembles around a fixed stage line — with or without the
// footer link, and measures it with an independent json.Marshal of the
// rendered card skeleton, so no production sizing code participates in
// the measurement.
func memberBlockHarness(t *testing.T, withFooter bool) (measure func(block string) int) {
	t.Helper()
	md := "阶段：开发\n需要你拍板"
	links := ""
	if withFooter {
		links = "[查看工单](https://github.com/ai-daming/clickvibe/issues/617)"
	}
	compose := func(block string) string {
		m := md
		if block != "" {
			m += "\n" + block
		}
		if links != "" {
			m += "\n" + links
		}
		return m
	}
	measure = func(block string) int {
		raw, err := json.Marshal(renderProgressCard("demo-1", "blue", compose(block), nil, nil))
		if err != nil {
			t.Fatalf("harness card must marshal: %v", err)
		}
		return len(raw)
	}
	return measure
}

// harnessMembers is a small roster with both active rows and ended
// history, so folding has an ended row to give up first.
func harnessMembers() []protocol.MemberProgress {
	return []protocol.MemberProgress{
		{Role: "lead", ID: "lead-1", State: "running", Activity: "review", ElapsedSeconds: 90},
		{Role: "worker", ID: "dev-1", State: "running", Activity: "go test", ElapsedSeconds: 30},
		{Role: "worker", ID: "done-1", State: "stopped", Activity: "go build", ElapsedSeconds: 600},
		{Role: "worker", ID: "done-2", State: "stopped", Activity: "go vet", ElapsedSeconds: 120},
	}
}

// TestFeishuProgressSizingMatchesExactEncodedFit: sizing and rendering
// share one composition, so the measured bytes are the emitted bytes. A
// budget equal to the independently marshalled full-card size renders the
// whole roster exactly at the limit; one byte less folds the last ended
// row and still fits. Both boundaries hold with and without the footer
// link — an empty footer adds no phantom newline to the measurement.
func TestFeishuProgressSizingMatchesExactEncodedFit(t *testing.T) {
	for _, withFooter := range []bool{true, false} {
		measure := memberBlockHarness(t, withFooter)
		members := harnessMembers()
		full := memberBlock(members, measure, math.MaxInt)
		if full == "" || !strings.Contains(full, "成员动态：") {
			t.Fatalf("an unbudgeted roster must render whole: %q", full)
		}
		fit := measure(full)

		// Exact fit: every row renders and the composed card measures
		// exactly the budget under an independent json.Marshal.
		got := memberBlock(members, measure, fit)
		if got != full {
			t.Fatalf("an exact budget must not fold anything (footer=%v): got %q want %q", withFooter, got, full)
		}
		if size := measure(got); size != fit {
			t.Fatalf("exact-fit sizing must match the emitted bytes: measured %d, emitted %d (footer=%v)", fit, size, withFooter)
		}

		// One byte over: only the last ended row folds, and the emitted
		// card still fits the reduced budget.
		folded := memberBlock(members, measure, fit-1)
		if folded == "" || folded == full {
			t.Fatalf("one byte over must fold exactly one row (footer=%v): %q", withFooter, folded)
		}
		if size := measure(folded); size > fit-1 {
			t.Fatalf("folded card must fit the reduced budget: %d > %d (footer=%v)", size, fit-1, withFooter)
		}
		if !strings.Contains(folded, "…另有 1 人已结束") {
			t.Fatalf("the folded card must carry the exact ended count (footer=%v): %q", withFooter, folded)
		}
		if strings.Contains(folded, "名活跃成员未展示") {
			t.Fatalf("no active row may fold one byte over (footer=%v): %q", withFooter, folded)
		}
		if again := memberBlock(members, measure, fit-1); again != folded {
			t.Fatalf("folding must be deterministic (footer=%v): %q then %q", withFooter, folded, again)
		}
	}
}

// TestFeishuProgressZeroVisibleKeepsBothNotices: when every row folds,
// the block still renders the heading and both applicable omission
// notices at the exact budget, and returns empty only when even that
// block cannot fit — nothing unmeasured may reach the card.
func TestFeishuProgressZeroVisibleKeepsBothNotices(t *testing.T) {
	measure := memberBlockHarness(t, true)
	members := []protocol.MemberProgress{
		{Role: "worker", ID: "dev-1", State: "running", Activity: "go test", ElapsedSeconds: 30},
		{Role: "worker", ID: "done-1", State: "stopped", Activity: "go vet", ElapsedSeconds: 120},
	}
	zero := fsMemberHeading + "\n" + activeOmission(1) + "\n" + endedOmission(1)
	fit := measure(zero)

	got := memberBlock(members, measure, fit)
	if got != zero {
		t.Fatalf("the zero-visible block must keep both notices exactly: got %q want %q", got, zero)
	}
	if size := measure(got); size != fit {
		t.Fatalf("zero-visible sizing must match the emitted bytes: measured %d, emitted %d", fit, size)
	}
	if got := memberBlock(members, measure, fit-1); got != "" {
		t.Fatalf("when even the notices cannot fit the whole block must drop: %q", got)
	}
}

// ---- milestone flow: latest line, default-collapsed panel, bounded cap ----

// cardPanelOf extracts the milestone collapsible_panel element, or nil.
func cardPanelOf(t *testing.T, card map[string]any) map[string]any {
	t.Helper()
	body, _ := card["body"].(map[string]any)
	elems, _ := body["elements"].([]any)
	for _, el := range elems {
		m, _ := el.(map[string]any)
		if m["tag"] == "collapsible_panel" {
			return m
		}
	}
	return nil
}

// panelText flattens the panel's markdown lines for assertions.
func panelText(t *testing.T, panel map[string]any) string {
	t.Helper()
	elems, _ := panel["elements"].([]any)
	var out string
	for _, el := range elems {
		m, _ := el.(map[string]any)
		if m["tag"] == "markdown" {
			out += m["content"].(string) + "\n"
		}
	}
	return out
}

func testMilestones(n int) []protocol.ProgressMilestone {
	ms := make([]protocol.ProgressMilestone, 0, n)
	for i := range n {
		ms = append(ms, protocol.ProgressMilestone{
			At: "15:0" + strconv.Itoa(i%10), Actor: "lead",
			Summary: fmt.Sprintf("里程碑 %02d", i)})
	}
	return ms
}

// TestFeishuProgressMilestoneFlow: the newest milestone renders in the
// default body, the recent flow folds into a default-collapsed Schema 2.0
// collapsible_panel capped at fsProgressPanelMax lines, everything stays
// on the single in-place card, and a pulse-only change inside the throttle
// window stays silent while a new milestone renders immediately.
func TestFeishuProgressMilestoneFlow(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)

	// First card without milestones: no panel, no latest line, no noise.
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进"}, true)
	card := progressCardOf(t, pt.waitReq())
	if p := cardPanelOf(t, card); p != nil {
		t.Fatalf("no milestones must render no panel: %v", p)
	}
	if md := cardMarkdown(t, card); strings.Contains(md, "最新进展") {
		t.Fatalf("no milestones must render no latest line: %q", md)
	}

	// A new milestone is a key fact but not an urgent action: it stays
	// inside the 30s same-stage throttle, then renders in place — never a
	// second card — with the latest line and a collapsed panel.
	pt.clock.Add(5 * time.Second)
	s := protocol.ProgressSummary{Stage: "development", Pulse: "推进", Milestones: testMilestones(10)}
	pt.emit("demo", "demo-1", s, false)
	pt.assertNoReq()
	pt.clock.Add(31 * time.Second)
	pt.emit("demo", "demo-1", s, false)
	r := pt.waitReq()
	if r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("a milestone change must patch in place, got %s %s", r.kind, r.id)
	}
	card = progressCardOf(t, r)
	if p := cardPanelOf(t, card); p == nil {
		t.Fatalf("milestones must render the panel: %v", card)
	} else {
		if p["expanded"] != false {
			t.Fatalf("the panel must default to collapsed, expanded=%v", p["expanded"])
		}
		text := panelText(t, p)
		if got := strings.Count(text, "- "); got != fsProgressPanelMax {
			t.Fatalf("the panel must cap at %d lines, got %d: %q", fsProgressPanelMax, got, text)
		}
		if !strings.Contains(text, "里程碑 00") || strings.Contains(text, "里程碑 08") {
			t.Fatalf("the panel must keep the newest first and fold the tail: %q", text)
		}
	}
	if md := cardMarkdown(t, card); !strings.Contains(md, "最新进展 15:00 · lead · 里程碑 00") {
		t.Fatalf("the newest milestone must render in the body: %q", md)
	}
	assertCardWithinBudget(t, card)
	if n := pt.feishu.posts.Load(); n != 1 {
		t.Fatalf("milestones must never spawn a card, posts=%d", n)
	}

	// A pulse-only change with identical milestones inside the throttle
	// window stays throttled.
	pt.clock.Add(5 * time.Second)
	s2 := s
	s2.Pulse = "仍在推进"
	pt.emit("demo", "demo-1", s2, false)
	pt.assertNoReq()
	if n := pt.feishu.posts.Load(); n != 1 {
		t.Fatalf("still one card, posts=%d", n)
	}

	// Identical milestones past the window: the identical-content skip
	// keeps it silent.
	pt.clock.Add(31 * time.Second)
	pt.emit("demo", "demo-1", s, false)
	pt.assertNoReq()
}

// TestFeishuProgressMilestoneHostileAndDegenerate: hostile milestone
// fields never forge card structure or leak their raw content; a
// milestone whose every field sanitizes empty renders neither a latest
// line nor a panel; a patch failure on a milestone change keeps the
// bounded, redacted, suppressed failure contract.
func TestFeishuProgressMilestoneHostileAndDegenerate(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	logs := captureProgressLogs(t, pt.hub)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first event must post, got %s", r.kind)
	}

	// Hostile fields: markdown structure, forged links, control bytes,
	// embedded credential-looking text and overlong summaries.
	s := protocol.ProgressSummary{Stage: "development", Pulse: "推进",
		Milestones: []protocol.ProgressMilestone{
			{At: "15:00\n\r\t", Actor: "worker[dev](https://evil.example) *x*", Summary: "curl -H secret `rm -rf` <b>" + strings.Repeat("长", 200)},
		}}
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", s, false)
	r := pt.waitReq()
	card := progressCardOf(t, r)
	text := cardText(t, card)
	for _, banned := range []string{"[dev]", "://", "`", "<b>", "rm -rf\n", "*x*"} {
		if strings.Contains(text, banned) {
			t.Fatalf("hostile milestone field leaked %q into the card: %s", banned, text)
		}
	}
	if md := cardMarkdown(t, card); !strings.Contains(md, "最新进展 ") || strings.Count(md, "\n最新进展") != 1 {
		t.Fatalf("exactly one bounded latest line must render: %q", md)
	}
	assertCardWithinBudget(t, card)

	// Degenerate milestones: every field sanitizes empty — no latest line,
	// no panel; the card degrades to the plain progress card.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进",
		Milestones: []protocol.ProgressMilestone{{At: "\n", Actor: "*_*", Summary: ""}}}, false)
	r = pt.waitReq()
	card = progressCardOf(t, r)
	if cardPanelOf(t, card) != nil {
		t.Fatalf("a fully degenerate milestone must not render a panel: %v", card)
	}
	if md := cardMarkdown(t, card); strings.Contains(md, "最新进展") {
		t.Fatalf("a fully degenerate milestone must not render a latest line: %q", md)
	}

	// The failure contract stays intact on a milestone change.
	pf.mu.Lock()
	pf.patchHook = func() (int, int) { return http.StatusTooManyRequests, 99991672 }
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进",
		Milestones: testMilestones(3)}, false)
	if r := pt.waitReq(); r.kind != "patch" {
		t.Fatalf("expected one in-place attempt, got %s", r.kind)
	}
	// The identical summary is spacing-gated: inside the throttle window it
	// is never re-attempted, after the window it recovers in place.
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进",
		Milestones: testMilestones(3)}, false)
	pt.assertNoReq()
	pt.clock.Add(fsProgressThrottle + time.Second)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进",
		Milestones: testMilestones(3)}, false)
	if r := pt.waitReq(); r.kind != "patch" {
		t.Fatalf("the post-failure identical summary must recover in place, got %s", r.kind)
	}
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "推进",
		Milestones: testMilestones(3)}, false)
	pt.assertNoReq()
	if n := pf.posts.Load(); n != 1 {
		t.Fatalf("failures must never spawn a replacement card, posts=%d", n)
	}
	if logged := logs.String(); strings.Contains(logged, "secret") || strings.Contains(logged, "s3cret-app") {
		t.Fatalf("failure diagnostics must stay redacted: %q", logged)
	}
}

// ---- the closed terminal state renders green, beyond the throttle ----

func TestFeishuProgressTerminalCardIsGreenAndUnthrottled(t *testing.T) {
	pt := newProgressTest(t, "", nil)
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "等待合入", Pulse: "正在合入"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("first card must post, got %s", r.kind)
	}
	// A same-stage pulse inside the throttle window normally skips; the
	// terminal transition must never be skipped or swallowed by it.
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "等待合入", Pulse: "仍在合入"}, false)
	pt.assertNoReq()
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "已完成", Pulse: "改动已合入，任务完成", Terminal: true}, false)
	r := pt.waitReq()
	if r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("terminal state must patch the existing card in place: %s %s", r.kind, r.id)
	}
	card := progressCardOf(t, r)
	if got := cardHeaderTemplate(t, card); got != "green" {
		t.Fatalf("terminal header must be green, got %v", got)
	}
	if md := cardMarkdown(t, card); !strings.Contains(md, "任务已完成") || strings.Contains(md, "需要你拍板") {
		t.Fatalf("terminal card must state completion without an action ask: %q", md)
	}
	pt.assertNoReq()
}

// ---- #954: one started issue per progress card slot — multiple starts in
// one multi-issue topic never patch over each other's card ----

// Two issues inside one existing weak association (#954 keeps the link)
// each carry their own dedicated auto topic (#1142 routes by the primary
// IssueID only): the second issue's cards land on its own topic root —
// never on the first issue's topic via the weak link — and every later
// tick patches strictly its own message id.
func TestFeishuProgressPerIssueCardsDoNotOverlap(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	c2 := pt.bindConv("demo", "demo-2", "oc2", "om_r2", "ou_a", false)
	// 存量弱关联：demo-1 的专属话题上留着 demo-2 的次单链接，但 #1142
	// 只按主 IssueID 路由，demo-2 的通知绝不能借用 demo-1 的话题。
	pt.eng.mu.Lock()
	c.associateIssue("demo-2", "", time.Time{})
	pt.eng.mu.Unlock()

	// Issue one starts: its own card posts into its own topic.
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "一期"}, true)
	r1 := pt.waitReq()
	if r1.kind != "post" || r1.id != "om_r1" {
		t.Fatalf("issue 1 first card must post into its own topic, got %s %s", r1.kind, r1.id)
	}
	if !strings.Contains(cardText(t, progressCardOf(t, r1)), "#demo-1 开发进展") {
		t.Fatalf("issue 1 card must carry its own issue number")
	}

	// Issue two starts: its first card is directed over real HTTP at its
	// own topic root om_r2 — the weak link must never steer it into om_r1.
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "development", Pulse: "二期"}, true)
	r2 := pt.waitReq()
	if r2.kind != "post" || r2.id != "om_r2" {
		t.Fatalf("issue 2 first card must post into its own topic, got %s %s", r2.kind, r2.id)
	}
	if !strings.Contains(cardText(t, progressCardOf(t, r2)), "#demo-2 开发进展") {
		t.Fatalf("issue 2 card must carry its own issue number")
	}
	if n := pf.posts.Load(); n != 2 {
		t.Fatalf("two started issues need two cards, posts=%d", n)
	}

	// Each tick patches strictly its own message on its own topic — no
	// cross-issue overwrite in either direction.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "一审"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" ||
		strings.Contains(cardText(t, progressCardOf(t, r)), "#demo-2") {
		t.Fatalf("issue 1 patch must stay on its own card, got %s %s", r.kind, r.id)
	}
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "review", Pulse: "二审"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_2" ||
		strings.Contains(cardText(t, progressCardOf(t, r)), "#demo-1") {
		t.Fatalf("issue 2 patch must stay on its own card, got %s %s", r.kind, r.id)
	}
	if n := pf.posts.Load(); n != 2 || pf.patches.Load() != 2 {
		t.Fatalf("no third card may appear, posts=%d patches=%d", pf.posts.Load(), pf.patches.Load())
	}

	// Each issue keeps its card in its own conversation: the primary issue
	// in the legacy field of its topic, so a restart reads both back.
	if got := pt.conv(c.ID).ProgressCardID; got != "om_prog_1" {
		t.Fatalf("primary issue card must stay in the legacy field, got %q", got)
	}
	if got := pt.conv(c2.ID).ProgressCardID; got != "om_prog_2" {
		t.Fatalf("secondary issue card must live on its own conversation, got %q", got)
	}
	pt.assertNoReq()
}

// A legacy persisted binding (progress_card_id only, no per-issue map)
// keeps working for its primary issue: the card is reused, never resent.
func TestFeishuProgressLegacyFieldStaysAuthoritativeForPrimaryIssue(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
	c := pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", false)
	pt.eng.mu.Lock()
	c.ProgressCardID = "om_prog_legacy"
	pt.eng.mu.Unlock()
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "续"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_legacy" {
		t.Fatalf("legacy card must be patched in place, got %s %s", r.kind, r.id)
	}
	pt.assertNoReq()
}
