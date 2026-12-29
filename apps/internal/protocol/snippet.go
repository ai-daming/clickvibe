package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// #1080: the global prompt snippet library (PromptSnippet, §2.2 of
// docs/design/team-identities-and-capabilities.zh-CN.md). The Server keeps
// exactly one shared library — snippets are never scoped to a project, and
// optional Tags are only classification. A snippet takes effect only after
// it is mounted by an identity (B1b) or by a project; creating one never
// changes any running Team, prompt or delivery decision.
//
// The library is administered by the Server's management API under the
// existing console authentication boundary: an authenticated admin may
// create, update and delete snippets, while listing and lookup ride the
// same console gate. SnippetInput and NormalizeSnippetInput hold the single
// implementation of the write rules; the HTTP layer maps the sentinel errors
// to statuses without re-validating.

const (
	// MaxSnippetBodyBytes bounds one Markdown body.
	MaxSnippetBodyBytes = 256 << 10
	// MaxSnippetNameRunes, MaxSnippetDescriptionRunes and MaxSnippetTagRunes
	// bound the display fields so a stored snippet stays a small record.
	MaxSnippetNameRunes        = 120
	MaxSnippetDescriptionRunes = 500
	MaxSnippetTagRunes         = 40
	// MaxSnippetTags bounds the optional classification list.
	MaxSnippetTags = 32
)

// ErrSnippetInvalid marks input the library refuses before it touches
// storage: an invalid ID, an empty body, an oversized field or a malformed
// tag list. It is distinct from ErrSnippetExists and ErrSnippetNotFound.
var ErrSnippetInvalid = errors.New("invalid prompt snippet")

// ErrSnippetExists marks a create whose ID is already taken in the global
// library.
var ErrSnippetExists = errors.New("prompt snippet already exists")

// ErrSnippetNotFound marks an update, delete or reference lookup whose
// snippet ID is not in the library.
var ErrSnippetNotFound = errors.New("prompt snippet not found")

// PromptSnippet is one entry of the Server's global snippet library.
// Version is the content digest of the exact stored Markdown body
// (SnippetVersion), recomputed by the Server on every body change; it is
// never accepted from a client. UpdatedAt is the Server clock in RFC 3339
// UTC when the stored content last changed.
type PromptSnippet struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Body        string   `json:"body"`
	Version     string   `json:"version"`
	UpdatedAt   string   `json:"updated_at"`
}

// SnippetVersion is the stable content hash of the exact Markdown body: the
// lowercase hex SHA-256 of its UTF-8 bytes. Two snippets with the same body
// share a version; an edit that keeps the body byte-identical keeps the
// version, and any body change yields a new one.
func SnippetVersion(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// SnippetInput carries the mutable fields a create or update writes. A
// create's ID comes from the request body and is validated with ValidID; an
// update's ID is the request target. The Server fills Version and UpdatedAt.
// An update replaces Name, Description, Tags and Body as one whole.
type SnippetInput struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Body        string   `json:"body"`
}

// NormalizeSnippetInput validates one write and returns the record to store.
// The Markdown body is stored exactly as submitted — never trimmed or
// rewritten — so its version always hashes the exact bytes the admin wrote;
// a body that is empty or only whitespace is refused as blank. Display
// fields are trimmed, empty tags dropped, duplicate tags removed in
// first-seen order and every bound checked. It is the single implementation
// of the snippet write rules: the Server calls it before persisting and both
// the HTTP layer and tests rely on its sentinel errors.
func NormalizeSnippetInput(in SnippetInput) (SnippetInput, error) {
	out := SnippetInput{
		Name:        strings.TrimSpace(in.Name),
		Description: strings.TrimSpace(in.Description),
		Body:        in.Body,
	}
	if strings.TrimSpace(out.Body) == "" {
		return out, fmt.Errorf("%w: body is empty", ErrSnippetInvalid)
	}
	if len(out.Body) > MaxSnippetBodyBytes {
		return out, fmt.Errorf("%w: body exceeds %d bytes", ErrSnippetInvalid, MaxSnippetBodyBytes)
	}
	if out.Name == "" {
		return out, fmt.Errorf("%w: name is empty", ErrSnippetInvalid)
	}
	if n := len([]rune(out.Name)); n > MaxSnippetNameRunes {
		return out, fmt.Errorf("%w: name exceeds %d characters", ErrSnippetInvalid, MaxSnippetNameRunes)
	}
	if n := len([]rune(out.Description)); n > MaxSnippetDescriptionRunes {
		return out, fmt.Errorf("%w: description exceeds %d characters", ErrSnippetInvalid, MaxSnippetDescriptionRunes)
	}
	seen := map[string]bool{}
	for _, t := range in.Tags {
		tag := strings.TrimSpace(t)
		if tag == "" || seen[tag] {
			continue
		}
		if n := len([]rune(tag)); n > MaxSnippetTagRunes {
			return out, fmt.Errorf("%w: tag exceeds %d characters", ErrSnippetInvalid, MaxSnippetTagRunes)
		}
		seen[tag] = true
		out.Tags = append(out.Tags, tag)
	}
	if len(out.Tags) > MaxSnippetTags {
		return out, fmt.Errorf("%w: more than %d tags", ErrSnippetInvalid, MaxSnippetTags)
	}
	return out, nil
}

// SnippetReferences answers "which identities currently mount snippet id?".
// The unified TeamIdentity (B1b) is the future source of this relation; until
// it lands the Server answers an empty reference list for every existing
// snippet, and the field stays a JSON array (never null) so consumers can
// iterate without a nil check.
type SnippetReferences struct {
	SnippetID string   `json:"snippet_id"`
	Version   string   `json:"version,omitempty"`
	Refs      []string `json:"refs"`
}
