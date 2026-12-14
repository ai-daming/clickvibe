package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intake"
)

func (s *server) materialScope(w http.ResponseWriter, r *http.Request, owner string, bearer bool) (intake.MaterialScope, bool) {
	if !bearer {
		return intake.MaterialScope{Owner: owner}, true
	}
	q := r.URL.Query()
	connector, conversation, requester := q.Get("connector"), q.Get("conversation"), q.Get("requester")
	if connector == "" || conversation == "" || requester == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "trusted channel requires connector, conversation and requester")
		return intake.MaterialScope{}, false
	}
	return intake.MaterialScope{Origin: intake.Origin{Connector: connector, Conversation: conversation, Requester: requester}}, true
}

func materialOperationKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || keys[0] == "" || len(keys[0]) > 256 {
		writeError(w, http.StatusBadRequest, "invalid_request", "a single Idempotency-Key header is required")
		return "", false
	}
	return keys[0], true
}

func readMaterialBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, intake.MaxMaterialBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request", "material body exceeds the size limit")
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "material body could not be read completely")
		return nil, false
	}
	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "material body is required within the size limit")
		return nil, false
	}
	return data, true
}

func (s *server) handleUploadIntakeMaterial(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if bearer && q.Get("create_key") != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "trusted channel upload takes connector, conversation and requester instead of create_key")
		return
	}
	operationID, ok := materialOperationKey(w, r)
	if !ok {
		return
	}
	data, ok := readMaterialBody(w, r)
	if !ok {
		return
	}
	scope, ok := s.materialScope(w, r, owner, bearer)
	if !ok {
		return
	}
	view, err := svc.UploadMaterial(r.Context(), scope, "", intake.MaterialUpload{
		Name: q.Get("name"), ContentType: r.Header.Get("Content-Type"), ParentID: q.Get("parent_id"),
		OperationID: operationID, CreateKey: q.Get("create_key"), Repo: strings.TrimSpace(q.Get("repo")), Data: data,
	})
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *server) handleIntakeMaterialOperation(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	view, ok := s.materialOperationView(w, r, svc, owner, bearer, "")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *server) materialOperationView(w http.ResponseWriter, r *http.Request, svc *intake.Service, owner string, bearer bool, sessionID string) (intake.MaterialView, bool) {
	q := r.URL.Query()
	operationID := q.Get("operation_id")
	if operationID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "operation_id query is required")
		return intake.MaterialView{}, false
	}
	repo := strings.TrimSpace(q.Get("repo"))
	if repo == "" && sessionID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "repo query is required")
		return intake.MaterialView{}, false
	}
	var scope intake.MaterialScope
	var createKey string
	if bearer {
		createKey = ""
		scopeOK := false
		scope, scopeOK = s.materialScope(w, r, owner, bearer)
		if !scopeOK {
			return intake.MaterialView{}, false
		}
	} else {
		createKey = q.Get("create_key")
		if createKey == "" && sessionID == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "web operation lookup requires the create key")
			return intake.MaterialView{}, false
		}
		scope = intake.MaterialScope{Owner: owner}
	}
	view, err := svc.MaterialOperation(r.Context(), scope, sessionID, repo, createKey, operationID)
	if err != nil {
		s.writeIntakeError(w, err)
		return intake.MaterialView{}, false
	}
	return view, true
}

func (s *server) handleUploadSessionMaterial(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	if r.URL.Query().Get("create_key") != "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "session upload takes no create_key")
		return
	}
	operationID, ok := materialOperationKey(w, r)
	if !ok {
		return
	}
	data, ok := readMaterialBody(w, r)
	if !ok {
		return
	}
	scope, ok := s.materialScope(w, r, owner, bearer)
	if !ok {
		return
	}
	view, err := svc.UploadMaterial(r.Context(), scope, r.PathValue("id"), intake.MaterialUpload{
		Name: r.URL.Query().Get("name"), ContentType: r.Header.Get("Content-Type"),
		ParentID: r.URL.Query().Get("parent_id"), OperationID: operationID, Data: data,
	})
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *server) handleListSessionMaterials(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	scope, ok := s.materialScope(w, r, owner, bearer)
	if !ok {
		return
	}
	sessionID := r.PathValue("id")
	if r.URL.Query().Get("operation_id") != "" {
		view, ok := s.materialOperationView(w, r, svc, owner, bearer, sessionID)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, view)
		return
	}
	materials, err := svc.ListMaterials(r.Context(), scope, sessionID)
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	if materials == nil {
		materials = []intake.MaterialView{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"materials": materials})
}

func (s *server) handleGetSessionMaterial(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	scope, ok := s.materialScope(w, r, owner, bearer)
	if !ok {
		return
	}
	view, err := svc.MaterialInfo(r.Context(), scope, r.PathValue("id"), r.PathValue("mid"))
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func contentDispositionName(name string) string {
	cleaned := strings.Map(func(ch rune) rune {
		if ch == '"' || ch == '\\' || ch == '%' || unicode.IsControl(ch) {
			return '_'
		}
		return ch
	}, name)
	if cleaned == "" {
		cleaned = "material"
	}
	return cleaned
}

func (s *server) handleGetSessionMaterialContent(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	scope, ok := s.materialScope(w, r, owner, bearer)
	if !ok {
		return
	}
	view, data, err := svc.ReadMaterial(r.Context(), scope, r.PathValue("id"), r.PathValue("mid"))
	if err != nil {
		if errors.Is(err, intake.ErrMaterialDigest) {
			writeError(w, http.StatusInternalServerError, "internal_error", "material content failed verification")
			return
		}
		s.writeIntakeError(w, err)
		return
	}
	contentType := view.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", contentDisposition(view.Name))
	http.ServeContent(w, r, view.Name, time.Time{}, bytes.NewReader(data))
}

func contentDisposition(name string) string {
	fallback := contentDispositionName(name)
	if utf8.RuneCountInString(name) == len(name) && !strings.ContainsAny(name, "\"\\%") {
		return "attachment; filename=" + strconv.Quote(fallback)
	}
	return "attachment; filename=" + strconv.Quote(fallback) + "; filename*=UTF-8''" + url.PathEscape(name)
}
