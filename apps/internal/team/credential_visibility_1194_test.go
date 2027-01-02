package team

// Issue #1194 wave A, producer side: the journal handoff marks the
// credential-selection sidecar private from its known spool role — never
// from its content — so the transport carries the marking as the private
// ingress kind an old Server rejects before writing, and the logged event
// stays an ordinary original event with no visibility trace.

import (
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func Test1194VisibilityProducerMarksSelectionPrivate(t *testing.T) {
	t.Parallel()
	sink := &memSink{}
	core := &journalCore{
		claimDir: t.TempDir(),
		publish:  sink.ArchiveArtifact,
		session:  "sess-1194",
		note:     func(member, text string) {},
		scrub:    func(s string) string { return s },
	}
	dir := core.claimDir
	body := `{"version":1,"kind":"launch","credential":{"provider":"p","handle":"h"}}`
	if _, err := writeSpoolFile(dir, protocol.CredentialSelectionName, []byte(body)); err != nil {
		t.Fatal(err)
	}
	if _, err := writeSpoolFile(dir, "bodies/input.txt", []byte("prompt body")); err != nil {
		t.Fatal(err)
	}
	files := spoolFileEntries(dir)
	ident := LaunchIdent{Member: "dev", Session: "sess-1194", Launch: 1, Attempt: 1}
	if err := core.handoff(t.Context(), dir, files, ident, "worker", ""); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	private, ordinary := 0, 0
	for _, e := range sink.events {
		if e.Kind != protocol.OriginalKind {
			continue
		}
		if e.Private {
			private++
		} else {
			ordinary++
		}
	}
	recorded := len(sink.events)
	sink.mu.Unlock()
	if private != 1 || ordinary != 1 {
		t.Fatalf("selection private=%d ordinary=%d (events %+v)", private, ordinary, sink.events)
	}
	// The ledger replay of the same handoff adds nothing and re-marks
	// nothing: idempotence is unchanged.
	if err := core.handoff(t.Context(), dir, files, ident, "worker", ""); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	priv := 0
	for _, e := range sink.events {
		if e.Kind == protocol.OriginalKind && e.Private {
			priv++
		}
	}
	if len(sink.events) != recorded || priv != 1 {
		t.Fatalf("replayed handoff changed the record: %d events, private=%d", len(sink.events), priv)
	}
}
