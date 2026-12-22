package server

import (
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Keep only the status and safe routing facts. In particular never buffer
// NDJSON, an attachment, a discussion response or a long-lived SSE stream.
type requestLog struct {
	http.ResponseWriter
	status                                int
	route, project, issue, session, cause string
	secrets                               []string
}

func (w *requestLog) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *requestLog) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *requestLog) job(j p.Job) {
	w.project, w.issue, w.session = j.Project.Name, j.Issue.ID, p.RunSession(j.Claim)
}

// SafeError filters credentials while the message is still plain text,
// before the connector encodes JSON or http.Error writes the response.
func (w *requestLog) SafeError(text string) string {
	return obs.Safe(text, w.secrets...)
}

func (s *Server) observe(next http.Handler, secrets ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		ctx, id := obs.Request(r.Context())
		r = r.WithContext(ctx)
		log := &requestLog{ResponseWriter: w, secrets: secrets}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(log, r)
		if log.status == 0 {
			log.status = http.StatusOK
		}
		// ServeMux sets Pattern to the registered template, not the request's
		// conversation id, attachment name or raw URL.
		if log.route == "" {
			log.route = r.Pattern
		}
		if log.route == "/" {
			switch r.URL.Path {
			case "/api/diagnostics", "/api/logs/artifact", "/api/logs/review", "/api/logs/collaboration", "/api/events/stream", "/api/status":
				log.route = r.URL.Path
			default:
				log.route = "/api/"
			}
		}
		args := []any{"req_id", id, "route", log.route, "status", log.status, "duration_ms", time.Since(start).Milliseconds()}
		if log.project != "" {
			args = append(args, "project", log.project)
		}
		if log.issue != "" {
			args = append(args, "issue", log.issue)
		}
		if log.session != "" {
			args = append(args, "session", log.session)
		}
		if log.status >= 400 {
			if log.cause == "" {
				log.cause = http.StatusText(log.status)
			}
			slog.Error("http request", append(args, "err", log.cause)...)
			return
		}
		slog.Info("http request", args...)
	})
}
