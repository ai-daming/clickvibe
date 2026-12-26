package server

// #972 progress-card proposal delivery regression: the progress summary
// carries the open body proposal as a bounded display brief bound to the
// exact version token, and a committed decision refreshes the summary
// without the decided proposal, so the shared Feishu progress card loses
// its decision buttons and never acts on a replaced version.

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestProgressSummaryCarriesOpenProposal(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	srv := httptest.NewServer(s.Handler("key", "admin", "pw", nil))
	defer srv.Close()
	ctx := t.Context()
	j, _ := ready(t, s)
	next := progressCard(t, s)

	client := node.NewClient(srv.URL, "key", j.Claim, t.TempDir())
	longBody := strings.Repeat("正文", 700) // 2100 runes, far beyond the brief budget
	if err := client.Propose(ctx, p.Proposal{Title: "修正后的验收", Body: longBody,
		Reason: "用户改了验收方式", Digest: j.Digest}); err != nil {
		t.Fatal(err)
	}
	card := next()
	prop := card.Proposal
	if prop == nil || prop.ID == "" {
		t.Fatalf("the open proposal must ride the progress summary: %+v", card)
	}
	if prop.Title != "修正后的验收" || prop.Reason != "用户改了验收方式" {
		t.Fatalf("the brief must show the proposal the proposer saw: %+v", prop)
	}
	if prop.Status == "" {
		t.Fatalf("the brief must bind the buttons to the item status: %+v", prop)
	}
	if n := len([]rune(prop.Body)); n != p.ProgressProposalBodyRunes {
		t.Fatalf("the brief body must clip to the bounded excerpt, got %d runes", n)
	}
	if !card.NeedsAction {
		t.Fatalf("an open proposal must ask for action: %+v", card)
	}

	// Replacing the proposal swaps the brief to the new version token, so a
	// refreshed progress card can never keep buttons for the old one.
	if err := client.Propose(ctx, p.Proposal{Title: "再改一版", Body: "第二版正文",
		Reason: "又改了", Digest: j.Digest}); err != nil {
		t.Fatal(err)
	}
	card = next()
	if card.Proposal == nil || card.Proposal.ID == "" || card.Proposal.ID == prop.ID || card.Proposal.Title != "再改一版" {
		t.Fatalf("a replaced proposal must publish its own token: %+v", card)
	}

	// The committed adopt decision refreshes the summary: the brief is gone
	// and the card no longer asks for a body decision.
	if err := adopt(t, s, pr, j.Issue.ID, card.Proposal.ID, "web-972-adopt"); err != nil {
		t.Fatal(err)
	}
	card = next()
	if card.Proposal != nil {
		t.Fatalf("a decided proposal must leave the progress summary: %+v", card.Proposal)
	}
}

// The plain projection never invents a brief: no proposal or a tokenless
// proposal renders nil, so a progress card carries no decision buttons.
func TestProgressProposalBriefAbsentWithoutToken(t *testing.T) {
	t.Parallel()
	it := p.Item{Project: "demo", Status: "running"}
	if got := progress(it, nil, time.Now(), nil); got.Proposal != nil {
		t.Fatalf("no proposal must project no brief: %+v", got.Proposal)
	}
	it.Proposal = &p.Proposal{Title: "t", Body: "b", Digest: "base"} // no version token
	if got := progress(it, nil, time.Now(), nil); got.Proposal != nil {
		t.Fatalf("a tokenless proposal must not carry buttons: %+v", got.Proposal)
	}
}
