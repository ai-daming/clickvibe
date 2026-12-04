// diagnostic.go carries the explicit producer/consumer contract for GitHub
// CLI diagnostic evidence (issue #224, F13). The CLI adapter (producer)
// irreversibly masks credential material in its error strings — the bounded,
// secret-redacted Error() output every local log and persisted field sees —
// before the audit boundary ever renders the field. That mutation destroys
// transcript match evidence: a private reply quoted in gh's stderr survives
// redaction around the masked region and leaks its remainder. The contract
// closes that hole structurally instead of with another password pattern:
//
//   - Typed CLI failures (commandError, cliInterruptedError) privately retain
//     the complete, unredacted, whitespace-folded stderr as evidence — but
//     only when the whole stderr fits the existing stderrSummaryLimit, so a
//     truncated (never provable) remainder is never stored. The evidence
//     never appears in Error(), is never logged, and is never persisted; it
//     exists only in the in-memory error value.
//   - ComposeCLIDiagnostic hands that evidence to a caller-supplied callback
//     together with the fixed, daemon-generated metadata (source, exit
//     status, interrupt cause), so the audit boundary composes its full
//     transcript + credential sweep over the UNMODIFIED field — the shape the
//     egress scanner's composed ranges expect — and the returned text is the
//     only thing that ever leaves the boundary.
//
// Consumers must not read raw stderr anywhere else: string-only copies of CLI
// diagnostics (persisted prompts, joined composites) carry the masking
// placeholder and are recognized and failed closed by the audit boundary, not
// rebuilt here.

package github

import "fmt"

// CLIDiagnostic is the fixed metadata plus privately retained original
// evidence of one typed GitHub CLI failure, handed to a ComposeCLIDiagnostic
// callback. Every field except Original is daemon-generated and safe to
// render verbatim; Original is unredacted child stderr and must only be used
// inside the consumer's sanitizing composition.
type CLIDiagnostic struct {
	// Status is the child process exit code (-1 for interruptions, where
	// InterruptCause carries the reason instead).
	Status int
	// InterruptCause is the daemon-generated context cause ("context
	// deadline exceeded" / "context canceled") when the daemon ended the
	// call; empty for a normal child exit.
	InterruptCause string
	// Original is the complete, unredacted, whitespace-folded stderr the
	// child wrote — the single-line form every consumer renders. Empty when
	// the child wrote nothing useful.
	Original string
	// Complete reports whether Original carries the entire stderr: evidence
	// is retained only when the folded stderr fits the producer's summary
	// bound, so a truncated copy is never kept. Consumers must fail closed
	// to metadata-only rendering when it is false.
	Complete bool
}

// Source renders the fixed source/status/context prefix of the diagnostic —
// byte-identical to the typed errors' own Error() shapes, which the audit
// boundary's clip detection pattern-matches. It carries no child stderr.
func (d CLIDiagnostic) Source() string {
	if d.InterruptCause != "" {
		return cliInterruptedShape + d.InterruptCause + ": "
	}
	return fmt.Sprintf("%s%d: ", cliExitShape, d.Status)
}

// ComposeCLIDiagnostic reports whether err is a typed GitHub CLI failure
// attributable to the whole error — its own formatting accounts for the
// entire wrap chain, with no joined sibling segments — and if so invokes
// compose exactly once with the diagnostic's metadata and original evidence,
// returning compose's result. compose returning an empty string declines the
// evidence (an incomplete original, or a composition the consumer cannot
// prove) and ComposeCLIDiagnostic reports false so the caller keeps its own
// string-boundary path. Multi-error joins and foreign wrapper prose are never
// attributed: the CLI diagnostic is rendered from its structured fields, not
// rebuilt out of arbitrary strings.
func ComposeCLIDiagnostic(err error, compose func(CLIDiagnostic) string) (string, bool) {
	diag, ok := typedCLIFailure(err)
	if !ok {
		return "", false
	}
	out := compose(diag)
	if out == "" {
		return "", false
	}
	return out, true
}

// typedCLIFailure walks the error's single Unwrap chain — fmt wraps descend,
// errors.Join trees and opaque wrappers stop the walk — and returns the
// typed CLI failure at its root. The chain walk is the attribution rule: an
// error whose every level wraps exactly one error is one CLI diagnostic with
// contextual wrapping, so its typed fields describe the whole string;
// anything else keeps string-level handling.
func typedCLIFailure(err error) (CLIDiagnostic, bool) {
	for err != nil {
		switch e := err.(type) {
		case *commandError:
			return CLIDiagnostic{
				Status:   e.code,
				Original: e.retainedEvidence(),
				Complete: e.evidence != nil,
			}, true
		case *cliInterruptedError:
			return CLIDiagnostic{
				Status:         -1,
				InterruptCause: e.cause.Error(),
				Original:       e.retainedEvidence(),
				Complete:       e.evidence != nil,
			}, true
		case interface{ Unwrap() error }:
			err = e.Unwrap()
		default:
			return CLIDiagnostic{}, false
		}
	}
	return CLIDiagnostic{}, false
}
