package connector

// Issue #1085: the Feishu delivery end of the Server's deduped runtime
// capability alert, driven through the hub's real fsClient against the fake
// Feishu transport. Pins: the optional-desk wiring, one top-level group
// POST per alert with the stable signature uuid, the foreign-project and
// missing-destination non-sends, and a definite provider refusal that keeps
// the Server-side retry semantics honest (a non-nil error, never a silent
// drop).

import (
	"strings"
	"testing"
	"time"
)

// runtimeAlertDesk captures the Server-side OnRuntimeAlert registration the
// hub wires through the frozen optional interface.
type runtimeAlertDesk struct {
	*mockDesk
	alert func(project, signature, text string) error
}

func (d *runtimeAlertDesk) OnRuntimeAlert(fn func(project, signature, text string) error) {
	d.alert = fn
}

// TestRuntimeAlertWiring1085 proves a desk exposing the subscription is
// wired by newFeishuHub and a desk without it keeps today's behaviour.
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
	if d.alert == nil {
		t.Fatal("the runtime alert subscription is not wired to the hub")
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

// TestRuntimeAlertNotify1085 walks the send path: one confirmed top-level
// group POST bound to the alert signature's uuid, foreign-project and
// missing-destination definite non-sends, and a provider refusal that the
// hub reports as an error so the Server keeps the alert unarmed.
func TestRuntimeAlertNotify1085(t *testing.T) {
	t.Parallel()
	f := newFakeFeishu("fs-secret-xyz")
	dir := t.TempDir()
	d := &notifyDesk{mockDesk: newMockDesk()}
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		socketChat: "oc_g", BaseURL: f.server(t).URL, AppID: "cli_x",
		AppSecret: f.secret, VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"},
	}}
	e, err := newEngine(d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	hub := newFeishuHub(e, cfg.Feishu)
	text := "⚠️ 运行期能力失配 · 项目 demo\n工单所需 CLI/模型能力当前没有任何在线 Runner 满足。"

	if err := hub.notifyRuntimeAlert("demo", "sig-1", text); err != nil {
		t.Fatalf("confirmed send: %v", err)
	}
	select {
	case r := <-f.roots:
		if r.chat != "oc_g" {
			t.Fatalf("alert chat = %q, want oc_g", r.chat)
		}
		if want := replyUUID("runtime-alert/sig-1"); r.uuid != want {
			t.Fatalf("alert uuid = %q, want the stable signature uuid %q", r.uuid, want)
		}
		if !strings.Contains(r.text, "demo") || !strings.Contains(r.text, "运行期能力失配") {
			t.Fatalf("alert text = %q", r.text)
		}
	case <-time.After(time.Second):
		t.Fatal("no group POST reached the provider")
	}

	// A foreign project is a definite non-send: nothing posted, error
	// returned so the Server never arms on a lost alert.
	if err := hub.notifyRuntimeAlert("other", "sig-2", text); err == nil {
		t.Fatal("a foreign project must not be delivered by this hub")
	}
	select {
	case r := <-f.roots:
		t.Fatalf("foreign project posted anyway: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}

	// A hub whose project has no bound chat is a definite non-send too.
	cfg2 := cfg
	cfg2.DataDir = dir + "-empty"
	cfg2.Feishu.socketChat = ""
	e2, err := newEngine(d, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	hub2 := newFeishuHub(e2, cfg2.Feishu)
	if err := hub2.notifyRuntimeAlert("demo", "sig-3", text); err == nil {
		t.Fatal("a project without a bound chat must be a definite non-send")
	}
	select {
	case r := <-f.roots:
		t.Fatalf("destinationless alert posted anyway: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}

	// A provider refusal is reported as an error, never a silent drop. The
	// fake records the body in history even when it refuses, so the POST is
	// proven without relying on the success-only roots channel.
	f.mu.Lock()
	f.failRoot = true
	f.mu.Unlock()
	if err := hub.notifyRuntimeAlert("demo", "sig-4", text); err == nil {
		t.Fatal("a refused send must surface as an error")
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
