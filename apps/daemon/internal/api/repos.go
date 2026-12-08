package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// handleGetRepoConfig serves GET /api/v1/repos/{owner}/{repo}/config.
// Confidential environment details (GHConfigDir) are stripped from the output.
func (s *server) handleGetRepoConfig(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("owner") + "/" + r.PathValue("repo")
	if !validRepoKey(repo) {
		writeError(w, http.StatusBadRequest, "invalid_repo", "repo must be owner/repo")
		return
	}

	cfg, etag, err := s.opts.Repo(r.Context(), repo)
	if err != nil {
		switch {
		case errors.Is(err, config.ErrInvalidSavedRepoOverride):
			writeError(w, http.StatusInternalServerError, "invalid_saved_repo_override", "saved repository override is invalid")
		case errors.Is(err, config.ErrRepoConfigStorage):
			writeError(w, http.StatusInternalServerError, "repo_config_storage_unavailable", "repository configuration storage is unavailable")
		default:
			s.mapError(w, err)
		}
		return
	}

	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, map[string]any{
		"repo":   cfg.Repo,
		"etag":   etag,
		"config": sanitizeConfig(cfg),
	})
}

// handlePutRepoConfig serves PUT /api/v1/repos/{owner}/{repo}/config with
// If-Match optimistic locking and durable idempotency. The config update and
// the idempotency journal row commit in the same transaction.
func (s *server) handlePutRepoConfig(w http.ResponseWriter, r *http.Request) {
	repo := r.PathValue("owner") + "/" + r.PathValue("repo")
	if !validRepoKey(repo) {
		writeError(w, http.StatusBadRequest, "invalid_repo", "repo must be owner/repo")
		return
	}

	ifMatch := r.Header.Get("If-Match")
	if ifMatch == "" {
		writeError(w, http.StatusBadRequest, "missing_if_match", "If-Match header is required")
		return
	}
	// Exactly one header value carrying one RFC strong quoted opaque tag;
	// rejected before the body or the idempotency journal are touched.
	if values := r.Header.Values("If-Match"); len(values) != 1 || !config.IsStrongRepoETag(values[0]) {
		writeError(w, http.StatusBadRequest, "invalid_if_match", "If-Match must be a single strong ETag")
		return
	}

	body, err := readBody(w, r)
	if err != nil {
		s.mapError(w, err)
		return
	}
	if !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}

	s.writeIdempotent(w, r, body, func(ctx context.Context, tx *store.Tx) (writeResult, error) {
		cfg, etag, err := s.opts.UpdateRepo(ctx, tx, repo, ifMatch, body)
		if err != nil {
			return writeResult{}, err
		}
		return jsonResult(http.StatusOK, map[string]any{
			"repo":   cfg.Repo,
			"etag":   etag,
			"config": sanitizeConfig(cfg),
		})
	}, s.wakeScheduler)
}
