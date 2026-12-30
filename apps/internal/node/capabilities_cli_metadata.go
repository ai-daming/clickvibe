package node

// Issue #1079: bounded, local, passive per-CLI metadata discovery for
// claude / codex / pi. The entry point answers exactly two questions per
// CLI — "is it configured/logged in" and "which logical model IDs does
// local evidence prove" — and nothing else. Availability and sandbox
// launchability are separate observations (owned by cli_probe.go); the
// configured host path itself is never reported here or anywhere else on
// the wire.
//
// Observation rules, shared with capabilities_probe.go and
// capabilities_login.go:
//
//   - Everything is passive: reading this Runner's own CLI configuration
//     files and running the CLIs' own documented, read-only status
//     queries. No login, no token refresh, no model invocation, no
//     network model request, no writes. Raw file contents and command
//     output never leave the probe process.
//   - Every read is bounded: regular files only, a fixed per-file size
//     cap, an overall per-CLI context bound, and short per-command bounds
//     with WaitDelay so a stuck child can never hang the heartbeat loop.
//   - Only conclusions travel, never evidence: auth states are the fixed
//     protocol.Auth* values and models are vetted logical IDs. A model ID
//     is kept only if it passes the wire's logical-name validation and is
//     not a known credential value (screened against this process's own
//     credential-shaped environment variables and credential-named fields
//     of the same document), so a credential value that accidentally sits
//     in a model field can never be reported.
//   - Failures degrade, never guess: a missing or unreadable config
//     yields an empty model list and an unknown (or, where a CLI's own
//     query answers explicitly, missing) auth state with a fixed reason.
//     No error text, path, URL, account or environment value is produced.
//
// The shared bounded I/O, command capture and credential screening live in
// capabilities_cli_metadata_io.go; each CLI's own probe, query contracts
// and local evidence rules live in capabilities_cli_metadata_{claude,codex,
// pi}.go.

import (
	"context"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// cliMetaBound bounds one whole metadata pass per CLI. The composition
	// wave budgets a few seconds per CLI for auth + models; exceeding this
	// bound degrades the affected answers to unknown/empty, never a guess.
	cliMetaBound = 2500 * time.Millisecond
	// cliMetaQueryBound bounds one status child process (claude auth
	// status / codex login status / pi auth check). The CLI's own status
	// answer is one short line or one small JSON object; a cold CLI start
	// on a real install takes well under a second.
	cliMetaQueryBound = 1800 * time.Millisecond
	// cliMetaQueryDelay is the WaitDelay after context kill so a stuck
	// child holding its output open can never stall the heartbeat.
	cliMetaQueryDelay = 500 * time.Millisecond
	// cliMetaMaxFile caps one configuration file read. Real CLI config
	// files are far smaller; anything larger is not trusted as evidence.
	cliMetaMaxFile = 1 << 20
	// cliMetaMaxStream bounds each captured status-query stream.
	cliMetaMaxStream = 8 << 10
	// cliMetaMaxModels caps the reported model list per CLI.
	cliMetaMaxModels = 64
)

// probeCLIModelMetadata observes one AI CLI's auth/config state and the
// model list local evidence proves, for the CLI named by cli (a trusted
// protocol CLI identifier) launched as executable. The returned auth
// pointer is never nil; an absent or unconclusive observation reads as
// unknown with a fixed reason. The returned model list holds only vetted
// logical model IDs (possibly empty); nil and empty are equivalent. The
// call is bounded by cliMetaBound on top of whatever ctx already carries.
//
// It is the selector-less entry point: probeCLIModelMetadataWithSelector
// with no locally configured selector (the composition wave passes the
// Runner's own configured launch selector through the sibling call).
func probeCLIModelMetadata(ctx context.Context, cli, executable string) (*p.CLIToolAuth, []string) {
	return probeCLIModelMetadataWithSelector(ctx, cli, executable, "", "")
}

// probeCLIModelMetadataWithSelector is the composition wave's entry point.
// provider and model are the Runner's own locally configured launch
// selector for the probed executable (the `--provider` / `--model` values
// its configured launch argv carries), or empty when there is none or the
// configured roles disagree. They are evidence only: never forwarded as
// arguments other than the CLI's own documented selector flags, and never
// reported themselves.
func probeCLIModelMetadataWithSelector(ctx context.Context, cli, executable, provider, model string) (*p.CLIToolAuth, []string) {
	ctx, cancel := context.WithTimeout(ctx, cliMetaBound)
	defer cancel()
	provider, model = strings.TrimSpace(provider), strings.TrimSpace(model)
	if ctx.Err() != nil {
		return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeFailed}, nil
	}
	switch cli {
	case p.CLIToolClaude:
		return probeClaudeMetadata(ctx, executable, model)
	case p.CLIToolCodex:
		return probeCodexMetadata(ctx, executable, model)
	case p.CLIToolPi:
		return probePiMetadata(ctx, executable, provider, model)
	}
	return &p.CLIToolAuth{State: p.AuthUnknown, Reason: p.CapabilityReasonProbeUnsupported}, nil
}
