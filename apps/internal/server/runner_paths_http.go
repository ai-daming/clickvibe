package server

// Issue #1082: the HTTP management API of the per-Runner custom-path
// configuration, next to the other runner-facing console entries.
//
// Routing (under the console gate, JSON):
//
//	GET /api/runners/paths        list every configured Runner
//	GET /api/runners/paths/{id}   read one Runner's configuration and latest report
//	PUT /api/runners/paths/{id}   replace the configuration {paths:[{kind,path}]}
//
// Both reads and writes require the verified admin stamp the Server stamped
// on the request context (管理员 GET/写入口): the configured host paths and
// the retest results are Runner-environment facts, so an ordinary visitor of
// the open console is refused with 401. The stored path strings are redacted
// against every configured credential before they reach a response, and a
// retest report never carries the configured path itself (the wire contract
// refuses it), so no response or log line can leak a credential.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) serveRunnerPaths(w http.ResponseWriter, r *http.Request, secret, password string) {
	user, admin := p.AdminUser(r.Context())
	if !admin {
		writeSnippetErr(w, http.StatusUnauthorized, "管理认证失败：Runner 路径配置需要已通过认证的管理员凭据")
		return
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/runners/paths")
	rest = strings.TrimPrefix(rest, "/")
	var id string
	if rest != "" {
		var err error
		if id, err = url.PathUnescape(rest); err != nil || id == "" {
			writeSnippetErr(w, http.StatusBadRequest, "invalid runner path")
			return
		}
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if id == "" {
			s.runnerPathsList(w, user)
			return
		}
		s.runnerPathsGet(w, id, user, secret, password)
	case http.MethodPut:
		if id == "" {
			writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		s.runnerPathsPut(w, r, id)
	default:
		if id == "" {
			w.Header().Set("Allow", "GET, HEAD")
		} else {
			w.Header().Set("Allow", "GET, HEAD, PUT")
		}
		writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) runnerPathsList(w http.ResponseWriter, user string) {
	ids, err := s.ListRunnerPathIDs()
	if err != nil {
		writeSnippetErr(w, http.StatusInternalServerError, obs.HTTPError(w, err.Error()))
		return
	}
	writeSnippetJSON(w, http.StatusOK, map[string]any{"runners": ids})
}

func (s *Server) runnerPathsGet(w http.ResponseWriter, id, user, secret, password string) {
	if !runnerIDPattern.MatchString(id) {
		writeSnippetErr(w, http.StatusBadRequest, "runner id must be 16 lowercase hex characters")
		return
	}
	cfg, rep, err := s.GetRunnerPaths(id)
	if err != nil {
		writeSnippetErr(w, http.StatusInternalServerError, obs.HTTPError(w, err.Error()))
		return
	}
	online, supports := s.runnerContract(id)
	// The configured path strings are the admin's own input, but they still
	// pass the credential scrubber before reaching a response.
	paths := make([]map[string]any, 0, len(cfg.Paths))
	for _, e := range cfg.Paths {
		paths = append(paths, map[string]any{"kind": e.Kind, "index": e.Index, "path": snapshotText(e.Path, secret, password)})
	}
	view := map[string]any{
		"runner_id":     id,
		"online":        online,
		"paths_support": supports,
		"revision":      cfg.Revision,
		"paths":         paths,
	}
	if rep != nil {
		view["last_report"] = map[string]any{"revision": rep.Report.Revision, "results": rep.Report.Results, "at": rep.At}
	}
	writeSnippetJSON(w, http.StatusOK, view)
}

type runnerPathsPutBody struct {
	Paths []struct {
		Kind string `json:"kind"`
		Path string `json:"path"`
	} `json:"paths"`
}

func (s *Server) runnerPathsPut(w http.ResponseWriter, r *http.Request, id string) {
	if !runnerIDPattern.MatchString(id) {
		writeSnippetErr(w, http.StatusBadRequest, "runner id must be 16 lowercase hex characters")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, identityMaxBody)
	var body runnerPathsPutBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeSnippetErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := json.NewDecoder(r.Body).Decode(new(any)); err != io.EOF {
		writeSnippetErr(w, http.StatusBadRequest, "trailing payload")
		return
	}
	in := make([]RunnerPathInput, 0, len(body.Paths))
	for _, e := range body.Paths {
		in = append(in, RunnerPathInput{Kind: e.Kind, Path: e.Path})
	}
	res, err := s.SetRunnerPaths(id, in)
	if err != nil {
		writeSnippetErr(w, http.StatusUnprocessableEntity, obs.HTTPError(w, err.Error()))
		return
	}
	writeSnippetJSON(w, http.StatusOK, res)
}
