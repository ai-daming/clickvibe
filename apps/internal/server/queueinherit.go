package server

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// inheritWholeQueueApproval checks the original approval for a globally
// manual project or a protected target branch. The caller has already
// proved a pure synthesis of the reviewed change on the current baseline.
// The trace must still bind the carried chain, and its whole business
// change must match the synthesized change exactly.
func inheritWholeQueueApproval(ctx context.Context, pr p.Project, slot *laneSlot, synthedDelta string) (*approvalTrace, string) {
	t := slot.Approval
	if t == nil {
		return nil, "原候选未携带人工批准凭据（旧记录或未批准），按未批准处理"
	}
	if !validApprovalTraceCredentials(t) {
		return nil, "原批准审计凭据不符合渠道契约，不可沿用"
	}
	// The trace must bind the chain it travels with and the baseline the
	// human actually approved against: the immutable model-review binding,
	// the queue origin the carried chain stands on, the immediately
	// preceding synthesis whose fresh human approval the candidate may
	// carry, or the authoritative approval binding that travels with the
	// chain through every inherited synthesis. Any other pairing — a
	// legacy record, an inconsistent or tampered binding — is unprovable:
	// fail closed. The recorded review itself is only read.
	bound := t.Head == slot.Review.Head && t.Base == slot.Review.Base || slot.Queue != nil && ((t.Head == slot.Queue.Origin && t.Base == slot.Queue.OriginBase) ||
		(t.Head == slot.Queue.Synth && t.Base == slot.Queue.SynthBase) ||
		(slot.Queue.ApprovalHead != "" && t.Head == slot.Queue.ApprovalHead && t.Base == slot.Queue.ApprovalBase))
	anc, err := isAncestorSHA(ctx, pr, t.Head, slot.Head)
	if err != nil || !anc || !bound {
		return nil, "原批准凭据与队列候选的派生链不符，不可沿用"
	}
	originDelta, err := rawTreeDelta(ctx, pr, t.Base, t.Head)
	if err != nil {
		return nil, "原批准候选的差异不可读，安全降级为人工审批：" + Safe(err)
	}
	if synthedDelta != originDelta {
		return nil, "人工门禁下业务改动与原批准候选不一致，需重新人工审批"
	}
	return t, ""
}

// scopedTreeDelta filters a raw tree delta to the project's protected
// paths, keeping each entry's full metadata so equality stays byte-exact.
// A malformed protected-path pattern is returned rather than swallowed.
func scopedTreeDelta(pr p.Project, delta string) (string, error) {
	if err := validateProtectedPaths(pr); err != nil {
		return "", fmt.Errorf("protected-path pattern: %w", err)
	}
	fields := strings.Split(delta, "\x00")
	kept := make([]string, 0, len(fields))
	for i := 0; i+1 < len(fields); i += 2 {
		hit, err := protectedPathHit(pr, fields[i+1])
		if err != nil {
			return "", fmt.Errorf("protected-path pattern: %w", err)
		}
		if hit {
			kept = append(kept, fields[i], fields[i+1])
		}
	}
	return strings.Join(kept, "\x00"), nil
}

// validApprovalTraceCredentials checks that a recorded approval trace could
// have been issued by the authenticated channel it names, using the actual
// contract of each channel entry:
//   - Feishu card approval: Source "feishu", Actor "feishu:<open_id>", and
//     RequestID and MessageID both the exact platform message id (the
//     card callback's approve request id is the message id), which must
//     satisfy the Feishu id contract.
//   - Web approval: Source "web", Actor prefixed by the authenticated Web
//     identity forms ("web:basic:<user>", "web:bearer:<12-hex digest>",
//     "web:sid:<48-hex session>"), a non-empty request id, and no platform
//     message id (the Web entry has no message).
//
// Any other source or a field outside those contracts is not evidence of a
// human approval that may be inherited.
func validApprovalTraceCredentials(t *approvalTrace) bool {
	if t == nil {
		return false
	}
	switch t.Source {
	case "feishu":
		const prefix = "feishu:"
		if !strings.HasPrefix(t.Actor, prefix) {
			return false
		}
		openID := strings.TrimPrefix(t.Actor, prefix)
		if !credentialField(openID) {
			return false
		}
		if !validFeishuMessageID(t.MessageID) {
			return false
		}
		return t.RequestID == t.MessageID
	case "web":
		if !validWebActor(t.Actor) || t.MessageID != "" {
			return false
		}
		return credentialField(t.RequestID)
	default:
		return false
	}
}

// credentialField accepts the non-empty, unbounded-by-channel identifier
// shapes the entry points preserve: no outer whitespace and no control
// characters. (Audit display still bounds and redacts the stored values.)
func credentialField(s string) bool {
	if s == "" || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// validWebActor recognizes the three authenticated Web identity forms the
// connector's identify path produces, never colliding with each other or
// with Feishu identities.
func validWebActor(actor string) bool {
	switch {
	case strings.HasPrefix(actor, "web:basic:"):
		user := strings.TrimPrefix(actor, "web:basic:")
		return credentialField(user) && !strings.ContainsRune(user, ':')
	case strings.HasPrefix(actor, "web:bearer:"):
		sum := strings.TrimPrefix(actor, "web:bearer:")
		return len(sum) == 12 && lowerHex(sum)
	case strings.HasPrefix(actor, "web:sid:"):
		sid := strings.TrimPrefix(actor, "web:sid:")
		if len(sid) != 48 {
			return false
		}
		_, err := hex.DecodeString(sid)
		return err == nil
	default:
		return false
	}
}

func lowerHex(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// validFeishuMessageID mirrors the connector's Feishu message-id path guard
// (validFsID): non-empty, at most 128 bytes, no control/space/percent and
// none of the URL path delimiters.
func validFeishuMessageID(s string) bool {
	if s == "" || len(s) > 128 || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || r == '%' {
			return false
		}
	}
	return !strings.ContainsAny(s, "/?#")
}
