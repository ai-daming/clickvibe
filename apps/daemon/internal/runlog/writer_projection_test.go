package runlog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Reproduces issue #486 / #484: an actor searching its own worktree with
// absolute paths must publish worktree-relative display actions instead of
// redacting every operand, while the raw NDJSON keeps the native command.
func TestTraceProjectsActorWorktreePathsInBashActions(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "worker"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	workDir := root // any absolute actor-local root; synthetic here
	const token = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	commands := []struct {
		raw, want string
	}{
		{"ls " + workDir + "/apps/web-console/qa", "bash ls apps/web-console/qa"},
		{"find " + workDir + "/apps/daemon/internal/webui/dist -type f",
			"bash find apps/daemon/internal/webui/dist -type f"},
		{`grep -n "board" "` + workDir + `/apps/web-console/src/components/app-shell.tsx" "` + workDir + `/apps/web-console/src/routes/app-routes.tsx"`,
			`bash grep -n "board" 'apps/web-console/src/components/app-shell.tsx' 'apps/web-console/src/routes/app-routes.tsx'`},
		// Outside and adjacent roots are not proven actor-local; they keep
		// their absolute text for the conservative downstream guard.
		{"ls /tmp/elsewhere/private " + workDir + "-other/apps", "bash ls /tmp/elsewhere/private " + workDir + "-other/apps"},
		// A credential stays redacted; curl is not a known path-operand
		// command, so its argument keeps the conservative absolute text.
		{"curl -H 'Authorization: Bearer " + token + "' " + workDir + "/apps/x",
			"bash curl -H 'Authorization: Bearer [REDACTED]' " + workDir + "/apps/x"},
		// The worktree root itself displays as ".".
		{"ls " + workDir, "bash ls ."},
		// Without the actor worktree context the generic action is kept.
		{"ls " + workDir + "/apps/web-console/qa", "bash ls " + workDir + "/apps/web-console/qa"},
	}
	for i, tc := range commands {
		var wantWorkDir string
		if i != len(commands)-1 {
			wantWorkDir = workDir
		}
		raw := "bash " + tc.raw
		if err := w.Trace(ctx, Entry{Type: "bash", Action: raw, WorkDir: wantWorkDir,
			Detail: map[string]string{"command": tc.raw}}); err != nil {
			t.Fatalf("trace %d: %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, event := range events {
		if event.Type != "run.progress" || event.RunID == nil || *event.RunID != run.ID {
			continue
		}
		var payload struct {
			Type   string `json:"type"`
			Action string `json:"action"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("SSE payload %s: %v", event.Payload, err)
		}
		if payload.Type != "bash" {
			continue
		}
		actions = append(actions, payload.Action)
	}
	for i, tc := range commands {
		if actions[i] != tc.want {
			t.Fatalf("action %d = %q, want %q", i, actions[i], tc.want)
		}
		// A projected action must not carry the root prefix; unproven tokens
		// (the adjacent root, or an argument kept absolute for an unknown
		// command) are covered by the exact wants above.
		if actions[i] != tc.want && actions[i] != "bash "+commands[i].raw && strings.Contains(actions[i], root) {
			t.Fatalf("projected action %d leaked the worktree root: %q", i, actions[i])
		}
	}
	// Raw NDJSON keeps every native command unprojected and unredacted.
	page, err := Read(root, run, 0, 100)
	if err != nil || len(page.Entries) != len(commands) {
		t.Fatalf("raw entries = %d, %v", len(page.Entries), err)
	}
	for i, entry := range page.Entries {
		if !strings.Contains(string(entry), strings.ReplaceAll(commands[i].raw, `"`, `\"`)) {
			t.Fatalf("raw entry %d lost the native command: %s", i, entry)
		}
		if strings.Contains(string(entry), `"work_dir"`) {
			t.Fatalf("raw entry %d leaked the projection context: %s", i, entry)
		}
	}
}
