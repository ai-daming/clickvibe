// Package obs is the process diagnostic boundary. Archived execution events
// have a separate storage and access contract and never pass through it.
package obs

import (
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var (
	privateKey   = regexp.MustCompile(`(?i)token|password|secret|claim|authorization|cookie|api[_-]?key|prompt|body|message|headers?|query|url|payload`)
	privateValue = regexp.MustCompile(`(?i)\b(?:set-)?cookie["']?\s*[:=][^\r\n]*|[a-z][a-z0-9+.-]*://[^\s]+|[0-9a-f]{48}|(?:x-clickvibe-claim|claim|cv_[a-z0-9_]+|app_secret)\s*["']?\s*[:=]\s*["']?[^\s"',;]+`)
)

// Safe removes literal secrets before shortening the diagnostic, including
// credentials that no longer carry a recognisable key or header.
func Safe(text string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return p.Diagnostic(privateValue.ReplaceAllString(text, "[redacted]"))
}

func New(w io.Writer, component string, secrets ...string) *slog.Logger {
	replace := func(_ []string, a slog.Attr) slog.Attr {
		if privateKey.MatchString(a.Key) {
			return slog.String(a.Key, "[redacted]")
		}
		switch a.Value.Kind() {
		case slog.KindString:
			return slog.String(a.Key, Safe(a.Value.String(), secrets...))
		case slog.KindAny:
			if err, ok := a.Value.Any().(error); ok {
				return slog.String(a.Key, Safe(err.Error(), secrets...))
			}
			if a.Key != slog.LevelKey {
				return slog.String(a.Key, "[redacted]")
			}
		}
		return a
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: replace})).With("component", component)
}

// Install captures the service credentials before the entrypoint clears its
// environment. SetDefault routes existing standard log calls here as well.
func Install(component string, extra ...string) {
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if (strings.HasPrefix(k, "CV_") && privateKey.MatchString(k)) || k == "GH_TOKEN" || k == "GITHUB_TOKEN" {
			extra = append(extra, v)
		}
	}
	slog.SetDefault(New(os.Stderr, component, extra...))
}

// HTTPError lets the authenticating server remove its secrets without
// handing the credentials themselves to the web connector.
func HTTPError(w io.Writer, text string) string {
	if filter, ok := w.(interface{ SafeError(string) string }); ok {
		return filter.SafeError(text)
	}
	return Safe(text)
}
