package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

const (
	webSessionCookie = "clickvibe_session"
	sessionRefHeader = "ClickVibe-Session-Ref"
	sessionRefDomain = "clickvibe/daemon/web-session-ref/v1"
	sessionBytes     = 32
	maxAuthBody      = 4096
)

type publicWebUser struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"`
}

type webAuthStatus struct {
	Initialized   bool           `json:"initialized"`
	Authenticated bool           `json:"authenticated"`
	User          *publicWebUser `json:"user,omitempty"`
}

func publicUser(u store.WebUser) publicWebUser {
	return publicWebUser{ID: u.ID, Username: u.Username, Role: u.Role}
}

type requestSession struct {
	value  string
	digest [32]byte
	data   store.WebSession
}

func (s *server) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

func newWebToken() (string, [32]byte, error) {
	var raw [sessionBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", [32]byte{}, err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), sha256.Sum256(raw[:]), nil
}

// setSessionRef projects the token digest into a separate domain for local
// session equality. Cookie renewal keeps the digest and the reference stable.
func setSessionRef(w http.ResponseWriter, digest [32]byte) {
	ref := sha256.Sum256(append([]byte(sessionRefDomain), digest[:]...))
	w.Header().Set(sessionRefHeader, base64.RawURLEncoding.EncodeToString(ref[:16]))
}

func (s *server) lookupSession(r *http.Request, now time.Time) (requestSession, error) {
	cookies := r.CookiesNamed(webSessionCookie)
	if len(cookies) != 1 || len(cookies[0].Value) != base64.RawURLEncoding.EncodedLen(sessionBytes) {
		return requestSession{}, store.ErrNotFound
	}
	value := cookies[0].Value
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(raw) != sessionBytes {
		return requestSession{}, store.ErrNotFound
	}
	if s.store == nil {
		return requestSession{}, errWebStoreUnavailable
	}
	digest := sha256.Sum256(raw)
	session, err := s.store.LookupWebSession(r.Context(), digest, now)
	return requestSession{value: value, digest: digest, data: session}, err
}

var errWebStoreUnavailable = errors.New("web auth store unavailable")

func secureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func writeSessionCookie(w http.ResponseWriter, r *http.Request, value string, expires time.Time, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: webSessionCookie, Value: value, Expires: expires, MaxAge: maxAge,
		Path: "/", HttpOnly: true, Secure: secureRequest(r), SameSite: http.SameSiteLaxMode,
	})
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, value string, expires, now time.Time) {
	seconds := (expires.Sub(now) + time.Second - 1) / time.Second
	writeSessionCookie(w, r, value, expires, int(seconds))
}

func (s *server) renewSession(w http.ResponseWriter, r *http.Request, session *requestSession, now time.Time) error {
	if !session.data.NeedsRenewal(now) {
		return nil
	}
	renewed, err := s.store.RenewWebSession(r.Context(), session.digest, now)
	if err != nil {
		return err
	}
	session.data = renewed
	setSessionCookie(w, r, session.value, renewed.ExpiresAt, now)
	return nil
}

func isCookieWrite(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

func csrfAllowed(r *http.Request, public bool) bool {
	fetch := r.Header.Values("Sec-Fetch-Site")
	origin := r.Header.Values("Origin")
	if len(fetch) > 1 || len(origin) > 1 {
		return false
	}
	fetchSame := false
	if len(fetch) == 1 {
		switch fetch[0] {
		case "same-origin":
			fetchSame = true
		case "none":
			// Direct browser navigation supplies no same-origin evidence.
		default:
			return false
		}
	}
	if len(origin) == 1 {
		return sameRequestOrigin(r, origin[0])
	}
	return fetchSame || public && len(fetch) == 0
}

func sameRequestOrigin(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || u.Path != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(origin, "#") {
		return false
	}
	scheme, port := "http", "80"
	if secureRequest(r) {
		scheme, port = "https", "443"
	}
	if u.Scheme != scheme {
		return false
	}
	originHost, originPort, ok := originAuthority(u.Host, port)
	requestHost, requestPort, validHost := originAuthority(r.Host, port)
	return ok && validHost && originPort == requestPort && strings.EqualFold(originHost, requestHost)
}

// originAuthority validates and normalizes serialized origins and Host headers.
func originAuthority(authority, defaultPort string) (string, string, bool) {
	u, err := url.Parse("http://" + authority)
	if err != nil || u.Host != authority || u.User != nil || u.Path != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.ContainsAny(authority, "#%") {
		return "", "", false
	}
	host, port := u.Hostname(), u.Port()
	if strings.HasPrefix(authority, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return "", "", false
		}
		host = ip.String()
	} else {
		if host == "" {
			return "", "", false
		}
		for _, c := range host {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
				return "", "", false
			}
		}
	}
	if port == "" {
		if strings.HasSuffix(authority, ":") {
			return "", "", false
		}
		port = defaultPort
	} else {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return "", "", false
		}
		port = strconv.FormatUint(number, 10)
	}
	return host, port, true
}

// authFields accepts one bounded JSON object with exactly two string fields.
func authFields(w http.ResponseWriter, r *http.Request, first, second string) (string, string, bool) {
	contentType := r.Header.Values("Content-Type")
	if len(contentType) != 1 || r.Body == nil {
		return "", "", false
	}
	mediaType, _, err := mime.ParseMediaType(contentType[0])
	if err != nil || mediaType != "application/json" {
		return "", "", false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAuthBody))
	if err != nil || !utf8.Valid(body) {
		return "", "", false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return "", "", false
	}
	fields := make(map[string]string, 2)
	for d.More() {
		key, err := d.Token()
		if err != nil || key != first && key != second {
			return "", "", false
		}
		name := key.(string)
		if _, exists := fields[name]; exists {
			return "", "", false
		}
		token, err := d.Token()
		value, stringValue := token.(string)
		if err != nil || !stringValue {
			return "", "", false
		}
		fields[name] = value
	}
	if _, err := d.Token(); err != nil {
		return "", "", false
	}
	if _, err := d.Token(); err != io.EOF || len(fields) != 2 {
		return "", "", false
	}
	return fields[first], fields[second], true
}

func webUnauthorized(w http.ResponseWriter) {
	writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid web session")
}

func writeAuthInternal(w http.ResponseWriter) {
	writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
}

func writeInvalidAuth(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "invalid_request", "invalid request")
}

func writeInvalidCredentials(w http.ResponseWriter) {
	writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid credentials")
}

func writeCSRFRejected(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "csrf_rejected", "same-origin request required")
}

func writeAlreadyInitialized(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "already_initialized", "web auth is already initialized")
}

func writeSessionError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		webUnauthorized(w)
	} else {
		writeAuthInternal(w)
	}
}

func (s *server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeAuthInternal(w)
		return
	}
	initialized, err := s.store.WebAuthInitialized(r.Context())
	if err != nil {
		writeAuthInternal(w)
		return
	}
	status := webAuthStatus{Initialized: initialized}
	now := s.now()
	session, err := s.lookupSession(r, now)
	if err == nil {
		err = s.renewSession(w, r, &session, now)
	}
	switch {
	case err == nil:
		setSessionRef(w, session.digest)
		user := publicUser(session.data.User)
		status.Authenticated, status.User = true, &user
	case !errors.Is(err, store.ErrNotFound):
		writeAuthInternal(w)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	if !csrfAllowed(r, true) {
		writeCSRFRejected(w)
		return
	}
	username, password, ok := authFields(w, r, "username", "password")
	if !ok {
		writeInvalidAuth(w)
		return
	}
	if s.store == nil {
		writeAuthInternal(w)
		return
	}
	ctx := r.Context()
	initialized, err := s.store.WebAuthInitialized(ctx)
	if err != nil {
		writeAuthInternal(w)
		return
	}
	if initialized {
		writeAlreadyInitialized(w)
		return
	}
	username, err = webauth.NormalizeUsername(username)
	if err != nil || webauth.ValidatePassword(password) != nil {
		writeInvalidAuth(w)
		return
	}
	hash, err := webauth.HashPassword(password)
	if err != nil {
		writeAuthInternal(w)
		return
	}
	value, digest, err := newWebToken()
	if err != nil {
		writeAuthInternal(w)
		return
	}
	now := s.now()
	session, err := s.store.SetupWebAuth(ctx, username, hash, digest, now)
	if errors.Is(err, store.ErrAlreadyInitialized) {
		writeAlreadyInitialized(w)
		return
	}
	if err != nil {
		writeAuthInternal(w)
		return
	}
	setSessionRef(w, digest)
	setSessionCookie(w, r, value, session.ExpiresAt, now)
	writeJSON(w, http.StatusCreated, publicUser(session.User))
}

func (s *server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if !csrfAllowed(r, true) {
		writeCSRFRejected(w)
		return
	}
	username, password, ok := authFields(w, r, "username", "password")
	if !ok {
		writeInvalidAuth(w)
		return
	}
	attempt, retry := s.loginLimits.begin(loginRequestIP(r), s.now())
	if attempt == nil {
		seconds := (retry + time.Second - 1) / time.Second
		w.Header().Set("Retry-After", strconv.Itoa(int(seconds)))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many login attempts. Try again after the Retry-After delay.")
		return
	}
	result := loginNeutral
	defer func() { attempt.finish(s.now(), result) }()
	if s.store == nil {
		writeAuthInternal(w)
		return
	}
	ctx := r.Context()
	normalized, err := webauth.NormalizeUsername(username)
	var credentials store.WebCredentials
	if err != nil {
		err = store.ErrNotFound
	} else {
		credentials, err = s.store.LookupWebCredentials(ctx, normalized)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeAuthInternal(w)
		return
	}
	if err != nil || credentials.Disabled {
		webauth.DummyVerifyPassword(password)
		result = loginFailed
		writeInvalidCredentials(w)
		return
	}
	if !webauth.VerifyPassword(credentials.PasswordHash, password) {
		result = loginFailed
		writeInvalidCredentials(w)
		return
	}
	value, digest, err := newWebToken()
	if err != nil {
		writeAuthInternal(w)
		return
	}
	now := s.now()
	session, err := s.store.CreateWebSession(ctx, credentials.UserID, credentials.PasswordHash, digest, now)
	if errors.Is(err, store.ErrNotFound) {
		result = loginFailed
		writeInvalidCredentials(w)
		return
	}
	if err != nil {
		writeAuthInternal(w)
		return
	}
	result = loginSucceeded
	setSessionRef(w, digest)
	setSessionCookie(w, r, value, session.ExpiresAt, now)
	writeJSON(w, http.StatusOK, publicUser(session.User))
}

func (s *server) requireCookieWrite(w http.ResponseWriter, r *http.Request) (requestSession, bool) {
	session, err := s.lookupSession(r, s.now())
	if err != nil {
		writeSessionError(w, err)
		return requestSession{}, false
	}
	if !csrfAllowed(r, false) {
		writeCSRFRejected(w)
		return requestSession{}, false
	}
	return session, true
}

func (s *server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireCookieWrite(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteWebSession(r.Context(), session.digest); err != nil {
		writeAuthInternal(w)
		return
	}
	writeSessionCookie(w, r, "", time.Unix(1, 0).UTC(), -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireCookieWrite(w, r)
	if !ok {
		return
	}
	current, next, ok := authFields(w, r, "current_password", "new_password")
	if !ok || webauth.ValidatePassword(next) != nil {
		writeInvalidAuth(w)
		return
	}
	ctx := r.Context()
	credentials, err := s.store.LookupWebCredentials(ctx, session.data.User.Username)
	if err != nil {
		writeSessionError(w, err)
		return
	}
	if credentials.Disabled || credentials.UserID != session.data.User.ID {
		webUnauthorized(w)
		return
	}
	if !webauth.VerifyPassword(credentials.PasswordHash, current) {
		if _, err := s.lookupSession(r, s.now()); err != nil {
			writeSessionError(w, err)
			return
		}
		writeInvalidCredentials(w)
		return
	}
	hash, err := webauth.HashPassword(next)
	if err != nil {
		writeAuthInternal(w)
		return
	}
	now := s.now()
	if err := s.store.ChangeWebPassword(ctx, session.digest, credentials.PasswordHash, hash, now); err != nil {
		writeSessionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
