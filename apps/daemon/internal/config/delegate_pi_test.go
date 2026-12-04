package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadConfigJSON(t *testing.T, body string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "daemon.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return Load(path)
}

func TestWorkerDelegatePiConfigAndOverrides(t *testing.T) {
	cfg, err := loadConfigJSON(t, `{
		"node_id": "test-node",
		"state_dir": "/tmp/cv-state",
		"defaults": {
			"roles": {
				"worker": {
					"backend": "codex",
					"model": "default",
					"delegate_pi": {
						"provider": "zai-coding-cn",
						"model": "glm-5.3-flash"
					}
				}
			}
		},
		"repos": [
			{"repo": "ai-daming/clickvibe"},
			{
				"repo": "ai-daming/optout-empty",
				"roles": {"worker": {"delegate_pi": {}}}
			},
			{
				"repo": "ai-daming/plain-pi",
				"roles": {"worker": {"backend": "pi", "model": "zai-coding-cn/glm-5.3-flash"}}
			}
		]
	}`)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	r1, ok := cfg.FindRepo("ai-daming/clickvibe")
	if !ok || r1.Roles.Worker.DelegatePi == nil {
		t.Fatalf("expected inherited delegate_pi on clickvibe, got %+v", r1.Roles.Worker)
	}
	if r1.Roles.Worker.DelegatePi.Provider != "zai-coding-cn" || r1.Roles.Worker.DelegatePi.Model != "glm-5.3-flash" {
		t.Fatalf("unexpected delegate_pi: %+v", r1.Roles.Worker.DelegatePi)
	}

	r2, ok := cfg.FindRepo("ai-daming/optout-empty")
	if !ok || r2.Roles.Worker.DelegatePi != nil {
		t.Fatalf("expected empty delegate_pi override to opt out, got %+v", r2.Roles.Worker.DelegatePi)
	}

	r3, ok := cfg.FindRepo("ai-daming/plain-pi")
	if !ok || r3.Roles.Worker.Backend != BackendPi || r3.Roles.Worker.DelegatePi != nil {
		t.Fatalf("expected switching backend to pi to clear inherited delegate_pi, got %+v", r3.Roles.Worker)
	}

	// Verify hot override can update delegate_pi without mutating the original Repo.
	updated, err := r1.WithOverride([]byte(`{"roles":{"worker":{"delegate_pi":{"model":"glm-5.4-flash"}}}}`))
	if err != nil {
		t.Fatalf("WithOverride() unexpected error: %v", err)
	}
	if updated.Roles.Worker.DelegatePi == nil || updated.Roles.Worker.DelegatePi.Provider != "zai-coding-cn" || updated.Roles.Worker.DelegatePi.Model != "glm-5.4-flash" {
		t.Fatalf("unexpected updated delegate_pi: %+v", updated.Roles.Worker.DelegatePi)
	}
	if r1.Roles.Worker.DelegatePi.Model != "glm-5.3-flash" {
		t.Fatalf("WithOverride mutated original Repo delegate_pi: %+v", r1.Roles.Worker.DelegatePi)
	}
}

func TestWorkerDelegatePiValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		json    string
		wantErr string
	}{
		{
			name: "non-worker role rejected",
			json: `{
				"node_id": "test-node",
		"state_dir": "/tmp/cv-state",
				"repos": [{
					"repo": "ai-daming/clickvibe",
					"roles": {"lead": {"backend": "codex", "model": "default", "delegate_pi": {"provider": "zai-coding-cn", "model": "glm-5.3-flash"}}}
				}]
			}`,
			wantErr: "only supported on the worker role",
		},
		{
			name: "non-codex worker rejected",
			json: `{
				"node_id": "test-node",
		"state_dir": "/tmp/cv-state",
				"repos": [{
					"repo": "ai-daming/clickvibe",
					"roles": {"worker": {"backend": "pi", "model": "zai-coding-cn/glm-5.3-flash", "delegate_pi": {"provider": "zai-coding-cn", "model": "glm-5.3-flash"}}}
				}]
			}`,
			wantErr: `requires backend "codex"`,
		},
		{
			name: "missing model rejected",
			json: `{
				"node_id": "test-node",
		"state_dir": "/tmp/cv-state",
				"repos": [{
					"repo": "ai-daming/clickvibe",
					"roles": {"worker": {"backend": "codex", "model": "default", "delegate_pi": {"provider": "zai-coding-cn"}}}
				}]
			}`,
			wantErr: "delegate_pi.model is required",
		},
		{
			name: "missing provider rejected",
			json: `{
				"node_id": "test-node",
		"state_dir": "/tmp/cv-state",
				"repos": [{
					"repo": "ai-daming/clickvibe",
					"roles": {"worker": {"backend": "codex", "model": "default", "delegate_pi": {"model": "glm-5.3-flash"}}}
				}]
			}`,
			wantErr: "delegate_pi.provider is required",
		},
		{
			name: "shell metacharacters rejected",
			json: `{
				"node_id": "test-node",
		"state_dir": "/tmp/cv-state",
				"repos": [{
					"repo": "ai-daming/clickvibe",
					"roles": {"worker": {"backend": "codex", "model": "default", "delegate_pi": {"provider": "zai; rm -rf /", "model": "glm-5.3-flash"}}}
				}]
			}`,
			wantErr: "unsupported character",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfigJSON(t, tc.json)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
