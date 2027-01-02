package node

// Issue #1193: the Runner's independent, non-blocking configuration-
// credential reporting loop. It runs beside the claim loop in the main
// process (the process that holds CV_SERVER_TOKEN), never touches the claim
// or scheduling path and never launches a model: it fetches the derived
// credential-ID key and its per-project identity/role/model projections
// over the authenticated operations channel, recognizes the actual local
// configuration with the shared credrecog rules, derives the redacted IDs
// and posts the report. Failures retry at the fixed interval with fixed,
// non-sensitive log phrases; claiming, heartbeats and every other Runner
// capability keep working regardless.
//
// What is reported, per the shared contract:
//
//   - Device scope, one usage per role (lead/worker/reviewer): the local
//     configuration's role command plus its fallbacks, deduplicated into
//     the same ordered candidate sequence the Team launches (the Team's
//     OrderedModelCandidates). Every candidate is recognized and reported,
//     including the ones whose own recognition failed: an unknown candidate
//     keeps its ordered slot; a repeated command keeps only its first slot.
//   - Project and identity scope, one usage per bootstrap projection: the
//     Server's authoritative effective-model fold per project identity,
//     launched through the same argv builder the Team runs, with the role's
//     fallbacks after it in the same ordered, deduplicated sequence the Team
//     launches. A projection the Server could not solve keeps its ordered
//     slot with an unknown credential; a projection with no tier evidence
//     (an older Server) reports the explicit unknown scope, never a guess.
//   - A projection with no known role cannot form a valid report entry and
//     is skipped: the report must stay valid as a whole.

// Issue #1195: alongside the redacted credential report, the same cycle
// collects the provider quota observations for the credentials this node
// actually identified. The collection is gated on the bootstrap's
// QuotaReportVersion: an older Server strict-decodes the report, so quota
// observations ride the wire only when that Server advertised the version.
// The collection runs in this same non-business goroutine under the
// collector's own fixed cycle budget — detached from this loop's
// operations budget, so a slow provider never consumes the report's
// upload budget — and keeps its history in the shared QuotaCollector
// across cycles. The collector's transport is injected at construction;
// there is no global seam.

import (
	"context"
	"log/slog"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/team"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialReportInterval is the fixed reporting/retry interval.
const credentialReportInterval = 5 * time.Minute

// credentialReportOpsBudget bounds each independent operation of one
// report attempt — bootstrap, submit — separately. A var only so tests
// shorten it; production keeps the fixed bound.
var credentialReportOpsBudget = 30 * time.Second

// buildCredentialReport performs one bounded bootstrap-recognize-derive
// cycle. The bootstrap call runs under its own bounded operations context
// derived from the loop's lifetime ctx; the recognition is read-only and
// local: it reads the actual running account's CLI configuration through
// the same controlled source the launches use, and never runs a CLI, a
// probe launch or an inference request. Quota collection inherits the
// loop's lifetime ctx directly — the collector caps the cycle with its own
// fixed budget, so a slow provider never consumes the submit budget that
// is opened fresh after collection.
func buildCredentialReport(ctx context.Context, c Config, client *Client, qc *credrecog.QuotaCollector) (p.CredentialReport, bool) {
	opsCtx, cancel := context.WithTimeout(ctx, credentialReportOpsBudget)
	bootstrap, err := client.CredentialBootstrap(opsCtx)
	cancel()
	if err != nil {
		slog.Warn("runner credential report bootstrap failed")
		return p.CredentialReport{}, false
	}
	if err := bootstrap.Validate(); err != nil {
		slog.Warn("runner credential report bootstrap rejected")
		return p.CredentialReport{}, false
	}
	// Quota collection only when the Server advertised the quota-report
	// version: an older Server strict-decodes the report body, so nothing
	// quota-shaped rides the wire to it.
	var sink *credrecog.QuotaSink
	if bootstrap.QuotaReportVersion >= p.CredentialQuotaReportVersion {
		sink = credrecog.NewQuotaSink()
	}
	// #1194: the same negotiated answer also gates the credential-selection
	// transport (the private original ingress kind). A failed bootstrap never
	// reaches this line, so a transient operations outage cannot downgrade
	// the peer.
	client.noteSelectionPeer(bootstrap.SelectionArchiveVersion)
	report := p.CredentialReport{
		Node:   client.runnerID,
		Usages: append(deviceCredentialUsages(c.Models, bootstrap.Key, sink), projectedCredentialUsages(c.Models, bootstrap, bootstrap.Key, sink)...),
	}
	if sink != nil && qc != nil {
		report.QuotaObservations = qc.Collect(ctx, sink)
	}
	if err := report.Validate(); err != nil {
		// A locally produced report that fails validation is a defect, not
		// a user-facing error: log the fixed phrase, never the details.
		slog.Warn("runner credential report invalid")
		return p.CredentialReport{}, false
	}
	return report, true
}

// deviceCredentialUsages recognizes the Runner's own configured model
// bindings: one usage per role, the command plus the fallbacks folded by
// the same ordered candidate function the Team launches with, so a
// repeated command keeps only its first slot.
func deviceCredentialUsages(models p.Models, key []byte, sink *credrecog.QuotaSink) []p.CredentialUsage {
	roles := []struct {
		name string
	}{
		{p.CredentialRoleLead},
		{p.CredentialRoleWorker},
		{p.CredentialRoleReviewer},
	}
	out := make([]p.CredentialUsage, 0, len(roles))
	for _, role := range roles {
		argvs := team.OrderedModelCandidates(models, role.name, models.Command(role.name))
		if len(argvs) == 0 {
			// A role with no configured command at all is provably not
			// configured on this device.
			out = append(out, p.CredentialUsage{
				Scope: p.CredentialScopeDevice,
				Role:  role.name,
			})
			continue
		}
		out = append(out, p.CredentialUsage{
			Scope:      p.CredentialScopeDevice,
			Role:       role.name,
			Candidates: candidatesFrom(argvs, p.IdentityModel{}, 0, key, sink),
		})
	}
	return out
}

// projectedCredentialUsages recognizes the Server's authoritative per-
// project identity projections through the same launch argv the Team
// builds, followed by the role's fallbacks in the same ordered,
// deduplicated sequence the Team launches with.
func projectedCredentialUsages(models p.Models, bootstrap p.CredentialBootstrap, key []byte, sink *credrecog.QuotaSink) []p.CredentialUsage {
	out := []p.CredentialUsage{}
	for _, proj := range bootstrap.Projects {
		for _, m := range proj.Models {
			if !p.ValidCredentialRole(m.Role) {
				// A projection without a known role cannot form a valid
				// report entry; it is skipped rather than guessed.
				continue
			}
			// Scope is the source tier of the effective model; Project and
			// Identity attribute the usage to the launching pairing.
			usage := p.CredentialUsage{
				Scope:    p.CredentialScopeUnknown,
				Role:     m.Role,
				Project:  proj.Project,
				Identity: m.Identity,
			}
			if p.ValidCredentialScope(m.Scope) && m.Scope != p.CredentialScopeUnknown {
				usage.Scope = m.Scope
			}
			if m.Model == nil {
				// An unsolved projection keeps its ordered slot with an
				// unknown credential: nothing named, nothing guessed.
				usage.Candidates = []p.CredentialCandidate{{
					Position:   0,
					Credential: p.CredentialRef{State: p.CredentialStateUnknown, Reason: p.CredentialReasonUnrecognized},
				}}
				out = append(out, usage)
				continue
			}
			argv := team.IdentityModelArgv(models, m.Role, m.Model)
			argvs := team.OrderedModelCandidates(models, m.Role, argv)
			if len(argvs) == 0 {
				// The projection names a model the local configuration
				// cannot launch: its ordered slot stays, unknown, and the
				// role's fallbacks follow it exactly as a launch would try
				// them.
				usage.Candidates = append([]p.CredentialCandidate{{
					Position:   0,
					CLI:        m.Model.CLI,
					Credential: p.CredentialRef{State: p.CredentialStateUnknown, Reason: p.CredentialReasonUnrecognized},
				}}, candidatesFrom(team.OrderedModelCandidates(models, m.Role, nil), p.IdentityModel{}, 1, key, sink)...)
				out = append(out, usage)
				continue
			}
			// The primary is the projection's launch argv, recognized against
			// the projection's own configured values; the fallbacks carry no
			// projection to lean on and report only what recognition proves.
			usage.Candidates = append(
				[]p.CredentialCandidate{candidateFrom(argvs[0], *m.Model, 0, key, sink)},
				candidatesFrom(argvs[1:], p.IdentityModel{}, 1, key, sink)...)
			out = append(out, usage)
		}
	}
	return out
}

// candidatesFrom recognizes an ordered candidate list into its redacted
// candidates with contiguous 0-based positions starting at start. sink, when
// set, records each identified credential's local collection input for the
// quota collector (the material stays in local memory only).
func candidatesFrom(argvs [][]string, configured p.IdentityModel, start int, key []byte, sink *credrecog.QuotaSink) []p.CredentialCandidate {
	cands := make([]p.CredentialCandidate, 0, len(argvs))
	for i, argv := range argvs {
		cands = append(cands, candidateFrom(argv, configured, start+i, key, sink))
	}
	return cands
}

// candidateFrom recognizes one launch argv into its redacted candidate.
// The recognized labels are the evidence; a label recognition could not
// prove falls back to the configured projection's value — a known fact, not
// a guess — and stays empty when neither has one.
func candidateFrom(argv []string, configured p.IdentityModel, position int, key []byte, sink *credrecog.QuotaSink) p.CredentialCandidate {
	ev := credrecog.Recognize(argv)
	if sink != nil {
		sink.Add(ev, key)
	}
	cand := p.CredentialCandidate{
		Position:   position,
		Model:      ev.Model,
		CLI:        ev.CLI,
		Provider:   ev.Provider,
		Credential: ev.Ref(key),
	}
	if cand.Model == "" {
		cand.Model = configured.Model
	}
	if cand.CLI == "" {
		cand.CLI = configured.CLI
	}
	if cand.Model != "" && !p.ValidIdentityModel(cand.Model) {
		cand.Model = ""
	}
	if cand.CLI != "" && !p.ValidIdentityCLI(cand.CLI) {
		cand.CLI = ""
	}
	return cand
}

// RunCredentialReport reports the Runner's configuration-credential result
// on startup and then at the fixed interval until ctx ends. Every attempt
// re-fetches the bootstrap so a rotated key is picked up. It never touches
// the claim path and never launches a model; every attempt is bounded.
func RunCredentialReport(ctx context.Context, c Config, client *Client) {
	// Serve publishes the client only after setRunner; a caller that built
	// the client itself (tests, future entries) still needs the identity
	// headers the Server attributes the report with.
	if client.runnerID == "" {
		client.setRunner(c)
	}
	runCredentialReportLoop(ctx, c, client, credrecog.NewQuotaCollector())
}

// runCredentialReportLoop is the reporting loop proper, with the quota
// collector injected (internal dependency injection: production passes
// NewQuotaCollector, tests inject a collector with a loopback transport).
func runCredentialReportLoop(ctx context.Context, c Config, client *Client, qc *credrecog.QuotaCollector) {
	// One quota collector for the whole loop: it keeps the observation
	// history across cycles, queries each distinct key at most once per
	// cycle under its own cycle budget, beside the business path.
	attempt := func() {
		// Bootstrap and recognition under their own bounded operations
		// context; quota collection inherits the loop's lifetime ctx, capped
		// by the collector's own cycle budget.
		report, ok := buildCredentialReport(ctx, c, client, qc)
		if !ok {
			return
		}
		// The submit budget opens fresh from the loop ctx after collection:
		// time the bootstrap or a slow provider spent never eats into it.
		actx, cancel := context.WithTimeout(ctx, credentialReportOpsBudget)
		defer cancel()
		if err := client.SubmitCredentialReport(actx, report); err != nil {
			slog.Warn("runner credential report failed")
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
