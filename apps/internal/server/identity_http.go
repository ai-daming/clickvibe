package server

// #1083: the HTTP management API of the unified team-identity catalog and
// the segmented full-prompt preview. Storage and validation live in
// identity_store.go / identity_ops.go / identity_refs.go / identity_prompt.go;
// this file maps them onto
// /api/identities and /api/projects/{project}/identities behind the Server
// console gate.
//
// Routing (JSON responses, under the console credentials):
//
//	GET    /api/identities                                  list global identities
//	POST   /api/identities                                  create a global identity
//	GET    /api/identities/{id}                             read one global identity
//	PUT    /api/identities/{id}                             replace one global identity
//	DELETE /api/identities/{id}                             delete one custom global identity
//	POST   /api/identities/preview                          assemble the segmented preview
//
//	GET    /api/projects/{project}/identities               project view (resolved globals + local + overlays)
//	POST   /api/projects/{project}/identities               create a project-exclusive identity
//	GET    /api/projects/{project}/identities/{id}          resolved identity (+ overlay)
//	PUT    /api/projects/{project}/identities/{id}          update a project-exclusive identity
//	DELETE /api/projects/{project}/identities/{id}          delete a project-exclusive identity
//	PUT    /api/projects/{project}/identities/{id}/overlay  write the overlay of a global identity
//	DELETE /api/projects/{project}/identities/{id}/overlay  drop the overlay of a global identity
//
// Reads (GET/HEAD) ride the console gate like /api/status; writes additionally
// require the verified admin stamp the gate placed on the request context
// (Basic credentials or, with console login enabled, the server-minted site
// session). A non-Basic write also obeys the console mutation contract
// (same-origin + JSON content type), enforced where the route is mounted.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const identitiesPathPrefix = "/api/identities"

func (s *Server) serveIdentities(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), identitiesPathPrefix)
	path = strings.TrimPrefix(path, "/")
	var segs []string
	if path != "" {
		for _, raw := range strings.Split(path, "/") {
			seg, err := url.PathUnescape(raw)
			if err != nil || seg == "" {
				writeIdentityErr(w, http.StatusBadRequest, "invalid identity path")
				return
			}
			segs = append(segs, seg)
		}
	}
	_, admin := p.AdminUser(r.Context())
	switch len(segs) {
	case 0:
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.identitiesList(w)
		case http.MethodPost:
			if !admin {
				writeIdentityErr(w, http.StatusUnauthorized, "管理认证失败：写入成员身份需要已通过认证的管理员凭据")
				return
			}
			s.identitiesCreate(w, r)
		default:
			w.Header().Set("Allow", "GET, HEAD, POST")
			writeIdentityErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case 1:
		if segs[0] == "preview" {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeIdentityErr(w, http.StatusMethodNotAllowed, "method not allowed")
				return
			}
			s.identitiesPreview(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.identitiesGet(w, segs[0])
		case http.MethodPut:
			if !admin {
				writeIdentityErr(w, http.StatusUnauthorized, "管理认证失败：更新成员身份需要已通过认证的管理员凭据")
				return
			}
			s.identitiesUpdate(w, r, segs[0])
		case http.MethodDelete:
			if !admin {
				writeIdentityErr(w, http.StatusUnauthorized, "管理认证失败：删除成员身份需要已通过认证的管理员凭据")
				return
			}
			s.identitiesDelete(w, segs[0])
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
			writeIdentityErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	default:
		writeIdentityErr(w, http.StatusNotFound, "未知的成员身份接口")
	}
}

func (s *Server) identitiesList(w http.ResponseWriter) {
	list, err := s.GlobalIdentities()
	if err != nil {
		writeIdentityErr(w, http.StatusInternalServerError, obs.HTTPError(w, err.Error()))
		return
	}
	writeIdentityJSON(w, http.StatusOK, map[string]any{"identities": list})
}

func (s *Server) identitiesGet(w http.ResponseWriter, id string) {
	v, err := s.GetGlobalIdentity(id)
	if err != nil {
		writeIdentityFailure(w, err)
		return
	}
	writeIdentityJSON(w, http.StatusOK, v)
}

// identitiesCreate creates a global identity. The ID may be supplied as the
// body id; a reserved base ID already exists (409), a local-only ID is 409.
func (s *Server) identitiesCreate(w http.ResponseWriter, r *http.Request) {
	var in p.TeamIdentity
	if err := decodeIdentityBody(w, r, &in, "id"); err != nil {
		writeIdentityFailure(w, err)
		return
	}
	v, err := s.CreateGlobalIdentity(in)
	if err != nil {
		writeIdentityFailure(w, err)
		return
	}
	writeIdentityJSON(w, http.StatusOK, v)
}

func (s *Server) identitiesUpdate(w http.ResponseWriter, r *http.Request, id string) {
	var in p.TeamIdentity
	if err := decodeIdentityBody(w, r, &in, "id"); err != nil {
		writeIdentityFailure(w, err)
		return
	}
	// The ID is the request target, never the body: an update body that
	// names a different id is refused instead of writing the wrong item.
	if in.ID != "" && in.ID != id {
		writeIdentityFailure(w, fmt.Errorf("%w: body id %q does not match target %q", p.ErrIdentityInvalid, in.ID, id))
		return
	}
	v, err := s.UpdateGlobalIdentity(id, in)
	if err != nil {
		writeIdentityFailure(w, err)
		return
	}
	writeIdentityJSON(w, http.StatusOK, v)
}

func (s *Server) identitiesDelete(w http.ResponseWriter, id string) {
	if err := s.DeleteGlobalIdentity(id); err != nil {
		writeIdentityFailure(w, err)
		return
	}
	writeIdentityJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// identitiesPreview assembles the segmented full prompt for one identity.
// Body: p.IdentityPreviewRequest {project, id, preview_role}. With a project
// the project's effective view is used (overlay applied; project-exclusive
// identities resolve locally); without one the global identity is previewed
// as if it had no project overlay. The response is the full
// p.IdentityPreviewResponse.
func (s *Server) identitiesPreview(w http.ResponseWriter, r *http.Request) {
	var req p.IdentityPreviewRequest
	if err := decodePreviewBody(w, r, &req); err != nil {
		writeIdentityFailure(w, err)
		return
	}
	if err := req.Validate(); err != nil {
		writeIdentityFailure(w, err)
		return
	}
	var (
		identity p.TeamIdentity
		overlay  *p.IdentityOverlay
		local    bool
		err      error
	)
	if req.Project == "" {
		identity, err = s.GetGlobalIdentity(req.ID)
	} else {
		if _, ok := s.projects[req.Project]; !ok {
			writeIdentityErr(w, http.StatusNotFound, fmt.Sprintf("project %q not found", req.Project))
			return
		}
		identity, overlay, local, err = s.GetProjectIdentity(req.Project, req.ID)
	}
	if err != nil {
		writeIdentityFailure(w, err)
		return
	}
	if !local {
		// The preview renders the same effective model/tools the project view
		// resolves — the shared preparation the snapshot freeze uses too.
		overlay = effectiveOverlay(identity, overlay)
	}
	snips, err := s.snippetMap()
	if err != nil {
		writeIdentityErr(w, http.StatusInternalServerError, obs.HTTPError(w, err.Error()))
		return
	}
	resp, err := assembleIdentityPreview(identity, overlay, local, req.PreviewRole, snips)
	if err != nil {
		writeIdentityFailure(w, err)
		return
	}
	writeIdentityJSON(w, http.StatusOK, resp)
}

// snippetMap returns the whole snippet library keyed by ID for prompt
// assembly. A missing referenced snippet is reported by the assembler as
// p.ErrIdentityInvalid.
func (s *Server) snippetMap() (map[string]p.PromptSnippet, error) {
	list, err := s.ListSnippets()
	if err != nil {
		return nil, err
	}
	out := make(map[string]p.PromptSnippet, len(list))
	for _, v := range list {
		out[v.ID] = v
	}
	return out, nil
}

// decodeIdentityBody reads one TeamIdentity JSON object: a bounded body with
// no unknown fields and no trailing content. On success the decoded value
// replaces *dst.
func decodeIdentityBody(w http.ResponseWriter, r *http.Request, dst *p.TeamIdentity, _ string) error {
	body := http.MaxBytesReader(w, r.Body, identityMaxBody)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid request body: %v", p.ErrIdentityInvalid, obs.Safe(err.Error()))
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%w: trailing content after request body", p.ErrIdentityInvalid)
	}
	return nil
}

func decodePreviewBody(w http.ResponseWriter, r *http.Request, dst *p.IdentityPreviewRequest) error {
	body := http.MaxBytesReader(w, r.Body, identityMaxBody)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid request body: %v", p.ErrIdentityInvalid, obs.Safe(err.Error()))
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%w: trailing content after request body", p.ErrIdentityInvalid)
	}
	return nil
}

// decodeOverlayBody reads one IdentityOverlay JSON object.
func decodeOverlayBody(w http.ResponseWriter, r *http.Request, dst *p.IdentityOverlay) error {
	body := http.MaxBytesReader(w, r.Body, identityMaxBody)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid request body: %v", p.ErrIdentityInvalid, obs.Safe(err.Error()))
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%w: trailing content after request body", p.ErrIdentityInvalid)
	}
	return nil
}

func writeIdentityFailure(w http.ResponseWriter, err error) {
	var capErr *ModelCapabilityError
	if errors.As(err, &capErr) {
		// #1082: a model-configuration write refused by the config-time
		// capability gate answers 422 with its per-Runner diagnostics.
		writeIdentityJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": capErr.Message, "runners": capErr.Runners})
		return
	}
	switch {
	case errors.Is(err, ErrIdentityExists):
		writeIdentityErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrIdentityNotFound):
		writeIdentityErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrSnippetReferenced):
		writeIdentityErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, p.ErrIdentityInvalid):
		writeIdentityErr(w, http.StatusBadRequest, err.Error())
	default:
		writeIdentityErr(w, http.StatusInternalServerError, "成员身份存储失败："+obs.Safe(err.Error()))
	}
}

func writeIdentityErr(w http.ResponseWriter, status int, msg string) {
	writeIdentityJSON(w, status, map[string]string{"error": msg})
}

func writeIdentityJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// ---- project scope ----

const projectsPrefix = "/api/projects/"

// isProjectIdentitiesPath reports whether the escaped path belongs to the
// project-scoped identity subtree: /api/projects/{project}/identities... The
// project segment is matched up to the first "/" after the prefix.
func isProjectIdentitiesPath(escaped string) bool {
	rest := strings.TrimPrefix(escaped, projectsPrefix)
	if rest == escaped {
		return false
	}
	i := strings.Index(rest, "/")
	if i <= 0 {
		return false
	}
	tail := rest[i+1:]
	return tail == "identities" || strings.HasPrefix(tail, "identities/")
}

// serveProjectIdentities mounts /api/projects/{project}/identities... The
// caller (http.go) has already confirmed the path is inside this subtree.
func (s *Server) serveProjectIdentities(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), projectsPrefix)
	// rest = {project}/identities[/{id}[/overlay]]
	parts := strings.SplitN(rest, "/", 3)
	if len(parts) < 2 || parts[1] != "identities" {
		writeIdentityErr(w, http.StatusNotFound, "未知的成员身份接口")
		return
	}
	project, err := url.PathUnescape(parts[0])
	if err != nil || project == "" {
		writeIdentityErr(w, http.StatusBadRequest, "invalid project path")
		return
	}
	// The raw path may carry escaped slashes for the id tail; unescape each
	// remaining segment.
	var tail []string
	if len(parts) == 3 && parts[2] != "" {
		for _, raw := range strings.Split(parts[2], "/") {
			seg, err := url.PathUnescape(raw)
			if err != nil || seg == "" {
				writeIdentityErr(w, http.StatusBadRequest, "invalid identity path")
				return
			}
			tail = append(tail, seg)
		}
	}
	_, admin := p.AdminUser(r.Context())
	writeOp := func() bool {
		if admin {
			return true
		}
		writeIdentityErr(w, http.StatusUnauthorized, "管理认证失败：写入项目成员身份需要已通过认证的管理员凭据")
		return false
	}

	switch len(tail) {
	case 0:
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			view, err := s.ProjectIdentities(project)
			if err != nil {
				writeIdentityFailure(w, err)
				return
			}
			writeIdentityJSON(w, http.StatusOK, view)
		case http.MethodPost:
			if !writeOp() {
				return
			}
			var in p.TeamIdentity
			if err := decodeIdentityBody(w, r, &in, "id"); err != nil {
				writeIdentityFailure(w, err)
				return
			}
			v, err := s.CreateProjectLocalIdentity(project, in)
			if err != nil {
				writeIdentityFailure(w, err)
				return
			}
			writeIdentityJSON(w, http.StatusOK, v)
		default:
			w.Header().Set("Allow", "GET, HEAD, POST")
			writeIdentityErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case 1:
		id := tail[0]
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			identity, overlay, local, err := s.GetProjectIdentity(project, id)
			if err != nil {
				writeIdentityFailure(w, err)
				return
			}
			// The detail read reports the same effective identity the project
			// list resolves (overlay applied: prompt, enabled, model, narrowed
			// tools) so the two views can never disagree. The stored overlay
			// is echoed alongside it as before.
			if !local && overlay != nil {
				identity = resolvedGlobalIdentity(identity, *overlay)
			}
			writeIdentityJSON(w, http.StatusOK, map[string]any{
				"identity": identity, "overlay": overlay, "local": local,
			})
		case http.MethodPut:
			if !writeOp() {
				return
			}
			var in p.TeamIdentity
			if err := decodeIdentityBody(w, r, &in, "id"); err != nil {
				writeIdentityFailure(w, err)
				return
			}
			if in.ID != "" && in.ID != id {
				writeIdentityFailure(w, fmt.Errorf("%w: body id %q does not match target %q", p.ErrIdentityInvalid, in.ID, id))
				return
			}
			v, err := s.UpdateProjectLocalIdentity(project, id, in)
			if err != nil {
				writeIdentityFailure(w, err)
				return
			}
			writeIdentityJSON(w, http.StatusOK, v)
		case http.MethodDelete:
			if !writeOp() {
				return
			}
			if err := s.DeleteProjectLocalIdentity(project, id); err != nil {
				writeIdentityFailure(w, err)
				return
			}
			writeIdentityJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
			writeIdentityErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case 2:
		if tail[1] != "overlay" {
			writeIdentityErr(w, http.StatusNotFound, "未知的成员身份接口")
			return
		}
		id := tail[0]
		switch r.Method {
		case http.MethodPut:
			if !writeOp() {
				return
			}
			var o p.IdentityOverlay
			if err := decodeOverlayBody(w, r, &o); err != nil {
				writeIdentityFailure(w, err)
				return
			}
			v, err := s.SetProjectOverlay(project, id, o)
			if err != nil {
				writeIdentityFailure(w, err)
				return
			}
			writeIdentityJSON(w, http.StatusOK, v)
		case http.MethodDelete:
			if !writeOp() {
				return
			}
			if err := s.DeleteProjectOverlay(project, id); err != nil {
				writeIdentityFailure(w, err)
				return
			}
			writeIdentityJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
		default:
			w.Header().Set("Allow", "PUT, DELETE")
			writeIdentityErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	default:
		writeIdentityErr(w, http.StatusNotFound, "未知的成员身份接口")
	}
}
