package intake

// Issue #1193: the Intake's independent, non-blocking configuration-
// credential reporting loop. It runs in its own goroutine, never touches
// the discussion path and never launches a model: it fetches the derived
// credential-ID key over the authenticated operations channel, recognizes
// the actual startup configuration locally (credential_config.go), derives
// the redacted IDs and posts the report. Failures retry at the fixed
// interval with fixed, non-sensitive log phrases; the discussion and every
// other Intake capability keep working regardless.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialReportInterval is the fixed reporting/retry interval.
const credentialReportInterval = 5 * time.Minute

// instanceIDFile is the private file holding the Intake's stable instance
// identity inside the data root. The identity is a random logical ID: it
// carries no path, host or account information and is safe to report.
const instanceIDFile = "instance-id"

// instanceIDPrefix tags the stored and reported identity.
const instanceIDPrefix = "intake-"

// intakeInstanceID returns the data root's stable instance identity,
// creating a fresh random ID on first use. Persistence keeps the identity
// stable across restarts so the Server can group reports from the same
// Intake installation. A persistence failure falls back to a per-process
// random ID — reporting still works, it just cannot be grouped; the failure
// itself is never reported with any path or detail.
func intakeInstanceID(root string) string {
	file := filepath.Join(root, instanceIDFile)
	if raw, err := os.ReadFile(file); err == nil {
		if id := storedInstanceID(string(raw)); id != "" {
			return id
		}
	}
	id := instanceIDPrefix + hex.EncodeToString(randomIDBytes())
	if err := os.MkdirAll(root, 0o700); err == nil {
		_ = os.WriteFile(file, []byte(id), 0o600)
	}
	return id
}

// storedInstanceID accepts only a well-formed stored identity: the prefix
// plus 64 lowercase hex characters, ASCII-trimmed.
func storedInstanceID(raw string) string {
	id := strings.Trim(raw, " \t\r\n")
	const hexLen = 64
	if len(id) != len(instanceIDPrefix)+hexLen || !strings.HasPrefix(id, instanceIDPrefix) {
		return ""
	}
	if _, err := hex.DecodeString(id[len(instanceIDPrefix):]); err != nil {
		return ""
	}
	return id
}

// randomIDBytes returns 32 random bytes for the instance identity. A
// crypto/rand failure falls back to a time-derived value: still unique per
// process, still opaque.
func randomIDBytes() []byte {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixNano()))
		for i := 1; i < 4; i++ {
			binary.BigEndian.PutUint64(b[i*8:], uint64(time.Now().UnixNano())+uint64(i))
		}
	}
	return b[:]
}

// credentialUsageFor turns the local recognition into the redacted report
// entry for the Intake role: device scope, the intake role, one candidate
// (position 0, the actual startup selection), with the credential ID
// derived locally from the operations-channel key. A key that has not been
// delivered leaves recognition unknown with the fixed key-missing reason —
// known facts stay, no ID is invented.
func credentialUsageFor(ev credentialEvidence, key []byte) protocol.CredentialUsage {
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
	return protocol.CredentialUsage{
		Scope: protocol.CredentialScopeDevice,
		Role:  protocol.CredentialRoleIntake,
		Candidates: []protocol.CredentialCandidate{{
			Position:   0,
			Model:      ev.Model,
			CLI:        ev.CLI,
			Provider:   ev.Provider,
			Credential: ref,
		}},
	}
}

// buildCredentialReport performs one bounded bootstrap-recognize-derive
// cycle and returns the redacted report.
func buildCredentialReport(ctx context.Context, cfg Config, token, node string) (protocol.CredentialReport, bool) {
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
	ev := recognizeIntakeCredential(cfg.Model)
	usage := credentialUsageFor(ev, bootstrap.Key)
	report := protocol.CredentialReport{Node: node, Usages: []protocol.CredentialUsage{usage}}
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
	node := intakeInstanceID(intakeDataRoot(cfg))
	attempt := func() {
		actx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		report, ok := buildCredentialReport(actx, cfg, token, node)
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
