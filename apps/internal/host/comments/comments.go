// Package comments carries the comment wire format shared by the local
// (GitSocial) and GitHub backends: a hidden HTML comment marker at the end
// of the rendered Markdown stores the machine metadata (role, request ID,
// nanosecond write time, and optional question metadata) so repeated writes
// are recognised and question options survive a round trip.
package comments

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var (
	requestIDRe = regexp.MustCompile(`\A[A-Za-z0-9_-]+\z`)
	// bodyRe anchors the full encoded body: the rendered role header, the
	// complete original text, and exactly one trailing marker. The optional
	// last field is a base64url JSON payload emitted only when QuestionID
	// or Options is set; legacy markers without it still decode.
	bodyRe = regexp.MustCompile(`(?s)\A\*\*(Lead|User|Assistant)\*\*\n\n(.*)\n\n<!-- cv:([A-Za-z0-9_-]+):([0-9]+)(?::([A-Za-z0-9_-]+))? -->\z`)
)

var roleNames = map[string]string{"user": "User", "lead": "Lead", "assistant": "Assistant"}

// markerMeta is the optional extended marker payload. Base64url keeps
// arbitrary option text from closing the HTML comment, adding a second
// marker or changing the visible comment body.
type markerMeta struct {
	QuestionID string   `json:"question_id,omitempty"`
	Options    []string `json:"options,omitempty"`
	// RecommendedOption carries the question's one recommended choice
	// (#1065); omitted for questions without a recommendation so legacy
	// payloads and the legacy marker shape stay byte for byte unchanged.
	RecommendedOption string `json:"recommended_option,omitempty"`
}

// oneLine flattens a wrapped cause into a single short line.
func oneLine(err error) string {
	return strings.ReplaceAll(strings.TrimSpace(err.Error()), "\n", " ")
}

// Encode renders one machine comment: the role header, the complete
// original text, and the hidden marker carrying the request ID and the
// write time (time.Now, never c.At). Comments without QuestionID or
// Options keep the legacy two-value marker byte for byte, so older
// readers still recognise them.
func Encode(c protocol.Comment) string {
	body := "**" + roleNames[c.Role] + "**\n\n" + c.Text + "\n\n<!-- cv:" + c.RequestID + ":" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if c.QuestionID != "" || len(c.Options) > 0 || c.RecommendedOption != "" {
		// A struct of strings and string slices always marshals.
		payload, _ := json.Marshal(markerMeta{QuestionID: c.QuestionID, Options: c.Options, RecommendedOption: c.RecommendedOption})
		body += ":" + base64.RawURLEncoding.EncodeToString(payload)
	}
	return body + " -->"
}

// decodeMeta parses the optional base64url JSON payload. A malformed
// payload yields ok false so the caller never trusts partial metadata.
func decodeMeta(raw string) (markerMeta, bool) {
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return markerMeta{}, false
	}
	var meta markerMeta
	if err := json.Unmarshal(payload, &meta); err != nil {
		return markerMeta{}, false
	}
	return meta, true
}

// Decode maps one own comment in the anchored marker format into the
// protocol shape; any other comment stays a native user comment with the
// host's text, author and time.
func Decode(c protocol.Comment, own bool) protocol.Comment {
	if own {
		if m := bodyRe.FindStringSubmatch(c.Text); m != nil {
			if ns, err := strconv.ParseInt(m[4], 10, 64); err == nil {
				meta := markerMeta{}
				ok := true
				if m[5] != "" {
					meta, ok = decodeMeta(m[5])
				}
				if ok {
					return protocol.Comment{
						ID:                c.ID,
						Role:              strings.ToLower(m[1]),
						Text:              m[2],
						At:                time.Unix(0, ns),
						RequestID:         m[3],
						Options:           meta.Options,
						RecommendedOption: meta.RecommendedOption,
						QuestionID:        meta.QuestionID,
					}
				}
			}
		}
	}
	return protocol.Comment{ID: c.ID, Role: "user", Author: c.Author, Text: c.Text, At: c.At}
}

// Write applies one comment at most once: validate, accept an identical
// already-present comment, refuse a conflicting one, write once and let
// the read back decide — a missing or conflicting comment after the write
// is an error even when the write reported success. Identity covers the
// question metadata as well as role and text.
func Write(c protocol.Comment, read func() ([]protocol.Comment, error), write func(string) error) error {
	if roleNames[c.Role] == "" || !requestIDRe.MatchString(c.RequestID) {
		return fmt.Errorf("comment write: invalid role or request ID")
	}
	// JSON cannot faithfully carry invalid UTF-8. Refuse it before writing
	// instead of letting the marker decode to different text later.
	if !utf8.ValidString(c.QuestionID) {
		return fmt.Errorf("comment write: invalid question ID")
	}
	for _, option := range c.Options {
		if !utf8.ValidString(option) {
			return fmt.Errorf("comment write: invalid option text")
		}
	}
	if !utf8.ValidString(c.RecommendedOption) {
		return fmt.Errorf("comment write: invalid recommended option text")
	}
	// find reports whether c is already applied (id) or conflicts with an
	// earlier comment under the same request ID.
	find := func(cs []protocol.Comment) (applied, conflict bool) {
		for _, e := range cs {
			if e.RequestID != c.RequestID {
				continue
			}
			same := e.Role == c.Role && e.Text == c.Text &&
				e.QuestionID == c.QuestionID && slices.Equal(e.Options, c.Options) &&
				e.RecommendedOption == c.RecommendedOption
			return same, !same
		}
		return false, false
	}
	existing, err := read()
	if err != nil {
		return fmt.Errorf("comment write: read before write: %s", oneLine(err))
	}
	if applied, conflict := find(existing); applied {
		return nil
	} else if conflict {
		return fmt.Errorf("comment write: request ID already used with different content")
	}
	writeErr := write(Encode(c))
	after, err := read()
	if err != nil {
		if writeErr != nil {
			return fmt.Errorf("comment write: read back: %s; write: %s", oneLine(err), oneLine(writeErr))
		}
		return fmt.Errorf("comment write: read back: %s", oneLine(err))
	}
	if applied, conflict := find(after); applied {
		return nil
	} else if conflict {
		return fmt.Errorf("comment write: request ID read back with different content")
	}
	if writeErr != nil {
		return fmt.Errorf("comment write: %s", oneLine(writeErr))
	}
	return fmt.Errorf("comment write: comment missing after the write")
}
