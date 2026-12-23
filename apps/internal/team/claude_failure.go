package team

// Shared Claude structured-failure evidence types and delivery interface.
//
// This is the first-wave skeleton for #695 only: it defines what both the
// single-shot stream extractor (claude_stream.go) and the duplex parser
// (claude_duplex.go) will hand over when the CLI reports a structured error
// on stdout. It deliberately contains no parsing, redaction, classification
// or failover wiring; those are connected in a later wave as described at
// the bottom of this file.
//
// Sources recognised (explicit CLI error fields only):
//   - a result event with is_error:true (evidence text: the result/errors
//     fields of that event);
//   - a top-level type:"error" event (evidence text: its error.message or
//     equivalent explicit error fields).
//
// Ordinary results, assistant text and tool_result payloads are never
// evidence and must not be scanned for rate-limit keywords.

// claudeFailureSource identifies which structured stdout event produced the
// evidence, so the classifier can keep its existing precedence rules
// (explicit stderr refusals such as 401/403/404 still win).
type claudeFailureSource string

const (
	// claudeFailureResult is a result event carrying is_error:true.
	claudeFailureResult claudeFailureSource = "result"
	// claudeFailureErrorEvent is a top-level type:"error" event.
	claudeFailureErrorEvent claudeFailureSource = "error"
)

// claudeFailureEvidence is one structured failure fact reported by the
// Claude CLI on stdout. Text keeps the CLI's own structured error content
// untruncated-by-display: providers put the error code and reset time (e.g.
// 429/1308 with quota-reset wording) at arbitrary offsets, so any
// presentation-oriented tail clipping before classification would lose the
// facts the existing classifier needs. Bounding and redaction are applied
// later, by the shared diagnostic path (redactSecrets /
// protocol.DiagnosticTail), in a single authoritative place.
type claudeFailureEvidence struct {
	Source claudeFailureSource
	Text   string
}

// claudeFailureSink is the one entry point through which both call
// directions deliver structured stdout failure evidence. Implementers feed
// the evidence into the existing failure pipeline without changing its
// policies.
type claudeFailureSink interface {
	// RecordClaudeFailure accepts one structured evidence item. Duplicate
	// delivery for the same CLI run is allowed; implementations keep the
	// first or the most severe per their existing failure handling.
	RecordClaudeFailure(evidence claudeFailureEvidence)
}

// Wiring plan (next wave, deliberately not implemented here):
//
//  1. Extraction: extend claudeStreamEvent (single-shot) and
//     claudeDuplexEvent (duplex) with the explicit error fields they
//     already see on the wire (is_error, result, errors, top-level
//     error.message) and recognise the two sources above per parsed line.
//  2. Delivery: the single-shot extractor and the duplex session (which
//     already surfaces result is_error text via protocol.DiagnosticTail in
//     claude_duplex.go) call RecordClaudeFailure on the command runner /
//     session instead of formatting ad-hoc error strings.
//  3. Classification: the recorded evidence text joins the existing cause
//     path in exec.go (modelFailureOf / causeSource), so
//     protocol.ClassifyModelFailure sees 429/1308 and reset times and the
//     existing ShouldFailover / cooldown (fallback.go) and Waitable /
//     RetryAt (wait.go) behaviour takes effect unchanged, with stderr
//     permanent refusals keeping their priority.
//  4. Redaction: applied once on the combined evidence before it reaches
//     diagnostics, failover logs and cooldown reasons, preserving the
//     existing bounded single-line format and model-cooldown.json
//     compatibility.
