package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestRunnerHandoffLock(t *testing.T) {
	dir := t.TempDir()
	lock, e := Lock(filepath.Join(dir, "owner"))
	if e != nil {
		t.Fatal(e)
	}
	if b, e := Lock(filepath.Join(dir, "owner")); e == nil {
		b.Close()
		t.Fatal("duplicated owner")
	}
	lock.Close()
	a, e := Lock(filepath.Join(dir, "owner"))
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
}
func TestClientAndSpool(t *testing.T) {
	var fail = true
	var saved p.Event
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/event", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-ClickVibe-Claim") != "claim" {
			w.WriteHeader(401)
			return
		}
		if fail {
			http.Error(w, "unavailable", 500)
			return
		}
		json.NewDecoder(r.Body).Decode(&saved)
		w.Write([]byte("{}"))
	})
	mux.HandleFunc("/api/v1/exec/tick", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(409) })
	mux.HandleFunc("/api/v1/exec/claim", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	c := NewClient(srv.URL, "key", "claim", dir)
	j, e := c.claim(t.Context())
	if j.Claim != "" || e != nil {
		t.Fatal(e)
	}
	if err := c.Log(t.Context(), p.Event{ID: "1", Text: "buffered", Kind: "test"}); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) == 0 {
		t.Fatal("lost durable spool")
	}
	fail = false
	if err := c.flush(t.Context()); err != nil || saved.Text != "buffered" {
		t.Fatal(saved, err)
	}
	if err := c.tick(t.Context()); err != ErrRevoked {
		t.Fatal(err)
	}
}
func TestRejectedRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/stolen", 307) }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if e := NewClient(srv.URL, "key", "claim", t.TempDir()).tick(ctx); e == nil {
		t.Fatal("redirect accepted")
	}
}
