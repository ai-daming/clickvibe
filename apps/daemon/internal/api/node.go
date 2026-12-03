package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// handleNodeInfo serves GET /api/v1/node/info.
func (s *server) handleNodeInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	used, err := s.store.ActiveCount(ctx)
	if err != nil {
		s.mapError(w, err)
		return
	}

	repos, err := s.repos(ctx)
	if err != nil {
		s.mapError(w, err)
		return
	}

	backends := map[string]bool{}
	if s.opts.Backends != nil {
		if b := s.opts.Backends(); b != nil {
			backends = b
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"node_id":  s.opts.NodeID,
		"version":  s.opts.Version,
		"healthy":  true,
		"slots":    map[string]int{"used": used, "capacity": s.opts.MaxConcurrentTasks},
		"repos":    repos,
		"backends": backends,
	})
}

func (s *server) repos(ctx context.Context) ([]string, error) {
	if s.opts.Repos == nil {
		return []string{}, nil
	}
	rs, err := s.opts.Repos(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Repo)
	}
	return out, nil
}

// handleDiscoveryScan serves POST /api/v1/discovery/scan. The scan is a
// non-blocking poll trigger dispatched after the response is committed.
func (s *server) handleDiscoveryScan(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		s.mapError(w, err)
		return
	}
	var request struct {
		Repo string `json:"repo"`
	}
	if len(body) > 0 && json.Unmarshal(body, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be JSON")
		return
	}
	if request.Repo != "" {
		if !validRepoKey(request.Repo) {
			writeError(w, http.StatusBadRequest, "invalid_repo", "repo must be owner/repo")
			return
		}
		cfg, _, err := s.opts.Repo(r.Context(), request.Repo)
		if err != nil {
			s.mapError(w, err)
			return
		}
		request.Repo = cfg.Repo
	}

	s.writeIdempotent(w, r, body, func(context.Context, *store.Tx) (writeResult, error) {
		return jsonResult(http.StatusAccepted, map[string]string{"status": "queued"})
	}, func() {
		if s.opts.RequestScan != nil {
			s.opts.RequestScan(request.Repo)
		}
	})
}

var statsRanges = map[string]time.Duration{
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

// handleStats serves GET /api/v1/stats?range=7d|30d.
func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	rangeKey := r.URL.Query().Get("range")
	if rangeKey == "" {
		rangeKey = "7d"
	}
	d, ok := statsRanges[rangeKey]
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_range", "range must be 7d or 30d")
		return
	}

	data, err := s.opts.Stats(r.Context(), d)
	if err != nil {
		s.mapError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"range": rangeKey, "stats": data})
}
