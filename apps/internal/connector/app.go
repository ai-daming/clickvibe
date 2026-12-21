package connector

import (
	"io/fs"
	"net/http"
	"path"
	"strings"

	webembed "github.com/ai-daming/clickvibe/apps/web/embed"
)

// appAssets serves the embedded Vite/React Web Console under /app/. The old
// root console remains untouched during the transition.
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

// redirectRoot sends /app to the canonical /app/ mount. The console
// contract is GET-only, so HEAD answers 405 like every other Web Console
// response; the mount still carries the console security headers.
func (a *appAssets) redirectRoot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	http.Redirect(w, r, "/app/", http.StatusMovedPermanently)
}

// serve maps /app/ to index.html and every other /app/<path> to the matching
// embedded file. Unknown files answer a bounded 404 without exposing the
// embedded filesystem layout or server paths. The console contract is
// GET-only: even HEAD is refused with 405, and the ServeMux method pattern
// rejects the write verbs the same way.
func (a *appAssets) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	name := strings.TrimPrefix(r.URL.Path, "/app/")
	if name == "" {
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
