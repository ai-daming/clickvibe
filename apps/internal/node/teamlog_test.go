package node

// Per-session team.log: the parent never opens a shared teams.log and never
// depends on a log handle across a hot upgrade; the team process itself
// records safe lifecycle and failure facts into its claim directory's
// team.log while it holds the spool lock, through the obs boundary. These
// tests pin the isolation, the degradation, the simple size bound and the
// redaction; the sweep cooperation — an active team's log survives a real
// upgrade, a dead team's log is recycled with its claim directory — is
// pinned by the real-subprocess upgrade test in upgrade_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// parseTeamLog reads the session's NDJSON log; every non-empty line must
// be one JSON record.
func parseTeamLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("team.log: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("team.log line is not one JSON record: %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func wantField(t *testing.T, rec map[string]any, key, want string) {
	t.Helper()
	if got, ok := rec[key].(string); !ok || got != want {
		t.Fatalf("team.log %s = %v, want %q (%v)", key, rec[key], want, rec)
	}
}

func TestTeamLogIsolatedPerSession(t *testing.T) {
	const token = "s3cr3t-service-token"
	claim := strings.Repeat("ab", 24)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	runtime := t.TempDir()
	c := Config{Server: srv.URL, Runtime: runtime}
	j := p.Job{Claim: claim, Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "42"}}
	err := Execute(context.Background(), c, token, j, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink) (p.Result, error) {
		return p.Result{Status: "ready"}, nil
	})
	if err != nil {
		t.Fatalf("the run must succeed: %v", err)
	}
	if _, e := os.Stat(filepath.Join(runtime, "teams.log")); !os.IsNotExist(e) {
		t.Fatalf("the parent must not write a shared teams.log: %v", e)
	}
	recs := parseTeamLog(t, filepath.Join(runtime, claim, "team.log"))
	if len(recs) < 2 {
		t.Fatalf("team.log must hold the lifecycle records: %d", len(recs))
	}
	wantField(t, recs[0], "msg", "team started")
	wantField(t, recs[0], "component", "runner")
	wantField(t, recs[0], "project", "demo")
	wantField(t, recs[0], "issue", "42")
	wantField(t, recs[0], "session", p.RunSession(claim))
	finished := recs[len(recs)-1]
	wantField(t, finished, "msg", "team finished")
	wantField(t, finished, "component", "runner")
	wantField(t, finished, "status", "ready")
	if dur, ok := finished["duration_ms"].(float64); !ok || dur < 0 {
		t.Fatalf("team finished must carry duration_ms, got %v", finished["duration_ms"])
	}
	raw, _ := os.ReadFile(filepath.Join(runtime, claim, "team.log"))
	for _, secret := range []string{token, claim} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("team.log leaked %q: %s", secret, raw)
		}
	}
}

func TestTeamLogIsolatedPerSessionSecrets(t *testing.T) {
	const token = "s3cr3t-service-token"
	const chatBody = "private-chat-body"
	const modelPrompt = "model-prompt"
	claim := strings.Repeat("cd", 24)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	runtime := t.TempDir()
	c := Config{Server: srv.URL, Runtime: runtime}
	j := p.Job{Claim: claim, Project: p.Project{Name: "demo", Path: t.TempDir()}, Issue: p.Issue{ID: "42"}}
	err := Execute(context.Background(), c, token, j, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink) (p.Result, error) {
		// The raw run failure is untrusted end to end: the boom line and the
		// next line both carry private chat and a model prompt, next to the
		// claim, the token and an internal URL. None of the raw content may
		// reach the process log; the record keeps only the fixed operation
		// category.
		return p.Result{}, errors.New("boom " + claim + " " + token + " https://user:pwd@host/internal " + chatBody + " " + modelPrompt + "\nsecond raw line " + chatBody + " " + modelPrompt)
	})
	if err == nil {
		t.Fatal("the run failure must surface to the caller")
	}
	recs := parseTeamLog(t, filepath.Join(runtime, claim, "team.log"))
	finished := recs[len(recs)-1]
	wantField(t, finished, "msg", "team finished")
	wantField(t, finished, "status", "failed")
	// The untrusted cause is recorded only as the fixed operation category,
	// and the safe facts — status, bounded duration — stay queryable.
	wantField(t, finished, "err", "team execution failed")
	if dur, ok := finished["duration_ms"].(float64); !ok || dur < 0 {
		t.Fatalf("team finished must carry duration_ms, got %v", finished["duration_ms"])
	}
	raw, _ := os.ReadFile(filepath.Join(runtime, claim, "team.log"))
	var process bytes.Buffer
	obs.New(&process, "runner", token).Error("runner stopped", "err", err)
	raw = append(raw, process.Bytes()...)
	for _, secret := range []string{token, claim, "user:pwd", "host/internal", "boom", chatBody, modelPrompt, "second raw line"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("team.log leaked %q: %s", secret, raw)
		}
	}
}

// TestTeamFailureClassAllowsOnlySafeCategories pins the whole whitelist:
// a run's error reaches the record only as the fixed operation category,
// plus the allowed context deadline, cancel and revoked classifications —
// never any wording of the raw error.
func TestTeamFailureClassAllowsOnlySafeCategories(t *testing.T) {
	for in, want := range map[error]string{
		context.DeadlineExceeded:                 "team execution failed: context deadline exceeded",
		context.Canceled:                         "team execution failed: context canceled",
		fmt.Errorf("wrapped: %w", ErrRevoked):    "team execution failed: claim revoked",
		fmt.Errorf("boom: %w", context.Canceled): "team execution failed: context canceled",
		errors.New("boom private chat body"):     "team execution failed",
	} {
		if got := teamFailureClass(in); got != want {
			t.Fatalf("teamFailureClass(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestTeamLogDegradesWhenUnavailable(t *testing.T) {
	dir := t.TempDir()
	// An unwritable team.log — here: the path is a directory — must degrade
	// to a discarded logger, never block or panic the team.
	if err := os.Mkdir(filepath.Join(dir, "team.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	log, closer := openTeamLog(dir, "tok", strings.Repeat("ab", 24))
	log.Info("team started", "project", "demo")
	if err := closer.Close(); err != nil {
		t.Fatalf("closing a degraded team log must not fail the team: %v", err)
	}
}

func TestTeamLogBounded(t *testing.T) {
	var buf bytes.Buffer
	b := newBoundedWriter(&buf, 256)
	chunk := bytes.Repeat([]byte("x"), 100)
	for i := 0; i < 10; i++ {
		n, err := b.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
	}
	if buf.Len() > 256 {
		t.Fatalf("the bound must hold: %d bytes", buf.Len())
	}
	if !strings.Contains(buf.String(), "team log cap reached") {
		t.Fatalf("the sealed note must say why the log ends: %q", buf.String())
	}
	before := buf.Len()
	if _, err := b.Write(chunk); err != nil {
		t.Fatalf("writes past the cap must stay silent successes: %v", err)
	}
	if buf.Len() != before {
		t.Fatal("writes past the cap must be dropped")
	}
}

func TestTeamLogNeverCopiesServerBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-conversation Cookie: sid=secret-cookie", 422)
	}))
	defer srv.Close()
	dir := t.TempDir()
	client := NewClient(srv.URL, "service-token", "my-claim", dir)
	log, closer := openTeamLog(dir, "service-token", "my-claim")
	client.bgLog = log
	if err := client.Log(t.Context(), p.Event{ID: "queued", Kind: "start"}); err != nil {
		t.Fatal(err)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, teamLogName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("HTTP 422")) || bytes.Contains(b, []byte("private-conversation")) || bytes.Contains(b, []byte("secret-cookie")) {
		t.Fatalf("need status, no body: %s", b)
	}
}

func TestTeamLogWriteFailureAndReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, teamLogName)
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), teamLogCap-1), 0600); err != nil {
		t.Fatal(err)
	}
	log, closer := openTeamLog(dir, "tok", "claim")
	log.Info("another entry")
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() > teamLogCap {
		t.Fatalf("reopened log exceeded bound: %v %v", info, err)
	}
	log, closer = openTeamLog(t.TempDir(), "tok", "claim")
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	log.Warn("writer closed")
}
