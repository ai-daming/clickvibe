package intakeapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Private intake archive endpoints (#641). These extend the existing
// authenticated intake callback prefix with the write/read capability over
// the Server's shared private archive. Authentication is still the shared
// CV_INTAKE_TOKEN; the conversation scope is resolved from the Connector's
// trusted binding (an active Registry round or the persisted conversation
// archive token carried in X-Intake-Archive), and a record's self-reported
// Scope must match it exactly.

const (
	// ArchiveBodyLimit is the shared archive record body bound. It is
	// exported so the Intake caller can enforce it locally: a record that
	// exceeds it fails at the caller instead of drawing the archive
	// endpoint's uniform decode-failure 400, which is reserved for the
	// definitive old-peer strict-decode rejection of the selection field.
	ArchiveBodyLimit = 128 << 20
	archiveBodyLimit = ArchiveBodyLimit
	archiveUploadMax = 128 << 20
)

// trustedArchiveScope resolves the original conversation scope of an archive
// call. The request can present the durable conversation archive token
// (X-Intake-Archive) issued by the Connector and/or an active round callback
// scope (X-Intake-Scope) whose Registry session bound the same scope. There
// is no path that trusts a self-reported scope from the request body.
func (r *Registry) trustedArchiveScope(req *http.Request, resolvers []archiveResolver) (p.IntakeScope, bool) {
	var scope p.IntakeScope
	have := false
	tok := strings.TrimSpace(req.Header.Get(archiveHeader))
	if tok != "" {
		for _, resolve := range resolvers {
			s, ok := resolve(tok)
			if !ok {
				continue
			}
			if have && scope != s {
				// Never let registration order decide an ambiguous identity.
				return p.IntakeScope{}, false
			}
			scope, have = s, true
		}
		if !have {
			return p.IntakeScope{}, false
		}
	}
	if scopeID := req.Header.Get(scopeHeader); scopeID != "" {
		r.mu.RLock()
		sess := r.sessions[scopeID]
		r.mu.RUnlock()
		if sess != nil && sess.archiveScope != nil {
			if have && scope != *sess.archiveScope {
				return p.IntakeScope{}, false
			}
			if !have {
				scope, have = *sess.archiveScope, true
			}
		} else if !have {
			// An unknown/released callback scope alone can never authorize
			// archive access; only the durable archive token survives a
			// restart.
			return p.IntakeScope{}, false
		}
	}
	if !have || scope.Valid() != nil {
		return p.IntakeScope{}, false
	}
	return scope, true
}

func archiveStatus(err error) int {
	switch {
	case errors.Is(err, p.ErrIntakeScope), errors.Is(err, p.ErrIntakeRecord):
		return http.StatusBadRequest
	case errors.Is(err, p.ErrIntakeForbidden):
		return http.StatusForbidden
	case errors.Is(err, p.ErrIntakeKeyConflict):
		return http.StatusConflict
	case errors.Is(err, p.ErrIntakeAttachmentMissing):
		return http.StatusNotFound
	default:
		return http.StatusBadGateway
	}
}

func writeArchiveJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func (r *Registry) serveArchive(w http.ResponseWriter, req *http.Request, rest string) {
	// Snapshot the append-only list with its store. Never hold the Registry
	// lock while calling resolvers, which acquire individual engine locks.
	r.mu.RLock()
	store, resolvers := r.archive, r.archiveResolvers
	r.mu.RUnlock()
	scope, ok := r.trustedArchiveScope(req, resolvers)
	if !ok || store == nil {
		writeErr(w, http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), callTimeout*2)
	defer cancel()
	switch rest {
	case "archive":
		if req.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed)
			return
		}
		var rec p.IntakeRecord
		if err := decodeStrict(w, req, archiveBodyLimit, &rec); err != nil {
			writeErr(w, http.StatusBadRequest)
			return
		}
		if rec.Scope != scope {
			writeErr(w, http.StatusForbidden)
			return
		}
		if err := store.ArchiveIntake(ctx, rec); err != nil {
			writeErr(w, archiveStatus(err))
			return
		}
		writeArchiveJSON(w, map[string]any{"ok": true})
	case "archive/attachment":
		switch req.Method {
		case http.MethodPost:
			q := req.URL.Query()
			key := q.Get("key")
			if key == "" {
				writeErr(w, http.StatusBadRequest)
				return
			}
			meta := p.IntakeAttachmentMeta{Name: q.Get("name"), ContentType: q.Get("content_type")}
			body := http.MaxBytesReader(w, req.Body, archiveUploadMax)
			att, err := store.ArchiveIntakeAttachment(ctx, scope, key, meta, body)
			if err != nil {
				writeErr(w, archiveStatus(err))
				return
			}
			writeArchiveJSON(w, att)
		case http.MethodGet:
			digest := req.URL.Query().Get("digest")
			data, err := store.IntakeAttachment(ctx, scope, digest)
			if err != nil {
				writeErr(w, archiveStatus(err))
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
		default:
			writeErr(w, http.StatusMethodNotAllowed)
		}
	case "archive/records":
		if req.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed)
			return
		}
		q := req.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				writeErr(w, http.StatusBadRequest)
				return
			}
			limit = n
		}
		filter := p.IntakeArchiveFilter{Scope: scope, Kind: q.Get("kind"), Limit: limit, After: q.Get("after")}
		if v := q.Get("from_seq"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				writeErr(w, http.StatusBadRequest)
				return
			}
			filter.FromSeq = n
		}
		rows, err := store.IntakeRecords(ctx, filter)
		if err != nil {
			writeErr(w, archiveStatus(err))
			return
		}
		if rows == nil {
			rows = []p.IntakeRecord{}
		}
		writeArchiveJSON(w, map[string]any{"records": rows})
	default:
		writeErr(w, http.StatusNotFound)
	}
}
