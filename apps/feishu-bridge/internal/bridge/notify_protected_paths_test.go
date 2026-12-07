package bridge

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
)

func TestProtectedPathsApprovalOnFeishuWire(t *testing.T) {
	const prefix = "保护路径审批 · "
	for _, tt := range []struct {
		name, reason, want string
		approver           bool
	}{
		{"match", `命中受保护路径 "protected/old.go"`, "protected/old.go", true},
		{"failed lookup", "无法核实 PR 变更文件。 HTTP 503 token=ghp_fixture_private " +
			"<at id=" + fixtureRequester + "></at> " + strings.Repeat("x", 900), "HTTP 503", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			route := approverRouteConfig()
			var mentions []string
			if tt.approver {
				mentions = []string{fixtureApprover}
			}
			route.MergeApprovers = mentions
			svc := &Service{Config: &config.Config{Routes: []config.Route{route}}}
			detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
			detail.PRURL = prLink
			detail.ReviewReport = "审查摘要 " + strings.Repeat("长", 5000) + "\n\n## 技术证据附录\n补充证据"
			attention := daemonclient.Attention{ID: 12, Kind: kindReadyToMerge,
				PromptText: prefix + tt.reason + "\n审查已通过，请确认是否合并。\n/resolve-unmerged /resume /retry-merge"}
			payload := decodePayload(t, svc.attentionOutbox(attentionSenderBinding(), detail, attention))
			if payload.AttentionCard == nil || payload.AttentionCard.Link != prLink || payload.AttentionCard.Appendix != "补充证据" {
				t.Fatalf("approval card lost its review appendix or link: %+v", payload.AttentionCard)
			}

			mock := newMockFeishu(t)
			client := mock.client()
			card := feishu.AttentionCardContent(*payload.AttentionCard)
			if _, err := client.SendAttentionCard(t.Context(), "oc_chat", "protected:card", card, payload.MentionOpenIDs, nil); err != nil {
				t.Fatal(err)
			}
			cardWire := cardElements(t, wireTextContent(t, mock.createBody(t)))
			if _, err := client.SendAttentionText(t.Context(), "oc_chat", "protected:text", payload.Text, payload.MentionOpenIDs, nil); err != nil {
				t.Fatal(err)
			}
			textWire := wireTextBody(t, mock.createBody(t))
			for _, wire := range []string{cardWire, textWire} {
				assertApprovalWire(t, wire, mentions, tt.approver)
				reason, review := strings.Index(wire, prefix), strings.Index(wire, "审查摘要")
				if reason < 0 || review <= reason || !strings.Contains(wire[reason:review], tt.want) {
					t.Fatal("expected the protected paths reason before verbose reviewer content")
				}
				for _, bad := range []string{"ghp_fixture_private", "<at id=" + fixtureRequester, strings.Repeat("x", 600),
					"/resolve-unmerged", "/resume", "/retry-merge"} {
					if strings.Contains(wire, bad) {
						t.Fatalf("approval contains unsafe or unrelated text %q", bad)
					}
				}
			}
		})
	}
}

func TestApprovalIgnoresNonPolicyPrompt(t *testing.T) {
	detail := daemonclient.TaskDetail{Task: testTask(stateReadyMerge)}
	detail.PRURL = prLink
	detail.ReviewReport = "普通审查摘要"
	prompt := "审查已通过，请确认是否合并。\n保护路径审批 · 不应显示的正文"
	payload := decodePayload(t, approverService().attentionOutbox(attentionSenderBinding(), detail,
		daemonclient.Attention{ID: 12, Kind: kindReadyToMerge, PromptText: prompt}))
	for _, text := range []string{payload.Text, payload.AttentionCard.Core} {
		if !strings.Contains(text, detail.ReviewReport) || strings.Contains(text, "不应显示") {
			t.Fatalf("unexpected manual approval text %q", text)
		}
	}
}
