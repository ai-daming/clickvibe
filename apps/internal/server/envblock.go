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

import ()

// The two seams are implemented in envblock_claim.go / envblock_reverify.go
// (workstream A) and extended by envblock_verify.go (workstream B):
//
//	envBlockForItem(ctx, project, i, it, d, l) *p.EnvBlock
//	envReverify(ctx, req p.EnvReverifyRequest) (p.EnvReverifyResult, error)
//
// The signatures never change again; downstream work fills the bodies.
