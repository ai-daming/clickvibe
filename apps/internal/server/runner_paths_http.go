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
		s.runnerPathsPut(w, r, id, secret, password)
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
	_, current := s.currentPathReportLocked(id, cfg)
	online, supports := s.runnerContract(id)
	// The configured path strings are the admin's own input: they are
	// returned exactly as stored, still passing the credential scrubber
	// before reaching a response (also for data written before a
	// credential rotation).
	paths := make([]map[string]any, 0, len(cfg.Paths))
	for _, e := range cfg.Paths {
		paths = append(paths, map[string]any{"kind": e.Kind, "index": e.Index, "path": adminPathText(e.Path, secret, password)})
	}
	view := map[string]any{
		"runner_id":     id,
		"online":        online,
		"paths_support": supports,
		"revision":      cfg.Revision,
		"paths":         paths,
	}
	if rep != nil {
		// A stale (previous Runner process or revision) or incomplete report
		// is history, never the current result: the flag says which it is.
		view["last_report"] = map[string]any{"revision": rep.Report.Revision, "results": rep.Report.Results, "at": rep.At, "current": current}
	}
	writeSnippetJSON(w, http.StatusOK, view)
}

// adminPathText returns a configured host path verbatim unless it carries
// a credential, in which case only the path is redacted. Unlike
// snapshotText it accepts absolute paths, tildes, spaces and any other
// protocol-valid host path: a single-token display grammar must not
// redact the admin's own valid configuration. Two refusal gates cover the
// credential cases: the shared protocol credential pattern (generic
// secret-shaped text such as sk- tokens, regardless of what the Server
// currently has configured), and the write-side guard's exact check — a
// stored path may only echo credentials that are currently configured on
// this Server, so a value written before a credential rotation is caught
// only when it still matches a current credential; arbitrary historical
// secret values are unidentifiable to the read side.
func adminPathText(path, token, password string) string {
	if path == "" || claimKeyPattern.MatchString(path) || p.CarriesCredentialPattern(path) ||
		carriesCredentialExact(path, token, password) {
		return "[redacted]"
	}
	return path
}

type runnerPathsPutBody struct {
	Paths []struct {
		Kind string `json:"kind"`
		Path string `json:"path"`
	} `json:"paths"`
}

func (s *Server) runnerPathsPut(w http.ResponseWriter, r *http.Request, id, secret, password string) {
	if !runnerIDPattern.MatchString(id) {
		writeSnippetErr(w, http.StatusBadRequest, "runner id must be 16 lowercase hex characters")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, identityMaxBody)
	// One strict decoder: unknown fields and a missing paths field are
	// refused, so clearing stays an explicit `"paths": []` and `{}` or null
	// can never silently wipe a Runner's configuration.
	var body runnerPathsPutBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeSnippetErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Paths == nil {
		writeSnippetErr(w, http.StatusBadRequest, "paths must be an explicit array: [] clears the configuration")
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeSnippetErr(w, http.StatusBadRequest, "trailing payload")
		return
	}
	in := make([]RunnerPathInput, 0, len(body.Paths))
	for _, e := range body.Paths {
		in = append(in, RunnerPathInput{Kind: e.Kind, Path: e.Path})
	}
	// The wait honours the request's cancellation; the save itself persists
	// before any wait begins.
	res, err := s.SetRunnerPaths(r.Context(), id, in, secret, password)
	if err != nil {
		writeSnippetErr(w, http.StatusUnprocessableEntity, obs.HTTPError(w, err.Error()))
		return
	}
	writeSnippetJSON(w, http.StatusOK, res)
}
