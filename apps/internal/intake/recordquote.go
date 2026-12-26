package intake

import "strings"

// recordQuoteStart and recordQuoteEnd mark the bounded quote block the
// Connector renders for a ticket-record reference (#953). The block shape
// is produced solely by the Connector's trusted recordQuote renderer on a
// validated reference; this package never synthesizes it.
const (
	recordQuoteStart = "[引用 "
	recordQuoteEnd   = "[引用结束]"
)

// spokenWords strips one leading trusted record-quote block (#953) from the
// current user message so every authorization check judges only the words
// the user typed this round. The quote stays in the discussion context —
// the full message, quote included, still reaches the round prompt, the
// history and the archive — but quoted ticket content is other people's or
// earlier records: it is background, never the sender's current utterance,
// so a quoted "开工" must not authorize a write. A message that does not
// carry the trusted block shape at its head is returned unchanged; the
// Connector joins the block to the user's words with a blank line.
func spokenWords(text string) string {
	if !strings.HasPrefix(text, recordQuoteStart) {
		return text
	}
	end := strings.Index(text, recordQuoteEnd)
	if end < 0 {
		// Not a well-formed trusted block: keep the whole text so nothing
		// typed by the user is silently dropped from the judged input.
		return text
	}
	return strings.TrimLeft(text[end+len(recordQuoteEnd):], "\n")
}
