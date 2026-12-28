package intake

// End-to-end production-Handler recovery regression for #998. The three
// discussion rounds run through service.turn -> beginDiscussionSession ->
// invoke with a scripted CLI and the local archive fixture, proving the
// proven-corruption failure keeps identity/cursor/evidence and records one
// pending rebuild, the next user round rebuilds into a freshly provisioned
// generation with a fresh explicit id, and after its successful full-history
// bootstrap the following round resumes natively even after a restart.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRecovery998HandlerCorruptRebuildsAndResumesAfterRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-recovery-handler", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	fake.mu.Lock()
	fake.scopeSessions["callback-scope"] = scope
	fake.mu.Unlock()
	dataDir := t.TempDir()
	log := filepath.Join(t.TempDir(), "fake.log")
	t.Setenv("FAKE_LOG", log)
	pi := lifecycleScript(t, "pi", piFakeBody)
	cfg := Config{Server: srvURL, DataDir: dataDir, Model: []string{pi, "-p"}, ModelTimeout: 10}
	h := Handler(cfg, "intake-token")

	post := func(t *testing.T, id string, seq int64, text string) int {
		t.Helper()
		q := dialog.Request{
			Scope: "callback-scope", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: seq,
			Project: "demo", NextVersion: int(seq),
			Capabilities: []string{dialog.CapabilityNativeSession},
			Messages:     []dialog.Message{{ID: id, Seq: seq, Role: "user", Text: text}},
		}
		body, _ := json.Marshal(q)
		r := httptest.NewRequest("POST", "/v1/discuss", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer intake-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}

	base := filepath.Join(dataDir, "native-sessions")
	sessionFiles := func(t *testing.T) []string {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(base, "*", "native-session-pi*", "sessions", "work", "*.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		return files
	}

	if code := post(t, "msg-r1", 1, "第一轮：请记住这句话"); code != 200 {
		t.Fatalf("round 1 status = %d, want 200", code)
	}
	files := sessionFiles(t)
	if len(files) != 1 {
		t.Fatalf("round 1 must create exactly one Pi session file, got %v", files)
	}
	oldFile := files[0]
	oldBytes, err := os.ReadFile(oldFile)
	if err != nil {
		t.Fatal(err)
	}
	oldID := strings.TrimSuffix(filepath.Base(oldFile), ".jsonl")
	if argv := logValue(t, log, "ARGV", 1); !strings.Contains(argv, "--session-id "+oldID) {
		t.Fatalf("round 1 argv = %q, want explicit Pi session id", argv)
	}

	// Round 2: proven corruption fails closed, preserves identity/cursor and
	// the CLI-owned file, persists the pending rebuild, and never replays.
	corrupt := filepath.Join(t.TempDir(), "corrupt")
	if err := os.WriteFile(corrupt, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CORRUPT", corrupt)
	if code := post(t, "msg-r2", 2, "第二轮"); code != 502 {
		t.Fatalf("round 2 status = %d, want 502 fail closed", code)
	}
	meta := metaOnDisk(t, base, sessionScopeKey(dialog.Request{IntakeScope: &scope}))
	if meta.PendingRebuild == "" || meta.SessionID != oldID || meta.LastSeenSeq == 0 {
		t.Fatalf("failed corrupt round must keep identity/cursor and record pending rebuild: %+v", meta)
	}
	if got, err := os.ReadFile(oldFile); err != nil || string(got) != string(oldBytes) {
		t.Fatalf("CLI-owned corrupt file must stay byte-identical: err=%v", err)
	}
	if n := recoveryArgvCount(t, log); n != 2 {
		t.Fatalf("no automatic retry of the failed attempt allowed, ARGV entries=%d", n)
	}

	// Round 3: the next user round rebuilds from the complete archive in a
	// freshly provisioned generation with a fresh explicit id.
	if err := os.Remove(corrupt); err != nil {
		t.Fatal(err)
	}
	if code := post(t, "msg-r3", 3, "第三轮：继续"); code != 200 {
		t.Fatalf("round 3 status = %d, want 200", code)
	}
	files = sessionFiles(t)
	if len(files) != 2 {
		t.Fatalf("rebuild must allocate a fresh generation with its own session file, got %v", files)
	}
	var newFile string
	for _, f := range files {
		if f != oldFile {
			newFile = f
		}
	}
	newID := strings.TrimSuffix(filepath.Base(newFile), ".jsonl")
	if newID == oldID || !strings.Contains(newID, "-g1") {
		t.Fatalf("rebuild must allocate a fresh generation id, got %q (old %q)", newID, oldID)
	}
	if filepath.Dir(filepath.Dir(newFile)) == filepath.Dir(filepath.Dir(oldFile)) {
		t.Fatal("rebuild must use a fresh state directory, never reopen corrupt state")
	}
	argv3 := logValue(t, log, "ARGV", 3)
	if !strings.Contains(argv3, "--session-id "+newID) || strings.Contains(argv3, oldID) {
		t.Fatalf("round 3 argv = %q, want only fresh generation id", argv3)
	}
	if n := recoveryArgvCount(t, log); n != 3 {
		t.Fatalf("exactly three CLI invocations expected, ARGV entries=%d", n)
	}
	meta = metaOnDisk(t, base, sessionScopeKey(dialog.Request{IntakeScope: &scope}))
	if meta.Rebuilt == "" || meta.PendingRebuild != "" || meta.SessionID != newID || meta.Generation != 1 || meta.LastSeenSeq != 3 {
		t.Fatalf("rebuild must consume pending mark and publish fresh identity/cursor: %+v", meta)
	}
	if got, err := os.ReadFile(oldFile); err != nil || string(got) != string(oldBytes) {
		t.Fatalf("prior generation Pi-owned file must stay byte-identical: err=%v", err)
	}

	// Persist the rebuilt state and verify the next round resumes natively
	// after a fresh process restart (not resending the archived bootstrap).
	restarted := newNativeSessionManager(base)
	runner := modelRunner{argv: cfg.Model, sessionManager: restarted}
	q := dialog.Request{IntakeScope: &scope, Capabilities: []string{dialog.CapabilityNativeSession}}
	_, plan, release, err := runner.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatalf("restarted entry after rebuild: %v", err)
	}
	release()
	if plan.Transport != dialog.HistoryTransportNative || plan.Identity == nil || plan.Identity.SessionID != newID || bootstrapRound(plan, runner.session) {
		t.Fatalf("next round after successful rebuild and restart must resume natively: plan=%+v", plan)
	}
	if fake.creates != 0 {
		t.Fatal("discussion-only scenario must not create issues")
	}
}
