package server

// Issue #1027 first-wave contract skeleton: the binding points the three
// downstream workstreams fill in. This file deliberately contains no
// projection or re-verification runtime — only the typed seams, so the
// shared wire contract (protocol/envblock.go) compiles and every existing
// behavior is unchanged until a downstream implementation lands.
//
// Downstream file boundaries (agreed split, no same-file concurrency):
//
//  1. Ordinary / unclaimed / queue projection + re-verify —
//     apps/internal/server/envblock_claim.go fills envBlockForItem for the
//     claim, unclaimed and queue stages (from taskEnvGap, the #1022
//     platformDispatchBlock gate facts and queue-wait state) and implements
//     the envReverify settlement for those stages in envblock_reverify.go.
//     The Act dispatch for ActionEnvReverify joins the desk action switch in
//     apps/internal/connector/engine.go with a call into this package.
//  2. Platform-verify projection + re-verify —
//     apps/internal/server/envblock_verify.go fills the Verify sub-block
//     from the durable verifyRecord in platform_verify.go (target platform,
//     candidates, commands, untested reason, latest re-verify outcome) and
//     extends envReverify for the verify stage.
//  3. Original page / channel consumption —
//     apps/web/src/components/EnvBlockCard.tsx renders Item.EnvBlock on
//     ProjectPage and posts ActionEnvReverify through the existing
//     POST /api/actions; Feishu channel rendering reads the same Item field
//     in apps/internal/connector (own file) without a new route.

import (
	"context"
	"errors"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// errEnvReverifyUnavailable is what the unimplemented seam returns. A
// downstream implementation replaces it; until then no route exposes it.
var errEnvReverifyUnavailable = errors.New("env reverify: not implemented")

// envBlockForItem is the projection hook the status list calls for every
// visible issue. It returns nil — the exact pre-#1027 rendering — until a
// downstream implementation fills the ordinary/queue or platform-verify
// projection. The signature carries everything those projections need so
// the call site below never changes again: the issue's current decision and
// lease, the already-built item, and the project key.
func (s *Server) envBlockForItem(project string, i p.Issue, it *p.Item, d *decision, l *lease) *p.EnvBlock {
	return nil // downstream A: ordinary/unclaimed/queue; downstream B: verify
}

// envReverify is the settlement hook behind ActionEnvReverify. Downstreams
// A and B implement the stage-specific judgement inside the existing desk
// action pipeline: the connector validates the action and its
// ExpectedStatus/ExpectedWaitID binding exactly like approve, then calls
// here under the same authorization the original page already has. Until
// implemented it always fails without touching any state.
func (s *Server) envReverify(ctx context.Context, req p.EnvReverifyRequest) (p.EnvReverifyResult, error) {
	return p.EnvReverifyResult{}, errEnvReverifyUnavailable
}
