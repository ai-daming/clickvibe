package server

import (
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1187: the entry/platform-verify empty-probe capability is retired.
// An old Runner's combined wait — platform stage plus the retired entry
// requirement — used to lock the whole issue to a strict capability match
// no machine could satisfy, surviving restarts through the persisted wait
// record. The strict matching stays for every live requirement (model
// logins, intake and any future entry); only the retired requirement, and
// the platform preference that existed only as part of that combination,
// stop gating a claim. The candidate, saved progress, real platform-verify
// requests, receipts and every other gate are untouched: the neutralized
// wait re-drives like any ordinary transient backoff, so any eligible
// Runner may claim at the due time.

// neutralizeLegacyCapabilityWait rewrites one persisted wait in place when
// its capability requirement targets the retired entry/platform-verify
// empty probe. The requirement and the combination's platform preference
// are dropped and the cause loses the retired requirement's summary head,
// so a restored chain renders and dispatches like an ordinary wait. Any
// other wait — including a genuine capability wait — is kept byte-exact.
func neutralizeLegacyCapabilityWait(w *extWait) {
	if w == nil || !w.Capability.IsLegacyPlatformVerify() {
		return
	}
	w.Capability = nil
	w.Platform = ""
	// The combination's platform stage existed only as part of the retired
	// requirement: keep the restored wait on the same ordinary retry
	// semantics the live result path already normalizes it to (unknown
	// stage), so the rendered line never shows a blank or stale platform
	// preference and no dispatch path treats it as a platform handoff.
	w.Stage = "unknown"
	w.Reason = stripLegacyCapabilitySummary(w.Reason)
}

// legacyCapabilitySummary is the head the strict capability renderer wrote
// for the retired requirement: the requirement text plus the platform
// qualifier, before the bounded live-fleet status.
const legacyCapabilitySummary = "所需能力：入口 " + p.PlatformVerifyEntry + "；"

// stripLegacyCapabilitySummary removes the retired requirement's summary
// segment — "所需能力：入口 platform-verify；" plus its trailing
// "限定平台 X；" or "平台不限；" qualifier — from a bounded cause or
// detail the capability renderer wrote, keeping the status text as the
// visible cause. Text without the segment is returned unchanged.
func stripLegacyCapabilitySummary(text string) string {
	idx := strings.Index(text, legacyCapabilitySummary)
	if idx < 0 {
		return text
	}
	rest := text[idx+len(legacyCapabilitySummary):]
	switch {
	case strings.HasPrefix(rest, "平台不限；"):
		rest = strings.TrimPrefix(rest, "平台不限；")
	case strings.HasPrefix(rest, "限定平台 "):
		if _, after, ok := strings.Cut(rest, "；"); ok {
			rest = after
		}
	}
	return text[:idx] + rest
}
