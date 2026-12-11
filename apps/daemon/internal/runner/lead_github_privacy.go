package runner

import (
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// The metadata write-authorization screen (issue #420): the exact payload a
// Lead-authorized journal is about to write to a public GitHub field must
// never quote the task's private human context — the carried reply and
// steering texts plus the durable reply history (resolved attention replies
// and retained Lead-mailbox human replies). The retired per-task audit
// envelope screened the same material through internal/audit; upstream moved
// audit to a stateless judge with no per-task history, so the private-
// context half of the policy lives here at the write boundary while the
// stateless judge keeps covering credential/path shapes. The screen is
// bounded and fails closed: a history that cannot be read or bounded defers
// the write instead of trusting an unproven payload.

// Bounds mirror the retired envelope's provenance caps.
const (
	// leadMaxHistoryReplies bounds the resolved replies joined into the
	// screen. The read probes one entry past the bound so a task sitting
	// exactly at it still proves its history fully loaded; more than that
	// is excessive history and fails closed.
	leadMaxHistoryReplies = 64
	// leadMaxTranscriptRunes bounds one transcript entry's normalized
	// pattern; a longer entry cannot be patterned and fails the screen
	// closed.
	leadMaxTranscriptRunes = 2000
	// leadMaxTranscriptTexts bounds the pattern count per screen; past it
	// the screen fails closed instead of silently dropping coverage.
	leadMaxTranscriptTexts = 200
	// leadMinBoundaryRunes: transcript entries shorter than this still
	// match, but only at whole-token boundaries so generic short ordinary
	// words cannot cause false-positive refusals of unrelated payloads.
	leadMinBoundaryRunes = 12
)

// Fixed screen classifications. They never reach a diagnostic verbatim:
// a suspect screen defers the write with one bounded static cause and no
// quote claim, because the screen itself could not be proven complete.
const (
	leadScreenUnreadable = "history-unreadable"   // reply history could not be loaded
	leadScreenOverCap    = "history-over-cap"     // reply history exceeds leadMaxHistoryReplies
	leadScreenOversize   = "transcript-oversized" // an entry exceeds the pattern budget
)

// leadTranscriptPattern is one whitespace-flexible verbatim pattern for a
// private entry or one of its lines. boundary marks short entries, which
// match only at whole-token boundaries.
type leadTranscriptPattern struct {
	pattern  *regexp.Regexp
	boundary bool
}

// leadPrivateWriteScreen is one task's private-context screen for metadata
// write authorization.
type leadPrivateWriteScreen struct {
	patterns []leadTranscriptPattern
	suspect  string // fixed classification when the screen failed closed
}

// leadPrivateWriteScreenFor builds the screen for one task snapshot from the
// carried reply and steering texts plus the bounded local reply history.
// The read is a pure local store query; no remote I/O is added. A history
// that cannot be read, is over budget, or carries an unpatterning entry
// fails the screen closed.
func leadPrivateWriteScreenFor(ctx context.Context, db *store.Store, task *store.Task) leadPrivateWriteScreen {
	screen := leadPrivateWriteScreen{}
	if task.ID == "" {
		return leadPrivateWriteScreen{suspect: leadScreenUnreadable}
	}
	if err := ctx.Err(); err != nil {
		return leadPrivateWriteScreen{suspect: leadScreenUnreadable}
	}
	history, err := db.ResolvedReplies(ctx, task.ID, leadMaxHistoryReplies+1)
	if err != nil {
		return leadPrivateWriteScreen{suspect: leadScreenUnreadable}
	}
	if len(history) > leadMaxHistoryReplies {
		return leadPrivateWriteScreen{suspect: leadScreenOverCap}
	}
	seen := map[string]bool{}
	add := func(text string) {
		for _, line := range strings.Split(text, "\n") {
			screen.addLine(line, seen)
		}
		screen.addLine(text, seen)
	}
	if strings.TrimSpace(task.ReplyText) != "" {
		add(task.ReplyText)
	}
	for _, entry := range task.Steering {
		if strings.TrimSpace(entry) != "" {
			add(entry)
		}
	}
	for _, entry := range history {
		if strings.TrimSpace(entry) != "" {
			add(entry)
		}
	}
	return screen
}

// addLine compiles one entry (or one of its lines). Patterns are built from
// the fields-folded, inert-control-stripped form; the separator class makes
// them match any re-quoting whose whitespace folds the same way, including
// across newlines in a multi-line field.
func (s *leadPrivateWriteScreen) addLine(text string, seen map[string]bool) {
	normalized := strings.Join(strings.Fields(leadStripInertControls(text)), " ")
	if normalized == "" || seen[normalized] {
		return
	}
	if len([]rune(normalized)) > leadMaxTranscriptRunes || len(s.patterns) >= leadMaxTranscriptTexts {
		s.suspect = leadScreenOversize
		return
	}
	seen[normalized] = true
	quoted := strings.ReplaceAll(regexp.QuoteMeta(normalized), " ", leadSeparatorClass)
	pattern, err := regexp.Compile("(?:" + quoted + ")")
	if err != nil {
		s.suspect = leadScreenOversize
		return
	}
	s.patterns = append(s.patterns, leadTranscriptPattern{
		pattern:  pattern,
		boundary: len([]rune(normalized)) < leadMinBoundaryRunes,
	})
}

// leadSeparatorClass matches the whitespace runs strings.Fields folds, so a
// transcript quoted back in different spacing (NBSP, tabs, a line break)
// still matches its pattern.
const leadSeparatorClass = `(?:[\t\n\v\f\r \p{Z}\x{0085}])*`

// quotesPrivateTranscript reports whether the payload quotes any screened
// private text. The payload is judged on its inert-control-stripped,
// CRLF-folded form with whitespace kept: patterns are separator-flexible,
// so a quote re-flowed across lines still matches.
func (s leadPrivateWriteScreen) quotesPrivateTranscript(payload string) bool {
	if s.suspect != "" {
		// The caller defers on a suspect screen before consulting this
		// method: an unproven screen never claims a confirmed quote.
		return false
	}
	field := leadStripInertControls(strings.ReplaceAll(payload, "\r\n", "\n"))
	if field == "" {
		return false
	}
	for _, t := range s.patterns {
		for from := 0; from < len(field); {
			loc := t.pattern.FindStringIndex(field[from:])
			if loc == nil {
				break
			}
			start, end := from+loc[0], from+loc[1]
			if !t.boundary || leadTokenBounded(field, start, end) {
				return true
			}
			// An embedded short match is harmless. Advance one rune to
			// keep looking, including for an overlapping whole-token match.
			_, size := utf8.DecodeRuneInString(field[start:])
			from = start + size
		}
	}
	return false
}

// leadStripInertControls drops control characters while keeping whitespace,
// so a transcript pattern never carries a rune its target text can no
// longer contain.
func leadStripInertControls(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
}

// leadTokenBounded reports whether the match [s,e) sits on whole-token
// boundaries in text: the runes immediately before and after must be absent
// or outside [A-Za-z0-9_]. An embedded run inside a longer word must not
// match (multibyte UTF-8 continuation bytes never fall in that ASCII class).
func leadTokenBounded(text string, s, e int) bool {
	return !(s > 0 && leadIsWordByte(text[s-1])) && !(e < len(text) && leadIsWordByte(text[e]))
}

func leadIsWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
