package credrecog

// Issue #1193: the shared redacted-conclusion derivation. The recognized
// evidence plus the operations-channel derived key produce the wire
// credential reference: identified with the derived cross-device ID, or
// unknown with exactly one fixed reason — known facts stay, no ID is ever
// invented from a name or a token. The subject material never leaves this
// package: it exists only as the derivation input.

import "github.com/ai-daming/clickvibe/apps/internal/protocol"

// Ref derives the redacted credential reference for the recognized
// evidence. key is the credential-ID key delivered over the node-
// authenticated operations channel; a key that has not been delivered (or
// is too short to be the derived key) leaves the reference unknown with the
// fixed key-missing reason. An identified evidence whose service identity
// could not be resolved into a stable cross-device derivation domain stays
// unknown with the service-unresolved reason.
func (ev Evidence) Ref(key []byte) protocol.CredentialRef {
	ref := protocol.CredentialRef{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonKeyMissing}
	switch {
	case ev.State == protocol.CredentialStateUnconfigured:
		ref = protocol.CredentialRef{State: protocol.CredentialStateUnconfigured}
	case ev.State == protocol.CredentialStateUnknown:
		ref = protocol.CredentialRef{State: protocol.CredentialStateUnknown, Reason: ev.Reason}
	case ev.State == protocol.CredentialStateIdentified && len(key) >= 32:
		if id, err := protocol.DeriveCredentialID(key, ev.Service, ev.Subject, ev.material); err == nil {
			ref = protocol.CredentialRef{State: protocol.CredentialStateIdentified, Subject: ev.Subject, ID: id}
		} else {
			// Unresolved service identity (no stable cross-device evidence):
			// keep the known facts and mark the rest unknown. No ID is ever
			// invented from a name or a token.
			ref = protocol.CredentialRef{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonServiceUnresolved}
		}
	}
	return ref
}

// Usage turns the recognized evidence into one single-candidate report
// usage entry: the given scope and role, one candidate at position 0 with
// the reference derived from the operations-channel key.
func (ev Evidence) Usage(scope, role string, key []byte) protocol.CredentialUsage {
	return protocol.CredentialUsage{
		Scope: scope,
		Role:  role,
		Candidates: []protocol.CredentialCandidate{{
			Position:   0,
			Model:      ev.Model,
			CLI:        ev.CLI,
			Provider:   ev.Provider,
			Credential: ev.Ref(key),
		}},
	}
}
