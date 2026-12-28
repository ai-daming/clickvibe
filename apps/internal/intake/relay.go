package intake

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// noteTextMaxRunes bounds one relayed comment's content. It mirrors the
// draft body budget (dialog 的 maxBodyRunes) so an oversized relay is
// refused before any external write instead of being clipped into
// different words.
const noteTextMaxRunes = 64000

// relayAccess carries this round's controlled natural-language handoff
// (#999). The tool exists only on rounds whose conversation carries issue
// associations supplied by the Connector; the model can neither add nor
// widen the target set, and no argument accepts a project, sender or
// credential. Ordinary questions never call it: the prompt contract makes
// clear that any ambiguity about target, visibility or content is resolved
// by asking the user, never by sending.
type relayAccess struct {
	// associated is the round's fixed association set from the Connector —
	// the permission boundary: only these issues may ever be written, and
	// on a shared round it is already narrowed to the disclosed set.
	associated []string
	// disclosed is the set of issue identities the Connector itself
	// confirmed disclosed in this round's scope (on a shared group-topic
	// round the topic's confirmed binding facts; otherwise the round's own
	// associations). Ambiguity is judged against THIS set, never the
	// personal intersection: a single permitted target inside several
	// publicly disclosed candidates is still a real ambiguity that only
	// the user's explicit number resolves — the permission filter must
	// not silently collapse it (#999).
	disclosed []string
	// spoken is this round's trusted verbatim user speech (the judgable
	// words behind the quote boundary, never quoted or historical text).
	// It is the required authorization basis: the tool exists only on a
	// round with non-empty judgable speech, and every relayed text must be
	// an exact verbatim excerpt of it.
	spoken string
	// captured is the single relay request recorded this round; a second
	// call with different content is refused instead of silently widened.
	captured *dialog.RelayNote
}

func newRelayAccess(associated, disclosed []string) *relayAccess {
	return &relayAccess{associated: associated, disclosed: disclosed}
}

// setSpoken installs this round's trusted speech. An empty judgable speech
// (a quote-only message whose own utterance is empty) disables the tool:
// nothing typed this round can authorize a relay.
func (r *relayAccess) setSpoken(spoken string) {
	if strings.TrimSpace(spoken) == "" {
		r.spoken = ""
		return
	}
	r.spoken = spoken
}

// enabled reports whether the tool may act this round.
func (r *relayAccess) enabled() bool { return r.spoken != "" }

// note returns the round's recorded relay request, or nil.
func (r *relayAccess) note() *dialog.RelayNote {
	return r.captured
}

// targets returns this round's permitted relay target set: the round's
// fixed associations, already narrowed by the service on a shared round
// to the Connector's confirmed topic-disclosed binding facts (#999
// review fix). Authorization permission is judged against this set.
func (r *relayAccess) targets() []string { return r.associated }

// disclosedTargets returns the scope's confirmed disclosed issue set —
// the ambiguity basis for both the omit-number fill and the isolated
// intent verification's uniqueness grounding (#999).
func (r *relayAccess) disclosedTargets() []string { return r.disclosed }

// relayClarification is the actionable clarification returned when the
// isolated relay-intent verification does not confirm an explicit,
// unambiguous handoff: nothing was sent, and the user is told exactly what
// to restate.
func relayClarification(issue string) string {
	return "本次没有发送任何工单评论：你的消息里没有明确的转交指令，或目标工单（当前候选 #" + issue + "）、要逐字发送的内容或可见范围不够清楚。如需转交，请直接回复：要转交的工单、要发送的原文（将逐字作为该工单的公开评论，团队可见），确认后我再发送。"
}

// relayNoteTool is the controlled handoff tool. Its description states the
// user-facing contract: only an explicit, unambiguous relay instruction on
// the current message triggers a call; anything else is a plain answer.
var relayNoteTool = modeltools.Definition{Name: "cv_ticket_note", Description: "把用户在本条消息中明确要求转交给团队的内容，作为一条工单评论发送（受控转交）。仅当同时满足：用户本条消息明确要求转交给团队；目标工单是本轮已关联工单之一且无歧义；要发送的内容逐字明确、可见范围清楚。内容必须逐字取自用户指定的文字，不得附加草稿、待办答复或其他上下文。目标不明、内容含糊或用户只是提问/讨论时，一律不调用本工具，改为向用户澄清。", Schema: json.RawMessage(`{"type":"object","properties":{"issue":{"type":"string","description":"目标工单 ID，只能取本轮已关联工单"},"text":{"type":"string","description":"逐字发送的评论内容"}},"required":["issue","text"],"additionalProperties":false}`)}

// tools wires cv_ticket_note into the round's tool chain.
func (r *relayAccess) tools(h modeltools.Handler) modeltools.Handler {
	h.Definitions = append(h.Definitions, relayNoteTool)
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		if name != "cv_ticket_note" {
			return next(id, name, args)
		}
		var q struct {
			Issue string
			Text  string
		}
		if len(strings.TrimSpace(string(args))) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(args)))
			dec.DisallowUnknownFields()
			if dec.Decode(&q) != nil {
				return modeltools.Reply("", errors.New("参数无效"))
			}
		}
		issue := strings.TrimSpace(q.Issue)
		text := strings.TrimSpace(q.Text)
		// 单一可信目标（#999 review fix）：目标由系统上下文唯一确定时才允
		// 许省略编号——唯一性以本轮范围的已公开绑定集为准，不是个人关联：
		// 群内公开多个工单而个人只关联其中一个时，缺编号是真实歧义，权限
		// 过滤不得自动消解它。多个候选或无候选一律澄清，绝不猜测。先归
		// 一化目标，再进入统一的校验链，避免省略编号绕过任何后续检查。
		if issue == "" {
			switch {
			case len(r.disclosed) == 1 && slices.Contains(r.associated, r.disclosed[0]):
				issue = r.disclosed[0]
			default:
				return modeltools.Reply("", errors.New("目标工单不唯一，禁止省略编号转交；请向用户澄清要转交哪个工单"))
			}
		}
		switch {
		case !r.enabled():
			// No trusted current speech this round: quotes, history and
			// boundary-less legacy messages cannot authorize a relay, and a
			// forged or premature call is refused before anything is recorded.
			return modeltools.Reply("", errors.New("本轮没有可判定的当前原话，禁止转交；转交授权只能来自用户本条消息的明确原话"))
		case !slices.Contains(r.associated, issue):
			return modeltools.Reply("", errors.New("目标工单不在本轮已关联工单内，禁止转交；请向用户澄清"))
		case text == "":
			return modeltools.Reply("", errors.New("缺少要转交的内容：内容不明确时不得转交，请向用户澄清"))
		case !strings.Contains(r.spoken, text):
			// The relayed comment must be the words the user designated this
			// round, verbatim. A paraphrase, a fabricated summary or anything
			// drawn from quoted or historical text is refused so the model can
			// only ever send what the user actually wrote.
			return modeltools.Reply("", errors.New("转交内容不是用户本轮原话中逐字指定的文字，禁止转交；请让用户在本条消息中明确写出要逐字发送的内容"))
		case len([]rune(text)) > noteTextMaxRunes:
			return modeltools.Reply("", errors.New("转交内容超过字数上限，请让用户缩短后重试"))
		}
		if r.captured != nil && (r.captured.Issue != issue || r.captured.Text != text) {
			return modeltools.Reply("", errors.New("本轮已有其他转交请求"))
		}
		r.captured = &dialog.RelayNote{Issue: issue, Text: text}
		return modeltools.Reply("已登记转交请求，等待系统校验权限并发送结果。", nil)
	}
	return h
}
