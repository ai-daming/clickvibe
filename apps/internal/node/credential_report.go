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
//     configuration's role command plus its fallbacks, in configured order —
//     that order is the real primary/backup candidate sequence. Every
//     candidate is recognized and reported, including the ones whose own
//     recognition failed: an unknown candidate keeps its ordered slot.
//   - Project and identity scope, one usage per bootstrap projection: the
//     Server's authoritative effective-model fold per project identity,
//     launched through the same argv builder the Team runs. A projection
//     the Server could not solve keeps its ordered slot with an unknown
//     credential; a projection with no tier evidence (an older Server)
//     reports the explicit unknown scope, never a guess.
//   - A projection with no known role cannot form a valid report entry and
//     is skipped: the report must stay valid as a whole.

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

// buildCredentialReport performs one bounded bootstrap-recognize-derive
// cycle. The recognition is read-only: it reads the actual running
// account's CLI configuration through the same controlled source the
// launches use, and never runs a CLI, a probe launch or an inference
// request.
func buildCredentialReport(ctx context.Context, c Config, client *Client) (p.CredentialReport, bool) {
	bootstrap, err := client.CredentialBootstrap(ctx)
	if err != nil {
		slog.Warn("runner credential report bootstrap failed")
		return p.CredentialReport{}, false
	}
	if err := bootstrap.Validate(); err != nil {
		slog.Warn("runner credential report bootstrap rejected")
		return p.CredentialReport{}, false
	}
	report := p.CredentialReport{
		Node:   client.runnerID,
		Usages: append(deviceCredentialUsages(c.Models, bootstrap.Key), projectedCredentialUsages(c.Models, bootstrap, bootstrap.Key)...),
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
// bindings: one usage per role, the command plus the fallbacks in
// configured order as the candidates' positions.
func deviceCredentialUsages(models p.Models, key []byte) []p.CredentialUsage {
	roles := []struct {
		name string
	}{
		{p.CredentialRoleLead},
		{p.CredentialRoleWorker},
		{p.CredentialRoleReviewer},
	}
	out := make([]p.CredentialUsage, 0, len(roles))
	for _, role := range roles {
		var argvs [][]string
		if cmd := models.Command(role.name); len(cmd) > 0 {
			argvs = append(argvs, cmd)
		}
		argvs = append(argvs, models.Fallbacks(role.name)...)
		if len(argvs) == 0 {
			// A role with no configured command at all is provably not
			// configured on this device.
			out = append(out, p.CredentialUsage{
				Scope: p.CredentialScopeDevice,
				Role:  role.name,
			})
			continue
		}
		candidates := make([]p.CredentialCandidate, 0, len(argvs))
		for i, argv := range argvs {
			candidates = append(candidates, candidateFrom(argv, p.IdentityModel{}, i, key))
		}
		out = append(out, p.CredentialUsage{
			Scope:      p.CredentialScopeDevice,
			Role:       role.name,
			Candidates: candidates,
		})
	}
	return out
}

// projectedCredentialUsages recognizes the Server's authoritative per-
// project identity projections through the same launch argv the Team builds.
func projectedCredentialUsages(models p.Models, bootstrap p.CredentialBootstrap, key []byte) []p.CredentialUsage {
	out := []p.CredentialUsage{}
	for _, proj := range bootstrap.Projects {
		for _, m := range proj.Models {
			if !p.ValidCredentialRole(m.Role) {
				// A projection without a known role cannot form a valid
				// report entry; it is skipped rather than guessed.
				continue
			}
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
			if len(argv) == 0 {
				usage.Candidates = []p.CredentialCandidate{{
					Position:   0,
					CLI:        m.Model.CLI,
					Credential: p.CredentialRef{State: p.CredentialStateUnknown, Reason: p.CredentialReasonUnrecognized},
				}}
				out = append(out, usage)
				continue
			}
			usage.Candidates = []p.CredentialCandidate{candidateFrom(argv, *m.Model, 0, key)}
			out = append(out, usage)
		}
	}
	return out
}

// candidateFrom recognizes one launch argv into its redacted candidate.
// The recognized labels are the evidence; a label recognition could not
// prove falls back to the configured projection's value — a known fact, not
// a guess — and stays empty when neither has one.
func candidateFrom(argv []string, configured p.IdentityModel, position int, key []byte) p.CredentialCandidate {
	ev := credrecog.Recognize(argv)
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
	attempt := func() {
		actx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		report, ok := buildCredentialReport(actx, c, client)
		if !ok {
			return
		}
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
