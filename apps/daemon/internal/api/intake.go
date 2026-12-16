package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intake"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

// requireIntake gates intake handlers on wiring the intake service. A nil
// service means intake is not configured; never dereference it.
func (s *server) requireIntake(w http.ResponseWriter) *intake.Service {
	w.Header().Set("Cache-Control", "no-store")
	if s.opts.Intake == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "intake service is not configured")
		return nil
	}
	return s.opts.Intake
}

// intakeCaller resolves the authenticated caller. An explicit valid bearer
// token is a trusted channel with an empty owner; a cookie request must carry
// a server-verified admin identity.
func (s *server) intakeCaller(w http.ResponseWriter, r *http.Request) (owner string, bearer bool, ok bool) {
	if _, explicit := bearerAuth(r); explicit {
		return "", true, true
	}
	if id, verified := webauth.VerifiedAdmin(r.Context()); verified {
		return "web:" + strconv.FormatInt(id, 10), false, true
	}
	writeError(w, http.StatusForbidden, "forbidden", "verified web identity or bearer token required")
	return "", false, false
}

// writeIntakeError maps intake validation failures to a generic 400 and
// defers all other errors to mapError, preserving conflicts and 404s.
func (s *server) writeIntakeError(w http.ResponseWriter, err error) {
	if errors.Is(err, intake.ErrInvalid) {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid request")
		return
	}
	if errors.Is(err, intake.ErrReconcileLookup) {
		writeError(w, http.StatusBadGateway, "intake_lookup_failed", err.Error())
		return
	}
	s.mapError(w, err)
}

// decodeIntakeJSON strictly decodes a size-bounded JSON body.
func decodeIntakeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, intake.MaxJSONBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request", "unexpected trailing data")
		return false
	}
	return true
}

func (s *server) handleCreateIntake(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	var req intake.Create
	if !decodeIntakeJSON(w, r, &req) {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if bearer {
		if req.Origin == nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "origin is required for trusted-channel create")
			return
		}
	} else {
		if req.Origin != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "web caller may not set origin")
			return
		}
		if key == "" || len(r.Header.Values("Idempotency-Key")) != 1 {
			writeError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key header is required")
			return
		}
		if channelOnlyInput(req.Input) {
			writeError(w, http.StatusBadRequest, "invalid_request", "web caller may not set actor, sent_at, delivery or channel-bound inputs")
			return
		}
	}
	sess, err := svc.Start(r.Context(), owner, key, req)
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *server) handleListIntakes(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	connector := q.Get("connector")
	conversation := q.Get("conversation")
	active, _ := strconv.ParseBool(q.Get("active"))
	if bearer && connector == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "connector query is required for trusted-channel list")
		return
	}
	sessions, err := svc.List(r.Context(), owner, connector, conversation, active)
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	if sessions == nil {
		sessions = []intake.Session{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"intakes": sessions})
}

func (s *server) handleGetIntake(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, _, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	sess, err := svc.Get(r.Context(), owner, r.PathValue("id"))
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *server) handleAddIntakeInput(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	owner, bearer, ok := s.intakeCaller(w, r)
	if !ok {
		return
	}
	var input intake.Input
	if !decodeIntakeJSON(w, r, &input) {
		return
	}
	if !bearer {
		if channelOnlyInput(input) {
			writeError(w, http.StatusBadRequest, "invalid_request", "web caller may not set actor, sent_at, delivery or channel-bound inputs")
			return
		}
	}
	sess, err := svc.Add(r.Context(), owner, r.PathValue("id"), input)
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func channelOnlyInput(input intake.Input) bool {
	return input.Actor != "" || input.MentionsOthers || input.SentAt != 0 || input.DeliveryID != "" || input.DeliveredMessageID != "" || input.ArtifactID != "" || input.DeliveryState != "" ||
		input.Kind == "artifact_receipt" || input.Kind == "delivered" || input.Kind == "bound" || input.Kind == "binding_conflict"
}

func (s *server) handleIntakePending(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	if _, explicit := bearerAuth(r); !explicit {
		writeError(w, http.StatusForbidden, "forbidden", "trusted channel only")
		return
	}
	repo := r.URL.Query().Get("repo")
	issueKey := r.URL.Query().Get("issue_key")
	if repo == "" || issueKey == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "repo and issue_key are required")
		return
	}
	pending, err := svc.Pending(r.Context(), repo, issueKey)
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": pending})
}

func (s *server) handleReconcileIntake(w http.ResponseWriter, r *http.Request) {
	svc := s.requireIntake(w)
	if svc == nil {
		return
	}
	if _, explicit := bearerAuth(r); !explicit {
		writeError(w, http.StatusForbidden, "forbidden", "daemon operator bearer token required")
		return
	}
	var decision intake.Reconciliation
	if !decodeIntakeJSON(w, r, &decision) {
		return
	}
	sess, err := svc.Reconcile(r.Context(), r.PathValue("id"), decision)
	if err != nil {
		s.writeIntakeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}
