package connector

import (
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"

	webembed "github.com/ai-daming/clickvibe/apps/web/embed"
)

// appAssets serves the embedded Vite/React Web Console at the Server root.
type appAssets struct {
	files fs.FS
}

func newAppAssets() (*appAssets, error) {
	files, err := fs.Sub(webembed.Dist, "dist")
	if err != nil {
		return nil, err
	}
	return &appAssets{files: files}, nil
}

// serve serves the embedded Vite/React Web Console at the canonical root.
// It is GET-only: even HEAD is refused with 405 and every response carries the
// console cache and sniffing contract. Known frontend page routes fall back to
// index.html so semantic paths survive direct visits and refreshes; everything
// else, including the retired /app mount, answers 404.
func (a *appAssets) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	} else if isConsolePagePath(r.URL) {
		name = "index.html"
	}
	if !safeAppPath(name) {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(a.files, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", appContentType(name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// consoleProjectSections are the single-section pages under /projects/<p>.
var consoleProjectSections = map[string]bool{
	"chats": true, "issues": true, "todo": true, "queue": true,
	"config": true, "logs": true, "usage": true, "storage": true,
}

// consoleSystemSections are the single-section pages under /system.
var consoleSystemSections = map[string]bool{
	"overview": true, "runtime": true, "runner-team": true,
	"project-runtime": true, "channels": true, "audit": true,
	"posts": true, "logs": true, "storage": true, "usage": true,
}

// isConsolePagePath reports whether u is a known Web Console frontend page
// route that should fall back to index.html. A <project>, <chatId> or
// <issueId> is exactly one non-empty path segment: segments are split on the
// raw slash of the escaped path, so URL-encoded characters — including a
// %2F-encoded slash — stay inside one segment and are allowed, because the
// fallback serves index.html and never touches the embedded filesystem by
// segment content. The literal dots "." and ".." and NUL bytes are rejected
// so a crafted segment can never express traversal. Static assets such as
// /assets/app.js are not page routes.
func isConsolePagePath(u *url.URL) bool {
	esc := u.EscapedPath()
	if esc == "/" {
		return true
	}
	segs := strings.Split(strings.TrimPrefix(esc, "/"), "/")
	decoded := make([]string, len(segs))
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || d == "." || d == ".." || strings.Contains(d, "\x00") {
			return false
		}
		decoded[i] = d
	}
	switch {
	case len(decoded) == 2 && decoded[0] == "projects":
		return true
	case len(decoded) == 3 && decoded[0] == "projects" && consoleProjectSections[decoded[2]]:
		return true
	case len(decoded) == 4 && decoded[0] == "projects" &&
		(decoded[2] == "chats" || decoded[2] == "issues"):
		return true
	case len(decoded) == 1 && decoded[0] == "system":
		return true
	case len(decoded) == 2 && decoded[0] == "system" && consoleSystemSections[decoded[1]]:
		return true
	default:
		return false
	}
}

// safeAppPath rejects anything that is not a clean relative slash path, so a
// request can never escape the embedded dist subtree.
func safeAppPath(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\x00") {
		return false
	}
	clean := path.Clean(name)
	return clean == name && clean != "." && clean != ".." && !strings.HasPrefix(clean, "../")
}

// appContentType pins the MIME type for built frontend assets independent of
// the host's /etc/mime.types, keeping macOS and Linux responses identical.
func appContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".webmanifest":
		return "application/manifest+json"
	default:
		return "application/octet-stream"
	}
}
