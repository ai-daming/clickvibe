package connector

import (
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/consolepath"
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
// index.html so semantic paths survive direct visits and refreshes; an
// encoded slash on a non-page route never reaches the embedded filesystem
// (its decoded content must not be read as a different file name);
// everything else, including the retired /app mount, answers 404.
func (a *appAssets) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := "index.html"
	if esc := r.URL.EscapedPath(); esc != "/" && !consolepath.IsPagePath(r.URL) {
		// Non-page routes are static assets: judge on the escaped path so a
		// %2F-encoded slash cannot turn into a different embedded file name.
		if strings.Contains(strings.ToLower(esc), "%2f") {
			http.NotFound(w, r)
			return
		}
		name = strings.TrimPrefix(r.URL.Path, "/")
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
