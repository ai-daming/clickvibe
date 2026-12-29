package connector

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// questionChoices carries one Lead question's explicit answer choices and
// its recommended option (#1065). The values come either from the real-time
// Lead question Comment the connector verified against the desk (its
// RequestID equals the live Item.QuestionID) or from the persisted original
// Lead comment read back through the desk's Discussion for a persisted
// needs_input wait — never from anything user-editable.
type questionChoices struct {
	// QuestionID is the question the choices belong to: the live
	// Item.QuestionID of a running Team, or the persisted Result.WaitID of
	// a needs_input hold.
	QuestionID string
	Options    []string
	// Recommend marks the one recommended option; empty means none. It is
	// a display marker only — the click binds the exact option value.
	Recommend string
}

// forQuestion returns the choices to render on this item's card, or nil
// when the item is not the exact waiting question the choices belong to.
// A running Team's active Lead question is the item's live QuestionID; a
// persisted needs_input hold is the Result's verified wait identity (and
// keeps no live QuestionID). A proposal wait, an approval, a paused or
// legacy needs_input without a verified wait never shows choices, and a
// replaced question never shows the old options. The signed bind carries
// that same wait_id, and the server re-checks it at write time.
func (ch questionChoices) forQuestion(item protocol.Item) []string {
	if ch.QuestionID == "" || len(ch.Options) == 0 || item.Proposal != nil {
		return nil
	}
	switch item.Status {
	case "running":
		if item.QuestionID == "" || item.QuestionID != ch.QuestionID {
			return nil
		}
	case "needs_input":
		// The persisted hold's wait identity is its stored result's WaitID;
		// it is distinct from an open proposal's ask (proposalWaitID).
		if item.Result == nil || item.Result.Kind != protocol.ResultNeedsInput || item.Result.WaitID == "" ||
			item.Result.WaitID != ch.QuestionID {
			return nil
		}
	default:
		return nil
	}
	if waitID(item) != ch.QuestionID {
		return nil
	}
	if opts := protocol.NormalizeOptions(ch.Options); len(opts) > 0 {
		return opts
	}
	return nil
}

// optionButtonName is the stable Feishu button name of the i-th rendered
// choice. Names must be unique inside one card, so the index — never the
// option text — is part of the name.
func optionButtonName(i int, recommended bool) string {
	if recommended {
		return "option_recommended_btn_" + strconv.Itoa(i)
	}
	return "option_btn_" + strconv.Itoa(i)
}

// optionLabel is the full option text shown on its button. A long option is
// not clipped on the card: the button always carries the complete choice.
func optionLabel(option string, recommended bool) string {
	if recommended {
		return "★推荐 · " + option
	}
	return option
}

// askListLine is the option listing appended to the plain Lead ask text.
// Long choices stay complete there too (each on its own line when long).
func askListLine(options []string, recommend string) string {
	long := false
	for _, o := range options {
		if len([]rune(o)) > 24 {
			long = true
			break
		}
	}
	mark := func(o string) string {
		if o == recommend {
			return "★推荐 " + o
		}
		return o
	}
	if long {
		out := "可选："
		for _, o := range options {
			out += "\n· " + mark(o)
		}
		return out + "\n（点选答复卡片或自由输入均可）"
	}
	parts := make([]string, 0, len(options))
	for _, o := range options {
		parts = append(parts, mark(o))
	}
	return "可选：" + strings.Join(parts, " ／ ") + "（点选答复卡片或自由输入均可）"
}

// replyFailureText is the operator-facing line for a reply the Server refused
// or failed before it landed: the Server's own reason stays first, followed by
// the recovery — re-check the current card facts or simply type the answer in
// the free-input box. It never reads as a submitted answer. A refused option
// click keeps the card's free-input form on top of its processing card, so
// the fallback stays available (or the fresh card / Web Console does).
func replyFailureText(reason string, option bool) string {
	if option {
		return reason + " 本次所选答复未写入；请刷新卡片查看最新问题后重选，或直接在输入框自由输入答复。 " + cardGuidance
	}
	return reason + " 本次答复未写入；请刷新卡片查看最新问题，或在输入框自由输入答复。 " + cardGuidance
}

// persistedQuestionChoices returns the original Lead question's choices for
// a persisted needs_input hold, read from the issue's existing Discussion.
// It returns a zero value (no option buttons, the free-input form stays)
// whenever the item is not a persisted ResultNeedsInput wait with a verified
// WaitID, the Discussion read fails, its latest state or wait identity no
// longer matches the card being rendered, or no Lead comment carries that
// exact RequestID. Ordinary needs_input cards without a verified question
// wait, proposals and every other status never reach the desk read.
func (h *feishuHub) persistedQuestionChoices(ctx context.Context, item protocol.Item) questionChoices {
	if item.Status != "needs_input" || item.Proposal != nil || item.WaitKind != "" {
		return questionChoices{}
	}
	if item.Result == nil || item.Result.Kind != protocol.ResultNeedsInput || item.Result.WaitID == "" {
		return questionChoices{}
	}
	return h.persistedChoicesFor(ctx, item, item.Result.WaitID)
}

// persistedChoicesFor reads the original Lead question with this exact wait
// identity back through the desk's Discussion and returns its choices only
// while the read-back item is still the same persisted needs_input hold.
func (h *feishuHub) persistedChoicesFor(ctx context.Context, item protocol.Item, qid string) questionChoices {
	if qid == "" || item.Status != "needs_input" || item.Proposal != nil || item.WaitKind != "" ||
		item.Result == nil || item.Result.Kind != protocol.ResultNeedsInput || item.Result.WaitID != qid {
		return questionChoices{}
	}
	live, cs, err := h.eng.desk.Discussion(ctx, item.Project, item.Issue.ID)
	if err != nil {
		h.logf("intake: 飞书持久提问选项读取未确认，保留自由输入: %s", errMessage(err, h.secrets))
		return questionChoices{}
	}
	// The read-back facts must still be the hold the card was rendered for:
	// a hold that moved on, closed or changed its wait shows no old choices.
	if live.Status != "needs_input" || live.Proposal != nil || live.WaitKind != "" ||
		live.QuestionID != "" || live.Result == nil || live.Result.Kind != protocol.ResultNeedsInput ||
		live.Result.WaitID != qid || waitID(live) != qid {
		return questionChoices{}
	}
	for _, c := range cs {
		// The persisted match is the verified wait identity plus the Lead
		// comment's RequestID and its explicit options. The live needs_input
		// flag (Comment.NeedsInput) is never part of the stored comment wire
		// format, so it must not gate the match here; proposals, approvals
		// and other waits are already excluded by the item guards above.
		if c.Role != "lead" || c.RequestID != qid {
			continue
		}
		opts := protocol.NormalizeOptions(c.Options)
		if len(opts) == 0 {
			return questionChoices{}
		}
		rec, _ := protocol.NormalizeRecommendedOption(opts, c.RecommendedOption)
		return questionChoices{QuestionID: qid, Options: opts, Recommend: rec}
	}
	return questionChoices{}
}

// resolveCardChoices is the single rule a card's choices come from (#1065):
// the choices already carried for this card when they belong to its exact
// waiting question (the real-time answer card path), otherwise — for a
// persisted needs_input hold with a verified wait — the original Lead
// question read back from the desk's Discussion, bounded by the request's
// remaining budget. Every other card keeps no choices.
func (h *feishuHub) resolveCardChoices(ctx context.Context, item protocol.Item, ch questionChoices) questionChoices {
	if len(ch.forQuestion(item)) > 0 {
		return ch
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, fsNoticeTimeout)
		defer cancel()
	}
	return h.persistedQuestionChoices(ctx, item)
}
