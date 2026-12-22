package team

// The archive boundary of the downloadable originals: every meta.json the
// artifact store receives — for a failed launch, a failed evidence record,
// a salvaged interrupted launch, a legacy spool settled by recovery and a
// dead claim's preserved scene — must satisfy the same rules the outbound
// JournalKind events do. No claim directory path, no claim key (the
// directory name is the claim credential), no configured credential
// environment value and no native_source path may leave in the archived
// metadata or in any other original of a failed record.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// archiveLeakSecrets lists the secret values a failed record is made to
// quote: the claim directory path, the claim key and a configured
// credential environment value.
func archiveLeakSecrets(t *testing.T, tm *team, dir *string) (claimDir, key, envValue string) {
	t.Helper()
	// A production claim key is a long credential-bearing name; a plain
	// t.TempDir base can be as short as a timestamp digit, so the claim
	// directory is renamed under a production-shaped key first.
	claimDir = filepath.Join(*dir, "claim-0f1e2d3c4b5a69788796a5b4c3d2e1f0a1b2c3d4")
	if err := os.MkdirAll(claimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	*dir = claimDir
	tm.dir = claimDir
	key = filepath.Base(claimDir)
	tm.job.Claim = key
	envValue = "s3cret-env-value-42"
	t.Setenv("CV_E2E_TOKEN", envValue)
	return claimDir, key, envValue
}

// failCause builds a cause the way a real OS error would quote it: every
// claim-scoped secret and the private CLI state dir inside one line.
func failCause(claimDir, key, envValue string) string {
	return "worktree create " + filepath.Join(claimDir, "wt", "api") + ": claim " + key + " token " + envValue + " refused"
}

// scanArchivedOriginals reads every original published in the artifact
// store back through its manifest and fails if any segment carries a
// secret, or if a meta.json original still carries a native_source or an
// unscrubbed cause.
func scanArchivedOriginals(t *testing.T, tm *team, sink *memSink, claimDir, key, envValue string, where string) {
	t.Helper()
	secretText := []string{claimDir, key, envValue}
	sink.mu.Lock()
	var summaries []protocol.Event
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind {
			summaries = append(summaries, e)
		}
	}
	sink.mu.Unlock()
	metaSeen := false
	for _, ev := range summaries {
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(ev.Text), &js); err != nil {
			t.Fatalf("%s: summary not parseable: %v", where, err)
		}
		if strings.Contains(ev.Text, "native_source") {
			t.Fatalf("%s: summary event carries native_source: %s", where, ev.Text)
		}
		for _, s := range secretText {
			if s != "" && strings.Contains(ev.Text, s) {
				t.Fatalf("%s: summary event carries a secret %q: %s", where, s, ev.Text)
			}
		}
		for _, en := range js.Files {
			got, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), en.Digest)
			for _, s := range secretText {
				if s != "" && strings.Contains(string(got), s) {
					t.Fatalf("%s: original %s carries a secret %q: %.200s", where, en.Rel, s, got)
				}
			}
			if en.Rel == protocol.JournalMetaName {
				metaSeen = true
				var m protocol.JournalSummary
				if err := json.Unmarshal(got, &m); err != nil {
					t.Fatalf("%s: archived meta.json not parseable: %v", where, err)
				}
				if m.NativeSource != "" {
					t.Fatalf("%s: archived meta.json carries native_source: %q", where, m.NativeSource)
				}
				if strings.Contains(m.Cause, claimDir) || strings.Contains(m.Cause, key) || strings.Contains(m.Cause, envValue) {
					t.Fatalf("%s: archived meta.json carries an unscrubbed cause: %q", where, m.Cause)
				}
				for _, g := range m.Gaps {
					for _, s := range secretText {
						if s != "" && strings.Contains(g, s) {
							t.Fatalf("%s: archived meta.json carries an unscrubbed gap: %q", where, g)
						}
					}
				}
			}
		}
	}
	if !metaSeen {
		t.Fatalf("%s: no meta.json original was published", where)
	}
}

// A failed launch: the archived meta.json of the failed record — read back
// from the artifact store, not from the spool — carries neither the claim
// path, the claim key, the credential environment value, nor the private
// CLI state dir; the record's other originals are clean too.
func TestArchiveMetaFailedLaunchCarriesNoSecrets(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	claimDir, key, envValue := archiveLeakSecrets(t, tm, &dir)
	state, _ := fakeState(t, "codex")
	defer os.RemoveAll(state)
	// Production layout: the private CLI state dir lives inside the claim.
	rel := filepath.Join(dir, "cli-e2estate")
	if err := os.Rename(state, rel); err != nil {
		t.Fatal(err)
	}
	id := ident(3, 1)
	if err := j.SpoolSource(id, []string{"codex"}, rel); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolNative(id, []string{"codex"}, rel, nil); err != nil {
		t.Fatal(err)
	}
	j.Record(LaunchRecord{
		Ident: id, Role: "worker", CLI: "codex", Outcome: "error",
		Cause: failCause(claimDir, key, envValue),
		Roots: CLIJournalRoots([]string{"codex"}),
	})
	scanArchivedOriginals(t, tm, sink, claimDir, key, envValue, "failed launch")
}

// A failed evidence record: its Cause and gaps hold claim-scoped secrets,
// and the archived meta.json must scrub them at the same boundary the
// summary event does.
func TestArchiveMetaFailedEvidenceRecordCarriesNoSecrets(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	claimDir, key, envValue := archiveLeakSecrets(t, tm, &dir)
	id := EvidenceIdent{Kind: EvidenceScene, Session: "sess", Member: "api", Role: "worker", Deleg: 1, Seq: 1, Inst: "inst"}
	if err := j.EvidenceBegin(id); err != nil {
		t.Fatal(err)
	}
	j.EvidenceRecord(EvidenceRecord{
		Ident: id, Outcome: "error",
		Cause: failCause(claimDir, key, envValue),
		Gaps:  []string{"capture bodies/stdout.raw: open " + filepath.Join(claimDir, key, "journal") + ": no such file"},
	})
	scanArchivedOriginals(t, tm, sink, claimDir, key, envValue, "failed evidence record")
}

// A strong kill leaves an open spool whose partial meta.json names the
// private CLI state dir (inside the claim): recovery salvages from it and
// rewrites the persisted metadata into its archive form before handoff, so
// the archived meta.json carries no native_source and no claim secret.
func TestArchiveMetaSalvagedLaunchCarriesNoSecrets(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	j := &durableJournal{t: tm}
	claimDir, key, envValue := archiveLeakSecrets(t, tm, &dir)
	state, _ := fakeState(t, "codex")
	rel := filepath.Join(dir, "cli-e2estate")
	if err := os.Rename(state, rel); err != nil {
		t.Fatal(err)
	}
	id := ident(9, 1)
	if err := j.SpoolBegin(id); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolSource(id, []string{"codex"}, rel); err != nil {
		t.Fatal(err)
	}
	if err := j.SpoolFragment(id, "bodies/stdout.raw", []byte("partial out")); err != nil {
		t.Fatal(err)
	}
	// The kill: recovery at the next construction salvages the fragments.
	newDurableJournal(tm)
	scanArchivedOriginals(t, tm, sink, claimDir, key, envValue, "salvaged launch")
}

// A spool whose persisted meta.json predates the archive-boundary form —
// a raw cause and a native_source on disk — is settled by recovery: the
// rewritten metadata is what the store receives.
func TestArchiveMetaLegacySpoolSettledClean(t *testing.T) {
	tm, sink, dir := journalTeam(t)
	claimDir, key, envValue := archiveLeakSecrets(t, tm, &dir)
	state, _ := fakeState(t, "codex")
	rel := filepath.Join(dir, "cli-e2estate")
	if err := os.Rename(state, rel); err != nil {
		t.Fatal(err)
	}
	id := ident(11, 1)
	sp := filepath.Join(dir, protocol.JournalRoot, dirName(id))
	if err := os.MkdirAll(sp, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "the full prompt\n"
	if err := os.WriteFile(filepath.Join(sp, "bodies_input.txt"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// A pre-fix meta.json: raw cause, live native_source.
	legacy := protocol.JournalSummary{
		Version: 1, Session: "sess", Member: "api", Role: "worker",
		Delegation: 1, Launch: 11, Attempt: 1, CLI: "codex",
		NativeSource: rel, Outcome: "error", Cause: failCause(claimDir, key, envValue),
	}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sp, protocol.JournalMetaName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	newDurableJournal(tm)
	scanArchivedOriginals(t, tm, sink, claimDir, key, envValue, "legacy settle")
	// The archived copy is the rewritten one: its native_source is gone.
	sink.mu.Lock()
	var archived protocol.JournalSummary
	for _, e := range sink.events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) == nil && js.Launch == 11 {
			for _, en := range js.Files {
				if en.Rel != protocol.JournalMetaName {
					continue
				}
				got, _ := readPublishedOriginal(t, sinkArtifactRoot(t, tm), en.Digest)
				if err := json.Unmarshal(got, &archived); err != nil {
					t.Fatalf("archived legacy meta not parseable: %v", err)
				}
			}
		}
	}
	sink.mu.Unlock()
	if archived.NativeSource != "" {
		t.Fatalf("settled legacy meta still carries native_source: %q", archived.NativeSource)
	}
}
