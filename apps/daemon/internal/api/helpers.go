package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

const maxBodyBytes = 1 << 20 // 1 MiB

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, errCode, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]string{"code": errCode, "message": msg}})
}

// readBody reads and enforces a size limit on the request body.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return nil, errors.Join(ErrInvalid, err)
	}
	return body, nil
}

func sanitizeConfig(cfg config.Repo) config.Repo {
	cfg.GHConfigDir = ""
	cfg.WorktreeSetupCmd = ""
	if cfg.GitMergeQueue != nil {
		queue := *cfg.GitMergeQueue
		queue.Remote, queue.CheckCommand = "", ""
		cfg.GitMergeQueue = &queue
	}
	return cfg
}

// validRepoKey checks an "owner/repo" style key.
func validRepoKey(repo string) bool {
	parts := strings.Split(repo, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

// parseBoolPtr parses an optional boolean query parameter.
func parseBoolPtr(v string) (*bool, error) {
	if v == "" {
		return nil, nil
	}
	switch v {
	case "true", "1":
		b := true
		return &b, nil
	case "false", "0":
		b := false
		return &b, nil
	default:
		return nil, errors.Join(ErrInvalid, errBadFilter)
	}
}

var errBadFilter = errors.New("invalid boolean filter")
