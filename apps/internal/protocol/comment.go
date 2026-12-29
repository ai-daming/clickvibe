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
	// RecommendedOption, when non-empty, marks the one option the asker
	// recommends; its value equals one member of Options after the shared
	// normalization. Empty means no recommendation and keeps historical
	// comments and free-form questions unchanged.
	RecommendedOption string `json:"recommended_option,omitempty"`
	// QuestionID binds a user's option reply to the exact question the
	// options belong to; empty for ordinary free-form comments.
	QuestionID string `json:"question_id,omitempty"`
	// ExpectedWaitID binds the comment to the waiting instance the caller
	// saw (#876), with the same semantics as Action.ExpectedWaitID: nil
	// means a legacy caller with no expectation (no enforcement); a
	// non-empty value must match the current live wait identity; an
	// explicit empty string is a stale or unknown identity and is refused
	// before the comment is posted.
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
