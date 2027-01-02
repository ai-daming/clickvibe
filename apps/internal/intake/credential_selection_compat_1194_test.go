package intake

// Issue #1194 bounded compatibility follow-up (Intake side): an old Server
// strict-decodes the intake archive and rejects the WHOLE call record with a
// pre-write 400 when it carries credential_selection. The call archive must
// still publish: the selection is stripped on the wire copy with the absence
// marked explicitly, the peer capability drops so later calls omit the
// selection at source, and a bootstrap that later advertises the selection
// archive re-enables it. No flag, env var or product switch exists.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func restoreSelectionPeer(t *testing.T) {
	t.Helper()
	selectionPeerMu.Lock()
	selectionPeerCapable = true
	selectionPeerDeferred = false
	selectionPeerMu.Unlock()
	t.Cleanup(func() {
		selectionPeerMu.Lock()
		selectionPeerCapable = true
		selectionPeerDeferred = false
		selectionPeerMu.Unlock()
	})
}

func selectionStubSink(recs *[]protocol.IntakeRecord) archiveWriter {
	return stubSink1194{recs: recs}
}

type stubSink1194 struct {
	recs *[]protocol.IntakeRecord
}

func (s stubSink1194) Archive(_ context.Context, rec protocol.IntakeRecord) error {
	if rec.Call != nil && rec.Call.CredentialSelection != nil {
		// The old Server's strict decode: definite pre-write 400.
		return &intakeapi.Failure{Operation: "archive", Reason: "upstream HTTP 400"}
	}
	*s.recs = append(*s.recs, rec)
	return nil
}

func (stubSink1194) ArchiveAttachment(context.Context, string, protocol.IntakeAttachmentMeta, io.Reader) (protocol.IntakeAttachment, error) {
	return protocol.IntakeAttachment{}, errors.New("no native attachments in this fixture")
}

func spoolWithSelection(t *testing.T) string {
	t.Helper()
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-compat", User: "u", Project: "demo"}
	cfg := Config{Server: "http://127.0.0.1:1", DataDir: t.TempDir()}
	dir := spoolDirFor(newCallSpool(cfg).root, scope, "msg-compat:call:01:discussion")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := persistSpoolEnvelope(dir, spoolEnvelope{
		ArchiveToken: "archive-token-1",
		Record: protocol.IntakeRecord{
			Scope: scope, Key: "msg-compat:call:01:discussion", Kind: protocol.IntakeKindCall, Seq: 1,
			Call: &protocol.IntakeCall{
				Kind: "discussion", CLI: "pi", Input: "普通调用输入", Outcome: "ok",
				CredentialSelection: &protocol.CredentialSelection{
					ID: "msg-compat:call:01:discussion", Source: protocol.CredentialSourceIntake,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func Test1194OldPeerStripsSelectionAndStillArchives(t *testing.T) {
	restoreSelectionPeer(t)
	dir := spoolWithSelection(t)
	var recs []protocol.IntakeRecord
	if err := archiveSpoolEntry(context.Background(), selectionStubSink(&recs), dir); err != nil {
		t.Fatalf("the call archive must still publish on an old peer: %v", err)
	}
	// The spool is consumed exactly like a confirmed archive.
	if entries, err := filepath.Glob(filepath.Join(dir, "*")); err == nil && len(entries) != 0 {
		t.Fatalf("spool residue after old-peer archive: %v", entries)
	}
	if len(recs) != 1 {
		t.Fatalf("archived records = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.Call == nil || rec.Call.CredentialSelection != nil {
		t.Fatalf("the wire record must carry no selection toward the old peer: %+v", rec.Call)
	}
	found := false
	if strings.Contains(rec.Missing, "credential selection not archived: the server does not accept the selection archive") {
		found = true
	}
	if !found {
		t.Fatalf("the explicit absence marker is missing: %+v", rec.Missing)
	}
	// The capability dropped: later calls omit the selection at source.
	if selectionArchiveCapable() {
		t.Fatal("the definite 400 must downgrade the peer capability")
	}
}

func Test1194OtherArchiveFailuresKeepTheirOriginalError(t *testing.T) {
	restoreSelectionPeer(t)
	dir := spoolWithSelection(t)
	// A transient outage (not the typed 400) keeps its original error and
	// the spool — no stripping, no masking.
	sink := failingSink1194{err: &intakeapi.Failure{Operation: "archive", Reason: "upstream HTTP 503"}}
	if err := archiveSpoolEntry(context.Background(), sink, dir); err == nil {
		t.Fatal("a transient archive failure must not be swallowed")
	}
	// A 400 that survives the strip (the record still carries the
	// selection because the strip-retry failed) keeps its error too, and
	// only a confirmed old-peer answer may drop the capability.
	sink2 := failingSink1194{err: &intakeapi.Failure{Operation: "archive", Reason: "upstream HTTP 400"}}
	if err := archiveSpoolEntry(context.Background(), sink2, dir); err == nil {
		t.Fatal("a 400 that survives the strip must not be swallowed")
	}
	if !selectionArchiveCapable() {
		t.Fatal("no confirmed old-peer answer, the capability must not drop")
	}
}

type failingSink1194 struct{ err error }

func (s failingSink1194) Archive(context.Context, protocol.IntakeRecord) error { return s.err }

func (failingSink1194) ArchiveAttachment(context.Context, string, protocol.IntakeAttachmentMeta, io.Reader) (protocol.IntakeAttachment, error) {
	return protocol.IntakeAttachment{}, errors.New("no native attachments in this fixture")
}

func Test1194NegotiationGatesAndReEnablesSelection(t *testing.T) {
	restoreSelectionPeer(t)
	// Default: capable — an up-to-date peer archives the selection with no
	// flag or configuration.
	if !selectionArchiveCapable() {
		t.Fatal("fresh process must default to archiving the selection")
	}
	// The bootstrap answered without the selection version: the old peer's
	// own negotiated answer keeps the selection off the wire entirely.
	noteSelectionPeer(0)
	if selectionArchiveCapable() {
		t.Fatal("a zero bootstrap version must disable the selection archive")
	}
	c := &captureCall{key: "msg-gate:call:01:discussion", dir: t.TempDir(), env: spoolEnvelope{
		Record: protocol.IntakeRecord{
			Scope: protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-gate", Project: "demo"},
			Key:   "msg-gate:call:01:discussion", Kind: protocol.IntakeKindCall, Seq: 1,
		},
	}}
	applyCallCredentialSelection(c, []string{"pi"}, "pi", t.TempDir())
	if c.env.Record.Call != nil && c.env.Record.Call.CredentialSelection != nil {
		t.Fatal("no selection may be produced toward the old peer")
	}
	// Peer upgrade: the next bootstrap advertises the selection archive and
	// the selection is produced again — recovery without any configuration.
	noteSelectionPeer(protocol.CredentialSelectionArchiveVersion)
	if !selectionArchiveCapable() {
		t.Fatal("the upgrade must re-enable the selection archive")
	}
}
