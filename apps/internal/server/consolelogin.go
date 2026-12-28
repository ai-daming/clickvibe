package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// #995: the Web Console's optional in-site login. The toggle defaults to
// off — an unset or disabled switch leaves the console open exactly as any
// visitor can reach it, with no browser authentication popup. When the
// deployment enables it, the catch-all console gate requires a same-site
// session cookie (or the pre-existing Basic credentials) before the SPA,
// its deep links, its data reads, writes, downloads and streams are served;
// authentication failures answer 401 without ever challenging Basic, so no
// browser credentials dialog appears.

const (
	// consoleSessionCookie carries the Server-signed console session. It is
	// HttpOnly, same-site, path-scoped to the whole console, bounded in
	// lifetime, and marked Secure when the request arrived over TLS.
	consoleSessionCookie = "cv_console_session"
	// consoleSessionTTL bounds every session's lifetime; the signed expiry
	// inside the token is checked on every request.
	consoleSessionTTL = 12 * time.Hour
	// consoleLoginPath is the single unauthenticated console endpoint when
	// login is enabled: a same-site POST exchanging the admin credentials
	// for a session cookie.
	consoleLoginPath = "/api/console/login"
)

// sessionKey derives the signing key for console session tokens from the
// two Server secrets the deployment already holds. Both stay in memory
// only; the token never carries either.
func sessionKey(secret, password string) []byte {
	sum := sha256.Sum256([]byte("clickvibe console session\x00" + secret + "\x00" + password))
	return sum[:]
}

// mintConsoleSession signs a bounded-lifetime session token for user.
// The signed payload carries the base64url-encoded username before the
// expiry so any configured username — including one containing the '|'
// separator — round-trips unambiguously: a login that succeeds must keep
// working on every subsequent request.
func mintConsoleSession(user, secret, password string, now time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(user)) + "|" +
		strconv.FormatInt(now.Add(consoleSessionTTL).Unix(), 10)
	mac := hmac.New(sha256.New, sessionKey(secret, password))
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// validConsoleSession checks the token's signature, bound user and expiry.
func validConsoleSession(token, user, secret, password string, now time.Time) bool {
	body, sig, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, sessionKey(secret, password))
	mac.Write(payload)
	if subtle.ConstantTimeCompare(got, mac.Sum(nil)) != 1 {
		return false
	}
	idx := strings.LastIndex(string(payload), "|")
	if idx < 0 {
		return false
	}
	name, err := base64.RawURLEncoding.DecodeString(string(payload[:idx]))
	if err != nil {
		return false
	}
	expiry, e := strconv.ParseInt(string(payload[idx+1:]), 10, 64)
	return string(name) == user && e == nil && now.Unix() < expiry
}

// sameOriginLogin rejects cross-site login attempts: browsers send
// Sec-Fetch-Site, non-browser same-origin callers send a matching Origin or
// none at all. A cross-site form can never mint a session.
func sameOriginLogin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	return true
}

// consoleSessionOK reports whether the request carries a valid console
// session cookie for user.
func consoleSessionOK(r *http.Request, user, secret, password string, now time.Time) bool {
	c, err := r.Cookie(consoleSessionCookie)
	return err == nil && validConsoleSession(c.Value, user, secret, password, now)
}

// consoleBasicOK reports whether the request carries exactly the
// deployment's configured Basic admin credentials. An empty configured
// username or password never matches, so an open console with no
// credentials configured has no admin entry at all.
func consoleBasicOK(r *http.Request, user, password string) bool {
	u, pw, ok := r.BasicAuth()
	return ok && matches(u, user) && matches(pw, password)
}

// serveConsoleLogin answers POST consoleLoginPath: same-site requests with
// the exact admin username and password receive a bounded, HttpOnly session
// cookie; everything else — wrong credentials, wrong method, cross-site —
// is refused with 401 and no Basic challenge. Form posts (the built-in
// login page) and JSON posts (programmatic callers) are both accepted.
func (s *Server) serveConsoleLogin(w http.ResponseWriter, r *http.Request, user, secret, password string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if !sameOriginLogin(r) {
		http.Error(w, "拒绝跨站登录", http.StatusForbidden)
		return
	}
	var username, pw string
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var body struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		e := decodeLoginJSON(w, r, &body)
		if e != nil {
			http.Error(w, "invalid login request", http.StatusBadRequest)
			return
		}
		username, pw = body.Username, body.Password
	} else {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid login request", http.StatusBadRequest)
			return
		}
		username, pw = r.PostFormValue("username"), r.PostFormValue("password")
	}
	if !matches(username, user) || !matches(pw, password) {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "用户名或密码错误", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, &http.Cookie{
		Name:     consoleSessionCookie,
		Value:    mintConsoleSession(user, secret, password, s.now()),
		Path:     "/",
		MaxAge:   int(consoleSessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	})
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// serveConsoleLoginPage serves the self-contained same-origin login page
// for an unauthenticated console navigation. It needs no assets, so it
// works before and after a session ends.
func serveConsoleLoginPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>ClickVibe 控制台登录</title></head>
<body style="font-family:system-ui,sans-serif;display:flex;min-height:100vh;align-items:center;justify-content:center;background:#f5f6f8;margin:0">
<form method="post" action="` + consoleLoginPath + `" style="background:#fff;padding:2rem 2.5rem;border-radius:8px;box-shadow:0 1px 4px rgba(0,0,0,.12);min-width:280px">
<h1 style="font-size:1.1rem;margin:0 0 1rem">ClickVibe 控制台</h1>
<p style="margin:0 0 1rem;color:#6b7280;font-size:.85rem">请输入管理员用户名和密码</p>
<input name="username" autocomplete="username" required placeholder="用户名" style="width:100%;box-sizing:border-box;padding:.5rem;margin-bottom:.75rem;border:1px solid #d1d5db;border-radius:4px">
<input name="password" type="password" autocomplete="current-password" required placeholder="密码" style="width:100%;box-sizing:border-box;padding:.5rem;margin-bottom:.75rem;border:1px solid #d1d5db;border-radius:4px">
<button type="submit" style="width:100%;padding:.5rem;border:0;border-radius:4px;background:#2563eb;color:#fff;cursor:pointer">登录</button>
</form></body></html>`))
}

// decodeLoginJSON reads a small, single-object JSON login body.
func decodeLoginJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid login request")
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing payload")
	}
	return nil
}
