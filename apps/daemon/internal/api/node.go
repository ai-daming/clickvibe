package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// wakeScheduler triggers an immediate scheduler admission pass after a
// successful node mutation. writeIdempotent skips it on idempotent replays.
func (s *server) wakeScheduler() {
	if s.opts.Wake != nil {
		s.opts.Wake()
	}
}

// handleNodeInfo serves GET /api/v1/node/info. Slot settings resolve from the
// persisted store with the configured fallback; while draining the effective
// capacity is reported as zero, and active_runners is the larger of the
// claimed-slot count and live processes so operators can wait for a clean
// close.
func (s *server) handleNodeInfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	used, unattached, err := s.store.ActiveCountAndUnattachedRunners(ctx)
	if err != nil {
		s.mapError(w, err)
		return
	}
	settings, err := s.store.NodeSettings(ctx, s.opts.MaxConcurrentTasks)
	if err != nil {
		s.mapError(w, err)
		return
	}
	active := used
	if s.opts.ActiveRunners != nil {
		if active, err = s.opts.ActiveRunners(ctx); err != nil {
			s.mapError(w, err)
			return
		}
	}
	capacity := settings.Capacity
	if settings.Draining {
		capacity = 0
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
		"slots":    map[string]int{"used": used, "capacity": capacity},
		"draining": settings.Draining, "drain_mode": settings.DrainMode,
		"active_runners":     active,
		"unattached_runners": unattached,
		"repos":              repos,
		"backends":           backends,
	})
}

// handlePutNodeConfig serves PUT /api/v1/node/config with a positive integer
// max_concurrent_tasks. The write is durable and idempotent; the scheduler is
// woken after commit so admission follows immediately.
func (s *server) handlePutNodeConfig(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		s.mapError(w, err)
		return
	}
	var doc struct {
		MaxConcurrentTasks *int `json:"max_concurrent_tasks"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var extra any
	if err := decoder.Decode(&doc); err != nil || decoder.Decode(&extra) != io.EOF || doc.MaxConcurrentTasks == nil || *doc.MaxConcurrentTasks <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_config",
			`body must be {"max_concurrent_tasks": <positive integer>}`)
		return
	}
	capacity := *doc.MaxConcurrentTasks

	s.writeIdempotent(w, r, body, func(_ context.Context, tx *store.Tx) (writeResult, error) {
		if err := tx.SetNodeCapacity(capacity); err != nil {
			return writeResult{}, err
		}
		settings, err := tx.NodeOverride()
		if err != nil {
			return writeResult{}, err
		}
		return jsonResult(http.StatusOK, map[string]any{
			"max_concurrent_tasks": capacity, "etag": settings.ETag,
		})
	}, s.wakeScheduler)
}

// handleNodeDrain serves POST /api/v1/node/drain. The optional body selects
// the drain mode ("stage" by default, "task" allowed); drain state persists
// and therefore stops admission immediately and across restarts.
func (s *server) handleNodeDrain(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		s.mapError(w, err)
		return
	}
	mode := store.DrainStage
	if len(bytes.TrimSpace(body)) > 0 {
		var doc struct {
			Mode string `json:"mode"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		var extra any
		if err := decoder.Decode(&doc); err != nil || decoder.Decode(&extra) != io.EOF {
			writeError(w, http.StatusBadRequest, "invalid_drain",
				`body must be {"mode": "stage"|"task"}`)
			return
		}
		if doc.Mode != "" {
			mode = doc.Mode
		}
	}
	if mode != store.DrainStage && mode != store.DrainTask {
		writeError(w, http.StatusBadRequest, "invalid_drain", `mode must be "stage" or "task"`)
		return
	}

	s.writeIdempotent(w, r, body, func(_ context.Context, tx *store.Tx) (writeResult, error) {
		if err := tx.SetNodeDrain(mode); err != nil {
			return writeResult{}, err
		}
		return jsonResult(http.StatusOK, map[string]any{"draining": true, "drain_mode": mode})
	}, s.wakeScheduler)
}

// handleNodeUndrain serves POST /api/v1/node/undrain, leaving drain mode and
// re-enabling admission.
func (s *server) handleNodeUndrain(w http.ResponseWriter, r *http.Request) {
	body, err := readBody(w, r)
	if err != nil {
		s.mapError(w, err)
		return
	}
	if len(bytes.TrimSpace(body)) != 0 {
		writeError(w, http.StatusBadRequest, "invalid_undrain", "undrain takes no request body")
		return
	}

	s.writeIdempotent(w, r, body, func(_ context.Context, tx *store.Tx) (writeResult, error) {
		if err := tx.ClearNodeDrain(); err != nil {
			return writeResult{}, err
		}
		return jsonResult(http.StatusOK, map[string]any{"draining": false, "drain_mode": ""})
	}, s.wakeScheduler)
}

func (s *server) handleNodeShutdown(w http.ResponseWriter, r *http.Request) {
	if s.opts.RequestShutdown == nil {
		writeError(w, http.StatusServiceUnavailable, "shutdown_unavailable", "node shutdown is unavailable")
		return
	}
	body, err := readBody(w, r)
	if err != nil {
		s.mapError(w, err)
		return
	}
	if r.URL.Query().Get("kill_runners") != "true" || len(bytes.TrimSpace(body)) != 0 {
		writeError(w, http.StatusBadRequest, "invalid_shutdown", "hard shutdown requires kill_runners=true and an empty request body")
		return
	}
	s.writeIdempotent(w, r, body, func(context.Context, *store.Tx) (writeResult, error) {
		return jsonResult(http.StatusAccepted, map[string]bool{"shutting_down": true})
	}, s.opts.RequestShutdown)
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
