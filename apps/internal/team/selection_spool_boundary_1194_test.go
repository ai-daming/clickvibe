package team

// Issue #1194 mixed-version follow-up: the durable selection sidecar lives
// under a spool name a rolled-back Runner's legacy scanner can never
// enumerate as ordinary input. The legacy fixture reproduces the pre-change
// scanner verbatim — the exact WalkDir exclusion set of fa193342
// apps/internal/team/journal.go spoolFileEntries, the listing that Record,
// settle and salvage all hand to the original store — so the boundary is
// proven against the real old reader shape, not against an assumption.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// legacySpoolFileEntries is the verbatim pre-change spool scanner (commit
// fa193342, apps/internal/team/journal.go, spoolFileEntries): every regular
// file except the fixed bookkeeping names and any ".tmp" suffix. It is the
// listing a rolled-back Runner hands to its ordinary original ingress.
func legacySpoolFileEntries(dir string) []protocol.JournalEntry {
	var out []protocol.JournalEntry
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, path)
		if rerr != nil || rel == protocol.JournalOpenName ||
			rel == protocol.JournalLedgerName || rel == protocol.JournalArchivedName ||
			strings.HasSuffix(rel, ".tmp") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		sum := sha256.Sum256(b)
		out = append(out, protocol.JournalEntry{Rel: filepath.ToSlash(rel), Digest: hex.EncodeToString(sum[:]), Size: int64(len(b))})
		return nil
	})
	return out
}

func Test1194SelectionSpoolNameIsInvisibleToLegacyScanner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	body := `{"version":1,"source":"team","kind":"initial","candidate_position":0,"credential":{"state":"unknown"},"outcome":"unknown"}`
	if _, err := writeSpoolFile(dir, protocol.CredentialSelectionSpoolName, []byte(body)); err != nil {
		t.Fatal(err)
	}
	if _, err := writeSpoolFile(dir, protocol.JournalUsageName, []byte(`{"version":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, protocol.CredentialSelectionSpoolName+".tmp"), []byte("torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A rolled-back Runner's scanner lists the ordinary captures only: the
	// private sidecar — durable or torn mid-write — is never enumerated,
	// so its bytes can never ride the ordinary original ingress toward an
	// old Server that would publish them to ordinary readers.
	for _, en := range legacySpoolFileEntries(dir) {
		if strings.Contains(en.Rel, "selection") {
			t.Fatalf("legacy scanner enumerated the private selection as %q", en.Rel)
		}
	}
	// This Runner's scanner still lists the durable sidecar (never the
	// torn write), so recovery and the normal private handoff keep it.
	var listed bool
	for _, en := range spoolFileEntries(dir) {
		if en.Rel == protocol.CredentialSelectionSpoolName {
			listed = true
			if en.Digest == "" || en.Size != int64(len(body)) {
				t.Fatalf("listed selection entry = %+v", en)
			}
		}
		if en.Rel == protocol.CredentialSelectionSpoolName+".tmp" {
			t.Fatal("a torn write must never become a record entry")
		}
	}
	if !listed {
		t.Fatal("the durable private selection is not listed for the private handoff")
	}
	// A plain spool rel's atomic write (rel written via its rel+".tmp"
	// transient) can never clobber the private record: the private name is
	// not any rel's transient name.
	if _, err := writeSpoolFile(dir, protocol.CredentialSelectionName, []byte(`{"version":1}`)); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, protocol.CredentialSelectionSpoolName))
	if err != nil || string(b) != body {
		t.Fatalf("the private record did not survive a plain spool write: err=%v body=%q", err, b)
	}
}

func Test1194HandoffMarksBothSelectionSpoolNamesPrivate(t *testing.T) {
	t.Parallel()
	sink := &memSink{}
	core := &journalCore{
		claimDir: t.TempDir(),
		publish:  sink.ArchiveArtifact,
		session:  "sess-1194b",
		note:     func(member, text string) {},
		scrub:    func(s string) string { return s },
	}
	dir := core.claimDir
	body := `{"version":1,"source":"team","kind":"initial","candidate_position":0,"credential":{"state":"unknown"},"outcome":"unknown"}`
	// Both durable names: the version-safe private spool name this build
	// writes, and the plain name an earlier build of this extension already
	// wrote into surviving spools. Distinct bytes: the store deduplicates
	// content by digest, and the marking is per spool role, not per
	// content.
	for i, rel := range []string{protocol.CredentialSelectionSpoolName, protocol.CredentialSelectionName} {
		if _, err := writeSpoolFile(dir, rel, []byte(body+fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	files := spoolFileEntries(dir)
	ident := LaunchIdent{Member: "dev", Session: "sess-1194b", Launch: 1, Attempt: 1}
	if err := core.handoff(t.Context(), dir, files, ident, "worker", ""); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	private := 0
	for _, e := range sink.events {
		if e.Kind == protocol.OriginalKind && e.Private {
			private++
		}
	}
	if private != 2 {
		t.Fatalf("private originals = %d, want both selection names archived admin-only (%+v)", private, sink.events)
	}
}

func Test1194SelectionBindMigratesPlainNameToPrivateSpoolName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// An earlier build's spool: the record sits at the plain name.
	rec := protocol.CredentialSelection{
		Source:            protocol.CredentialSourceTeam,
		Kind:              protocol.CredentialSelectionInitial,
		CandidatePosition: 0,
		Credential:        protocol.CredentialRef{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonKeyMissing},
		Outcome:           protocol.CredentialOutcomeUnknown,
	}
	if err := rec.Validate(); err != nil {
		t.Fatalf("fixture record is not valid: %v", err)
	}
	plain, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeSpoolFile(dir, protocol.CredentialSelectionName, plain); err != nil {
		t.Fatal(err)
	}
	// A launch that provably failed before its command re-classifies the
	// record — and the durable copy moves to the private spool name, so a
	// rollback after this bind finds nothing a legacy scanner could list.
	if err := bindSelectionLaunchOutcome(dir, LaunchError); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, protocol.CredentialSelectionName)); !os.IsNotExist(err) {
		t.Fatalf("the plain-named copy survived the migration: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, protocol.CredentialSelectionSpoolName))
	if err != nil {
		t.Fatalf("migrated record: %v", err)
	}
	var bound protocol.CredentialSelection
	if err := json.Unmarshal(b, &bound); err != nil {
		t.Fatal(err)
	}
	if bound.Outcome != protocol.CredentialOutcomeFailed {
		t.Fatalf("outcome = %s, want failed", bound.Outcome)
	}
	if err := bound.Validate(); err != nil {
		t.Fatalf("migrated record is not valid: %v", err)
	}
	// The record was read and rewritten through the same durable name; a
	// second bind is a no-op on an already-classified outcome.
	if err := bindSelectionLaunchOutcome(dir, LaunchFailover); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	b2, _ := os.ReadFile(filepath.Join(dir, protocol.CredentialSelectionSpoolName))
	var again protocol.CredentialSelection
	if err := json.Unmarshal(b2, &again); err != nil {
		t.Fatal(err)
	}
	if again.Outcome != protocol.CredentialOutcomeFailed {
		t.Fatalf("rebind rewrote a classified outcome: %s", again.Outcome)
	}
}

func Test1194SpooledSelectionReadsBothDurableNames(t *testing.T) {
	t.Parallel()
	start := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	mk := func(dir string, rel string) {
		t.Helper()
		rec := protocol.CredentialSelection{
			Source:            protocol.CredentialSourceTeam,
			Kind:              protocol.CredentialSelectionInitial,
			CandidatePosition: 2,
			Credential:        protocol.CredentialRef{State: protocol.CredentialStateUnknown, Reason: protocol.CredentialReasonKeyMissing},
			Outcome:           protocol.CredentialOutcomeUnknown,
			OccurredAt:        start.Format(time.RFC3339),
		}
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writeSpoolFile(dir, rel, b); err != nil {
			t.Fatal(err)
		}
	}
	// The current build's name reads as before.
	cur := t.TempDir()
	mk(cur, protocol.CredentialSelectionSpoolName)
	sel, ok := spooledSelection(cur)
	if !ok || sel.Position != 2 || sel.StartedAt.IsZero() {
		t.Fatalf("current-name spool: %+v ok=%v", sel, ok)
	}
	// A spool written before the rename still reads — recovery never
	// fabricates, and it never silently loses the proven facts either.
	old := t.TempDir()
	mk(old, protocol.CredentialSelectionName)
	sel, ok = spooledSelection(old)
	if !ok || sel.Position != 2 {
		t.Fatalf("earlier-name spool: %+v ok=%v", sel, ok)
	}
	// No record: none reported, nothing invented.
	if sel, ok := spooledSelection(t.TempDir()); ok || sel.Position != 0 {
		t.Fatalf("empty spool: %+v ok=%v", sel, ok)
	}
}
