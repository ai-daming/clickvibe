package connector

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The visible todo card names the trusted project next to the issue number
// and carries the real Web destination; the signed payload is unchanged
// (#954). The fallback note stays when the item has no usable URL.
func TestCardShowsProjectNumberAndWebDestination954(t *testing.T) {
	h := &feishuHub{secrets: []string{"card-secret"}, cfg: FeishuConfig{AppID: "app", AppSecret: "card-secret"}}
	item := protocol.Item{Project: "demo", Status: "needs_input",
		Issue:  protocol.Issue{ID: "d1", URL: "https://example.test/demo/issues/1"},
		Result: &protocol.ResultFact{Kind: protocol.ResultFailed, Detail: "失败阶段：CI 校验"}}
	card, ok := h.cardPayload(item, "om_root")
	if !ok {
		t.Fatal("card missing")
	}
	if title := cardHeaderTitle(t, card); !strings.HasPrefix(title, "demo #d1 ") {
		t.Errorf("visible title = %q, want project and number prefix", title)
	}
	if md := cardMarkdown(t, card); !strings.Contains(md, "[工单页面](https://example.test/demo/issues/1)") {
		t.Errorf("issue page link missing from card body: %s", md)
	}
	if md := cardMarkdown(t, card); !strings.Contains(md, "请到 Web Console 这张工单操作。") {
		t.Errorf("plain Web Console guidance missing: %s", md)
	}
	if md := cardMarkdown(t, card); strings.Contains(md, "Web Console 这张工单](https") {
		t.Errorf("the issue page link must not be labeled Web Console: %s", md)
	}
	for _, b := range cardBindValues(t, card) {
		if b.Project != "demo" || b.Issue != "d1" || !b.verify("card-secret") {
			t.Errorf("signed payload changed: %+v", b)
		}
	}

	// A URL that fails SafeLink keeps the plain fallback note only.
	item.Issue.URL = "http://insecure.example/x"
	card, _ = h.cardPayload(item, "om_root")
	if md := cardMarkdown(t, card); strings.Contains(md, "](http") {
		t.Errorf("insecure URL must not render as a link: %s", md)
	}

	// Same visible facts on the body-proposal card.
	card = h.proposalCard(protocol.Item{Project: "demo", Status: "needs_input",
		Issue:    protocol.Issue{ID: "d2", URL: "https://example.test/demo/issues/2"},
		Proposal: &protocol.Proposal{ID: "p1", Title: "改标题", Body: "新正文"}}, "om_root")
	if title := cardHeaderTitle(t, card); !strings.HasPrefix(title, "demo #d2 ") {
		t.Errorf("proposal title = %q, want project and number prefix", title)
	}
	if md := cardMarkdown(t, card); !strings.Contains(md, "[工单页面](https://example.test/demo/issues/2)") {
		t.Errorf("proposal issue page link missing: %s", md)
	}
}
