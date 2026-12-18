// Package comments carries the comment wire format shared by the local
// (GitSocial) and GitHub backends: a hidden HTML comment marker at the end
// of the rendered Markdown stores the machine metadata (role, request ID,
// nanosecond write time) so repeated writes are recognised.
package comments

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

var (
	requestIDRe = regexp.MustCompile(`\A[A-Za-z0-9_-]+\z`)
	// bodyRe anchors the full encoded body: the rendered role header, the
	// complete original text, and exactly one trailing marker.
	bodyRe = regexp.MustCompile(`(?s)\A\*\*(Lead|User|Assistant)\*\*\n\n(.*)\n\n<!-- cv:([A-Za-z0-9_-]+):([0-9]+) -->\z`)
)

var roleNames = map[string]string{"user": "User", "lead": "Lead", "assistant": "Assistant"}

// oneLine flattens a wrapped cause into a single short line.
func oneLine(err error) string {
	return strings.ReplaceAll(strings.TrimSpace(err.Error()), "\n", " ")
}

// Encode renders one machine comment: the role header, the complete
// original text, and the hidden marker carrying the request ID and the
// write time (time.Now, never c.At).
func Encode(c protocol.Comment) string {
	return "**" + roleNames[c.Role] + "**\n\n" + c.Text + "\n\n<!-- cv:" + c.RequestID + ":" + strconv.FormatInt(time.Now().UnixNano(), 10) + " -->"
}

// Decode maps one own comment in the anchored marker format into the
// protocol shape; any other comment stays a native user comment with the
// host's text, author and time.
func Decode(c protocol.Comment, own bool) protocol.Comment {
	if own {
		if m := bodyRe.FindStringSubmatch(c.Text); m != nil {
			if ns, err := strconv.ParseInt(m[4], 10, 64); err == nil {
				return protocol.Comment{
					ID:        c.ID,
					Role:      strings.ToLower(m[1]),
					Text:      m[2],
					At:        time.Unix(0, ns),
					RequestID: m[3],
				}
			}
		}
	}
	return protocol.Comment{ID: c.ID, Role: "user", Author: c.Author, Text: c.Text, At: c.At}
}

// Write applies one comment at most once: validate, accept an identical
// already-present comment, refuse a conflicting one, write once and let
// the read back decide — a missing or conflicting comment after the write
// is an error even when the write reported success.
func Write(c protocol.Comment, read func() ([]protocol.Comment, error), write func(string) error) error {
	if roleNames[c.Role] == "" || !requestIDRe.MatchString(c.RequestID) {
		return fmt.Errorf("comment write: invalid role or request ID")
	}
	// find reports whether c is already applied (id) or conflicts with an
	// earlier comment under the same request ID.
	find := func(cs []protocol.Comment) (applied, conflict bool) {
		for _, e := range cs {
			if e.RequestID != c.RequestID {
				continue
			}
			return e.Role == c.Role && e.Text == c.Text, e.Role != c.Role || e.Text != c.Text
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
