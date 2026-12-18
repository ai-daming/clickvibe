package node

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestCrashDrainsOnlyLogsOfExitedTeam(t *testing.T) {
	root := t.TempDir()
	key := strings.Repeat("c", 48)
	dir := filepath.Join(root, key)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	guard, e := Lock(filepath.Join(dir, "spool.lock"))
	if e != nil {
		t.Fatal(e)
	}
	defer guard.Close()
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/exec/event" || r.Header.Get("X-ClickVibe-Claim") != key {
			t.Errorf("unexpected call %s", r.URL)
			w.WriteHeader(400)
			return
		}
		seen.Add(1)
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	if err := store(filepath.Join(dir, "pending-1.json"), p.Event{ID: "last", Kind: "talk", Text: "response lost"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(srv.URL, "test", "", root)
	if err := c.drain(t.Context()); err != nil || seen.Load() != 0 {
		t.Fatal(err, seen.Load())
	}
	guard.Close()
	for range 2 {
		if err := c.drain(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if seen.Load() != 1 {
		t.Fatal(seen.Load())
	}
}
func TestSingleLineFailure(t *testing.T) {
	msg := cleanFailure("worker check: Authorization: Bearer some-key\npassword=private "+strings.Repeat("x", 2000), "other")
	if strings.Contains(msg, "private") || strings.Contains(msg, "some-key") || strings.Contains(msg, "\n") || len(msg) > 410 || !strings.Contains(msg, "worker check") {
		t.Fatal(msg)
	}
}
