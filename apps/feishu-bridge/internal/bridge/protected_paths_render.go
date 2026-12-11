package bridge

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

var protectedPathEscapes = strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`, "`", `\u0060`)

func (s *Service) protectedPathLiteral(path string) string {
	return protectedPathEscapes.Replace(strconv.QuoteToGraphic(s.redactRecoveryCredentials(path)))
}

// protectedApprovalPayload fits the exact notification forms before the
// outbox can send either one. Evidence gets the shared budget first.
func (s *Service) protectedApprovalPayload(attention daemonclient.Attention, prefix, core, appendix, instructions, link string, mentions []string) store.OutboundPayload {
	evidence := attention.ProtectedPaths
	lines := make([]string, min(len(evidence.Paths), evidence.Total))
	for i := range lines {
		lines[i] = s.protectedPathLiteral(evidence.Paths[i])
	}

	build := func(shown int, review, extra string) (store.OutboundPayload, bool) {
		heading := fmt.Sprintf("%s命中 %d 条", protectedPathsApprovalPrefix, evidence.Total)
		body := prefix + "\n" + heading
		cardCore := prefix + "\n\n" + heading
		if shown > 0 {
			paths := strings.Join(lines[:shown], "\n")
			body += "\n" + paths
			cardCore += "\n\n```\n" + paths + "\n```"
		}
		if omitted := evidence.Total - shown; omitted > 0 {
			notice := fmt.Sprintf("另有 %d 条。发送 /approval-paths %d 分页查看完整列表。", omitted, attention.Revision)
			body += "\n" + notice
			cardCore += "\n\n" + notice
		}
		if review != "" {
			body += "\n" + review
			cardCore += "\n\n" + review
		}
		plain := body + "\n" + instructions
		if link != "" {
			plain += "\n" + link
		}
		card := store.AttentionCard{Phase: attention.Kind, Core: cardCore,
			Appendix: extra, Instructions: instructions, Link: link}
		// Issue #440: protected-path approvals are also delivered as the
		// actionable text first — the plain body already carries the policy
		// reason, the path list, the approval audience instructions and the
		// link — while the card stays in the payload as the journal anchor.
		payload := store.OutboundPayload{Text: plain, MentionOpenIDs: mentions, AttentionCard: &card,
			AttentionDelivery: store.AttentionTextPending}
		if utf8.RuneCountInString(plain) > feishu.PlainOutgoingBudget(len(mentions)) || !feishu.AttentionCardCoreFits(cardCore) {
			return payload, false
		}
		_, err := feishu.RenderAttentionCard(feishu.AttentionCardContent(card), mentions)
		return payload, err == nil
	}

	// Reserve the trusted footer even on routes with unusually many approvers.
	// Only omit mentions if they would crowd out the minimum notification.
	for _, fits := build(0, "", ""); !fits && len(mentions) > 0; _, fits = build(0, "", "") {
		mentions = mentions[:len(mentions)-1]
	}
	shown := len(lines)
	// Keep all fitting files even when the remaining reviewer text has to
	// be dropped. For oversized lists, stop only at a whole path boundary.
	payload, fits := build(shown, "", "")
	for !fits && shown > 0 {
		shown--
		payload, fits = build(shown, "", "")
	}
	if withReview, ok := build(shown, core, appendix); ok {
		return withReview
	}
	if withAppendix, ok := build(shown, "", appendix); ok {
		return withAppendix
	}
	return payload
}
