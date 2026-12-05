package app

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// Offline app integration tests for the dynamic root reaction delivery loop
// (#228). Feishu interactions use a local httptest server or fake transport and
// desired states are seeded through the store exactly as the independent
// SSE bridge worker records them in production. Controlled timeouts and a
// cleanup-ordered release channel guarantee test servers and goroutines
// always terminate, even on assertion failure.

// reactionOp is one dynamic reaction request seen by the mock, reduced to
// routing identifiers only: kind ("create"/"delete"), the target message id
// and the desired emoji (create) or bot-owned reaction id (delete).
type reactionOp struct {
	kind, target, detail string
}

// reactionFake is an offline Feishu stand-in with controllable dynamic
// reaction endpoints plus the static text/card reply routes. Stalled
// handlers release on the shared channel (closed by cleanup, before the
// server closes) or when the request context ends, so nothing can outlive
// the test. Overrides run after recording and answer only when they return
// true; otherwise the default success acknowledgement follows.
type reactionFake struct {
	mu          sync.Mutex
	ops         []reactionOp
	ackIDs      []string // reaction ids returned by successful creates, op order
	replies     []string // static reply targets (text and card)
	create      func(w http.ResponseWriter, r *http.Request) bool
	del         func(w http.ResponseWriter, r *http.Request) bool
	release     chan struct{}
	unblockOnce sync.Once
	seq         atomic.Int64
	srv         *httptest.Server
}

func newReactionFake(t *testing.T) *reactionFake {
	t.Helper()
	f := &reactionFake{release: make(chan struct{})}
	f.srv = httptest.NewServer(f.mux())
	// LIFO cleanup: the release channel closes BEFORE the server closes so
	// stalled handlers always finish and Close never waits forever.
	t.Cleanup(f.srv.Close)
	t.Cleanup(f.unblock)
	return f
}

func (f *reactionFake) unblock() { f.unblockOnce.Do(func() { close(f.release) }) }

func (f *reactionFake) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc(feishuTokenURL, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"msg":"ok","tenant_access_token":"test-token","expire":7200}`)
	})
	mux.HandleFunc("POST /open-apis/im/v1/messages/{messageID}/reactions", f.handleCreate)
	mux.HandleFunc("DELETE /open-apis/im/v1/messages/{messageID}/reactions/{reactionID}", f.handleDelete)
	mux.HandleFunc("POST /open-apis/im/v1/messages/{messageID}/reply", f.handleReply)
	return mux
}

func (f *reactionFake) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ReactionType struct {
			EmojiType string `json:"emoji_type"`
		} `json:"reaction_type"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.ops = append(f.ops, reactionOp{"create", r.PathValue("messageID"), body.ReactionType.EmojiType})
	override := f.create
	f.mu.Unlock()
	if override != nil && override(w, r) {
		return
	}
	f.ackCreate(w)
}

func (f *reactionFake) handleDelete(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.ops = append(f.ops, reactionOp{"delete", r.PathValue("messageID"), r.PathValue("reactionID")})
	override := f.del
	f.mu.Unlock()
	if override != nil && override(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"code":0,"msg":"success"}`)
}

func (f *reactionFake) handleReply(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.replies = append(f.replies, r.PathValue("messageID"))
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"code":0,"msg":"ok","data":{"message_id":"om_sent_reply","root_id":"om_root","thread_id":"om_thread"}}`)
}

// ackCreate writes the default create acknowledgement: a fresh, delete-safe
// server-assigned reaction id per create.
func (f *reactionFake) ackCreate(w http.ResponseWriter) {
	id := fmt.Sprintf("om_react_%d", f.seq.Add(1))
	f.mu.Lock()
	f.ackIDs = append(f.ackIDs, id)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"code":0,"msg":"success","data":{"reaction_id":%q}}`, id)
}

// reset clears all endpoint overrides; default success follows again.
func (f *reactionFake) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.create, f.del = nil, nil
}

func (f *reactionFake) failCreate(status int, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.create = func(w http.ResponseWriter, r *http.Request) bool {
		writeRaw(w, status, payload)
		return true
	}
}

// failCreateOnce fails only the first create; later creates fall through to
// the default success acknowledgement.
func (f *reactionFake) failCreateOnce(status int, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	first := true
	f.create = func(w http.ResponseWriter, r *http.Request) bool {
		if first {
			first = false
			writeRaw(w, status, payload)
			return true
		}
		return false
	}
}

func (f *reactionFake) failDelete(status int, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.del = func(w http.ResponseWriter, r *http.Request) bool {
		writeRaw(w, status, payload)
		return true
	}
}

func (f *reactionFake) stallCreate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.create = func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-f.release:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"msg":"success","data":{"reaction_id":"om_react_late"}}`)
		case <-r.Context().Done():
		}
		return true
	}
}

func (f *reactionFake) stallDelete() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.del = func(w http.ResponseWriter, r *http.Request) bool {
		select {
		case <-f.release:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"msg":"success"}`)
		case <-r.Context().Done():
		}
		return true
	}
}

// cutCreateAfterFullRequest aborts the connection after the create request
// has been fully received (op recorded, body consumed) but before any
// acknowledgement byte is written: the remote side already holds the whole
// write while the client observes an ambiguous transport failure.
func (f *reactionFake) cutCreateAfterFullRequest() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.create = func(w http.ResponseWriter, r *http.Request) bool {
		panic(http.ErrAbortHandler)
	}
}

// cutDeleteAfterFullRequest is the delete counterpart of
// cutCreateAfterFullRequest.
func (f *reactionFake) cutDeleteAfterFullRequest() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.del = func(w http.ResponseWriter, r *http.Request) bool {
		panic(http.ErrAbortHandler)
	}
}

func writeRaw(w http.ResponseWriter, status int, payload string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, payload)
}

func (f *reactionFake) opsSnapshot() []reactionOp {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]reactionOp(nil), f.ops...)
}

func (f *reactionFake) ackSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ackIDs...)
}

func (f *reactionFake) replySnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.replies...)
}

func (f *reactionFake) countOps(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, op := range f.ops {
		if op.kind == kind {
			n++
		}
	}
	return n
}

// logBuffer is a mutex-guarded capture of slog output for redaction checks.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// reactionHarness wires an App against the reaction fake with a real store;
// desired states are seeded through the store, mirroring how the
// independent SSE bridge worker records them in production.
type reactionHarness struct {
	app    *App
	db     *store.Store
	dbPath string
	feishu *reactionFake
	logs   *logBuffer // captured slog output; nil when discarded
}

// botHTTP is optional (nil = transport default); it lets tests control
// client-level timeouts for deterministic bounded stalls.
func newReactionHarness(t *testing.T, botHTTP *http.Client, captureLogs bool) *reactionHarness {
	t.Helper()
	fe := newReactionFake(t)
	return newReactionHarnessWithFake(t, fe, fe.srv.URL, botHTTP, captureLogs)
}

func newReactionHarnessWithFake(t *testing.T, fe *reactionFake, domain string, botHTTP *http.Client, captureLogs bool) *reactionHarness {
	t.Helper()
	// The daemon URL is never dialed by these tests: no discovery, no SSE.
	cfg := testConfig(t, domain, "http://127.0.0.1:1")
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	bots := map[string]*feishu.Client{
		testBotName: feishu.New(feishu.Options{
			AppID: "cli_test", AppSecret: "s", Domain: domain, OpenID: "ou_bot",
			HTTPClient: botHTTP,
		}),
	}
	a := &App{Config: &cfg, Store: db, Bots: bots, Logger: testLogger()}
	h := &reactionHarness{app: a, db: db, dbPath: cfg.Database, feishu: fe}
	if captureLogs {
		h.logs = &logBuffer{}
		a.Logger = slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	t.Cleanup(func() { _ = h.db.Close() })
	return h
}

// seedBoundIssue reserves a Daemon-linked binding and confirms its root via
// the root outbox receipt, exactly like a delivered topic root does.
func (h *reactionHarness) seedBoundIssue(t *testing.T, number int, root string) string {
	t.Helper()
	ctx := context.Background()
	issue := fmt.Sprintf("%s#%d", testRepo, number)
	rootKey := fmt.Sprintf("root:%d", number)
	if _, err := h.db.ReserveExternalBinding(ctx, store.Binding{
		IssueKey: issue, Bot: testBotName, ChatID: testChatID,
	}, store.Outbox{Key: rootKey, Payload: []byte(`{"text":"new topic"}`)}); err != nil {
		t.Fatalf("reserve binding %s: %v", issue, err)
	}
	if err := h.db.CompleteOutbox(ctx, rootKey, root); err != nil {
		t.Fatalf("confirm root %s: %v", root, err)
	}
	return issue
}

func (h *reactionHarness) setDesired(t *testing.T, issue, emoji string) {
	t.Helper()
	if err := h.db.SetRootReactionDesired(context.Background(), issue, emoji); err != nil {
		t.Fatalf("set desired %s=%q: %v", issue, emoji, err)
	}
}

func (h *reactionHarness) pollReactions(t *testing.T, ctx context.Context) {
	t.Helper()
	h.app.pollRootReactions(ctx, ctx)
}

func (h *reactionHarness) pollOutbox(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := h.app.pollOutbox(ctx); err != nil {
		t.Fatalf("pollOutbox: %v", err)
	}
}

// mustNotClaim asserts nothing is claimable anymore: parked uncertain and
// converged records never auto-retry. It uses a fresh context so shutdown
// tests can call it after cancelling the runtime context.
func (h *reactionHarness) mustNotClaim(t *testing.T) {
	t.Helper()
	if _, err := h.db.ClaimRootReaction(context.Background()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim must report nothing deliverable, got %v", err)
	}
}

// rootReactionState reads the persisted lifecycle state of one root reaction
// record straight from the test SQL store, distinguishing a successful
// completion (idle) from a persisted uncertain park — neither of which is
// claimable, so the claim sentinel alone cannot tell them apart.
func (h *reactionHarness) rootReactionState(t *testing.T, root string) string {
	t.Helper()
	var state string
	if err := h.db.Change(context.Background(), func(tx *store.Tx) error {
		return tx.QueryRow(
			"SELECT state FROM root_reactions WHERE bot=? AND root_message_id=?",
			testBotName, root,
		).Scan(&state)
	}); err != nil {
		t.Fatalf("read root reaction state for %s: %v", root, err)
	}
	return state
}

func TestRootReactionWireOrderCreateDeleteCreate(t *testing.T) {
	h := newReactionHarness(t, nil, false)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 1, "om_wire1")

	// 1. Desired create: exactly one create request, no delete, and the
	// returned reaction id is the only thing a later delete may target.
	h.setDesired(t, issue, "OK")
	h.pollReactions(t, ctx)
	ops, acks := h.feishu.opsSnapshot(), h.feishu.ackSnapshot()
	if len(ops) != 1 || ops[0] != (reactionOp{"create", "om_wire1", "OK"}) || len(acks) != 1 {
		t.Fatalf("first pass must create once: ops=%v acks=%v", ops, acks)
	}
	firstID := acks[0]
	h.mustNotClaim(t) // converged after the create
	if state := h.rootReactionState(t, "om_wire1"); state != store.RootReactionIdle {
		t.Fatalf("successful create must persist the idle state, got %q", state)
	}

	// 2. Emoji switch (OK -> the literal documented wait wire key
	// OneSecond): delete by the persisted id first, then the replacement
	// create, in that order; the emoji_type is forwarded to the wire
	// verbatim.
	h.setDesired(t, issue, "OneSecond")
	h.pollReactions(t, ctx)
	ops, acks = h.feishu.opsSnapshot(), h.feishu.ackSnapshot()
	if len(ops) != 3 || ops[1].kind != "delete" || ops[1].target != "om_wire1" ||
		ops[1].detail != firstID || ops[2].kind != "create" ||
		ops[2].target != "om_wire1" || ops[2].detail != "OneSecond" {
		t.Fatalf("switch must delete by persisted id %s then recreate: ops=%v", firstID, ops)
	}
	if len(acks) != 2 || acks[1] == firstID {
		t.Fatalf("replacement create must carry a fresh ack id: %v", acks)
	}
	h.mustNotClaim(t) // converged on OneSecond

	// 3. A settled state never issues further requests.
	h.pollReactions(t, ctx)
	if got := len(h.feishu.opsSnapshot()); got != 3 {
		t.Fatalf("settled state must not write, got %d ops", got)
	}
}

func TestRootReactionSameEmojiNoOp(t *testing.T) {
	h := newReactionHarness(t, nil, false)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 2, "om_noop2")

	// Re-setting the identical desired emoji before any claim is a store
	// no-op: one operation, delivered once.
	h.setDesired(t, issue, "OK")
	h.setDesired(t, issue, "OK")
	h.pollReactions(t, ctx)
	ops, _ := h.feishu.opsSnapshot(), h.feishu.ackSnapshot()
	if len(ops) != 1 || ops[0] != (reactionOp{"create", "om_noop2", "OK"}) {
		t.Fatalf("duplicate same-emoji desired must collapse: %v", ops)
	}

	// Re-setting the applied emoji after delivery is also a no-op.
	h.setDesired(t, issue, "OK")
	h.pollReactions(t, ctx)
	if got := len(h.feishu.opsSnapshot()); got != 1 {
		t.Fatalf("re-applied same emoji must not write again, got %d ops", got)
	}
	h.mustNotClaim(t)
}

func TestRootReactionCancellationRemovesOnlyOwnedID(t *testing.T) {
	h := newReactionHarness(t, nil, false)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 3, "om_cancel3")

	h.setDesired(t, issue, "OK")
	h.pollReactions(t, ctx)
	owned := h.feishu.ackSnapshot()[0]

	// Cancellation deletes exactly the bot-owned reaction id — never any
	// other id — and issues no create.
	h.setDesired(t, issue, "")
	h.pollReactions(t, ctx)
	ops := h.feishu.opsSnapshot()
	if len(ops) != 2 || ops[1] != (reactionOp{"delete", "om_cancel3", owned}) {
		t.Fatalf("cancellation must delete only owned id %s: %v", owned, ops)
	}
	h.mustNotClaim(t)

	// A fresh desired after full cancellation starts a new lifecycle with
	// the latest desired emoji.
	h.setDesired(t, issue, "DONE")
	h.pollReactions(t, ctx)
	ops = h.feishu.opsSnapshot()
	if len(ops) != 3 || ops[2] != (reactionOp{"create", "om_cancel3", "DONE"}) {
		t.Fatalf("post-cancellation create must use the latest desired: %v", ops)
	}
	h.mustNotClaim(t)
}

func TestRootReactionFailedCreateParksUncertain(t *testing.T) {
	ctx := context.Background()

	t.Run("semantic-rejection", func(t *testing.T) {
		h := newReactionHarness(t, nil, false)
		issue := h.seedBoundIssue(t, 4, "om_failc4")
		h.feishu.failCreate(http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
		h.setDesired(t, issue, "OK")
		h.pollReactions(t, ctx)
		if got := h.feishu.countOps("create"); got != 1 {
			t.Fatalf("a failed dynamic write is never retried, got %d attempts", got)
		}
		h.mustNotClaim(t) // parked uncertain
		// A desired change must not resurrect the parked record.
		h.setDesired(t, issue, "DONE")
		h.pollReactions(t, ctx)
		h.mustNotClaim(t)
		if got := h.feishu.countOps("create"); got != 1 {
			t.Fatalf("parked record must stay parked, got %d attempts", got)
		}
	})

	t.Run("http-rejection", func(t *testing.T) {
		h := newReactionHarness(t, nil, false)
		issue := h.seedBoundIssue(t, 5, "om_failc5")
		h.feishu.failCreate(http.StatusInternalServerError, `{"code":230099,"msg":"internal"}`)
		h.setDesired(t, issue, "OK")
		h.pollReactions(t, ctx)
		if got := h.feishu.countOps("create"); got != 1 {
			t.Fatalf("a failed dynamic write is never retried, got %d attempts", got)
		}
		h.mustNotClaim(t)
	})

	t.Run("connection-refused", func(t *testing.T) {
		h := newReactionHarness(t, nil, false)
		issue := h.seedBoundIssue(t, 6, "om_failc6")
		h.setDesired(t, issue, "OK")
		h.feishu.srv.Close() // transport refused; the cleanup close is a no-op re-run
		h.pollReactions(t, ctx)
		h.mustNotClaim(t) // parked uncertain
	})

	t.Run("timeout", func(t *testing.T) {
		h := newReactionHarness(t, &http.Client{Timeout: 150 * time.Millisecond}, false)
		issue := h.seedBoundIssue(t, 7, "om_failc7")
		h.feishu.stallCreate()
		h.setDesired(t, issue, "OK")
		h.pollReactions(t, ctx)
		if got := h.feishu.countOps("create"); got != 1 {
			t.Fatalf("exactly one timed-out attempt, got %d", got)
		}
		h.mustNotClaim(t)
	})
}

func TestRootReactionFailedDeleteParksUncertain(t *testing.T) {
	ctx := context.Background()

	t.Run("semantic-rejection", func(t *testing.T) {
		h := newReactionHarness(t, nil, false)
		issue := h.seedBoundIssue(t, 8, "om_faild8")
		h.setDesired(t, issue, "OK")
		h.pollReactions(t, ctx)
		owned := h.feishu.ackSnapshot()[0]

		h.feishu.failDelete(http.StatusOK, `{"code":230002,"msg":"not found"}`)
		h.setDesired(t, issue, "")
		h.pollReactions(t, ctx)
		if got := h.feishu.countOps("delete"); got != 1 {
			t.Fatalf("a failed delete is never retried, got %d attempts", got)
		}
		if got := h.feishu.countOps("create"); got != 1 {
			t.Fatalf("a parked delete must not spawn creates, got %d", got)
		}
		h.mustNotClaim(t)
		// Desired changes never resurrect a parked delete.
		h.setDesired(t, issue, "DONE")
		h.pollReactions(t, ctx)
		h.mustNotClaim(t)
		if got := h.feishu.countOps("delete"); got != 1 || owned == "" {
			t.Fatalf("parked delete must stay parked (delete ops %d, owned %q)", got, owned)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		h := newReactionHarness(t, &http.Client{Timeout: 150 * time.Millisecond}, false)
		issue := h.seedBoundIssue(t, 9, "om_faild9")
		h.setDesired(t, issue, "OK")
		h.pollReactions(t, ctx)
		owned := h.feishu.ackSnapshot()[0]

		h.feishu.stallDelete()
		h.setDesired(t, issue, "")
		h.pollReactions(t, ctx)
		if got := h.feishu.countOps("delete"); got != 1 {
			t.Fatalf("exactly one timed-out delete attempt, got %d", got)
		}
		h.mustNotClaim(t)
		if owned == "" {
			t.Fatal("expected a bot-owned reaction id from the create ack")
		}
	})
}

func TestRootReactionFailureWarningIsRedacted(t *testing.T) {
	h := newReactionHarness(t, nil, true)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 10, "om_redact10")

	// Create failure: the warning names the phase, the routing context and
	// the safe, bounded cause — and nothing else from the exchange.
	h.feishu.failCreate(http.StatusInternalServerError, `{"code":230099,"msg":"internal"}`)
	h.setDesired(t, issue, "OK")
	h.pollReactions(t, ctx)
	logs := h.logs.String()
	for _, want := range []string{
		"root reaction failed", "phase=create", "bot=main-bot", "message=om_redact10",
		"rejected status=500 code=230099",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("warning log %q missing %q", logs, want)
		}
	}
	for _, leak := range []string{"127.0.0.1", "http://", "open-apis", "test-token", "Bearer", "tenant_access_token"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("warning log leaks %q: %q", leak, logs)
		}
	}

	// Delete failure: same redaction rules, own phase. A second issue is
	// used because the parked first record never re-claims — not even for a
	// cancellation delete.
	h.feishu.reset()
	issue2 := h.seedBoundIssue(t, 110, "om_redact11")
	h.setDesired(t, issue2, "OK")
	h.pollReactions(t, ctx)
	h.feishu.failDelete(http.StatusBadGateway, "<html>bad gateway</html>")
	h.setDesired(t, issue2, "")
	h.pollReactions(t, ctx)
	logs = h.logs.String()
	if !strings.Contains(logs, "phase=delete") || !strings.Contains(logs, "rejected status=502") {
		t.Fatalf("delete warning log wrong: %q", logs)
	}
	if strings.Contains(logs, "bad gateway") {
		t.Fatalf("raw response text leaked into the log: %q", logs)
	}
}

// requireBoundedCause asserts the redaction invariants every persistence
// cause must keep: non-empty, single-line, short, and free of anything that
// could smuggle raw driver text (SQL fragments, sqlite codes, paths).
func requireBoundedCause(t *testing.T, cause string) {
	t.Helper()
	if cause == "" || len(cause) > 64 {
		t.Fatalf("persist cause must be non-empty and bounded, got %q", cause)
	}
	if strings.ContainsAny(cause, "\n\r\t()") || strings.Contains(cause, "sql:") || strings.Contains(cause, "root_") {
		t.Fatalf("persist cause must be single-line redacted text, got %q", cause)
	}
}

func TestReactionPersistCauseClassification(t *testing.T) {
	t.Run("synthetic", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
			want string
		}{
			{"nil", nil, "unknown persistence failure"},
			{"cancelled", context.Canceled, "cancelled"},
			// Generic across boundaries: the deadline may come from the
			// delivery loop's detached persistence grace window or from an
			// SSE-side runtime context — the category does not claim which.
			{"deadline", context.DeadlineExceeded, "deadline exceeded"},
			{"store-not-found", fmt.Errorf("wrapped: %w", store.ErrNotFound), "record not found"},
			{"store-conflict", fmt.Errorf("wrapped: %w", store.ErrConflict), "record state conflict"},
			{"tx-done", sql.ErrTxDone, "transaction already finished"},
			{"conn-done", sql.ErrConnDone, "database handle closed"},
			{"unknown", errors.New("boom"), "unknown persistence failure"},
		}
		for _, tc := range cases {
			got := store.RootReactionPersistenceCause(tc.err)
			if got != tc.want {
				t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
			}
			requireBoundedCause(t, got)
		}
	})

	// Real driver errors from a live store-backed database: the classifier
	// must map typed sqlite result codes without echoing the raw messages,
	// which embed table/column names ("NOT NULL constraint failed: ...") or
	// sqlite codes ("(5) (SQLITE_BUSY)").
	t.Run("real-driver-errors", func(t *testing.T) {
		h := newReactionHarness(t, nil, false)
		raw, err := sql.Open("sqlite", "file:"+h.dbPath)
		if err != nil {
			t.Fatalf("open raw sqlite handle: %v", err)
		}
		defer raw.Close()

		if _, err := raw.Exec("INSERT INTO root_reactions (bot) VALUES ('x')"); err == nil {
			t.Fatal("expected a NOT NULL constraint failure")
		} else if got := store.RootReactionPersistenceCause(err); got != "constraint violation" {
			t.Fatalf("constraint failure classified as %q, want %q (raw: %v)", got, "constraint violation", err)
		} else {
			requireBoundedCause(t, got)
		}

		_ = raw.Close()
		if _, err := raw.Exec("INSERT INTO root_reactions (bot) VALUES ('x')"); err == nil {
			t.Fatal("expected a closed-handle failure")
		} else if got := store.RootReactionPersistenceCause(err); got != "database handle closed" {
			t.Fatalf("closed handle classified as %q, want %q", got, "database handle closed")
		} else {
			requireBoundedCause(t, got)
		}

		// A typed but unclassified driver code keeps a concise numeric
		// suffix: SQLITE_ERROR(1) here, with the raw message ("SQL logic
		// error: no such table: ...") still never echoed.
		raw2, err := sql.Open("sqlite", "file:"+h.dbPath)
		if err != nil {
			t.Fatalf("reopen raw sqlite handle: %v", err)
		}
		defer raw2.Close()
		if _, err := raw2.Exec("SELECT * FROM no_such_table"); err == nil {
			t.Fatal("expected an unclassified sqlite failure")
		} else if got := store.RootReactionPersistenceCause(err); got != "sqlite failure code=1" {
			t.Fatalf("unclassified sqlite error classified as %q, want %q (raw: %v)", got, "sqlite failure code=1", err)
		} else {
			requireBoundedCause(t, got)
		}
	})
}

func TestRootReactionClaimFailureLogCarriesSQLiteCause(t *testing.T) {
	h := newReactionHarness(t, nil, true)
	ctx := context.Background()

	// Take the store away before polling: the claim fails locally and the
	// warning must carry the typed SQLite cause alongside the existing
	// transient-pass wording — never the raw driver text.
	if err := h.db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	h.app.pollRootReactions(ctx, ctx)

	logs := h.logs.String()
	for _, want := range []string{
		"root reaction claim failed", "pass ends, resumed on next tick",
		`cause="database handle closed"`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("claim-failure log %q missing %q", logs, want)
		}
	}
	for _, leak := range []string{"127.0.0.1", "http://", "test-token", "Bearer", "sql:"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("claim-failure log leaks %q: %q", leak, logs)
		}
	}
}

func TestRootReactionMarkFailureLogKeepsRemoteCause(t *testing.T) {
	h := newReactionHarness(t, nil, true)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 16, "om_mark16")
	h.setDesired(t, issue, "OK")

	// Claim, then make the local uncertainty write fail (store closed) while
	// the remote create keeps failing with a semantic rejection: the
	// mark-failure warning must still carry the safe remote cause so the
	// operator sees why the Feishu write failed.
	item, err := h.db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := h.db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	h.feishu.failCreate(http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
	h.app.deliverRootReaction(ctx, item)

	logs := h.logs.String()
	for _, want := range []string{
		"could not persist uncertainty", "phase=create", "bot=main-bot", "message=om_mark16",
		"rejected status=200 code=99991668",
		// The local SQLite failure gets its own typed, redacted cause while
		// the remote Feishu cause above is retained in the same line.
		`persist_cause="database handle closed"`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("mark-failure log %q missing %q", logs, want)
		}
	}
	for _, leak := range []string{"127.0.0.1", "http://", "test-token", "Bearer", "sql:"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("mark-failure log leaks %q: %q", leak, logs)
		}
	}
}

func TestRootReactionMarkFailureLogClassifiesSQLiteBusy(t *testing.T) {
	h := newReactionHarness(t, nil, true)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 19, "om_busy19")
	h.setDesired(t, issue, "OK")

	// Claim while the store is still available: the claim transaction itself
	// would contend for the same write lock.
	item, err := h.db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	// Hold the SQLite write lock from an independent raw connection — the
	// single-instance flock is process-scoped and already held by the
	// harness, so only SQLite's own locking applies. The uncertainty write
	// runs as a deferred transaction whose read must upgrade to a write
	// under the held lock, so SQLite fails it with SQLITE_BUSY at once
	// (deadlock avoidance: no busy-handler wait on read→write upgrade).
	raw, err := sql.Open("sqlite", "file:"+h.dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite handle: %v", err)
	}
	defer raw.Close()
	lockTx, err := raw.Begin()
	if err != nil {
		t.Fatalf("begin raw tx: %v", err)
	}
	t.Cleanup(func() { _ = lockTx.Rollback() })
	if _, err := lockTx.Exec("INSERT INTO root_reactions" +
		" (bot,root_message_id,issue_key,created_at,updated_at)" +
		" VALUES ('locker','om_lock','om_lock_issue',0,0)"); err != nil {
		t.Fatalf("take write lock: %v", err)
	}

	h.feishu.failCreate(http.StatusOK, `{"code":99991668,"msg":"too many requests"}`)
	h.app.deliverRootReaction(ctx, item)

	logs := h.logs.String()
	for _, want := range []string{
		"could not persist uncertainty", "phase=create", "bot=main-bot", "message=om_busy19",
		// Both causes in one line: the safe remote Feishu cause and the
		// typed SQLite lock-contention classification.
		"rejected status=200 code=99991668",
		`persist_cause="database locked or busy"`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("busy mark-failure log %q missing %q", logs, want)
		}
	}
	for _, leak := range []string{"SQLITE_", "is locked (5)", "sql:", "root_reactions"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("busy mark-failure log leaks raw driver text %q: %q", leak, logs)
		}
	}
}

func TestRootReactionCompleteFailureLogCarriesSQLiteCause(t *testing.T) {
	h := newReactionHarness(t, nil, true)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 18, "om_ack18")
	h.setDesired(t, issue, "OK")

	// Claim, then take the local acknowledgement store away before delivery:
	// the remote create lands exactly once, its completion cannot persist,
	// and the error log must carry the typed SQLite cause alongside the
	// routing context — with no transport or credential leakage.
	item, err := h.db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := h.db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	h.app.deliverRootReaction(ctx, item)

	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("the remote write must land exactly once, got %d", got)
	}
	logs := h.logs.String()
	for _, want := range []string{
		"root reaction completion failed", "the landed write stays parked, never reopened",
		"phase=create", "bot=main-bot", "message=om_ack18",
		`persist_cause="database handle closed"`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("completion-failure log %q missing %q", logs, want)
		}
	}
	for _, leak := range []string{"127.0.0.1", "http://", "test-token", "Bearer", "sql:"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("completion-failure log leaks %q: %q", leak, logs)
		}
	}
}

func TestRootReactionConnectionCutAfterFullRequestParksUncertain(t *testing.T) {
	// Baseline transport: the default HTTP client against a plain local
	// server — no TLS or HTTP/2 specifics are asserted here.
	h := newReactionHarness(t, nil, true)
	ctx := context.Background()

	// 1. Create: the mock fully receives the write, then cuts the connection
	// before any acknowledgement. The client cannot know whether the write
	// landed, so the record must park uncertain — never be re-sent.
	issue := h.seedBoundIssue(t, 17, "om_cut17")
	h.feishu.cutCreateAfterFullRequest()
	h.setDesired(t, issue, "OK")
	h.pollReactions(t, ctx)
	ops := h.feishu.opsSnapshot()
	if len(ops) != 1 || ops[0] != (reactionOp{"create", "om_cut17", "OK"}) {
		t.Fatalf("create must be fully received exactly once: %v", ops)
	}
	h.mustNotClaim(t) // parked uncertain, not claimable
	// Distinguish the outcome directly in the durable record: the cut create
	// persisted uncertain (a successful completion would persist idle).
	if state := h.rootReactionState(t, "om_cut17"); state != store.RootReactionUncertain {
		t.Fatalf("cut create must persist the uncertain state, got %q", state)
	}
	logs := h.logs.String()
	for _, want := range []string{
		"parked as uncertain", "phase=create", "bot=main-bot", "message=om_cut17",
		`cause="feishu create reaction: connection closed"`,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("cut-create park log %q missing %q", logs, want)
		}
	}
	for _, leak := range []string{"127.0.0.1", "http://", "test-token", "Bearer", "tenant_access_token"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("cut-create park log leaks %q: %q", leak, logs)
		}
	}

	// 2. Delete: with a fully landed create, the mock receives the delete
	// and cuts the connection before its acknowledgement — the delete parks
	// uncertain the same way.
	h.feishu.reset()
	issue2 := h.seedBoundIssue(t, 117, "om_cut18")
	h.setDesired(t, issue2, "OK")
	h.pollReactions(t, ctx)
	acks := h.feishu.ackSnapshot()
	if len(acks) != 1 || acks[0] == "" {
		t.Fatalf("the second create must be fully acknowledged: %v", acks)
	}
	owned := acks[0]
	if state := h.rootReactionState(t, "om_cut18"); state != store.RootReactionIdle {
		t.Fatalf("fully acknowledged create must persist the idle state, got %q", state)
	}
	h.feishu.cutDeleteAfterFullRequest()
	h.setDesired(t, issue2, "")
	h.pollReactions(t, ctx)
	ops = h.feishu.opsSnapshot()
	if len(ops) != 3 || ops[2] != (reactionOp{"delete", "om_cut18", owned}) {
		t.Fatalf("delete must be fully received exactly once: %v", ops)
	}
	h.mustNotClaim(t)
	if state := h.rootReactionState(t, "om_cut18"); state != store.RootReactionUncertain {
		t.Fatalf("cut delete must persist the uncertain state, got %q", state)
	}
	logs = h.logs.String()
	if !strings.Contains(logs, "phase=delete") || !strings.Contains(logs, `cause="feishu delete reaction: connection closed"`) {
		t.Fatalf("cut-delete park log must carry the delete phase and typed cause: %q", logs)
	}

	// 3. Further polls never resend either parked operation — not even after
	// desired changes: uncertain records are never automatically retried.
	h.setDesired(t, issue, "DONE")
	h.setDesired(t, issue2, "DONE")
	h.pollReactions(t, ctx)
	h.pollReactions(t, ctx)
	if got := len(h.feishu.opsSnapshot()); got != 3 {
		t.Fatalf("parked uncertain operations must never be resent, got %d ops", got)
	}
	h.mustNotClaim(t)
}

func TestRootReactionCancelAfterDispatchParksWithoutRetry(t *testing.T) {
	fake := &reactionFake{}
	dispatched := make(chan struct{})
	var dispatchOnce sync.Once
	fake.create = func(http.ResponseWriter, *http.Request) bool {
		dispatchOnce.Do(func() { close(dispatched) })
		return true
	}
	handler := fake.mux()
	fixtureCtx := t.Context()
	// Dynamic writes require an *http.Transport. A pipe keeps its real
	// cancellation path while allowing the fixture to run without TCP.
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			stop := context.AfterFunc(fixtureCtx, func() { _ = server.Close() })
			defer stop()

			reader := bufio.NewReader(server)
			req, err := http.ReadRequest(reader)
			if err != nil {
				return
			}
			recorder := httptest.NewRecorder()
			recorder.Code = 0
			handler.ServeHTTP(recorder, req)
			_ = req.Body.Close()
			if recorder.Code == 0 {
				// The stalled create sends no response. Cancellation closes
				// the client end and test cleanup also releases this read.
				_, _ = io.Copy(io.Discard, reader)
				return
			}
			resp := recorder.Result()
			defer resp.Body.Close()
			resp.Close = true
			_ = resp.Write(server)
		}()
		return client, nil
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}
	h := newReactionHarnessWithFake(t, fake, "http://feishu.test", client, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	issue := h.seedBoundIssue(t, 11, "om_shutd11")
	h.setDesired(t, issue, "OK")

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.app.pollRootReactions(ctx, ctx)
	}()
	select {
	case <-dispatched:
	case <-time.After(10 * time.Second):
		t.Fatal("create request did not reach the fake")
	}

	// The fake has recorded the write and will send no acknowledgement.
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("reaction pass did not finish after cancellation")
	}

	// Exactly one attempt: a cancelled dynamic write is never re-sent.
	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("cancelled write must not be retried, got %d attempts", got)
	}
	// The detached persistence window recorded the uncertainty despite the
	// cancelled runtime context: the durable record is uncertain (idle would
	// mean the write completed) and never auto-retries.
	if state := h.rootReactionState(t, "om_shutd11"); state != store.RootReactionUncertain {
		t.Fatalf("cancelled in-flight write must persist the uncertain state, got %q", state)
	}
	h.mustNotClaim(t)
	// Let any unexpected retry complete so the dispatch count exposes it.
	fake.reset()
	fresh := context.Background()
	h.app.pollRootReactions(fresh, fresh)
	h.mustNotClaim(t)
	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("parked record must stay parked after cancel, got %d attempts", got)
	}
}

func TestRootReactionParkedTaskDoesNotBlockOthers(t *testing.T) {
	h := newReactionHarness(t, nil, false)
	ctx := context.Background()
	blocked := h.seedBoundIssue(t, 12, "om_park12")
	other := h.seedBoundIssue(t, 13, "om_park13")

	// The oldest task's create fails permanently and parks uncertain; the
	// younger task still claims and delivers in the same pass.
	h.feishu.failCreateOnce(http.StatusInternalServerError, `{"code":230099,"msg":"internal"}`)
	h.setDesired(t, blocked, "OK")
	h.setDesired(t, other, "OK")

	// A text row must also flow while the dynamic pipeline has a parked
	// record: primary outbox delivery never waits on reactions.
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "text:parked", Bot: testBotName, ChatID: testChatID,
		Payload: []byte(`{"text":"进度更新","reply_to":"om_park12"}`),
	}); err != nil {
		t.Fatalf("enqueue text: %v", err)
	}
	h.pollOutbox(t, ctx)
	if got := h.feishu.replySnapshot(); len(got) != 1 || got[0] != "om_park12" {
		t.Fatalf("text must deliver beside a parked reaction task: %v", got)
	}

	h.pollReactions(t, ctx)
	ops, acks := h.feishu.opsSnapshot(), h.feishu.ackSnapshot()
	if len(ops) != 2 || ops[0].kind != "create" || ops[1].kind != "create" ||
		ops[0].target != "om_park12" || ops[1].target != "om_park13" {
		t.Fatalf("the younger task must progress past the parked one: %v", ops)
	}
	if len(acks) != 1 || acks[0] == "" {
		t.Fatalf("only the second create may succeed: acks=%v", acks)
	}
	h.mustNotClaim(t)

	// Later passes keep the parked task parked while the delivered task
	// converges further (here: cancellation deletes only its own reaction).
	h.setDesired(t, blocked, "DONE")
	h.setDesired(t, other, "")
	h.pollReactions(t, ctx)
	ops = h.feishu.opsSnapshot()
	if len(ops) != 3 || ops[2] != (reactionOp{"delete", "om_park13", acks[0]}) {
		t.Fatalf("only the unparked task progresses further: %v", ops)
	}
	h.mustNotClaim(t)
}

func TestTextAndCardDeliveryFlowWhileReactionLoopBlocked(t *testing.T) {
	h := newReactionHarness(t, nil, false)
	h.feishu.stallCreate()
	issue := h.seedBoundIssue(t, 14, "om_block14")
	h.setDesired(t, issue, "OK")

	// The dedicated reaction loop runs like production: a separate
	// supervised worker whose stalled Feishu write blocks nothing else.
	loopCtx, cancelLoop := context.WithCancel(context.Background())
	defer cancelLoop()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = h.app.runRootReactions(loopCtx, t.Context())
	}()
	waitFor(t, "reaction loop to dispatch the stalled create", func() bool {
		return h.feishu.countOps("create") == 1
	})

	// Text and card outbox delivery proceeds while the reaction write is
	// stuck in flight: separate loop, separate worker, no shared delay.
	ctx := context.Background()
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "text:blocked", Bot: testBotName, ChatID: testChatID,
		Payload: []byte(`{"text":"进度更新","reply_to":"om_block14"}`),
	}); err != nil {
		t.Fatalf("enqueue text: %v", err)
	}
	cardPayload, err := json.Marshal(store.OutboundPayload{
		ReplyTo:    "om_block14",
		IntakeCard: &store.IntakeCard{Anchor: "card:blocked", Timeline: []string{"正在分析"}},
	})
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "card:blocked", Bot: testBotName, ChatID: testChatID, Payload: cardPayload,
	}); err != nil {
		t.Fatalf("enqueue card: %v", err)
	}
	h.pollOutbox(t, ctx)
	replies := h.feishu.replySnapshot()
	if len(replies) != 2 || replies[0] != "om_block14" || replies[1] != "om_block14" {
		t.Fatalf("text and card must deliver while reactions are blocked: %v", replies)
	}
	// The stalled reaction write is still the only dynamic write: no retry.
	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("blocked loop must not have retried, got %d creates", got)
	}

	// Begin drain with the first write still in flight and a second reaction queued.
	second := h.seedBoundIssue(t, 16, "om_wait16")
	h.setDesired(t, second, "OK")
	cancelLoop()
	h.feishu.unblock()
	select {
	case <-loopDone:
	case <-time.After(10 * time.Second):
		t.Fatal("reaction loop did not stop after cancellation")
	}
	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("drain began a new write, got %d creates", got)
	}
	if state := h.rootReactionState(t, "om_block14"); state != store.RootReactionIdle {
		t.Fatalf("in-flight reaction did not settle during drain: %q", state)
	}
	item, err := h.db.ClaimRootReaction(ctx)
	if err != nil || item.MessageID != "om_wait16" {
		t.Fatalf("queued reaction missing after drain: %+v, %v", item, err)
	}
}

func TestRootReactionLocalAckFailureNeverReopensWrite(t *testing.T) {
	h := newReactionHarness(t, nil, false)
	ctx := context.Background()
	issue := h.seedBoundIssue(t, 15, "om_ack15")
	h.setDesired(t, issue, "OK")

	// Claim, then take the local acknowledgement store away before delivery:
	// the remote create must still land exactly once and never be re-sent.
	item, err := h.db.ClaimRootReaction(ctx)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := h.db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	h.app.deliverRootReaction(ctx, item)
	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("the remote write must land exactly once, got %d", got)
	}

	// Reopen: the residual sending state converts to uncertain (never back
	// to claimable idle), so the landed write is not reopened.
	reopened, err := store.Open(h.dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	h.db = reopened
	h.app.Store = reopened
	if _, err := reopened.ClaimRootReaction(ctx); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a landed write must never become claimable again: %v", err)
	}
	h.pollReactions(t, ctx)
	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("poll after reopen must not re-send the write, got %d creates", got)
	}
}

func TestStaticOutboxReactionPathUnchanged(t *testing.T) {
	h := newReactionHarness(t, nil, false)
	ctx := context.Background()

	// The legacy static reaction row (receipt acknowledgements) keeps using
	// the SDK-backed static OK path via the ordinary outbox; the dynamic
	// loop never touches it.
	if _, err := h.db.EnqueueOutbox(ctx, store.Outbox{
		Key: "react:static", Bot: testBotName, ChatID: testChatID,
		Payload: []byte(`{"reaction":"OK","reply_to":"om_msg1"}`),
	}); err != nil {
		t.Fatalf("enqueue static reaction: %v", err)
	}
	h.pollOutbox(t, ctx)
	if got := h.feishu.countOps("create"); got != 1 {
		t.Fatalf("static reaction must reach the reaction endpoint once, got %d", got)
	}
	row, err := h.db.OutboxItem(ctx, "react:static")
	if err != nil {
		t.Fatalf("outbox item: %v", err)
	}
	if row.Status != store.OutboxSent {
		t.Fatalf("static reaction row must complete after transport success, got %q", row.Status)
	}
	// No dynamic root reaction state was created for the static row.
	h.mustNotClaim(t)
}
