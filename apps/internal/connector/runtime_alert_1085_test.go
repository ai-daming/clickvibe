package connector

// Issue #1085: the Feishu delivery end of the Server's deduped runtime
// capability alert, driven through the hub's real fsClient against the fake
// Feishu transport. Pins: the optional-desk wiring, the project routing
// filter, one top-level group POST per alert keyed by the Server's durable
// per-episode request ID (fresh after recovery, so provider dedup can never
// suppress a fresh alert), authoritative-destination-only resolution, and
// the unknown-outcome path — reconciled against the provider's own history
// into a confirmed send or a definite non-send, with an unprovable outcome
// reported unknown so the Server never blindly retries.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runtimeAlertDesk captures the Server-side OnRuntimeAlert registration the
// hub wires through the optional interface.
type runtimeAlertDesk struct {
	*mockDesk
	serves func(project string) bool
	alert  func(ctx context.Context, project, requestID, text string) protocol.NoticeReceiptStatus
}

func (d *runtimeAlertDesk) OnRuntimeAlert(serves func(project string) bool, send func(ctx context.Context, project, requestID, text string) protocol.NoticeReceiptStatus) {
	d.serves, d.alert = serves, send
}

func runtimeAlertTestHub(t *testing.T, dir, chat string) (*feishuHub, *fakeFeishu) {
	t.Helper()
	f := newFakeFeishu("fs-secret-xyz")
	f.histBase = time.Now().Add(-time.Minute) // provider history sits inside the reconcile window
	d := &notifyDesk{mockDesk: newMockDesk()}
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		socketChat: chat, BaseURL: f.server(t).URL, AppID: "cli_x",
		AppSecret: f.secret, VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"},
	}}
	e, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return newFeishuHub(e, cfg.Feishu), f
}

// TestRuntimeAlertWiring1085 proves a desk exposing the subscription is
// wired by newFeishuHub with both the routing filter and the send, and a
// desk without it keeps today's behaviour.
func TestRuntimeAlertWiring1085(t *testing.T) {
	t.Parallel()
	f := newFakeFeishu("secret")
	dir := t.TempDir()
	d := &runtimeAlertDesk{mockDesk: newMockDesk()}
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		socketChat: "oc_g", BaseURL: f.server(t).URL, AppID: "cli_x",
		AppSecret: f.secret, VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"},
	}}
	e, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	newFeishuHub(e, cfg.Feishu)
	if d.alert == nil || d.serves == nil {
		t.Fatal("the runtime alert subscription is not wired to the hub")
	}
	if !d.serves("demo") || d.serves("other") {
		t.Fatalf("routing filter must declare exactly the hub's own project, got serves(demo)=%v serves(other)=%v", d.serves("demo"), d.serves("other"))
	}

	plain := &notifyDesk{mockDesk: newMockDesk()}
	e2, err := newEngine(plain, Config{DataDir: dir + "2", Feishu: FeishuConfig{
		socketChat: "oc_g", BaseURL: f.server(t).URL, AppID: "cli_x",
		AppSecret: f.secret, VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	newFeishuHub(e2, cfg.Feishu) // must not panic without the subscription
}

func runtimeAlertDrainRoot(t *testing.T, f *fakeFeishu, wantChat, wantUUID string) {
	t.Helper()
	select {
	case r := <-f.roots:
		if r.chat != wantChat {
			t.Fatalf("alert chat = %q, want %q", r.chat, wantChat)
		}
		if r.uuid != wantUUID {
			t.Fatalf("alert uuid = %q, want the episode uuid %q", r.uuid, wantUUID)
		}
		if !strings.Contains(r.text, "demo") || !strings.Contains(r.text, "运行期能力失配") {
			t.Fatalf("alert text = %q", r.text)
		}
	case <-time.After(time.Second):
		t.Fatal("no group POST reached the provider")
	}
}

// TestRuntimeAlertNotify1085 walks the send path: one confirmed top-level
// group POST keyed by the Server's per-episode request ID, foreign-project
// and missing-destination definite non-sends, and a provider refusal that
// the hub reports as a definite non-send so the Server keeps the alert
// unarmed and retries.
func TestRuntimeAlertNotify1085(t *testing.T) {
	t.Parallel()
	hub, f := runtimeAlertTestHub(t, t.TempDir(), "oc_g")
	text := "⚠️ 运行期能力失配 · 项目 demo\n工单所需 CLI/模型能力当前没有任何在线 Runner 满足。"
	ctx := context.Background()

	if got := hub.notifyRuntimeAlert(ctx, "demo", "ep-1", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("confirmed send status = %v, want confirmed", got)
	}
	runtimeAlertDrainRoot(t, f, "oc_g", replyUUID("runtime-alert/ep-1"))

	// A foreign project is a definite non-send: nothing posted.
	if got := hub.notifyRuntimeAlert(ctx, "other", "ep-2", text); got != protocol.ReceiptNotSent {
		t.Fatalf("foreign project status = %v, want not_sent", got)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("foreign project posted anyway: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}

	// A hub whose project has no authoritative destination is a definite
	// non-send too — and never an arbitrary pick among conversations.
	hub2, f2 := runtimeAlertTestHub(t, t.TempDir()+"-empty", "")
	if got := hub2.notifyRuntimeAlert(ctx, "demo", "ep-3", text); got != protocol.ReceiptNotSent {
		t.Fatalf("destinationless alert status = %v, want not_sent", got)
	}
	select {
	case r := <-f2.roots:
		t.Fatalf("destinationless alert posted anyway: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}

	// A provider refusal the transport cannot interpret (HTTP 5xx) is
	// outcome-unknown, never a guessed answer: the hub reconciles against
	// the provider's own history — and the fake records the body it
	// received even when it refuses — so the send is proven delivered and
	// reported confirmed without any resend.
	f.mu.Lock()
	f.failRoot = true
	f.mu.Unlock()
	if got := hub.notifyRuntimeAlert(ctx, "demo", "ep-4", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("refused-but-landed send status = %v, want confirmed via reconcile", got)
	}
	f.mu.Lock()
	found := false
	for _, h := range f.history {
		if strings.Contains(h.Text, "运行期能力失配") {
			found = true
		}
	}
	f.mu.Unlock()
	if !found {
		t.Fatal("the refused attempt never issued a POST")
	}
	f.mu.Lock()
	f.failRoot = false
	f.mu.Unlock()
}

// TestRuntimeAlertEpisodeUUIDs1085 pins the provider-dedup contract the
// Server's per-episode request ID exists for: one episode always derives
// the same uuid (a retried attempt never double-posts), while recovery
// followed by the identical mismatch recurrence — a new episode — provably
// sends under a different uuid, so the provider's dedup window can never
// suppress the required fresh alert.
func TestRuntimeAlertEpisodeUUIDs1085(t *testing.T) {
	t.Parallel()
	hub, f := runtimeAlertTestHub(t, t.TempDir(), "oc_g")
	text := "⚠️ 运行期能力失配 · 项目 demo"
	ctx := context.Background()

	if got := hub.notifyRuntimeAlert(ctx, "demo", "episode-a", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("first episode send = %v", got)
	}
	runtimeAlertDrainRoot(t, f, "oc_g", replyUUID("runtime-alert/episode-a"))
	// The same episode retried (e.g. the receipt was lost before the Server
	// armed) must reuse the identical uuid: provider-side dedup absorbs it.
	if got := hub.notifyRuntimeAlert(ctx, "demo", "episode-a", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("episode retry = %v", got)
	}
	runtimeAlertDrainRoot(t, f, "oc_g", replyUUID("runtime-alert/episode-a"))

	// Recovery happened Server-side: the recurrence is a new episode with
	// a fresh request ID, so the actual uuid differs from the suppressed
	// episode's and the fresh alert cannot be deduped away.
	if got := hub.notifyRuntimeAlert(ctx, "demo", "episode-b", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("recurrence send = %v", got)
	}
	runtimeAlertDrainRoot(t, f, "oc_g", replyUUID("runtime-alert/episode-b"))
	if replyUUID("runtime-alert/episode-a") == replyUUID("runtime-alert/episode-b") {
		t.Fatal("distinct episodes must derive distinct provider uuids")
	}
}

// TestRuntimeAlertUnknownReconciled1085: a lost receipt (the POST landed,
// the connection closed without a response) is outcome-unknown; the hub
// reconciles against the provider's own history and reports a confirmed
// send without ever resending — and when history proves the message absent
// it reports a definite non-send the Server may retry.
func TestRuntimeAlertUnknownReconciled1085(t *testing.T) {
	t.Parallel()
	hub, f := runtimeAlertTestHub(t, t.TempDir(), "oc_g")
	text := "⚠️ 运行期能力失配 · 项目 demo"
	ctx := context.Background()

	// The POST landed but the receipt was lost: the fake records the body
	// in history and closes the connection without a response.
	f.mu.Lock()
	f.dropRoot = true
	f.mu.Unlock()
	if got := hub.notifyRuntimeAlert(ctx, "demo", "ep-drop", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("reconciled send status = %v, want confirmed", got)
	}
	f.mu.Lock()
	posts := len(f.history)
	f.mu.Unlock()
	if posts != 1 {
		t.Fatalf("a reconciled unknown must never resend: %d POSTs", posts)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("reconciled send surfaced as a fresh root: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}

	// Outcome unknown and the provider's history proves the message
	// absent: a definite non-send, so the Server may safely retry.
	hub2, f2 := runtimeAlertTestHub(t, t.TempDir()+"-miss", "oc_g")
	f2.mu.Lock()
	f2.dropRoot = true
	f2.missHistory = true
	f2.mu.Unlock()
	if got := hub2.notifyRuntimeAlert(ctx, "demo", "ep-miss", text); got != protocol.ReceiptNotSent {
		t.Fatalf("proven-absent status = %v, want not_sent", got)
	}
	f2.mu.Lock()
	f2.missHistory = false
	f2.dropRoot = false
	f2.mu.Unlock()

	// Outcome unknown and the history scan cannot prove either answer (the
	// bounded scan runs out of pages): stay unknown, so the Server stops
	// instead of blindly repeating.
	hub3, f3 := runtimeAlertTestHub(t, t.TempDir()+"-more", "oc_g")
	f3.mu.Lock()
	f3.dropRoot = true
	f3.missHistory = true // the landed body never reaches history...
	f3.moreHistory = true // ...and the bounded scan cannot prove absence
	f3.mu.Unlock()
	if got := hub3.notifyRuntimeAlert(ctx, "demo", "ep-more", text); got != protocol.ReceiptUnknown {
		t.Fatalf("unprovable status = %v, want unknown", got)
	}
	f3.mu.Lock()
	posts = len(f3.history)
	f3.mu.Unlock()
	if posts != 1 {
		t.Fatalf("an unprovable outcome must never resend inside the attempt: %d POSTs", posts)
	}
}

// TestRuntimeAlertBoundedCtx1085: the Server's per-send budget propagates
// down to the transport — a ctx that expires before the POST is a
// not-issued attempt, never a fire-and-forget goroutine the Server
// abandons.
func TestRuntimeAlertBoundedCtx1085(t *testing.T) {
	t.Parallel()
	hub, f := runtimeAlertTestHub(t, t.TempDir(), "oc_g")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := hub.notifyRuntimeAlert(ctx, "demo", "ep-ctx", "⚠️ 运行期能力失配 · 项目 demo"); got == protocol.ReceiptConfirmed {
		t.Fatal("a cancelled budget must never report a confirmed send")
	}
	select {
	case r := <-f.roots:
		t.Fatalf("a cancelled budget issued a POST anyway: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestRuntimeAlertBareReceipt1085: a code-0 response that echoes no
// message id is an incomplete receipt — the send is confirmed only when
// the provider's own history proves the exact body delivered; a code 0 the
// history cannot confirm is never reported as a confirmed send without a
// usable message id, and an unprovable bare receipt stays unknown.
func TestRuntimeAlertBareReceipt1085(t *testing.T) {
	t.Parallel()
	hub, f := runtimeAlertTestHub(t, t.TempDir(), "oc_g")
	text := "⚠️ 运行期能力失配 · 项目 demo"
	ctx := context.Background()

	// Code 0 without a message id, and the history proves the episode's
	// body landed: confirmed via reconciliation.
	f.setBareRoot(true)
	if got := hub.notifyRuntimeAlert(ctx, "demo", "ep-bare", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("bare receipt proven delivered status = %v, want confirmed", got)
	}
	f.mu.Lock()
	posts := len(f.history)
	f.mu.Unlock()
	if posts != 1 {
		t.Fatalf("a reconciled bare receipt must never resend: %d POSTs", posts)
	}

	// Code 0 without a message id, and the history proves nothing: the two
	// answers contradict, so the outcome stays unknown — never a confirmed
	// send without an id, and never a definite non-send either.
	hub2, f2 := runtimeAlertTestHub(t, t.TempDir()+"-bare-miss", "oc_g")
	f2.setBareRoot(true)
	f2.setMissHistory(true)
	if got := hub2.notifyRuntimeAlert(ctx, "demo", "ep-bare-miss", text); got != protocol.ReceiptUnknown {
		t.Fatalf("unprovable bare receipt status = %v, want unknown", got)
	}
	f2.mu.Lock()
	posts = len(f2.history)
	f2.mu.Unlock()
	if posts != 1 {
		t.Fatalf("an unprovable bare receipt must never resend inside the attempt: %d POSTs", posts)
	}
}

// TestRuntimeAlertEpisodeSpecificReconcile1085: the reconciliation matches
// the exact sent body, and identical earlier mismatch episodes produce
// identical base bodies — so each episode's body carries a bounded stable
// request-ID reference that makes it provably distinct: an older identical
// episode in the provider's history can never satisfy (confirm) a new
// episode's send.
func TestRuntimeAlertEpisodeSpecificReconcile1085(t *testing.T) {
	t.Parallel()
	hub, f := runtimeAlertTestHub(t, t.TempDir(), "oc_g")
	text := "⚠️ 运行期能力失配 · 项目 demo"
	ctx := context.Background()

	if got := hub.notifyRuntimeAlert(ctx, "demo", "episode-a", text); got != protocol.ReceiptConfirmed {
		t.Fatalf("first episode send = %v", got)
	}
	r := <-f.roots
	if !strings.Contains(r.text, "（告警回执编号 episode-a）") {
		t.Fatalf("episode-a body must carry its bounded request-ID reference, got %q", r.text)
	}

	// The new episode's request is lost in transit: the provider's history
	// holds only the earlier identical episode's body. Reconciliation must
	// prove the new body absent — the old episode's presence must never
	// confirm the new send — so the status is a definite non-send and the
	// attempt never resends inside itself.
	f.setLostRoot(true)
	if got := hub.notifyRuntimeAlert(ctx, "demo", "episode-b", text); got != protocol.ReceiptNotSent {
		t.Fatalf("prior identical episode must not confirm a new send, got %v", got)
	}
	f.mu.Lock()
	posts := len(f.history)
	f.mu.Unlock()
	if posts != 1 {
		t.Fatalf("a proven-absent reconciliation must never resend inside the attempt: %d POSTs", posts)
	}
	select {
	case r := <-f.roots:
		t.Fatalf("a lost request surfaced as a second POST: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
}
