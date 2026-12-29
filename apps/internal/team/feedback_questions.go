package team

import (
	"fmt"
	"slices"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Keep the persisted transcript and delivery digest unchanged. Only a
// server-bound reply may inherit context from a prior Lead question.
func feedbackQuestions(cs []protocol.Comment) map[string]int {
	questions := make(map[string]int)
	answers := make(map[string]int)
	for i, c := range cs {
		if c.Role == "lead" && c.RequestID != "" {
			questions[c.RequestID] = i + 1
		}
		if c.Role == "user" && c.ID != "" && questions[c.QuestionID] != 0 {
			answers[c.ID] = questions[c.QuestionID]
		}
	}
	return answers
}

func linkedAnswer(n int, text string) string {
	if n == 0 {
		return text
	}
	return fmt.Sprintf("%s (answer to feedback entry %d)", text, n)
}

func linkedFeedback(cs []protocol.Comment, questions map[string]int) string {
	if len(questions) == 0 {
		return ""
	}
	view := slices.Clone(cs)
	for i, c := range view {
		if c.Role == "user" {
			view[i].Text = linkedAnswer(questions[c.ID], c.Text)
		}
	}
	return protocol.Transcript(view)
}
