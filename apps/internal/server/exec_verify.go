package server

// Read-only execution-surface verification (#1026). The shared execution
// token check in Handler already proved possession of the Runner credential
// before this runs; the answer carries project and issue counts only — no
// project names, paths, issue content or runner records — so a Runner can
// confirm reachability, identity and authorization scope without claiming
// work, sending a heartbeat or registering.
//
// Counting uses project+issue scope with the hosts' issue lists directly:
// the runtime/statistics projection (wireItemRuntime) and the archive scan
// stay out entirely. The issue count is never a precondition: a counting
// failure — including a project whose host would read an external service
// — leaves the count nil (unknown) and the answer still proves connection
// and identity. Issue numbers are only ever combined per project, so the
// same number in two projects can never collapse.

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
	if count, ok := s.verifyIssueCount(ctx); ok {
		out.Issues = &count
	}
	// A counting failure leaves Issues nil: the count stays unknown
	// instead of reading as zero, and never blocks the identity answer.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// verifyIssueCount sums the issue counts in project+issue scope: each
// project's own host list, deduplicated within the project, never merged
// across projects. ok is false when any project's list is unavailable; the
// whole count then stays unknown rather than partial.
func (s *Server) verifyIssueCount(ctx context.Context) (count int, ok bool) {
	for _, n := range s.Projects() {
		host := s.hosts[n]
		if host == nil {
			return 0, false
		}
		issues, e := host.List(ctx)
		if e != nil {
			return 0, false
		}
		seen := map[string]bool{}
		for _, i := range issues {
			seen[i.ID] = true
		}
		count += len(seen)
	}
	return count, true
}
