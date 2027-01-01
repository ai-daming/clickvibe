package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestOldTeamExitingDoesNotStopPolling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := Config{Runtime: t.TempDir(), Capacity: 2, PollSeconds: 1, Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
	j := p.Job{Project: p.Project{Name: "example"}, Issue: p.Issue{ID: "work"}, Claim: "new"}
	f, e := Lock(teamPath(cfg, j))
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	called := make(chan bool, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/heartbeat" || r.URL.Path == "/api/v1/exec/heartbeat-paths" || r.URL.Path == "/api/v1/exec/heartbeat-capabilities" || r.URL.Path == "/api/v1/exec/diagnostic" {
			w.Write([]byte("{}"))
			return
		}
		// #1193: the credential reporter polls the node operations channel
		// beside the claim loop; both routes are legitimate Runner traffic.
		if r.URL.Path == p.CredentialBootstrapPath {
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(p.CredentialBootstrap{Key: []byte(strings.Repeat("K", 32))})
			return
		}
		if r.URL.Path == p.CredentialReportPath {
			w.Write([]byte("{}"))
			return
		}
		if r.URL.Path != "/api/v1/exec/claim" {
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		called <- true
		if len(called) == 1 {
			json.NewEncoder(w).Encode(j)
			return
		}
		w.WriteHeader(204)
		cancel()
	}))
	defer srv.Close()
	cfg.Server = srv.URL
	if e := Serve(ctx, cfg, "key", "", false, nil); e != nil || len(called) != 2 {
		t.Fatal(e, len(called))
	}
}
