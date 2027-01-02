package intake

// Issue #1194 (Intake producer path): every archived call carries — when the
// launch actually used a supported private CLI state — a redacted record of
// which credential the call actually used, why (Intake has a single
// configured candidate, so every selection is the initial one at position
// 0), and how its outcome relates to the per-request usage facts already
// archived on the same call (#645).
//
// Evidence discipline: the recognition reads the launch's REAL private CLI
// state — the per-call copy inside the call spool or the conversation's
// durable generation — right before the CLI starts, after provisioning and
// env-login mapping, through the shared Runner-owned actual-launch helper
// (credrecog.RecognizeIn). It never quotes the ambient configuration-
// credential report (#1193), whose source directory may have rotated away
// from what the call actually used. The derived credential-ID key comes
// from the same #1193 operations-channel bootstrap the reporting loop
// fetches, cached in memory only. A call without recognized credential
// evidence (unsupported CLI, provisioning skipped, pre-provisioning
// failure) carries no selection at all: an unprovable attribution is
// omitted, never guessed.

import (
	"log/slog"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// The #1193 operations-channel derived credential-ID key, last delivered by
// the bootstrap the configuration-credential reporting loop fetched. Memory
// only: the key never enters any record, log or error — it exists solely as
// the derivation input for the redacted CredentialRef.
var (
	credentialIDKeyMu  sync.RWMutex
	credentialIDKeyVal []byte
	// selectionPeerMu/selectionPeerCapable cache the bootstrap's negotiated
	// selection-archive capability (#1194): a Server that strict-decodes the
	// intake archive rejects the whole call record with 400 when it carries
	// credential_selection, so the selection must stay off the wire toward
	// such a peer. A fresh process defaults to capable — an up-to-date peer
	// must archive the selection by default — and the archive write's own
	// definite 400 (strip-and-retry) corrects an old or rolled-back peer.
	selectionPeerMu       sync.RWMutex
	selectionPeerCapable  = true
	selectionPeerDeferred bool
)

// noteCredentialIDKey caches the bootstrap-derived key for per-call
// selection derivation. Called by the reporting loop after a successful
// bounded bootstrap.
func noteCredentialIDKey(key []byte) {
	if len(key) == 0 {
		return
	}
	credentialIDKeyMu.Lock()
	credentialIDKeyVal = key
	credentialIDKeyMu.Unlock()
}

// currentCredentialIDKey returns the cached derived key, or nil when the
// bootstrap has not delivered one yet (the reference stays unknown with the
// fixed key-missing reason — never a guessed ID).
func currentCredentialIDKey() []byte {
	credentialIDKeyMu.RLock()
	defer credentialIDKeyMu.RUnlock()
	return credentialIDKeyVal
}

// noteSelectionPeer caches the bootstrap's negotiated selection-archive
// answer for the call-archive path. Called by the reporting loop after a
// successful bounded bootstrap; a bootstrap failure never calls this, so a
// transient operations outage cannot downgrade the peer.
func noteSelectionPeer(version int) {
	capable := version >= protocol.CredentialSelectionArchiveVersion
	selectionPeerMu.Lock()
	defer selectionPeerMu.Unlock()
	if capable && !selectionPeerCapable {
		selectionPeerDeferred = false
	}
	selectionPeerCapable = capable
}

// downgradeSelectionPeer records the typed fact that the archive endpoint
// rejected the record with a pre-write 400 while it carried the selection —
// the old Server's strict decode. Later calls omit the selection at source.
func downgradeSelectionPeer() {
	selectionPeerMu.Lock()
	defer selectionPeerMu.Unlock()
	selectionPeerCapable = false
	selectionPeerDeferred = false
}

// selectionArchiveCapable reports whether the call record may carry the
// credential selection on the wire right now.
func selectionArchiveCapable() bool {
	selectionPeerMu.RLock()
	defer selectionPeerMu.RUnlock()
	return selectionPeerCapable
}

// noteSelectionDeferred logs the explicit absence once per downgraded state:
// the call is archived without its selection evidence, which the archived
// record itself marks as missing rather than guessing an attribution.
func noteSelectionDeferred() {
	selectionPeerMu.Lock()
	defer selectionPeerMu.Unlock()
	if selectionPeerDeferred {
		return
	}
	selectionPeerDeferred = true
	slog.Warn("intake credential selection deferred: peer does not accept the selection archive")
}

// applyCallCredentialSelection recognizes, from the launch's actual private
// CLI state directory, which credential this call used, and archives the
// redacted selection on the call. argv is the fully composed launch argv
// (after lifecycle resume composition, session-dir injection and
// ProvisionEnvLogin) so the recognition reads exactly what the CLI will.
// cli is the trusted CLI identity and stateDir the actual private state the
// launch uses. The launch-time record carries the identity, the redacted
// credential conclusion and the outer locator; the outcome and the launch
// totals are filled by refreshCallCredentialSelection once the call's own
// observed request facts are final.
func applyCallCredentialSelection(c *captureCall, argv []string, cli, stateDir string) {
	if c == nil || cli == "" || stateDir == "" {
		return
	}
	if !selectionArchiveCapable() {
		// #1194: an old (or rolled-back) Server strict-decodes the intake
		// archive and rejects the whole call record with 400 when it carries
		// credential_selection. No selection rides the wire toward it; the
		// absence is explicit, never guessed.
		noteSelectionDeferred()
		return
	}
	ev := credrecog.RecognizeIn(argv, stateDir)
	sel := protocol.CredentialSelection{
		Source:            protocol.CredentialSourceIntake,
		Kind:              protocol.CredentialSelectionInitial,
		CandidatePosition: 0,
		Outcome:           protocol.CredentialOutcomeUnknown,
	}
	c.mu.Lock()
	rec := c.env.Record
	if call := rec.Call; call != nil {
		sel.Launch = protocol.CredentialLaunch{
			Session: call.Session,
			Launch:  call.Launch,
			Attempt: call.Attempt,
		}
	}
	sel.ID = rec.Key
	sel.Project = rec.Scope.Project
	sel.RecordChannel = rec.Scope.Channel
	sel.RecordConversation = rec.Scope.Conversation
	sel.RecordKey = rec.Key
	sel.OccurredAt = rec.Time
	c.mu.Unlock()
	sel.CLI = cli
	sel.Credential = ev.Ref(currentCredentialIDKey())
	// Labels come from the actual launch evidence, never the configured
	// report: the private state the CLI reads is what governs the call.
	// A label the evidence cannot prove stays empty (unknown), and a label
	// carrying credential material was already filtered out by recognition.
	sel.Provider = ev.Provider
	sel.Model = ev.Model
	if err := sel.Validate(); err != nil {
		// A locally produced record that fails validation is a defect, not
		// a user-facing error: log the fixed phrase, never the details, and
		// archive no selection rather than an invalid one.
		slog.Warn("intake credential selection invalid")
		return
	}
	s := sel
	c.update(func(call *protocol.IntakeCall) {
		call.CredentialSelection = &s
	})
}

// refreshCallCredentialSelection recomputes a call's selection outcome and
// launch totals from the call's own observed request facts (#645) and its
// recorded outcome. Usage is counted ONLY from observed native request
// facts — never from the configured report or the aggregate counter — and
// unproven requests stay out of both the total and the request provenance.
//
//   - Requests: present only when at least one observed request fact exists;
//     no observed facts means the launch recorded no request count (no
//     evidence), never a proven zero. A present total counts exactly the
//     observed facts.
//   - Reported/TrueZero/Missing classify those same observed facts; without
//     a total they stay unset (classified counts require the total).
//   - RequestKeys carries exactly the deduplicated, non-empty
//     usage.Fact.Key() values of those observed facts: the exact request
//     provenance of this selection. A fact without a provable key is
//     omitted, not force-filled.
//   - Outcome: confirmed when at least one observed fact's usage is
//     verified (a reported value or a proven zero); failed when the call
//     recorded a failure and no request's usage is verified; unreported
//     when requests ran but no usage was verifiable; unknown when the
//     evidence to classify is absent. Missing evidence is labelled, never
//     filled with a zero or a success.
//
// The identity fields set at launch (source, kind, credential, locator) are
// preserved verbatim; only the call's Issue binding is adopted when the
// selection does not know it yet.
func refreshCallCredentialSelection(call *protocol.IntakeCall) {
	if call == nil || call.CredentialSelection == nil {
		return
	}
	sel := call.CredentialSelection
	if sel.Issue == "" && call.Issue != "" {
		sel.Issue = call.Issue
	}
	var reported, trueZero, missing int
	var keys []string
	seen := map[string]bool{}
	confirmed := false
	for _, fact := range call.Facts {
		switch fact.State() {
		case usage.StateReported:
			reported++
			confirmed = true
		case usage.StateTrueZero:
			trueZero++
			confirmed = true
		case usage.StateMissing:
			missing++
		}
		if k := fact.Key(); k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	switch {
	case confirmed:
		sel.Outcome = protocol.CredentialOutcomeConfirmed
	case call.Outcome == "error" || call.Outcome == "timeout" || call.Outcome == "interrupted":
		sel.Outcome = protocol.CredentialOutcomeFailed
	case missing > 0:
		sel.Outcome = protocol.CredentialOutcomeUnreported
	default:
		sel.Outcome = protocol.CredentialOutcomeUnknown
	}
	if len(call.Facts) > 0 {
		n := len(call.Facts)
		sel.Requests = &n
		sel.Reported = reported
		sel.TrueZero = trueZero
		sel.Missing = missing
	} else {
		// No observed request fact: the launch recorded no request count
		// and nothing can be classified — no evidence, never a zero.
		sel.Requests = nil
		sel.Reported, sel.TrueZero, sel.Missing = 0, 0, 0
	}
	sel.RequestKeys = keys
}
