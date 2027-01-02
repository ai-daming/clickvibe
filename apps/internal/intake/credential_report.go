package intake

// Issue #1193: the Intake's independent, non-blocking configuration-
// credential reporting loop. It runs in its own goroutine, never touches
// the discussion path and never launches a model: it fetches the derived
// credential-ID key over the authenticated operations channel, recognizes
// the actual startup configuration locally through the shared credrecog
// rules, derives the redacted IDs and posts the report. Failures retry at
// the fixed interval with fixed, non-sensitive log phrases; the discussion
// and every other Intake capability keep working regardless.

import (
	"context"
	"log/slog"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialReportInterval is the fixed reporting/retry interval.
const credentialReportInterval = 5 * time.Minute

// The report's logical source is the fixed intake role name. There is no
// intake-local instance identity: the Server attributes the report to the
// intake installation it authenticated (Bearer CV_INTAKE_TOKEN) — the
// authenticated channel is the single authority for who is reporting.

// buildCredentialReport performs one bounded bootstrap-recognize-derive
// cycle and returns the redacted report with its fixed logical source.
func buildCredentialReport(ctx context.Context, cfg Config, token string) (protocol.CredentialReport, bool) {
	client := intakeapi.NewClient(cfg.Server, token, "")
	bootstrap, err := client.CredentialBootstrap(ctx)
	if err != nil {
		slog.Warn("intake credential report bootstrap failed")
		return protocol.CredentialReport{}, false
	}
	if err := bootstrap.Validate(); err != nil {
		slog.Warn("intake credential report bootstrap rejected")
		return protocol.CredentialReport{}, false
	}
	// #1194: the same derived key drives per-call credential-selection
	// derivation; cache it for the selection path (memory only).
	noteCredentialIDKey(bootstrap.Key)
	ev := credrecog.Recognize(cfg.Model)
	usage := ev.Usage(protocol.CredentialScopeDevice, protocol.CredentialRoleIntake, bootstrap.Key)
	report := protocol.CredentialReport{Node: protocol.CredentialRoleIntake, Usages: []protocol.CredentialUsage{usage}}
	if err := report.Validate(); err != nil {
		// A locally produced report that fails validation is a defect, not
		// a user-facing error: log the fixed phrase, never the details.
		slog.Warn("intake credential report invalid")
		return protocol.CredentialReport{}, false
	}
	return report, true
}

// RunCredentialReport reports the Intake's configuration-credential result
// on startup and then at the fixed interval until ctx ends. Every attempt
// re-fetches the bootstrap so a rotated key is picked up. It never touches
// the discussion path and never launches a model; every attempt is bounded.
func RunCredentialReport(ctx context.Context, cfg Config, token string) {
	client := intakeapi.NewClient(cfg.Server, token, "")
	attempt := func() {
		actx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		report, ok := buildCredentialReport(actx, cfg, token)
		if !ok {
			return
		}
		if err := client.SubmitCredentialReport(actx, report); err != nil {
			slog.Warn("intake credential report failed")
			return
		}
	}
	attempt()
	t := time.NewTicker(credentialReportInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			attempt()
		}
	}
}
