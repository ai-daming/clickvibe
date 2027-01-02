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

// credentialReportOpsBudget bounds each independent operation of one
// report attempt — bootstrap, submit — separately. A var only so tests
// shorten it; production keeps the fixed bound.
var credentialReportOpsBudget = 30 * time.Second

// The report's logical source is the fixed intake role name. There is no
// intake-local instance identity: the Server attributes the report to the
// intake installation it authenticated (Bearer CV_INTAKE_TOKEN) — the
// authenticated channel is the single authority for who is reporting.

// buildCredentialReport performs one bounded bootstrap-recognize-derive
// cycle and returns the redacted report with its fixed logical source.
// Issue #1195: the same cycle collects the provider quota observations for
// the credential this Intake identified, gated on the bootstrap's
// QuotaReportVersion — an older Server strict-decodes the report, so
// nothing quota-shaped rides the wire to it. The bootstrap call runs under
// its own bounded operations context derived from the loop's lifetime ctx;
// quota collection inherits the loop's lifetime ctx directly — the
// collector caps the cycle with its own fixed budget, so a slow provider
// never consumes the submit budget that is opened fresh after collection —
// and the collector's transport is injected at construction (no global
// seam).
func buildCredentialReport(ctx context.Context, cfg Config, token string, qc *credrecog.QuotaCollector) (protocol.CredentialReport, bool) {
	client := intakeapi.NewClient(cfg.Server, token, "")
	opsCtx, cancel := context.WithTimeout(ctx, credentialReportOpsBudget)
	bootstrap, err := client.CredentialBootstrap(opsCtx)
	cancel()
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
	// #1194: the same negotiated answer also gates the call archive's
	// credential_selection field; a failed bootstrap never reaches this
	// line, so a transient operations outage cannot downgrade the peer.
	noteSelectionPeer(bootstrap.SelectionArchiveVersion)
	ev := credrecog.Recognize(cfg.Model)
	usage := ev.Usage(protocol.CredentialScopeDevice, protocol.CredentialRoleIntake, bootstrap.Key)
	report := protocol.CredentialReport{Node: protocol.CredentialRoleIntake, Usages: []protocol.CredentialUsage{usage}}
	if bootstrap.QuotaReportVersion >= protocol.CredentialQuotaReportVersion && qc != nil {
		sink := credrecog.NewQuotaSink()
		sink.Add(ev, bootstrap.Key)
		report.QuotaObservations = qc.Collect(ctx, sink)
	}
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
	runCredentialReportLoop(ctx, cfg, token, client, credrecog.NewQuotaCollector())
}

// runCredentialReportLoop is the reporting loop proper, with the operations
// client and the quota collector injected (internal dependency injection:
// production passes NewQuotaCollector, tests inject a collector with a
// loopback transport).
func runCredentialReportLoop(ctx context.Context, cfg Config, token string, client *intakeapi.Client, qc *credrecog.QuotaCollector) {
	attempt := func() {
		// Bootstrap and recognition under their own bounded operations
		// context; quota collection inherits the loop's lifetime ctx, capped
		// by the collector's own cycle budget.
		report, ok := buildCredentialReport(ctx, cfg, token, qc)
		if !ok {
			return
		}
		// The submit budget opens fresh from the loop ctx after collection:
		// time the bootstrap or a slow provider spent never eats into it.
		actx, cancel := context.WithTimeout(ctx, credentialReportOpsBudget)
		defer cancel()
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
