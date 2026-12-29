package server

// Read-only execution-surface verification (#1026). The shared execution
// token check in Handler already proved possession of the Runner credential
// before this runs; the answer carries project and issue counts only — no
// project names, paths, issue content or runner records — so a Runner can
// confirm reachability, identity and authorization scope without claiming
// work, sending a heartbeat or registering.

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) execVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out := p.VerifyAccess{Projects: len(s.Projects())}
	items, e := s.Items(ctx, "")
	if e == nil {
		seen := map[string]bool{}
		for _, it := range items {
			seen[it.Issue.ID] = true
		}
		count := len(seen)
		out.Issues = &count
	}
	// A counting failure leaves Issues nil: the count stays unknown
	// instead of reading as zero.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
