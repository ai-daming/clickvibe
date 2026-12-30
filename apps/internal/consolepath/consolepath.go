// Package consolepath holds the shared rule that rejects illegal Web Console
// request paths on the first HTTP response. Both the connector's root mux and
// the production Server.Handler mux wrap themselves with GuardPaths so neither
// ServeMux layer can clean and redirect a literal dot segment, duplicate
// slash, NUL byte or encoded slash into a canonical console route (#1134).
package consolepath

import (
	"net/http"
	"net/url"
	"strings"
)

// IllegalRequestPath reports whether the request URL is an illegal console
// path that must be rejected on the first response: literal or encoded dot
// segments, duplicate slashes, NUL bytes (raw or %00) and encoded slashes
// (%2F). Judged on the escaped path before any ServeMux path cleaning.
func IllegalRequestPath(u *url.URL) bool {
	esc := u.EscapedPath()
	if esc == "" || esc == "/" {
		return false
	}
	low := strings.ToLower(esc)
	if strings.Contains(low, "%2f") || strings.Contains(low, "%00") ||
		strings.Contains(esc, "\x00") || strings.Contains(esc, "//") {
		return true
	}
	for _, seg := range strings.Split(strings.TrimPrefix(esc, "/"), "/") {
		d, err := url.PathUnescape(seg)
		if err != nil || d == "." || d == ".." || strings.Contains(d, "\x00") {
			return true
		}
	}
	return false
}

// GuardPaths rejects illegal console request paths with a plain 404 —
// carrying the console cache and sniffing contract, no Location — before the
// wrapped mux can clean and redirect them. The API, Feishu webhook and
// healthz prefixes keep their existing dispatch untouched.
func GuardPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		esc := r.URL.EscapedPath()
		guarded := !strings.HasPrefix(esc, "/api") && !strings.HasPrefix(esc, "/feishu") && esc != "/healthz"
		if guarded && IllegalRequestPath(r.URL) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
