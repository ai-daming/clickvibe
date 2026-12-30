package server

// #1082: the management API for the four-tier model configuration. Reads
// ride the console gate like /api/status; writes require the same verified
// admin stamp and same-origin JSON mutation contract as every other console
// write route (the gate in http.go), and a refused save answers 422 with
// per-Runner diagnostics instead of ever touching disk.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// modelsConfigPath is the model-configuration management subtree.
const modelsConfigPath = "/api/models/config"

// serveModelsConfig mounts:
//
//	GET    /api/models/config                    — every configured tier (incl. global)
//	PUT    /api/models/config/global             — {"model": {...}}; JSON null or an
//	                                               absent model is refused: clearing
//	                                               requires DELETE, never a silent
//	                                               empty PUT
//	DELETE /api/models/config/global             — clear the global fallback
//	PUT    /api/models/config/project/{project}  — {"model": {...}} (same PUT rule)
//	DELETE /api/models/config/project/{project}  — clear the project fallback
//	PUT    /api/models/config/runner/{runner}    — {"model": {...}} (same PUT rule)
//	DELETE /api/models/config/runner/{runner}    — clear the Runner default
//	GET    /api/models/config/effective          — resolve one identity's effective
//	                                               four-tier model through the one
//	                                               authoritative fold;
//	                                               ?project=&identity=&runner=
func (s *Server) serveModelsConfig(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, modelsConfigPath)
	switch {
	case rest == "":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			modelsConfigMethod(w, "GET, HEAD")
			return
		}
		view, err := s.ModelsConfig()
		if err != nil {
			writeModelConfigFailure(w, err)
			return
		}
		writeIdentityJSON(w, http.StatusOK, view)
		return
	case rest == "/global":
		s.serveModelsConfigWrite(w, r, s.SetGlobalDefaultModel)
		return
	case rest == "/effective":
		s.serveModelsConfigEffective(w, r)
		return
	case strings.HasPrefix(rest, "/project/"):
		name, err := url.PathUnescape(strings.TrimPrefix(rest, "/project/"))
		if err != nil || name == "" {
			writeIdentityErr(w, http.StatusBadRequest, "invalid project path")
			return
		}
		s.serveModelsConfigWrite(w, r, func(m *p.IdentityModel) (ModelsConfigResult, error) {
			return s.SetProjectDefaultModel(name, m)
		})
		return
	case strings.HasPrefix(rest, "/runner/"):
		id := strings.TrimPrefix(rest, "/runner/")
		if id == "" {
			writeIdentityErr(w, http.StatusBadRequest, "invalid runner path")
			return
		}
		s.serveModelsConfigWrite(w, r, func(m *p.IdentityModel) (ModelsConfigResult, error) {
			return s.SetRunnerDefaultModel(id, m)
		})
		return
	default:
		writeIdentityErr(w, http.StatusNotFound, "未知的模型配置接口")
	}
}

// serveModelsConfigWrite runs one PUT/DELETE against one tier setter. The
// console gate in http.go let the request through as a same-origin session
// call; the write itself still requires the verified admin stamp.
func (s *Server) serveModelsConfigWrite(w http.ResponseWriter, r *http.Request, set func(*p.IdentityModel) (ModelsConfigResult, error)) {
	if _, admin := p.AdminUser(r.Context()); !admin {
		writeIdentityErr(w, http.StatusUnauthorized, "管理认证失败：写入模型配置需要已通过认证的管理员凭据")
		return
	}
	switch r.Method {
	case http.MethodPut:
		var body struct {
			Model *p.IdentityModel `json:"model"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, identityMaxBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeIdentityErr(w, http.StatusBadRequest, "invalid request body: "+obs.Safe(err.Error()))
			return
		}
		if dec.Decode(new(any)) != io.EOF {
			writeIdentityErr(w, http.StatusBadRequest, "trailing content after request body")
			return
		}
		if body.Model == nil {
			// A PUT with JSON null or an absent model is never an implicit
			// clear: clearing is the explicit DELETE's meaning.
			writeIdentityErr(w, http.StatusBadRequest, "PUT 需要明确的 model 字段；清空该档请使用 DELETE")
			return
		}
		res, err := set(body.Model)
		if err != nil {
			writeModelConfigFailure(w, err)
			return
		}
		writeIdentityJSON(w, http.StatusOK, res)
	case http.MethodDelete:
		res, err := set(nil)
		if err != nil {
			writeModelConfigFailure(w, err)
			return
		}
		writeIdentityJSON(w, http.StatusOK, res)
	default:
		modelsConfigMethod(w, "PUT, DELETE")
	}
}

// serveModelsConfigEffective answers GET /api/models/config/effective with
// one identity's effective four-tier model in one project under one Runner's
// default tier, resolved through the same authoritative fold the gate
// validates with. Reads ride the console gate like the tier view; query
// parameters name the scope: project, identity, and the optional runner
// (omitted resolves without a Runner default tier).
func (s *Server) serveModelsConfigEffective(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		modelsConfigMethod(w, "GET, HEAD")
		return
	}
	q := r.URL.Query()
	res := struct {
		Project  string           `json:"project"`
		Runner   string           `json:"runner,omitempty"`
		Identity string           `json:"identity"`
		Model    *p.IdentityModel `json:"model"`
	}{Project: q.Get("project"), Runner: q.Get("runner"), Identity: q.Get("identity")}
	m, err := s.EffectiveModel(res.Project, res.Runner, res.Identity)
	if err != nil {
		writeIdentityFailure(w, err)
		return
	}
	res.Model = m
	writeIdentityJSON(w, http.StatusOK, res)
}

func modelsConfigMethod(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeIdentityErr(w, http.StatusMethodNotAllowed, "method not allowed")
}

// writeModelConfigFailure maps one failed model-configuration write: the
// capability gate answers 422 with its per-Runner diagnostics attached.
func writeModelConfigFailure(w http.ResponseWriter, err error) {
	var capErr *ModelCapabilityError
	if errors.As(err, &capErr) {
		writeIdentityJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":   capErr.Message,
			"runners": capErr.Runners,
		})
		return
	}
	writeIdentityFailure(w, err)
}
