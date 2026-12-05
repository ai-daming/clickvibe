// Package webui serves the daemon's embedded Web Console.
//
// The console is built by apps/web-console (`pnpm --dir apps/web-console
// build`) into dist/, which is embedded at compile time. In a fresh checkout
// without a console build, dist/ contains only .gitkeep and the tracked
// fallback/index.html stub is served instead, so `go test ./...` and daemon
// builds always work. Generated bundles stay out of Git (see .gitignore).
package webui

import (
	"bytes"
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"
)

//go:embed all:dist
var distribution embed.FS

//go:embed fallback
var fallbackSource embed.FS

const index = "index.html"

// Rolldown defaults to a dash followed by an eight-character URL-safe base64
// hash. Also accept the existing dot- or dash-delimited hexadecimal hashes.
var hashedAsset = regexp.MustCompile(`(?:[.-][0-9a-fA-F]{8,}|^.+-[A-Za-z0-9_-]{8})\.[^.]+$`)

// New returns a handler for the embedded Web Console. It serves the built
// bundle from dist/ when present, and the tracked fallback stub otherwise.
func New() http.Handler {
	dist, err := fs.Sub(distribution, "dist")
	if err != nil {
		panic(err)
	}
	fallback, err := fs.Sub(fallbackSource, "fallback")
	if err != nil {
		panic(err)
	}
	return handler{dist: selectDist(dist, fallback)}
}

// selectDist picks the built bundle when dist carries an index.html and the
// tracked fallback stub otherwise (fresh checkout without a console build).
func selectDist(dist, fallback fs.FS) fs.FS {
	if info, err := fs.Stat(dist, index); err == nil && info.Mode().IsRegular() {
		return dist
	}
	return fallback
}

type handler struct {
	dist fs.FS
}

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// URL.Path is already decoded. Validate it before any path cleaning or
	// filesystem access so dot segments cannot become SPA routes.
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if !strings.HasPrefix(r.URL.Path, "/") ||
		strings.ContainsAny(name, "\\\x00") ||
		(r.URL.Path != "/" && (name == "." || !fs.ValidPath(name))) {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.URL.Path == "/" {
		h.serveFile(w, r, index)
		return
	}
	info, err := fs.Stat(h.dist, name)
	if err == nil && info.Mode().IsRegular() && !strings.HasSuffix(r.URL.Path, "/") {
		h.serveFile(w, r, name)
		return
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		http.Error(w, "could not read Web Console file", http.StatusInternalServerError)
		return
	}
	if path.Ext(name) != "" || name == "assets" || strings.HasPrefix(name, "assets/") {
		http.NotFound(w, r)
		return
	}
	h.serveFile(w, r, index)
}

func (h handler) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	data, err := fs.ReadFile(h.dist, name)
	if err != nil {
		http.Error(w, "could not read Web Console file", http.StatusInternalServerError)
		return
	}
	if name == index {
		w.Header().Set("Cache-Control", "no-cache")
	} else if hashedAsset.MatchString(path.Base(name)) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
