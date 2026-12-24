package team

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestSyncToolVisibility: only a worker's non-reply round is offered cv_sync.
// Reviewers, leads and reply rounds never see it.
func TestSyncToolVisibility(t *testing.T) {
	t.Parallel()
	worker := toolsFor("worker", false, false)
	found := false
	for _, d := range worker {
		if d.Name == "cv_sync" {
			found = true
			var schema struct {
				Properties map[string]json.RawMessage
				Required   []string
			}
			if err := json.Unmarshal(d.Schema, &schema); err != nil {
				t.Fatal(err)
			}
			if len(schema.Properties) != 0 || len(schema.Required) != 0 {
				t.Fatalf("cv_sync takes no arguments: %s", d.Schema)
			}
		}
	}
	if !found {
		t.Fatal("the worker role is not offered cv_sync")
	}
	for _, role := range []string{"lead", "reviewer"} {
		for _, d := range toolsFor(role, false, false) {
			if d.Name == "cv_sync" {
				t.Fatalf("the %s role must never be offered cv_sync", role)
			}
		}
	}
	for _, d := range toolsFor("worker", false, true) {
		if d.Name == "cv_sync" {
			t.Fatal("a worker reply round must never be offered cv_sync")
		}
	}
}

// TestSyncAllowlistCompatibility: a specialist allowlist written before
// cv_sync existed — and one that names it — both bind for the worker role,
// and narrowing only removes.
func TestSyncAllowlistCompatibility(t *testing.T) {
	t.Parallel()
	legacy := []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}
	sp, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{ID: "legacy-worker", Tools: legacy}}}, "legacy-worker", map[string][]skill{})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRoleTools("worker", &sp); err != nil {
		t.Fatal("a pre-sync allowlist keeps binding:", err)
	}
	sp2, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{ID: "sync-worker", Tools: append(append([]string{}, legacy...), "cv_sync")}}}, "sync-worker", map[string][]skill{})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkRoleTools("worker", &sp2); err != nil {
		t.Fatal("an allowlist declaring cv_sync binds:", err)
	}
	offered := memberToolsForArgv(&team{}, &member{id: "w", role: "worker", prof: &sp}, nil, false)
	if toolNames(offered)["cv_sync"] {
		t.Fatal("a narrowed worker must not be offered cv_sync")
	}
	if !toolNames(offered)["cv_done"] {
		t.Fatal("narrowing keeps the role's formal handoff")
	}
}

// TestSyncPromptOwnership: a worker that owns cv_sync is told how to use it;
// a narrowed worker and the reviewer are never told the tool exists.
func TestSyncPromptOwnership(t *testing.T) {
	t.Parallel()
	full := memberInstructions(&team{}, &member{id: "w", role: "worker"})
	if !strings.Contains(full, "cv_sync") || !strings.Contains(full, "integration baseline") {
		t.Fatal("a full worker keeps the sync paragraph", full)
	}
	allow := []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}
	sp, err := bindSpecialist(p.Models{Specialists: []p.Specialist{{ID: "narrow-worker", Tools: allow}}}, "narrow-worker", map[string][]skill{})
	if err != nil {
		t.Fatal(err)
	}
	narrow := memberInstructions(&team{}, &member{id: "w", role: "worker", prof: &sp})
	if strings.Contains(narrow, "cv_sync") {
		t.Fatal("a narrowed worker must not be told cv_sync is available")
	}
	rev := memberInstructions(&team{}, &member{id: "r", role: "reviewer"})
	if strings.Contains(rev, "cv_sync") {
		t.Fatal("the reviewer prompt must never name cv_sync")
	}
}

// TestSyncInvocationReturnsStatusAsIs: a worker session's cv_sync call routes
// straight to syncBaseline and returns its status string as-is — whatever the
// current implementation returns, including an error, with no handoff
// recorded and no arguments accepted.
func TestSyncInvocationReturnsStatusAsIs(t *testing.T) {
	t.Parallel()
	me := &member{id: "dev", role: "worker"}
	tm := &team{job: p.Job{}, sink: &memSink{}, members: map[string]*member{"dev": me}, inbox: map[string][]msg{}, wake: make(chan struct{}, 1)}
	sess := newSession(context.Background(), tm, me, false)
	status, directErr := tm.syncBaseline(context.Background(), me)
	out := sess.call("t1", "cv_sync", json.RawMessage(`{}`))
	if directErr != nil {
		if !out.IsError || out.Content[0]["text"] != protocol.Diagnostic(directErr.Error()) {
			t.Fatalf("cv_sync must surface the syncBaseline error as-is: %q / %v (direct %v)", out.Content[0]["text"], out.IsError, directErr)
		}
	} else if out.IsError || out.Content[0]["text"] != status {
		t.Fatalf("cv_sync must return the syncBaseline status as-is: %q / %v (direct %q)", out.Content[0]["text"], out.IsError, status)
	}
	if sess.next.Action != "" {
		t.Fatal("cv_sync must not record a handoff", sess.next.Action)
	}
	if out := sess.call("t2", "cv_sync", json.RawMessage(`{"force":true}`)); !strings.Contains(out.Content[0]["text"], "unexpected tool argument") {
		t.Fatalf("cv_sync must reject arguments: %s", out.Content[0]["text"])
	}
}
