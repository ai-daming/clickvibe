package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/maintenance"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

var maintenanceKey = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

type maintenanceIssue struct {
	Number      int    `json:"issue_number"`
	URL         string `json:"issue_url"`
	Title       string `json:"title"`
	ScanWarning string `json:"scan_warning,omitempty"`
}

func (s *server) handleMaintenancePlaybooks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"playbooks": maintenance.List()})
}

func (s *server) handleMaintenancePreview(w http.ResponseWriter, r *http.Request) {
	body, ok := readMaintenanceBody(w, r)
	if !ok {
		return
	}
	_, _, draft, ok := s.maintenanceDraft(w, r.Context(), body)
	if ok {
		writeJSON(w, http.StatusOK, draft)
	}
}

func (s *server) handleMaintenanceCreate(w http.ResponseWriter, r *http.Request) {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 || !maintenanceKey.MatchString(keys[0]) {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key",
			"send exactly one Idempotency-Key containing 1 to 128 ASCII letters, digits, dots, underscores, hyphens or colons")
		return
	}
	body, ok := readMaintenanceBody(w, r)
	if !ok {
		return
	}

	// Consult the journal before checking current configuration so completed
	// requests can still replay after their repository settings have changed.
	identity := requestIdentityFor(r, body)
	if result, found, err := s.lookupJournalCommitted(r.Context(), identity); s.respondMaintenanceReplay(w, result, found, err) {
		return
	}
	repo, input, draft, ok := s.maintenanceDraft(w, r.Context(), body)
	if !ok {
		return
	}
	if s.opts.CreateIssue == nil {
		writeError(w, http.StatusServiceUnavailable, "issue_creation_unavailable", "GitHub issue creation is unavailable")
		return
	}
	// Recheck and commit the reservation before invoking GitHub. Holding a
	// transaction across the call would block the Store's only connection.
	if result, found, err := s.reserveJournal(r.Context(), identity); s.respondMaintenanceReplay(w, result, found, err) {
		return
	}
	issue, err := s.opts.CreateIssue(r.Context(), repo, draft.Title, draft.Body)
	result := s.maintenanceResult(repo, input, draft, issue, err)
	if err := s.finalizeJournal(r.Context(), identity, result); err != nil {
		// Retain the actual remote result for this caller. A failed journal
		// commit can leave the durable reservation pending.
		w.Header().Set("Idempotency-Status", "unconfirmed")
	}
	writeIdempotentResult(w, r.Method, result, false)
}

func (s *server) respondMaintenanceReplay(w http.ResponseWriter, result writeResult, found bool, err error) bool {
	switch {
	case errors.Is(err, errIdempotencyPending):
		writeError(w, http.StatusConflict, "idempotency_key_pending",
			"GitHub issue creation is in progress or its outcome is unconfirmed. Check GitHub before attempting any new creation.")
	case errors.Is(err, errIdempotencyMismatch):
		s.mapError(w, err)
	case err != nil:
		writeError(w, http.StatusInternalServerError, "idempotency_journal_unavailable",
			"Could not confirm or reserve the GitHub issue creation record. Check GitHub before attempting any new creation.")
	case found:
		writeIdempotentResult(w, http.MethodPost, result, true)
	default:
		return false
	}
	return true
}

func readMaintenanceBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := readBody(w, r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body must be at most 1048576 bytes")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_json", "could not read the JSON request body")
		}
		return nil, false
	}
	return body, true
}

func (s *server) maintenanceDraft(w http.ResponseWriter, ctx context.Context, body []byte) (config.Repo, maintenance.Request, maintenance.Draft, bool) {
	// Raw option fields distinguish an omitted list from an explicit null.
	var input *struct {
		maintenance.Request
		NonGoals         json.RawMessage `json:"non_goals"`
		ExtraConstraints json.RawMessage `json:"extra_constraints"`
	}
	var repo config.Repo
	var request maintenance.Request
	var draft maintenance.Draft
	if !utf8.Valid(body) || !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid UTF-8 JSON")
		return repo, request, draft, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input == nil {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"send a JSON object with repo, playbook_id, target_scope and optional non_goals and extra_constraints")
		return repo, request, draft, false
	}
	request = input.Request
	for _, option := range []struct {
		field string
		raw   json.RawMessage
		to    *[]string
	}{
		{"non_goals", input.NonGoals, &request.NonGoals},
		{"extra_constraints", input.ExtraConstraints, &request.ExtraConstraints},
	} {
		if len(option.raw) != 0 && (json.Unmarshal(option.raw, option.to) != nil || *option.to == nil) {
			writeError(w, http.StatusBadRequest, "invalid_request", option.field+" must be an array of strings")
			return repo, request, draft, false
		}
	}
	draft, err := maintenance.Render(request)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return repo, request, draft, false
	}
	if s.opts.Repo == nil {
		s.mapError(w, errors.New("managed repository lookup unavailable"))
		return repo, request, draft, false
	}
	repo, _, err = s.opts.Repo(ctx, request.Repo)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "repo_not_found", "repo is not managed by this daemon")
	} else if err != nil {
		s.mapError(w, err)
	}
	return repo, request, draft, err == nil
}

func (s *server) maintenanceResult(repo config.Repo, input maintenance.Request, draft maintenance.Draft, issue github.CreatedIssue, createErr error) writeResult {
	if createErr != nil {
		cause := createErr.Error()
		var needles []string
		for _, value := range []string{draft.Body, draft.Title, s.opts.Token, repo.GHConfigDir} {
			if value != "" {
				needles = append(needles, value)
			}
		}
		callerFields := append([]string{input.TargetScope}, input.NonGoals...)
		callerFields = append(callerFields, input.ExtraConstraints...)
		// Short free-form values can match incidental fragments of the cause.
		for _, value := range callerFields {
			if trimmed := strings.TrimSpace(value); utf8.RuneCountInString(trimmed) >= 4 {
				needles = append(needles, trimmed)
			}
		}
		// Longest first so a shorter needle never claims a position that a
		// longer one would mask in the single replacer pass below.
		slices.SortFunc(needles, func(a, b string) int { return len(b) - len(a) })
		pairs := make([]string, 2*len(needles))
		for i, needle := range needles {
			pairs[2*i], pairs[2*i+1] = needle, "[redacted]"
		}
		cause = strings.NewReplacer(pairs...).Replace(cause)
		cause = github.SummarizeDiagnostic(cause)
		if cause == "" {
			cause = "GitHub returned no diagnostic"
		}
		result, _ := jsonResult(http.StatusBadGateway, map[string]any{"error": map[string]string{
			"code": "github_create_failed",
			"message": "GitHub issue creation failed: " + cause +
				". The write was not retried and its outcome may be uncertain. Check GitHub before attempting any new creation.",
		}})
		return result
	}

	var warnings []string
	switch {
	case !repo.Enabled:
		warnings = append(warnings, "Discovery is disabled for this repository.")
	case s.opts.RequestScan == nil:
		warnings = append(warnings, "The discovery scan trigger is unavailable.")
	default:
		s.opts.RequestScan(repo.Repo)
	}
	requiredLabel := strings.ToLower(strings.TrimSpace(repo.RequiredLabel))
	if requiredLabel != "" {
		hasLabel := false
		for _, label := range issue.Labels {
			if strings.ToLower(strings.TrimSpace(label)) == requiredLabel {
				hasLabel = true
				break
			}
		}
		if !hasLabel {
			warnings = append(warnings, "GitHub did not confirm the required label. Admission is gated by that label.")
		}
	}
	if len(warnings) > 0 {
		warnings = append(warnings, "Once discovery is available and the issue meets admission rules, request a discovery scan for this repository.")
	}
	result, _ := jsonResult(http.StatusCreated, maintenanceIssue{
		Number: issue.Number, URL: issue.URL, Title: issue.Title, ScanWarning: strings.Join(warnings, " "),
	})
	return result
}
