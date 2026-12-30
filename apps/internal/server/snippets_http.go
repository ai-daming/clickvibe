package server

// #1080: the HTTP management API of the global prompt snippet library.
// The storage, validation and seeding live in snippets.go; this file maps
// the library capability onto /api/snippets behind the Server console gate.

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

// serveSnippets is the management API entry behind the Server console gate.
//
// Routing (all under the console credentials, JSON responses):
//
//	GET    /api/snippets                    list the global library
//	POST   /api/snippets                    create {id,name,description,tags,body}
//	GET    /api/snippets/{id}               read one snippet
//	PUT    /api/snippets/{id}               replace one snippet's fields
//	DELETE /api/snippets/{id}               delete one snippet
//	GET    /api/snippets/{id}/references    current identity references
//
// Reads require the console gate; writes additionally require the verified
// admin stamp the Server stamped on the request context, so an ordinary
// visitor of the open console is refused with 401 and a wrong method is
// refused with 405 and a set Allow header.
func (s *Server) serveSnippets(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/snippets")
	path = strings.TrimPrefix(path, "/")
	var segs []string
	if path != "" {
		for _, raw := range strings.Split(path, "/") {
			id, err := url.PathUnescape(raw)
			if err != nil || id == "" {
				writeSnippetErr(w, http.StatusBadRequest, "invalid snippet path")
				return
			}
			segs = append(segs, id)
		}
	}
	_, admin := p.AdminUser(r.Context())

	switch len(segs) {
	case 0:
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.snippetsList(w)
		case http.MethodPost:
			if !admin {
				writeSnippetErr(w, http.StatusUnauthorized, "管理认证失败：写入规范片段需要已通过认证的管理员凭据")
				return
			}
			s.snippetsCreate(w, r)
		default:
			w.Header().Set("Allow", "GET, HEAD, POST")
			writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case 1:
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.snippetsGet(w, segs[0])
		case http.MethodPut:
			if !admin {
				writeSnippetErr(w, http.StatusUnauthorized, "管理认证失败：更新规范片段需要已通过认证的管理员凭据")
				return
			}
			s.snippetsUpdate(w, r, segs[0])
		case http.MethodDelete:
			if !admin {
				writeSnippetErr(w, http.StatusUnauthorized, "管理认证失败：删除规范片段需要已通过认证的管理员凭据")
				return
			}
			s.snippetsDelete(w, segs[0])
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
			writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	case 2:
		if segs[1] == "references" {
			switch r.Method {
			case http.MethodGet, http.MethodHead:
				s.snippetsReferences(w, segs[0])
			default:
				w.Header().Set("Allow", "GET, HEAD")
				writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
			}
			return
		}
		writeSnippetErr(w, http.StatusNotFound, "未知的规范片段接口")
	default:
		writeSnippetErr(w, http.StatusNotFound, "未知的规范片段接口")
	}
}

func (s *Server) snippetsList(w http.ResponseWriter) {
	list, err := s.ListSnippets()
	if err != nil {
		writeSnippetErr(w, http.StatusInternalServerError, obs.HTTPError(w, err.Error()))
		return
	}
	writeSnippetJSON(w, http.StatusOK, map[string]any{"snippets": list})
}

func (s *Server) snippetsGet(w http.ResponseWriter, id string) {
	v, err := s.GetSnippet(id)
	if err != nil {
		writeSnippetFailure(w, err)
		return
	}
	writeSnippetJSON(w, http.StatusOK, v)
}

func (s *Server) snippetsCreate(w http.ResponseWriter, r *http.Request) {
	var req snippetWriteBody
	if err := decodeSnippetBody(w, r, &req); err != nil {
		writeSnippetFailure(w, err)
		return
	}
	v, err := s.CreateSnippet(req.ID, req.input())
	if err != nil {
		writeSnippetFailure(w, err)
		return
	}
	writeSnippetJSON(w, http.StatusOK, v)
}

func (s *Server) snippetsUpdate(w http.ResponseWriter, r *http.Request, id string) {
	var req snippetWriteBody
	if err := decodeSnippetBody(w, r, &req); err != nil {
		writeSnippetFailure(w, err)
		return
	}
	// The ID is the request target, never the body: an update body that
	// names a different id is refused instead of writing the wrong item.
	if req.ID != "" && req.ID != id {
		writeSnippetFailure(w, fmt.Errorf("%w: body id %q does not match target %q", p.ErrSnippetInvalid, req.ID, id))
		return
	}
	v, err := s.UpdateSnippet(id, req.input())
	if err != nil {
		writeSnippetFailure(w, err)
		return
	}
	writeSnippetJSON(w, http.StatusOK, v)
}

func (s *Server) snippetsDelete(w http.ResponseWriter, id string) {
	if err := s.DeleteSnippet(id); err != nil {
		writeSnippetFailure(w, err)
		return
	}
	writeSnippetJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) snippetsReferences(w http.ResponseWriter, id string) {
	refs, err := s.SnippetReferences(id)
	if err != nil {
		writeSnippetFailure(w, err)
		return
	}
	writeSnippetJSON(w, http.StatusOK, refs)
}

// snippetWriteBody is the JSON body of a create or update. An unknown field
// is refused rather than silently ignored; a create reads ID from the body,
// an update must leave it empty or matching the URL target.
type snippetWriteBody struct {
	ID          string   `json:"id,omitempty"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Body        string   `json:"body"`
}

func (b snippetWriteBody) input() p.SnippetInput {
	return p.SnippetInput{Name: b.Name, Description: b.Description, Tags: b.Tags, Body: b.Body}
}

// decodeSnippetBody reads exactly one JSON object with no unknown fields and
// no trailing content, bounded by snippetMaxBody. A failure is a 400.
func decodeSnippetBody(w http.ResponseWriter, r *http.Request, dst *snippetWriteBody) error {
	body := http.MaxBytesReader(w, r.Body, snippetMaxBody)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: invalid request body: %v", p.ErrSnippetInvalid, obs.Safe(err.Error()))
	}
	if dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%w: trailing content after request body", p.ErrSnippetInvalid)
	}
	return nil
}

// writeSnippetFailure maps the library's sentinel errors to HTTP statuses.
// Everything else is an internal failure with a bounded, redacted cause.
//
// ErrSnippetReferenced wraps p.ErrSnippetInvalid so a library caller that
// only knows the protocol sentinel still recognizes the refusal, which means
// the conflict case must be matched first: a referenced snippet is 409, not
// the 400 that the wrapped sentinel would otherwise produce.
func writeSnippetFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrSnippetReferenced):
		writeSnippetErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, p.ErrSnippetInvalid):
		writeSnippetErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, p.ErrSnippetExists):
		writeSnippetErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, p.ErrSnippetNotFound):
		writeSnippetErr(w, http.StatusNotFound, err.Error())
	default:
		writeSnippetErr(w, http.StatusInternalServerError, "规范片段存储失败："+err.Error())
	}
}

func writeSnippetErr(w http.ResponseWriter, status int, msg string) {
	writeSnippetJSON(w, status, map[string]string{"error": msg})
}

func writeSnippetJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
