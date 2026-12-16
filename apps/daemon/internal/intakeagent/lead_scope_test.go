package intakeagent

import (
	"context"
	"strings"
	"testing"
)

func TestLeadScopeIsolation(t *testing.T) {
	opts := PiOptions{
		WorkCacheDir: t.TempDir(),
		Model:        "same-model",
		Connection: &ModelConnection{
			Protocol:      "openai-completions",
			BaseURL:       "https://one.invalid",
			CredentialEnv: "TEST_KEY",
		},
	}
	req := Request{
		ConversationID:  "session",
		Repo:            "owner/repo",
		BaseBranch:      "main",
		GHConfigDir:     "route-a",
		RequesterOpenID: "user-a",
		phase:           phaseDiscussion,
		Actions:         []string{"direct"},
	}

	prepare := func(t *testing.T, o PiOptions, r Request) string {
		t.Helper()
		ctx, snap, cleanup, err := NewPiAgent(o).prepareLead(context.Background(), r)
		if cleanup != nil {
			cleanup()
		}
		_ = ctx
		if err != nil {
			t.Fatalf("prepareLead: %v", err)
		}
		return snap
	}

	cloneOpts := func(o PiOptions) PiOptions {
		if o.Connection != nil {
			c := *o.Connection
			o.Connection = &c
		}
		return o
	}
	cloneReq := func(r Request) Request {
		r.Actions = append([]string(nil), r.Actions...)
		r.Turns = append([]Turn(nil), r.Turns...)
		return r
	}

	base := prepare(t, cloneOpts(opts), cloneReq(req))

	withTurn := cloneReq(req)
	withTurn.Turns = []Turn{{Text: "新问题"}}
	if got := prepare(t, cloneOpts(opts), withTurn); got != base {
		t.Fatalf("appending turn changed path: got %q want %q", got, base)
	}

	// Action availability and CreateOnlyAllowed are turn-level gates, not
	// workspace identity: switching direct to confirm/cancel or toggling
	// CreateOnlyAllowed must reuse the same prepared checkout.
	for _, tc := range []struct {
		name   string
		mutate func(*Request)
	}{
		{"actions_confirm", func(r *Request) { r.Actions = []string{"confirm"} }},
		{"actions_cancel", func(r *Request) { r.Actions = []string{"cancel"} }},
		{"create_only_allowed", func(r *Request) { r.CreateOnlyAllowed = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := cloneReq(req)
			tc.mutate(&r)
			if got := prepare(t, cloneOpts(opts), r); got != base {
				t.Fatalf("path changed: got %q want %q", got, base)
			}
		})
	}

	variants := []struct {
		name   string
		mutate func(*PiOptions, *Request)
	}{
		{"base_url", func(o *PiOptions, r *Request) { o.Connection.BaseURL = "https://two.invalid" }},
		{"credential_env", func(o *PiOptions, r *Request) { o.Connection.CredentialEnv = "OTHER_KEY" }},
		{"gh_config_dir", func(o *PiOptions, r *Request) { r.GHConfigDir = "route-b" }},
		{"repo", func(o *PiOptions, r *Request) { r.Repo = "owner/other" }},
		{"base_branch", func(o *PiOptions, r *Request) { r.BaseBranch = "dev" }},
		{"requester", func(o *PiOptions, r *Request) { r.RequesterOpenID = "user-b" }},
		{"load_materials", func(o *PiOptions, r *Request) {
			r.LoadMaterials = func(context.Context, []string) (string, error) { return "", nil }
		}},
		{"load_open_issues", func(o *PiOptions, r *Request) {
			r.LoadOpenIssues = func(context.Context) ([]IssueRef, error) { return nil, nil }
		}},
		{"model", func(o *PiOptions, r *Request) { o.Model = "other-model" }},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			o := cloneOpts(opts)
			r := cloneReq(req)
			tc.mutate(&o, &r)
			if got := prepare(t, o, r); got == base {
				t.Fatalf("path did not change: %q", got)
			}
		})
	}

	for _, banned := range []string{"same-model", "user-a", "openai", "route-a"} {
		if strings.Contains(base, banned) {
			t.Fatalf("path contains raw %q: %q", banned, base)
		}
	}
}

func TestLeadPassEnvIsolation(t *testing.T) {
	t.Setenv("GH_TOKEN", "bad")
	t.Setenv("CLICKVIBE_LEAD_RPC", "bad")
	p := NewPiAgent(PiOptions{PassEnv: []string{"GH_TOKEN", "CLICKVIBE_LEAD_RPC"}})
	for _, entry := range p.piEnv(nil) {
		name, _, _ := strings.Cut(entry, "=")
		if name == "GH_TOKEN" || name == "CLICKVIBE_LEAD_RPC" {
			t.Fatalf("piEnv leaked %s", name)
		}
	}
}
