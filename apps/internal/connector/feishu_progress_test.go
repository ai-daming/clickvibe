package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
	kind string // "post" or "patch"
	id   string // topic root for posts, card message id for patches
	body []byte
}

// progressFeishu is the fake Feishu endpoint with synchronous request
// capture. Hooks answer inline; requests land on reqs before the response,
// so a synchronous emit always leaves its request observable.
type progressFeishu struct {
	mu        sync.Mutex
	seq       int
	postHook  func(seq int) (int, string) // HTTP status + message id; nil = succeed
	patchHook func() (int, int)           // HTTP status + Feishu code; nil = succeed
	blockFor  string                      // when set, the PATCH to this message id waits
	block     chan struct{}               // closed to release the held PATCH
	reqs      chan progressReq
	posts     atomic.Int64
	patches   atomic.Int64
	server    *httptest.Server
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
		pf.mu.Lock()
		pf.posts.Add(1)
		pf.seq++
		seq, hook := pf.seq, pf.postHook
		pf.mu.Unlock()
		pf.reqs <- progressReq{kind: "post", id: root, body: raw}
		status, id := http.StatusOK, fmt.Sprintf("om_prog_%d", seq)
		if hook != nil {
			status, id = hook(seq)
		}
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
		hook, held, block := pf.patchHook, pf.blockFor, pf.block
		pf.mu.Unlock()
		pf.reqs <- progressReq{kind: "patch", id: id, body: raw}
		if id == held && block != nil {
			<-block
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

// bindConv binds one original (non-reused unless reused) Feishu topic
// conversation to an issue, exactly like the intake flow does.
func (pt *progressTest) bindConv(project, issue, chat, root, openID string, reused bool) *conversation {
	pt.t.Helper()
	pt.eng.mu.Lock()
	defer pt.eng.mu.Unlock()
	c := pt.eng.st.newConversation("feishu", fsIdentity(fsChatGrp, chat, root, openID), project, chat)
	c.Root, c.IssueID, c.Reused = root, issue, reused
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

func captureProgressLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer() // restore whatever was installed, not a hardcoded stderr
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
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

func TestFeishuProgressFailureSuppressUntilChange(t *testing.T) {
	logs := captureProgressLogs(t)
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)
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
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "进展一"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("expected one in-place attempt, got %s %s", r.kind, r.id)
	}

	// Same-stage events afterwards never retry: no loop, no spam, no new card.
	for i := 2; i <= 4; i++ {
		pt.clock.Add(time.Hour)
		pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: fmt.Sprintf("进展%d", i)}, false)
	}
	pt.assertNoReq()
	if n := pf.patches.Load(); n != 1 {
		t.Fatalf("429 must suppress same-stage retries, patches=%d", n)
	}

	// A message that can no longer be updated (business error code) behaves
	// the same: one attempt, then wait for the next stage.
	pf.mu.Lock()
	pf.patchHook = func() (int, int) { return http.StatusOK, 230001 }
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "待审"}, false)
	if r := pt.waitReq(); r.id != "om_prog_1" {
		t.Fatalf("stage change retries in place, got %s", r.id)
	}
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "仍待审"}, false)
	pt.assertNoReq()

	// A NeedsAction flip also releases the suppression, still in place —
	// but it fails too, so the same shape is suppressed again.
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "仍待审", NeedsAction: true}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("NeedsAction change must retry in place, got %s %s", r.kind, r.id)
	}
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "review", Pulse: "仍待审", NeedsAction: true}, false)
	pt.assertNoReq()

	// Recovery only on the next stage change; success resumes updates.
	pf.mu.Lock()
	pf.patchHook = nil
	pf.mu.Unlock()
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "approval", Pulse: "待批准"}, false)
	if r := pt.waitReq(); r.id != "om_prog_1" {
		t.Fatalf("recovery must stay in place, got %s", r.id)
	}
	pt.clock.Add(31 * time.Second)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "approval", Pulse: "仍待批准"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("post-recovery pulse after the window must render, got %s %s", r.kind, r.id)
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

// ---- isolation: one card, one original topic, one project, one audience ----

func TestFeishuProgressIsolation(t *testing.T) {
	pf := newProgressFeishu(t)
	pt := newProgressTest(t, "", pf)

	// Reused bindings never host a progress card.
	pt.bindConv("demo", "demo-1", "oc1", "om_r1", "ou_a", true)
	pt.emit("demo", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	pt.assertNoReq()

	// A foreign project never renders in this hub.
	pt.emit("other", "demo-1", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	pt.assertNoReq()

	// Outside the bound socket chat the hub stays silent.
	pt.hub.cfg.socketChat = "oc_elsewhere"
	pt.bindConv("demo", "demo-2", "oc2", "om_r2", "ou_a", false)
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	pt.assertNoReq()
	pt.hub.cfg.socketChat = ""

	// An issue with no bound topic returns immediately.
	pt.emit("demo", "demo-99", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	pt.assertNoReq()

	// Two original bindings for one issue still yield exactly one card, and
	// once it exists the card-hosting conversation wins every later pick.
	pt.bindConv("demo", "demo-2", "oc3", "om_r3", "ou_a", false)
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "development", Pulse: "x"}, true)
	if r := pt.waitReq(); r.kind != "post" {
		t.Fatalf("expected a single first card, got %s", r.kind)
	}
	pt.clock.Add(time.Hour)
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "review", Pulse: "y"}, false)
	if r := pt.waitReq(); r.kind != "patch" || r.id != "om_prog_1" {
		t.Fatalf("the card-hosting conversation must win, got %s %s", r.kind, r.id)
	}
	pt.assertNoReq()
	if n := pf.posts.Load(); n != 1 {
		t.Fatalf("one issue maps to one card, posts=%d", n)
	}

	// Unknown senders (whitelist boundary) never receive progress cards.
	pt.hub.cfg.AllowedUsers = []string{"ou_z"}
	pt.emit("demo", "demo-2", protocol.ProgressSummary{Stage: "approval", Pulse: "z"}, false)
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
	if err := pt.hub.sendActions(context.Background(), "om_r1", "req-1", item); err != nil {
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
