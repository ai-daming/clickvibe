package node

// Issue #1079 composition hook: the one place the CLI probe asks for an AI
// CLI's auth/config conclusion and its available model list. It is
// deliberately narrow — a trusted CLI identifier and the resolved
// executable, in, and a wire-safe auth observation plus a logical model
// name list, out. The models worker owns the richer discovery behind this
// exact signature (capabilities_cli_metadata.go, integrated separately);
// the default below keeps this commit honest and buildable on its own: the
// codex auth conclusion rides the #1064 login-status query, every other
// CLI stays unknown with the fixed probe-unsupported reason, and no model
// list is invented. The hook never performs a model call, never reads
// identity file contents and never returns credentials.
//
// NOTE for integration: when the models worker's
// capabilities_cli_metadata.go is present, DELETE THIS FILE — the two
// provide the same symbol, theirs is authoritative.

import (
	"context"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// probeCLIModelMetadata is the composition hook the CLI probe calls once a
// candidate CLI is resolved to an executable. models is nil when no model
// list was observed (the catalog is omitted from the report, which reads as
// unknown), non-nil when the hook concluded — an empty non-nil list reads
// as "no models observed". Never nil auth.
func probeCLIModelMetadata(ctx context.Context, cli, executable string) (*p.CLIToolAuth, []string) {
	switch cli {
	case p.CLIToolCodex:
		login := probeCodexLogin(ctx, executable)
		switch login.State {
		case p.CapabilityReady:
			return &p.CLIToolAuth{State: p.AuthConfigured}, nil
		case p.CapabilityUnavailable:
			return &p.CLIToolAuth{State: p.AuthMissing}, nil
		default:
			return &p.CLIToolAuth{State: p.AuthUnknown, Reason: login.Reason}, nil
		}
	default:
		return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeUnsupported}, nil
	}
}
