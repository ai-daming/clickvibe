package server

// Issue #1193: the real multi-Runner integration over the production entry
// points: real Runner reporting loops (the actual node client and
// node.RunCredentialReport) against the real Server handler over real
// local HTTP, then the admin-restricted view. Covered: the same provider
// and the same key on two devices folds into one cross-device credential
// group; a third device with a different key but the same provider name
// and model stays a separate group; the reported bindings carry the
// configuration scope and role the Server projected; and a non-admin
// caller still gets nothing.
//
// The recognition fixtures use each Runner's own env-overridden Pi state
// root. The environment is process-global, so the three Runners report
// sequentially; each loop is bounded and stopped before the next device
// starts.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runnerIntegrationFixture writes one Runner's controlled Pi configuration
// source and points the env override at it: the same read-only boundary
// recognition uses in production, never a production login.
func runnerIntegrationFixture(t *testing.T, apiKey string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	files := map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + apiKey + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// runnerAdminView fetches the admin view through the real handler.
func runnerAdminView(t *testing.T, h http.Handler) CredentialAdminView {
	t.Helper()
	w := credentialAdminReq(t, h, "GET", "/api/model-credentials", true)
	if w.Code != http.StatusOK {
		t.Fatalf("admin view: %d %s", w.Code, w.Body.String())
	}
	var view CredentialAdminView
	credentialDecode(t, w, &view)
	return view
}

// runRunnerUntilReported drives one real Runner reporting loop until the
// admin view records the node, then stops it.
func runRunnerUntilReported(t *testing.T, h http.Handler, srvURL string, cfg node.Config) {
	t.Helper()
	client := node.NewClient(srvURL, credentialRunnerToken, "", cfg.Runtime)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		node.RunCredentialReport(ctx, cfg, client)
		close(done)
	}()
	id := node.RunnerID(cfg.Runtime)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		view := runnerAdminView(t, h)
		for _, n := range view.Nodes {
			if n.Node == id {
				cancel()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("RunCredentialReport did not stop after context cancel")
				}
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatalf("node %s never reported", id)
}

func TestCredentialRunnerIntegration1193(t *testing.T) {
	// The recognition fixtures drive a process-global environment, so the
	// devices report one at a time; no parallel subtests below.
	s, h := credentialEnv(t, "")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	// A capable registered Runner satisfies the model gate; the three
	// reporting devices themselves report before any claim, unregistered,
	// so their projections fold without a runner tier.
	modelBeat(t, h, "aaaaaaaaaaaaaaaa", fullCLICaps(map[string][]string{"pi": {"prov/glm"}}))

	// The device-wide default tier: every Runner's projection resolves to
	// the global default (device scope) through the authoritative fold.
	if _, err := s.SetGlobalDefaultModel(&p.IdentityModel{CLI: p.IdentityCLIPi, Model: "prov/glm"}); err != nil {
		t.Fatal(err)
	}
	// The demo fixture already provisions the global "worker" identity; its
	// projection rides the same fold.

	runnerCfg := func() node.Config {
		return node.Config{
			Server:  srv.URL,
			Runtime: t.TempDir(), // distinct stable device identity per Runner
			Models: p.Models{
				Lead:   []string{"pi", "--provider", "prov", "-m", "prov/glm"},
				Worker: []string{"pi", "-m", "prov/glm"},
			},
		}
	}

	// Devices A and B configure the same provider with the same key; device
	// C uses a different key under an identical provider name and model.
	type device struct {
		id  string
		cfg node.Config
	}
	var devices []device
	for _, key := range []string{"sk-shared-cross-device", "sk-shared-cross-device", "sk-unique-device"} {
		runnerIntegrationFixture(t, key)
		cfg := runnerCfg()
		runRunnerUntilReported(t, h, srv.URL, cfg)
		devices = append(devices, device{id: node.RunnerID(cfg.Runtime), cfg: cfg})
	}

	view := runnerAdminView(t, h)
	if len(view.Credentials) != 2 {
		t.Fatalf("credential groups = %d, want the shared key and the unique key: %+v", len(view.Credentials), view.Credentials)
	}
	var reused, solo *CredentialAdminGroup
	for i := range view.Credentials {
		nodes := map[string]bool{}
		for _, use := range view.Credentials[i].Uses {
			nodes[use.Node] = true
		}
		switch len(nodes) {
		case 2:
			reused = &view.Credentials[i]
		case 1:
			solo = &view.Credentials[i]
		}
	}
	if reused == nil || solo == nil {
		t.Fatalf("cross-device grouping wrong: %+v", view.Credentials)
	}
	seen := map[string]bool{}
	for _, use := range reused.Uses {
		seen[use.Node] = true
		if use.Scope != p.CredentialScopeDevice {
			t.Fatalf("device-tier binding scope = %q, want device", use.Scope)
		}
		if use.CLI != p.IdentityCLIPi || use.Provider != "prov" || use.Subject != p.CredentialSubjectAPIKey {
			t.Fatalf("binding lost its known facts: %+v", use)
		}
	}
	if len(seen) != 2 || seen[devices[0].id] == false || seen[devices[1].id] == false {
		t.Fatalf("the shared key did not fold across the two devices: %+v vs %+v", reused.Uses, devices)
	}
	if solo.Uses[0].Node != devices[2].id {
		t.Fatalf("the unique key landed on %q, want %q", solo.Uses[0].Node, devices[2].id)
	}

	// The node states distinguish reporting devices from nodes without a
	// report (the gate-registered Runner reports nothing and stays null).
	reported := map[string]bool{}
	for _, n := range view.Nodes {
		if n.Kind != "runner" {
			t.Fatalf("unexpected node kind %q: %+v", n.Kind, n)
		}
		if n.Report == nil {
			continue // a registered node that has not reported: unknown
		}
		if len(n.Report.Usages) == 0 {
			t.Fatalf("a reporting device lost its usages: %+v", n)
		}
		reported[n.Node] = true
	}
	for _, d := range devices {
		if !reported[d.id] {
			t.Fatalf("device %s has no accepted report", d.id)
		}
	}

	// A non-admin caller gets nothing.
	w := credentialReq(t, h, "GET", "/api/model-credentials", "", credentialRunnerToken, nil)
	if w.Code == http.StatusOK {
		t.Fatalf("a node token read the admin view: %s", w.Body.String())
	}
}
