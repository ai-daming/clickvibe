package runner

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func TestIngestCarriesActorWorktreeForProjection(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	var entry runlog.Entry
	hooks := Hooks{Trace: func(value runlog.Entry) error {
		entry = value
		return nil
	}}
	command := "ls " + filepath.Join(state.workDir, "apps", "qa")
	if err := state.ingest(fmt.Appendf(nil, `{"type":"tool_execution_start","toolName":"bash","args":{"command":%q}}`, command), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "bash "+command {
		t.Fatalf("bash action = %q", entry.Action)
	}
	if entry.WorkDir != state.workDir {
		t.Fatalf("bash WorkDir = %q, want %q", entry.WorkDir, state.workDir)
	}
	// Entries without shell activity still carry the context harmlessly.
	if err := state.ingest([]byte(`{"type":"tool_execution_start","toolName":"read","args":{"path":"notes.md"}}`), hooks); err != nil {
		t.Fatal(err)
	}
	if entry.WorkDir != state.workDir {
		t.Fatalf("read WorkDir = %q, want %q", entry.WorkDir, state.workDir)
	}
}

func TestExecutionErrorProjectsWorktreePaths(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	const token = "sk-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"
	detail := "go build " + state.workDir + "/apps/daemon/x.go:12:5 failed: token=" + token
	err := state.executionError(detail)
	msg := err.Error()
	if contains := filepath.Base(state.workDir); msg != "" && (len(state.workDir) > 1) && strings.Contains(msg, state.workDir) {
		t.Fatalf("failure error leaked worktree root %q: %s", contains, msg)
	}
	if !strings.Contains(msg, "apps/daemon/x.go:12:5") {
		t.Fatalf("failure error lost the file location: %s", msg)
	}
	if strings.Contains(msg, token) {
		t.Fatalf("failure error leaked the credential: %s", msg)
	}
	// Without worktree context the out-of-tree location is unchanged.
	bare := parseState{backend: "pi"}
	if err := bare.executionError("go build /tmp/elsewhere/x.go:3:1 failed"); err == nil ||
		!strings.Contains(err.Error(), "/tmp/elsewhere/x.go:3:1") {
		t.Fatalf("missing context altered an out-of-tree location: %v", err)
	}
}

// Normal URLs keep their path and query for the actor failure notice;
// credentials in userinfo, query tokens, cookies and PEM blocks are fully
// redacted by the shared protection, with no residue after folding.
func TestExecutionErrorKeepsNormalURLsAndRedactsCredentials(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	detail := "GET https://example.com/api/status?id=7&page=2 failed: " +
		"clone https://deploy-bot:s3cret-Password42@example.invalid/repo.git, " +
		"POST https://host.example/v1/run?token=ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456, " +
		"set-cookie: session=abc123 def; path=/, at " + state.workDir + "/apps/x.go:3"
	err := state.executionError(detail)
	msg := err.Error()
	for _, kept := range []string{
		"https://example.com/api/status?id=7&page=2",
		"https://host.example/v1/run?[凭据已省略]",
	} {
		if !strings.Contains(msg, kept) {
			t.Fatalf("normal URL lost: %q in %s", kept, msg)
		}
	}
	for _, leaked := range []string{"s3cret-Password42", "deploy-bot", "ghp_", "abc123", "def"} {
		if strings.Contains(msg, leaked) {
			t.Fatalf("credential residue %q: %s", leaked, msg)
		}
	}
	if !strings.Contains(msg, "apps/x.go:3") {
		t.Fatalf("lost the file location: %s", msg)
	}
}

// A PEM private key folded onto the failure line is withheld whole.
func TestExecutionErrorRedactsFoldedPEM(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIB\nabc123\n-----END RSA PRIVATE KEY-----"
	err := state.executionError("deploy failed with key\n" + pem + "\nat " + state.workDir + "/apps/x.go:3")
	msg := err.Error()
	if strings.Contains(msg, "MIIB") || strings.Contains(msg, "PRIVATE KEY-----\n") || strings.Contains(msg, "abc123") {
		t.Fatalf("PEM material survived: %s", msg)
	}
	if strings.Contains(msg, state.workDir) || !strings.Contains(msg, "apps/x.go:3") {
		t.Fatalf("location wrong: %s", msg)
	}
}

// A synthetic cookie jar longer than any fixed prefix bound is withheld
// whole up to its deterministic value boundary (the next separator or the
// line end), with no residue and no swallowed neighbouring text.
func TestExecutionErrorRedactsWholeCookieValue(t *testing.T) {
	state := parseState{backend: "pi", workDir: t.TempDir()}
	long := strings.Repeat("v", 400)
	err := state.executionError("request rejected: set-cookie: sid=" + long + "; keep=me; at " + state.workDir + "/apps/x.go:3")
	msg := err.Error()
	if strings.Contains(msg, long) || strings.Contains(msg, strings.Repeat("v", 50)) {
		t.Fatalf("long cookie residue survived: %s", msg)
	}
	if !strings.Contains(msg, "keep=me") || !strings.Contains(msg, "apps/x.go:3") {
		t.Fatalf("cookie redaction swallowed the surrounding cause: %s", msg)
	}
	// Without a terminating separator the value runs to the line end, and
	// the neighbouring line survives: the fold runs after redaction.
	err = state.executionError("set-cookie: sid=" + long + "\nnext line ok")
	msg = err.Error()
	if strings.Contains(msg, long) || strings.Contains(msg, strings.Repeat("v", 50)) {
		t.Fatalf("unterminated cookie leaked: %s", msg)
	}
	if !strings.Contains(msg, "next line ok") {
		t.Fatalf("fold-before-redaction swallowed the neighbouring line: %s", msg)
	}
}
