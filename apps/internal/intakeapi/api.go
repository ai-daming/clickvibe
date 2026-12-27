// Package intakeapi exposes a small authenticated HTTP callback API over a
// project's intake facade plus the matching client. It depends only on the
// standard library and shared protocol types.
package intakeapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Prefix is the path prefix of every intake endpoint.
const Prefix = "/api/v1/intake/"

const (
	authHeader  = "Bearer "
	scopeHeader = "X-Intake-Scope"
	maxBody     = 50 << 20 // 50MiB, covers material uploads
	callTimeout = 30 * time.Second
)

// The registry talks to this slice of the desk facade only.
type intakeDesk interface {
	IntakeSource(context.Context, string) (p.Source, error)
}

// createRequest is shared by the client and the server.
type createRequest struct {
	Project   string `json:"project"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	RequestID string `json:"request_id"`
}

// sourceRequest is shared by the client and the server.
type sourceRequest struct {
	Project string `json:"project"`
	Op      string `json:"op"`
	Query   string `json:"query,omitempty"`
	Path    string `json:"path,omitempty"`
	Filter  string `json:"filter,omitempty"`
	Start   int    `json:"start,omitempty"`
}

type session struct {
	project  string
	desk     p.Desk
	create   func(context.Context, string, string, string) (p.Issue, error)
	material func(string) ([]byte, error)
	// archiveToken/archiveScope are the trusted original conversation
	// binding of this round, set by the Connector; never supplied by Intake.
	archiveToken string
	archiveScope *p.IntakeScope
	// Desk (#955): deskClosure is the Connector's own trusted closure
	// credential for this round, set at registration and never taken from a
	// request body; empty keeps the desk endpoints disabled. deskRecord and
	// deskGuard are the Connector's durable-association hooks: record
	// persists the confirmed item→issue facts, guard refuses a release when
	// an association was not durably recorded (a save failure can never
	// become a release).
	deskClosure  string
	deskSeries   string
	deskSubmitOK bool
	deskRecord   DeskRecordFunc
	deskGuard    DeskGuardFunc
	deskOpen     DeskOpenFunc
	// deskKnownRev is the Connector's durable current revision read at
	// registration. It is provenance only — the Server stays the single
	// authoritative revision — but a submit strictly older than it is
	// definitively superseded and is refused locally before any Server
	// call; the identical replay of the current revision stays possible.
	deskKnownRev p.DeskRevision

	snapOnce sync.Once
	snap     p.Source
	snapErr  error
}

func (s *session) snapshot(ctx context.Context) (p.Source, error) {
	sd, ok := s.desk.(intakeDesk)
	if !ok {
		return nil, errors.New("intake: source unavailable")
	}
	s.snapOnce.Do(func() {
		s.snap, s.snapErr = sd.IntakeSource(ctx, s.project)
	})
	return s.snap, s.snapErr
}

// Registry is the http.Handler serving intake callbacks for registered
// sessions. Zero value is not usable; use NewRegistry.
type Registry struct {
	token    string
	mu       sync.RWMutex
	sessions map[string]*session
	// Private intake archive (#641): the shared Server archive store plus one
	// resolver per Connector engine from a persisted archive token to its
	// trusted original scope. The authenticating CV_INTAKE_TOKEN is shared by
	// Server and Intake; the scope is never taken from the request body.
	archive          p.IntakeArchive
	archiveResolvers []archiveResolver
}

// NewRegistry returns a registry protected by token. An empty token is disabled.
func NewRegistry(token string) *Registry {
	if token == "" {
		return nil
	}
	return &Registry{token: token, sessions: map[string]*session{}}
}

// Register adds one project-scoped session and returns its scope plus a
// release function that invalidates the scope immediately.
func (r *Registry) Register(project string, desk p.Desk, create func(context.Context, string, string, string) (p.Issue, error), material func(string) ([]byte, error)) (string, func()) {
	return r.RegisterScoped(project, desk, create, material, "", nil)
}

// RegisterScoped is Register with the round's trusted original-conversation
// archive binding. Callers outside Connector use Register; the archive
// binding is what lets the archive endpoints attribute Intake-written calls
// and original bytes to exactly one private conversation while the round is
// active (the durable archive token covers resends after a restart too).
func (r *Registry) RegisterScoped(project string, desk p.Desk, create func(context.Context, string, string, string) (p.Issue, error), material func(string) ([]byte, error), archiveToken string, archiveScope *p.IntakeScope) (string, func()) {
	return r.RegisterDesk(project, desk, DeskOptions{ArchiveToken: archiveToken, ArchiveScope: archiveScope, Create: create, Material: material})
}

type archiveResolver func(string) (p.IntakeScope, bool)

// BindArchive registers one engine of this Server. Web and all socket
// groups share the Server archive but each owns an independent set of
// persisted conversation tokens. Registration lasts for the Registry's
// lifetime, including after a round's callback session is released.
func (r *Registry) BindArchive(store p.IntakeArchive, resolver func(string) (p.IntakeScope, bool)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.archive = store
	if resolver != nil {
		r.archiveResolvers = append(r.archiveResolvers, resolver)
	}
	r.mu.Unlock()
}

func writeErr(w http.ResponseWriter, code int) {
	http.Error(w, "intake: request failed", code)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// decodeStrict parses one JSON body of at most limit bytes, rejecting
// unknown fields and any trailing content.
func decodeStrict(w http.ResponseWriter, req *http.Request, limit int64, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("intake: trailing content")
	}
	return nil
}

func (r *Registry) lookup(req *http.Request) *session {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sessions[req.Header.Get(scopeHeader)]
}

func constTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (r *Registry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	rest, ok := strings.CutPrefix(req.URL.Path, Prefix)
	if !ok {
		writeErr(w, http.StatusNotFound)
		return
	}
	tok, ok := strings.CutPrefix(req.Header.Get("Authorization"), authHeader)
	if r == nil || r.token == "" || !ok || !constTimeEqual(tok, r.token) {
		writeErr(w, http.StatusUnauthorized)
		return
	}

	// Archive writes/reads use the shared private archive contract and
	// resolve their trusted conversation scope without trusting the request
	// body. They are dispatched before the ordinary callback body decoding.
	if rest == "archive" || strings.HasPrefix(rest, "archive/") {
		r.serveArchive(w, req, rest)
		return
	}

	// Read the body before resolving the scope so a slow request cannot
	// keep a released scope alive.
	var createIn createRequest
	var sourceIn sourceRequest
	var deskSubmitIn deskSubmitRequest
	var deskPrepareIn deskPrepareRequest
	var deskReleaseIn deskReleaseRequest
	switch rest {
	case "projects", "items", "item", "material":
		if req.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed)
			return
		}
	case "create", "source", "desk-submit", "desk-prepare", "desk-release":
		if req.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed)
			return
		}
		var in any
		switch rest {
		case "create":
			in = &createIn
		case "source":
			in = &sourceIn
		case "desk-submit":
			in = &deskSubmitIn
		case "desk-prepare":
			in = &deskPrepareIn
		default:
			in = &deskReleaseIn
		}
		if err := decodeStrict(w, req, 1<<20, in); err != nil {
			writeErr(w, http.StatusBadRequest)
			return
		}
	default:
		writeErr(w, http.StatusNotFound)
		return
	}

	ctx, cancel := context.WithTimeout(req.Context(), callTimeout)
	defer cancel()
	sess := r.lookup(req)
	if sess == nil {
		writeErr(w, http.StatusForbidden)
		return
	}

	switch rest {
	case "desk-submit", "desk-prepare", "desk-release":
		r.serveDesk(w, ctx, rest, sess, deskSubmitIn, deskPrepareIn, deskReleaseIn)
		return
	case "projects":
		writeJSON(w, map[string][]string{"projects": sess.desk.Projects()})
	case "items":
		q := req.URL.Query()
		if q.Get("project") != sess.project {
			writeErr(w, http.StatusBadRequest)
			return
		}
		items, err := sess.desk.Items(ctx, sess.project)
		if err != nil {
			writeErr(w, http.StatusBadGateway)
			return
		}
		out := make([]p.Item, len(items))
		copy(out, items)
		for i := range out {
			out[i].Detail = ""
		}
		writeJSON(w, map[string][]p.Item{"items": out})
	case "item":
		q := req.URL.Query()
		if q.Get("project") != sess.project {
			writeErr(w, http.StatusBadRequest)
			return
		}
		// The single-issue read keeps Detail: post-filing discussion (#952)
		// answers delivery, testing and deployment questions from this one
		// issue's execution detail, and the bounded clipping happens at the
		// rendering layer inside Intake, not by deleting the field here.
		issue := q.Get("issue")
		it, err := sess.desk.Item(ctx, sess.project, issue)
		if err != nil {
			writeErr(w, http.StatusBadGateway)
			return
		}
		resp := itemResponse{Item: it}
		if er, ok := sess.desk.(issueEvidenceReader); ok {
			raw, e := er.IntakeIssueEvidence(ctx, sess.project, issue)
			if e != nil || len(raw) == 0 || !json.Valid(raw) {
				resp.Evidence = evidenceUnavailableGap
			} else {
				resp.Evidence = raw
			}
		}
		writeJSON(w, resp)
	case "create":
		if ctx.Err() != nil ||
			createIn.Project != sess.project ||
			strings.TrimSpace(createIn.RequestID) == "" ||
			dialog.ValidateIssueDraft(createIn.Title, createIn.Body) != nil {
			writeErr(w, http.StatusBadRequest)
			return
		}
		if sess.create == nil {
			writeErr(w, http.StatusBadGateway)
			return
		}
		iss, err := sess.create(ctx, createIn.Title, createIn.Body, createIn.RequestID)
		if err != nil {
			writeErr(w, http.StatusBadGateway)
			return
		}
		writeJSON(w, iss)
	case "material":
		if sess.material == nil {
			writeErr(w, http.StatusBadRequest)
			return
		}
		data, err := sess.material(req.URL.Query().Get("id"))
		if err != nil {
			writeErr(w, http.StatusBadGateway)
			return
		}
		w.Write(data)
	case "source":
		if sourceIn.Project != sess.project {
			writeErr(w, http.StatusBadRequest)
			return
		}
		src, err := sess.snapshot(ctx)
		if err != nil {
			writeErr(w, http.StatusBadGateway)
			return
		}
		var out string
		switch sourceIn.Op {
		case "open": // snapshot only; no file access
		case "files":
			out, err = src.Files(ctx, sourceIn.Filter)
		case "search":
			out, err = src.Search(ctx, sourceIn.Query)
		case "read":
			out, err = src.Read(ctx, sourceIn.Path, sourceIn.Start)
		default:
			writeErr(w, http.StatusBadRequest)
			return
		}
		if err != nil {
			writeErr(w, http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]string{"text": out})
	}
}
