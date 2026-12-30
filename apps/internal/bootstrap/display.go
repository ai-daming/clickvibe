// Rendering of run results for the terminal entry. The text is derived from
// the live CheckResult list only; nothing here is persisted.
package bootstrap

import (
	"fmt"
	"io"
	"strings"
)

// WriteReport prints one run's results in canonical order and a closing
// recovery statement that names the missing permission, system component or
// external resource and the re-run entry. It returns the derived state.
func WriteReport(w io.Writer, root string, results []CheckResult) RecoveryState {
	return writeReport(w, root, results, false)
}

// writeReport renders the same component report. When authPending is true the
// ready closing states that the component checks passed and authorization is
// checked next, so a later authorization failure or interruption never
// advertises overall readiness.
func writeReport(w io.Writer, root string, results []CheckResult, authPending bool) RecoveryState {
	for _, r := range results {
		fmt.Fprintf(w, "  %-14s %-13s %s\n", r.Component, r.Status, r.Detail)
		if r.RecoveryHint != "" {
			fmt.Fprintf(w, "  %-14s %-13s %s\n", "", "→ action", r.RecoveryHint)
		}
		if r.Resolved != "" {
			fmt.Fprintf(w, "  %-14s %-13s %s\n", "", "→ path", r.Resolved)
		}
	}
	state := Summarize(results)
	fmt.Fprintln(w)
	switch state {
	case RecoveryReady:
		if authPending {
			fmt.Fprintf(w, "Required component checks passed under %s; service authorization is checked next.\n", root)
		} else {
			fmt.Fprintf(w, "All required components are ready under %s.\n", root)
		}
	case RecoveryNeedsAction:
		fmt.Fprintf(w, "Some components need action (see → action above). Fix what is named, then re-run clickvibe-init from %s to resume.\n", root)
	default:
		fmt.Fprintf(w, "Some checks are not implemented in this build; readiness is unknown for them. Re-run clickvibe-init from %s with a complete build.\n", root)
	}
	return state
}

// FormatChoices renders the durable choices in one short block.
func FormatChoices(c Choices) string {
	var b strings.Builder
	fmt.Fprintf(&b, "mode: %s\n", c.Mode)
	switch c.Mode {
	case ModeJoin:
		fmt.Fprintf(&b, "services: runner (joins the existing Server)\n")
	case ModeNew:
		var services []string
		if c.Services.Server {
			services = append(services, "server")
		}
		if c.Services.Runner {
			services = append(services, "runner")
		}
		if c.Services.Intake {
			services = append(services, "intake")
		}
		fmt.Fprintf(&b, "services: %s\n", strings.Join(services, ", "))
		fmt.Fprintf(&b, "hosting: %s\n", c.Hosting)
	}
	if c.ModelCLI != "" {
		fmt.Fprintf(&b, "model CLI: %s\n", c.ModelCLI)
	}
	return b.String()
}
