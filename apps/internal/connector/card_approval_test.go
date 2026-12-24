package connector

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestApprovalDecisionCard(t *testing.T) {
	const prURL = "https://github.com/ai-daming/clickvibe/pull/656"
	protected := &protocol.ApprovalContext{
		Reason: "命中受保护路径", ReapprovalReason: "重验后受保护改动已变化",
		ProtectedPaths:  []string{".github/workflows/ci.yml", "docs/[说明](草稿)/a_&<v>.md"},
		Stats:           &protocol.ApprovalStats{Files: 2, Additions: 12, Deletions: 3},
		DeliverySummary: "更新 CI 检查\n补充说明", ReviewSummary: "通过，覆盖回归测试\n审查详细输出", CIStatus: "passed",
	}
	for _, tt := range []struct {
		name     string
		approval *protocol.ApprovalContext
		want     []string
	}{
		{"protected paths and reapproval", protected, []string{
			"审批原因：命中受保护路径", "再次审批：重验后受保护改动已变化",
			".github/workflows/ci.yml", "docs/[说明](草稿)/a_&<v>.md",
			"改动：2 个文件，+12 / -3", "交付：更新 CI 检查 补充说明", "审查：通过，覆盖回归测试", "托管 CI：通过",
		}},
		{"manual approval and measured zero", &protocol.ApprovalContext{
			Reason: "项目要求人工审批", Stats: &protocol.ApprovalStats{},
		}, []string{"审批原因：项目要求人工审批", "改动：0 个文件，+0 / -0", "托管 CI：暂无状态"}},
		{"missing stats", &protocol.ApprovalContext{
			Reason: "命中受保护路径", ProtectedPaths: []string{"AGENTS.md"},
		}, []string{"受保护路径：AGENTS.md", "改动：统计暂不可用"}},
		{"legacy record", nil, []string{"审批原因：暂无记录", "改动：统计暂不可用", "交付：暂无摘要", "审查：暂无摘要", "托管 CI：暂无状态"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := newCardFake()
			h, desk := newCardHub(t, fake, t.TempDir())
			bindConv(t, h, "oc_g", "om_root", "ou_a", "668", false)
			item := cardItem(t, desk, "demo", protocol.Item{
				Issue: protocol.Issue{ID: "668"}, Status: "approval",
				PR: protocol.PR{Head: "candidate", URL: prURL}, Approval: tt.approval,
			})
			if _, err := h.sendActions(t.Context(), "om_root", "candidate-card", item); err != nil {
				t.Fatal(err)
			}
			post := waitChan(t, fake.cards)
			plain, markdown := approvalCardContents(t, post.cardRaw)
			for _, want := range tt.want {
				if !strings.Contains(plain, want) {
					t.Errorf("missing %q in %q", want, plain)
				}
			}
			if strings.Contains(plain, "审查详细输出") {
				t.Error("approval should only include the reviewer conclusion")
			}
			if !strings.Contains(markdown, "[查看 PR]("+prURL+")") {
				t.Errorf("missing PR link in %q", markdown)
			}
			buttons := cardButtons(t, post.cardRaw)
			for _, action := range []string{"approve", "reply"} {
				if b := buttons[action]; !b.verify("card-secret") || b.Head != "candidate" {
					t.Errorf("invalid %s binding: %+v", action, b)
				}
			}
			if tt.approval == nil || tt.approval.Stats == nil {
				event := cardEvent(t, "ev-approve", "cli_card", "oc_g", post.msgID, "ou_app", bindMap(t, buttons["approve"]), nil)
				if resp := h.handleCardAction(event); !wantToast(resp, "success", "已受理") {
					t.Fatalf("approve callback: %+v", resp)
				}
				if got := waitActs(t, desk, 1)[0]; got.Action != "approve" || got.Head != "candidate" {
					t.Fatalf("approve action: %+v", got)
				}
				fake.waitPatch(t, post.msgID)
			}
		})
	}
}

func TestApprovalDecisionCardBoundsAndRedacts(t *testing.T) {
	fake := newCardFake()
	h, desk := newCardHub(t, fake, t.TempDir())
	bindConv(t, h, "oc_g", "om_root", "ou_a", "668", false)
	mention := "ou_" + strings.Repeat("a", 32)
	h.cfg.Approvers = []string{mention}
	large := strings.Repeat("🚀<>&\u2028`\\", 1500)
	item := cardItem(t, desk, "demo", protocol.Item{
		Issue: protocol.Issue{ID: "668"}, Status: "approval",
		PR: protocol.PR{Head: "candidate", URL: "https://github.com/ai-daming/clickvibe/pull/656?value=private-query"},
		Approval: &protocol.ApprovalContext{
			Reason:           "card-secret /Users/private/.local/run 原因 " + large,
			ReapprovalReason: "Bearer review-secret 再次 " + large,
			ProtectedPaths: []string{
				"C:\\private\\work\\internal.txt", "repo/" + large, "rules/" + large, "src/" + large,
				"last-path-must-be-omitted",
			},
			DeliverySummary: "见 \"/tmp/private work/runner\" 后的结果 " + large,
			ReviewSummary:   "<at id=all></at> [手动链接](javascript:fake) " + large,
			CIStatus:        "token=private-ci " + large,
		},
	})
	if _, err := h.sendActions(t.Context(), "om_root", "large-card", item); err != nil {
		t.Fatal(err)
	}
	raw := waitChan(t, fake.cards).cardRaw
	if len(raw) > 30000 || !utf8.ValidString(raw) {
		t.Fatalf("invalid or oversized card (%d bytes)", len(raw))
	}
	plain, markdown := approvalCardContents(t, raw)
	for _, want := range []string{"另 1 项", "…", "<at id=all></at> [手动链接](javascript:fake)", "[redacted]"} {
		if !strings.Contains(plain, want) {
			t.Errorf("plain-text preview missing %q", want)
		}
	}
	for _, banned := range []string{
		"card-secret", "review-secret", "/Users/private", "/tmp/private", "internal.txt",
		"private-ci", "private-query", "last-path-must-be-omitted",
	} {
		if strings.Contains(plain+markdown, banned) || strings.Contains(raw, banned) {
			t.Errorf("card contains %q", banned)
		}
	}
	if !strings.Contains(markdown, "<at id="+mention+"></at>") || strings.Contains(markdown, "id=all") || strings.Contains(markdown, "[查看 PR]") {
		t.Errorf("unexpected active content: %q", markdown)
	}
	cardButtons(t, raw)
}

func TestApprovalDecisionCardRejectsUnsafeLinks(t *testing.T) {
	h := &feishuHub{secrets: []string{"card-secret"}, eng: &Engine{}}
	for i, u := range []string{
		"javascript:fake", "http://github.com/pull/1", "https://user:plain@github.com/pull/1",
		"https:///pull/1", "https://github.com/a)(https://fake", "https://github.com/pull/1#private",
		"https://github.com/a%29%28fake", "https://github.com/pull/1%3Fvalue=private",
		"https://github.com/card%2Dsecret/pull/1", "https://github.com/github_pat_fake/pull/1",
		"https://github.com/" + strings.Repeat("a", 3000),
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			item := protocol.Item{Status: "approval", PR: protocol.PR{Head: "candidate", URL: u}}
			card, ok := h.cardPayload(item, "om_root")
			if !ok {
				t.Fatal("unsafe link prevented card rendering")
			}
			raw, err := json.Marshal(card)
			if err != nil {
				t.Fatal(err)
			}
			_, markdown := approvalCardContents(t, string(raw))
			if strings.Contains(markdown, "[查看 PR]") || strings.Contains(string(raw), u) {
				t.Errorf("unsafe URL was emitted as a link")
			}
			cardButtons(t, string(raw))
			if receipt := h.approvalResult(cardBind{Head: item.PR.Head}, item, nil, nil); receipt.link != "" {
				t.Error("approval receipt restored the unsafe link")
			}
		})
	}
}

func TestApprovalDecisionCardLargeMentionList(t *testing.T) {
	ids := make([]string, 800)
	for i := range ids {
		ids[i] = fmt.Sprintf("ou_%032d", i)
	}
	h := &feishuHub{}
	card, ok := h.cardPayload(protocol.Item{
		Status: "approval", PR: protocol.PR{Head: "candidate"},
	}, "om_root", ids)
	if !ok {
		t.Fatal("large mention list prevented card rendering")
	}
	assertCardWithinBudget(t, card)
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	cardButtons(t, string(raw))
}

func approvalCardContents(t *testing.T, raw string) (plain, markdown string) {
	t.Helper()
	var doc struct {
		Body struct {
			Elements []struct {
				Tag, Content string
				Text         struct{ Tag, Content string }
			}
		}
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	for _, e := range doc.Body.Elements {
		switch {
		case e.Tag == "div" && e.Text.Tag == "plain_text":
			plain += e.Text.Content + "\n"
		case e.Tag == "markdown":
			markdown += e.Content + "\n"
		}
	}
	return plain, markdown
}
