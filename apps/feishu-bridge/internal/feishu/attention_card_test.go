package feishu

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRenderAttentionCardWire(t *testing.T) {
	const requester = "ou_0123456789abcdef0123456789abcdef"
	const forged = "<at id=all></at>"
	const core = "## Finding\n- **Keep** the `receipt` " + forged + " &lt;at id=all>&#60;/at>"
	for _, tc := range []struct {
		phase, title, color string
	}{
		{"needs_input", "等待补充信息", "orange"},
		{PhaseReviewWait, "审查等待人工处理", "orange"},
		{PhaseReviewRoundLimit, "已达到审查轮次上限", "orange"},
		{"ready_to_merge", "等待合并审批", "orange"},
		{"reconcile_required", "需要人工核对", "red"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			wire, err := RenderAttentionCard(AttentionCardContent{
				Phase: tc.phase, Core: core + "\n```unclosed",
				Appendix: "Evidence\n```unclosed", Instructions: "指令 /resume",
				Link: "https://github.com/owner/repo/pull/42",
			}, []string{requester, requester, forged})
			if err != nil {
				t.Fatal(err)
			}
			type markdown struct{ Tag, Content string }
			var card struct {
				Schema string
				Header struct {
					Template string
					Title    markdown
				}
				Body struct {
					Elements []struct {
						Tag, Content string
						Expanded     *bool
						Elements     []markdown
					}
				}
			}
			if err := json.Unmarshal([]byte(wire), &card); err != nil {
				t.Fatal(err)
			}
			if card.Schema != "2.0" || card.Header.Template != tc.color || card.Header.Title.Content != tc.title {
				t.Fatalf("unexpected header: %+v", card.Header)
			}
			e := card.Body.Elements
			if len(e) != 5 || e[0].Tag != "markdown" || !strings.Contains(e[0].Content, "## Finding\n- **Keep** the `receipt`") ||
				strings.Contains(e[0].Content, "<") || e[1].Tag != "collapsible_panel" ||
				e[1].Expanded == nil || *e[1].Expanded || len(e[1].Elements) != 1 || e[1].Elements[0].Tag != "markdown" ||
				e[1].Elements[0].Content != "Evidence\n```unclosed" || e[2].Content != "<at id="+requester+"></at>" ||
				e[3].Content != "指令 /resume" || e[4].Content != "[查看 PR](https://github.com/owner/repo/pull/42)" {
				t.Fatalf("unexpected card elements: %+v", e)
			}
		})
	}
}

func TestRenderAttentionCardRejectsUnsafeLink(t *testing.T) {
	_, err := RenderAttentionCard(AttentionCardContent{
		Phase: "needs_input", Core: "Core", Link: "https://example.test/sensitive-search",
	}, nil)
	if !errors.Is(err, ErrAttentionCardInvalid) || strings.Contains(err.Error(), "example.test") {
		t.Fatalf("local validation: %v", err)
	}
}

func TestAttentionCardReplyBoundsNestedJSON(t *testing.T) {
	const (
		requester   = "ou_0123456789abcdef0123456789abcdef"
		link        = "https://github.com/owner/repo/pull/42"
		instruction = "回复「批准」或 /approve"
		core        = "## Core heading\n- **Blocking finding** with `receipt`\n"
		appendix    = "## Evidence\n"
	)
	// Within the rune limits, but the ampersands alone grow enough to
	// exceed the entire reply limit once both JSON layers are encoded.
	fill := strings.Repeat("&界🙂", 20) + strings.Repeat("&", 2500)
	card := AttentionCardContent{
		Phase: "ready_to_merge", Core: core + fill, Appendix: appendix + fill,
		Instructions: instruction, Link: link,
	}
	m := newMockFeishu(t)
	client := newTestClient(m.srv.URL, m.srv.Client())
	sent, err := client.ReplyAttentionCard(t.Context(), "om_root1", "size-regression", card, []string{requester}, nil)
	if err != nil || sent.MessageID != "om_reply" {
		t.Fatalf("send: %+v, %v", sent, err)
	}
	body := m.replyBodies.Load().([]byte)
	if len(body) > attentionReplyMaxBytes || !utf8.Valid(body) {
		t.Fatalf("encoded reply is %d bytes or invalid UTF-8", len(body))
	}
	var reply struct{ Content string }
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	type block struct {
		Content  string
		Elements []struct{ Content string }
	}
	var wire struct{ Body struct{ Elements []block } }
	if err := json.Unmarshal([]byte(reply.Content), &wire); err != nil {
		t.Fatal(err)
	}
	e := wire.Body.Elements
	if len(e) != 5 || len(e[1].Elements) != 1 {
		t.Fatalf("expected core, panel, mention, instruction and link, got %d elements", len(e))
	}
	if !strings.HasPrefix(e[0].Content, core) || !strings.HasSuffix(e[0].Content, "…") ||
		!strings.HasPrefix(e[1].Elements[0].Content, appendix) || !strings.HasSuffix(e[1].Elements[0].Content, "…") ||
		!strings.Contains(e[0].Content, "&界🙂") {
		t.Fatal("byte clipping lost the start of a Markdown block or altered its Unicode text")
	}
	if e[2].Content != "<at id="+requester+"></at>" || e[3].Content != instruction ||
		e[4].Content != "[查看 PR]("+link+")" {
		t.Fatal("byte clipping altered a trusted footer block")
	}
}
