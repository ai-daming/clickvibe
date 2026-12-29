package connector

import "github.com/ai-daming/clickvibe/apps/internal/protocol"

// questionChoices carries one Lead question's explicit answer choices and
// its recommended option (#1065). The values come from the Lead question
// Comment the connector verified against the desk (its RequestID equals the
// live Item.QuestionID), never from anything user-editable.
type questionChoices struct {
	// QuestionID is the question the choices belong to: the live
	// Item.QuestionID the card was rendered for.
	QuestionID string
	Options    []string
	// Recommend marks the one recommended option; empty means none. It is
	// a display marker only — the click binds the exact option value.
	Recommend string
}

// forQuestion returns the choices to render on this item's card, or nil
// when the item is not the exact active Lead question the choices belong
// to: the rendered question must be the item's current wait (a running
// issue's live QuestionID), so a replaced question never shows the old
// options. The signed bind then carries that same wait_id, and the server
// re-checks it at write time.
func (ch questionChoices) forQuestion(item protocol.Item) []string {
	if ch.QuestionID == "" || len(ch.Options) == 0 {
		return nil
	}
	if item.Status != "running" || item.QuestionID == "" || item.QuestionID != ch.QuestionID {
		return nil
	}
	if waitID(item) != item.QuestionID {
		return nil
	}
	return ch.Options
}
