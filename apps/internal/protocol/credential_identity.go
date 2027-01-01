package protocol

// Issue #1193 wave 1: the shared credential-identification primitives.
//
// This file owns exactly two things: the stable service identity a
// credential belongs to, and the derived, redacted credential ID that lets
// two devices compare "the same key" without the key — or anything about
// it — ever crossing the wire in the clear.
//
// Design rules (all fixed by the Issue, none invented here):
//
//   - The credential ID is a standard keyed HMAC-SHA256, nothing more: no
//     custom cipher, no homemade hash chain, no encryption. The key is
//     derived by the Server from its own existing private server-side
//     material with the same standard primitive (DeriveCredentialIDKey)
//     and reaches Runner/Intake only over the authenticated operations
//     channel, so both live in the same derivation domain while keeping
//     their own request authentication separate.
//   - The derivation is versioned twice over: the version tag inside the
//     HMAC message domain-separates the derivation from every other use
//     of the same key, and the prefix on the output lets a later format
//     change be recognized on the wire.
//   - The service identity is part of the HMAC message, so credentials of
//     different services can never collide, and the ID is useless outside
//     its own service domain.
//   - The subject of the ID is either an API key or a stable OAuth account
//     identifier. An access or refresh token is NEVER an account ID: it
//     changes on every refresh, so it cannot identify an account and must
//     not be passed as one. Only the CLI's own stable, documented account
//     field may be used; when there is no such evidence the subject stays
//     unknown and no ID is derived.
//   - A derived ID is a protected identifier: it can be compared across
//     devices but cannot be turned into a working credential. It belongs
//     only in the admin-restricted configuration report. It must never be
//     attached to ordinary heartbeat capability lists or any agent-visible
//     context.
//
// Recognition happens where the credential lives (the Runner or Intake,
// reading its own local configuration); the Server only aggregates. That
// split is the reporting boundary of docs/design/runner-environments.zh-CN.md
// and is not changed here.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Credential ID format version. The prefix on every derived ID and the
// version tag inside the HMAC message both carry it.
const (
	CredentialIDVersion = "v1"
	CredentialIDPrefix  = "cv" + CredentialIDVersion
)

// HMAC message domains. Each is version-tagged so the same derived key can
// never be reused across different derivations.
const (
	credentialKeyDomain    = "clickvibe/credential-id-key/" + CredentialIDVersion
	credentialIDDomain     = "clickvibe/credential-id/" + CredentialIDVersion
	credentialIDMaxSubject = 4096 // bound on the subject material before it is hashed
)

// Service identity kinds. A built-in service is one of the well-known
// providers behind a supported CLI, identified by its canonical service
// name; a custom service is a locally configured provider whose stable
// identity needs endpoint evidence, because two different custom services
// may carry the same configured name.
const (
	ServiceBuiltin = "builtin"
	ServiceCustom  = "custom"
)

// ServiceIdentity is the stable identity of the service a credential
// belongs to. It is deliberately NOT the Pi provider alias or any other
// configured display name alone: names are local labels, and two different
// custom services may be configured under the same name on purpose.
//
//   - A built-in service is identified by Name alone (its canonical service
//     name); BaseURL stays empty.
//   - A custom service is identified by Name plus BaseURL, both from local
//     configuration evidence. Without endpoint evidence the identity is
//     unresolved: Canonical returns "", no credential ID may be derived,
//     and the report keeps the known facts and marks the rest unknown.
type ServiceIdentity struct {
	Kind    string `json:"kind"`     // ServiceBuiltin or ServiceCustom
	Name    string `json:"name"`     // canonical service name (builtin) or configured name (custom)
	BaseURL string `json:"base_url"` // canonical endpoint base URL; custom services only
}

// Canonical renders the identity as the stable string that separates the
// HMAC domain and is compared across devices. It returns "" for an
// unresolved identity: an unsupported kind, an empty name, or a custom
// service without endpoint evidence.
func (s ServiceIdentity) Canonical() string {
	name := strings.TrimSpace(s.Name)
	switch s.Kind {
	case ServiceBuiltin:
		if name == "" {
			return ""
		}
		return ServiceBuiltin + "/" + name
	case ServiceCustom:
		if name == "" || strings.TrimSpace(s.BaseURL) == "" {
			return ""
		}
		return ServiceCustom + "/" + name + "/" + CanonicalServiceURL(s.BaseURL)
	}
	return ""
}

// ValidServiceKind reports whether k is a wire-valid service identity kind.
func ValidServiceKind(k string) bool {
	return k == ServiceBuiltin || k == ServiceCustom
}

// CanonicalServiceURL normalizes an endpoint base URL into the comparable
// form used inside a service identity: lowercase scheme and host, default
// port dropped, path and query kept as configured, trailing slash on the
// bare path dropped. It returns "" for anything that is not an absolute
// http(s) URL, so malformed local evidence can never become a stable
// identity.
func CanonicalServiceURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.ToLower(u.Host)
	if (scheme == "http" && u.Port() == "80") || (scheme == "https" && u.Port() == "443") {
		if i := strings.LastIndex(host, ":"); i >= 0 {
			host = host[:i]
		}
	}
	path := strings.TrimSuffix(u.Path, "/")
	out := scheme + "://" + host + path
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

// Credential subject kinds. Only these two may be identified; anything
// else stays CredentialStateUnknown with a fixed reason.
const (
	// CredentialSubjectAPIKey: the credential is a shared secret (API key).
	// The subject material is the key itself, hashed locally, never sent.
	CredentialSubjectAPIKey = "api-key"
	// CredentialSubjectOAuthAccount: the credential is an OAuth login and
	// the CLI's own configuration exposes a stable account identifier.
	// Access and refresh tokens are never acceptable subject material.
	CredentialSubjectOAuthAccount = "oauth-account"
)

// ValidCredentialSubject reports whether k is a wire-valid subject kind.
func ValidCredentialSubject(k string) bool {
	return k == CredentialSubjectAPIKey || k == CredentialSubjectOAuthAccount
}

// DeriveCredentialIDKey derives the credential-ID HMAC key from the Server's
// own private master material (its existing server-side secret, e.g. the
// server token). The derivation is a standard keyed HMAC over a fixed,
// version-tagged domain string: no custom construction. The derived key is
// distributed to Runner/Intake only through the authenticated operations
// channel and must never leave it otherwise.
func DeriveCredentialIDKey(master []byte) []byte {
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte(credentialKeyDomain))
	return mac.Sum(nil)
}

// DeriveCredentialID derives one redacted credential ID: an HMAC-SHA256
// over the versioned derivation domain, the credential subject kind, the
// canonical service identity and the local subject material (the API key
// itself, or the CLI's stable OAuth account identifier). The result is the
// versioned ID string "cv1-<64 hex>" and is safe to aggregate and compare
// across devices; the subject material is not.
//
// It returns an error — and never an ID — when the service identity is
// unresolved (no stable cross-device evidence), the subject kind is not
// one of the two supported kinds, or the subject material is empty. The
// caller reports such a case as CredentialStateUnknown with a fixed
// reason; it never falls back to a name- or token-based pseudo-ID.
func DeriveCredentialID(key []byte, service ServiceIdentity, subject, material string) (string, error) {
	if len(key) < sha256.Size {
		return "", errors.New("credential ID key too short")
	}
	if !ValidCredentialSubject(subject) {
		return "", fmt.Errorf("credential subject %q is not supported", subject)
	}
	if strings.TrimSpace(material) == "" {
		return "", errors.New("credential subject material is empty")
	}
	if len(material) > credentialIDMaxSubject {
		return "", errors.New("credential subject material too large")
	}
	canonical := service.Canonical()
	if canonical == "" {
		return "", errors.New("service identity is unresolved")
	}
	mac := hmac.New(sha256.New, key)
	for _, part := range []string{credentialIDDomain, subject, canonical, material} {
		mac.Write([]byte(part))
		mac.Write([]byte{0})
	}
	return CredentialIDPrefix + "-" + hex.EncodeToString(mac.Sum(nil)), nil
}
