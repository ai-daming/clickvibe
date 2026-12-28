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
	// associated is the round's fixed association set from the Connector.
	associated []string
	// captured is the single relay request recorded this round; a second
	// call with different content is refused instead of silently widened.
	captured *dialog.RelayNote
}

func newRelayAccess(associated []string) *relayAccess {
	return &relayAccess{associated: associated}
}

// captured returns the round's recorded relay request, or nil.
func (r *relayAccess) note() *dialog.RelayNote {
	return r.captured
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
		switch {
		case issue == "":
			return modeltools.Reply("", errors.New("缺少目标工单：目标不明确时不得转交，请向用户澄清"))
		case !slices.Contains(r.associated, issue):
			return modeltools.Reply("", errors.New("目标工单不在本轮已关联工单内，禁止转交；请向用户澄清"))
		case text == "":
			return modeltools.Reply("", errors.New("缺少要转交的内容：内容不明确时不得转交，请向用户澄清"))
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
