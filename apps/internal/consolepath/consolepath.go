// Package consolepath holds the shared rules that classify a Web Console
// request path on the first HTTP response: whether it names one of the
// service namespaces that keep their own dispatch (/api, /feishu, /healthz),
// whether it is a known frontend page route, and whether it is an illegal
// path that must be rejected outright. Both the connector's root mux and the
// production Server.Handler mux wrap themselves with GuardPaths so neither
// ServeMux layer can clean and redirect an illegal path into a canonical
// console route (#1134).
package consolepath

import (
	"net/http"
	"net/url"
	"strings"
)

// decodedDotSegment reports whether any slash-delimited part of a decoded
// segment is "." or "..". A segment may legally carry %2F-encoded slashes,
// so the dot check must run on every part the decoded content would form,
// not only on the segment as a whole. This single predicate backs both
// IllegalRequestPath and IsPagePath.
func decodedDotSegment(d string) bool {
	for _, part := range strings.Split(d, "/") {
		if part == "." || part == ".." {
			return true
		}
	}
	return false
}

// consoleProjectSections are the single-section pages under /projects/<p>.
var consoleProjectSections = map[string]bool{
	"workbench": true,
	"chats": true, "issues": true, "todo": true, "queue": true,
	"config": true, "logs": true, "usage": true, "storage": true,
}

// consoleSystemSections are the single-section pages under /system.
var consoleSystemSections = map[string]bool{
	"overview": true, "runtime": true, "runner-team": true,
	"project-runtime": true, "channels": true, "audit": true,
	"posts": true, "logs": true, "storage": true, "usage": true,
	"runner-config": true, "rules": true,
}

// IsPagePath reports whether u is a known Web Console frontend page route
// that should fall back to index.html. A <project>, <chatId> or <issueId> is
// exactly one non-empty path segment: segments are split on the raw slash of
// the escaped path, so URL-encoded characters — including a %2F-encoded
// slash — stay inside one segment and are legal (a project or chat id may
// itself contain a slash), as long as the decoded content forms no "." or
// ".." part. Static assets such as /assets/app.js are not page routes.
func IsPagePath(u *url.URL) bool {
	esc := u.EscapedPath()
	if esc == "/" {
		return true
	}
	segs := strings.Split(strings.TrimPrefix(esc, "/"), "/")
	decoded := make([]string, len(segs))
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || decodedDotSegment(d) || strings.Contains(d, "\x00") {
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

// IllegalRequestPath reports whether the request URL is an illegal console
// path that must be rejected on the first response: literal or encoded dot
// segments, duplicate slashes, and NUL bytes (raw or %00) — including a
// "." or ".." part bounded by %2F-encoded slashes inside a decoded segment.
// Judged on the
// escaped path before any ServeMux path cleaning. A %2F-encoded slash inside
// a segment is not illegal by itself — an id may contain a slash — because
// neither mux layer redirects on it and the page fallback never reads the
// embedded filesystem by segment content; an encoded slash outside a page
// route simply fails the asset lookup and stays 404.
func IllegalRequestPath(u *url.URL) bool {
	esc := u.EscapedPath()
	if esc == "" || esc == "/" {
		return false
	}
	if strings.Contains(esc, "\x00") || strings.Contains(esc, "//") ||
		strings.Contains(strings.ToLower(esc), "%00") {
		return true
	}
	for _, seg := range strings.Split(strings.TrimPrefix(esc, "/"), "/") {
		d, err := url.PathUnescape(seg)
		if err != nil || decodedDotSegment(d) || strings.Contains(d, "\x00") {
			return true
		}
	}
	return false
}

// ServiceNamespace reports the request's first decoded path segment when it
// names one of the service namespaces that keep their own dispatch: the
// connector API under /api, the Feishu webhook under /feishu, and the
// Server's own /healthz probe. An empty string means a console page or asset
// path guarded by this package. Matching the exact first segment (not a
// prefix) keeps look-alike console paths such as /apiary or /feishux inside
// the guard.
func ServiceNamespace(u *url.URL) string {
	esc := u.EscapedPath()
	if esc == "" || esc[0] != '/' || esc == "/" {
		return ""
	}
	seg := esc[1:]
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	switch d, err := url.PathUnescape(seg); {
	case err != nil:
		return ""
	case d == "api" || d == "feishu" || d == "healthz":
		return d
	default:
		return ""
	}
}

// GuardPaths rejects illegal console request paths with a plain 404 —
// carrying the console cache and sniffing contract, no Location — before the
// wrapped mux can clean and redirect them. Only the exact first-segment
// service namespaces (/api, /feishu, /healthz) keep their existing dispatch
// untouched; look-alike console paths stay guarded.
func GuardPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ServiceNamespace(r.URL) == "" && IllegalRequestPath(r.URL) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
