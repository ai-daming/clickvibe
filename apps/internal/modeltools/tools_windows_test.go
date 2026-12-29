//go:build windows

package modeltools

import (
	"slices"
	"strings"
	"testing"
)

// TestAdvertiseWindowsForms checks that the per-CLI tool transport reaches
// the actual Windows entry forms: Claude's MCP config, Codex's ephemeral
// server option and Pi's extension with the steering flag.
func TestAdvertiseWindowsForms(t *testing.T) {
	defs := []Definition{{Name: "cv_talk"}}
	h := Handler{Definitions: defs, Steer: func() (string, string) { return "", "" }}
	dir := t.TempDir()

	args, env, _, cleanup, err := h.advertise([]string{`C:\npm\claude.cmd`, "-p", "hi"}, dir, "http://127.0.0.1:1/mcp/t")
	defer cleanup()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "--mcp-config") || !slices.Contains(args, "--strict-mcp-config") {
		t.Fatalf("claude.cmd missing MCP config: %v", args)
	}
	if len(env) != 0 {
		t.Fatalf("claude env: %v", env)
	}

	args, env, _, cleanup2, err := h.advertise([]string{`CODEX.EXE`, "exec", "-"}, dir, "http://127.0.0.1:1/mcp/t")
	defer cleanup2()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "-c") || !strings.Contains(strings.Join(args, " "), "mcp_servers.clickvibe") {
		t.Fatalf("CODEX.EXE missing MCP options: %v", args)
	}

	args, env, _, cleanup3, err := h.advertise([]string{`pi.cmd`, "--tools", "read", "-p"}, dir, "http://127.0.0.1:1/mcp/t")
	defer cleanup3()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "-e") || !slices.Contains(env, "CLICKVIBE_STEER=1") {
		t.Fatalf("pi.cmd missing extension or steering: %v %v", args, env)
	}
	if joined := strings.Join(args, " "); !strings.Contains(joined, "read,cv_talk") {
		t.Fatalf("pi.cmd tools not extended: %v", args)
	}

	// An ordinary wrapper gets no transport at all.
	args, env, _, cleanup4, err := h.advertise([]string{`run.cmd`, "-p"}, dir, "http://127.0.0.1:1/mcp/t")
	defer cleanup4()
	if err != nil || !slices.Equal(args, []string{`run.cmd`, "-p"}) || len(env) != 2 {
		t.Fatalf("wrapper transport injected: %v %v %v", args, env, err)
	}
}

// TestStartSteeringWindowsForm checks the endpoint-level steering gate: the
// Windows Pi entry keeps the steering methods live, a non-Pi command never
// answers them.
func TestStartSteeringWindowsForm(t *testing.T) {
	h := Handler{Steer: func() (string, string) { return "1", "hello there" }, Confirm: func(string) {}}
	dir := t.TempDir()
	ep, err := h.Start(dir, []string{`PI.CMD`, "-p"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ep.Env, "CLICKVIBE_STEER=1") {
		t.Fatalf("PI.CMD steering disabled: %v", ep.Env)
	}
	ep.Close()

	ep2, err := h.Start(dir, []string{`codex.cmd`, "exec"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ep2.Env {
		if strings.HasPrefix(e, "CLICKVIBE_STEER") {
			t.Fatalf("codex.cmd steering enabled: %v", ep2.Env)
		}
	}
	ep2.Close()
}
