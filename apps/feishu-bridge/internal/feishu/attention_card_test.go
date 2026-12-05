package feishu

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestRenderAttentionCardWire(t *testing.T) {
	const requester = "ou_0123456789abcdef0123456789abcdef"
	const forged = "<at id=all></at>"
	const core = "## Finding\n- **Keep** the `receipt` " + forged + " &lt;at id=all>&#60;/at>"
	for _, tc := range []struct {
		phase, title, color string
	}{
		{"needs_input", "等待补充信息", "orange"},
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
