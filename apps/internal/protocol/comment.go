package protocol

import (
	"fmt"
	"strings"
	"time"
)

// Native comments have no RequestID. For server notices, a non-empty ID
// identifies an existing channel message to update in place.
type Comment struct {
	ID        string    `json:"id,omitempty"`
	RequestID string    `json:"request_id,omitempty"`
	Role      string    `json:"role"` // user, lead, assistant
	Author    string    `json:"author,omitempty"`
	Text      string    `json:"text"`
	At        time.Time `json:"at,omitempty"`

	// Options lists the explicit answer choices attached to the question,
	// when the asker provided them. Empty means a free-form question.
	Options []string `json:"options,omitempty"`
	// QuestionID binds a user's option reply to the exact question the
	// options belong to; empty for ordinary free-form comments.
	QuestionID string `json:"question_id,omitempty"`
	// ExpectedWaitID binds the comment to the waiting instance the caller
	// saw (#876). A nil field keeps legacy behavior: callers that never
	// heard of the identity are not refused. A non-nil value — including
	// the empty string — must match the issue's current verifiable wait
	// identity before the comment is written.
	ExpectedWaitID *string `json:"expected_wait_id,omitempty"`

	NeedsInput bool `json:"-"` // Live Team signal, never part of the stored comment.
}

// Transcript renders the comments for the agents. Only the host owns the history.
func Transcript(comments []Comment) string {
	var b strings.Builder
	for _, c := range comments {
		label := c.Role
		if c.Author != "" {
			label += " " + c.Author
		}
		fmt.Fprintf(&b, "[%s] %s\n", label, c.Text)
	}
	return b.String()
}
