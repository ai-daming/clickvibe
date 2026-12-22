package team

// The shared evidence contract (#642): the minimal correlation and
// original-archiving boundary every later evidence producer — member
// lifecycle and messages, native and cv_* tool executions, project
// checks, and exception scenes — calls instead of building its own.
// It reuses the launch journal's whole spool → handoff → original store
// → recovery machinery unchanged: each record gets one spool directory
// under the journal root with the same open marker, partial metadata,
// per-spool handoff ledger and archived marker, so a crash anywhere is
// settled or salvaged by exactly the recovery that already handles
// launches, and every captured file becomes exactly one digest-bound
// original under a pre-allocated, replay-stable event ID.
//
// Producers declare their kind; the kind scopes the spool directory name
// and the deterministic event IDs, so two producers of the same member
// and sequence never collide. The record body is the producer's own:
// bodies are named files it supplies, the summary stays bounded and
// secret-free, and gaps are named in words — never guessed.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The evidence producer kinds. Each names one producer family the later
// waves wire in; a kind outside this set is refused, so a typo cannot
// open an unidentifiable spool class.
const (
	EvidenceLifecycle = "lifecycle" // member dispatch, queueing, wait, handoff, review, withdrawal, end
	EvidenceMessage   = "message"   // message sends and receives, per delivery outcome
	EvidenceTool      = "tool"      // native and cv_* tool calls: arguments, results, files touched
	EvidenceCheck     = "check"     // project checks: full stdout, stderr, exit status, duration
	EvidenceScene     = "scene"     // exception scenes: watchdog terminations, crashes, recoverable diffs
)

// evidenceKinds is the closed set of producer kinds.
var evidenceKinds = map[string]bool{
	EvidenceLifecycle: true,
	EvidenceMessage:   true,
	EvidenceTool:      true,
	EvidenceCheck:     true,
	EvidenceScene:     true,
}

// EvidenceIdent identifies one evidence record from existing identities
// only: the member and its dispatch delegation it belongs to, the run
// instance that owns it, the producer kind, and the producer's own 1-based
// per-member sequence. Session, Inst and Member mean what they mean for a
// LaunchIdent; Seq replaces the launch/attempt pair.
type EvidenceIdent struct {
	Kind    string // one of the Evidence* constants
	Session string
	Member  string
	Role    string
	Deleg   int // the member's delegation round; 0 = no delegation (Lead, reviewers)
	Seq     int
	Inst    string
}

// EvidenceRecord is one completed evidence record. Bodies maps a
// spool-relative name to the captured bytes the producer wants preserved
// as originals — full outputs, arguments, file contents — exactly as a
// launch's input and raw streams are. Unknown facts are absent, never
// zero-filled; a failed capture is a named gap, never an inference
// failure.
type EvidenceRecord struct {
	Ident     EvidenceIdent
	Outcome   string // the producer's own bounded outcome word
	Cause     string // bounded, redacted diagnostic; empty on success
	StartedAt time.Time
	EndedAt   time.Time
	Bodies    map[string]string // spool-relative name → captured content
	Gaps      []string          // explicitly recorded gaps, never guessed
}

// EvidenceJournal is the producer-facing evidence contract: begin the
// spool before capturing, stream fragments while the source is live, and
// close the record when the producer is done. SpoolBegin creates an
// attributable, salvageable spool before anything is captured, so a crash
// mid-capture leaves a named gap, never a silent hole; recovery of an
// interrupted record is the launch journal's own, unchanged.
type EvidenceJournal interface {
	EvidenceBegin(id EvidenceIdent) error
	EvidenceDir(id EvidenceIdent) string
	EvidenceFragment(id EvidenceIdent, rel string, p []byte) error
	EvidenceRecord(rec EvidenceRecord)
}

// errBadEvidenceIdent refuses a record the contract cannot attribute.
var errBadEvidenceIdent = errors.New("evidence record: unknown producer kind or missing member")

// evidenceJournal exposes the durable journal's evidence half.
func (j *durableJournal) evidenceJournal() EvidenceJournal { return j }

func validEvidenceIdent(id EvidenceIdent) bool {
	return evidenceKinds[id.Kind] && id.Member != "" && id.Seq >= 1
}

func (j *durableJournal) evidenceDir(id EvidenceIdent) string {
	return filepath.Join(j.t.dir, protocol.JournalRoot, evidenceDirName(id))
}

// EvidenceBegin opens the record's spool before anything is captured: the
// open marker and the partial identity metadata land first, so a crash
// mid-capture leaves recovery an attributable record it can salvage. An
// unknown kind or an identity without a member is refused before the
// spool exists.
func (j *durableJournal) EvidenceBegin(id EvidenceIdent) error {
	if !validEvidenceIdent(id) {
		return errBadEvidenceIdent
	}
	dir := j.evidenceDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, protocol.JournalOpenName), nil, 0o600); err != nil {
		return err
	}
	return j.writeEvidenceMeta(dir, id, nil, nil)
}

// EvidenceDir returns the record's spool directory, so the producer can
// stream fragments into it while its source is still live.
func (j *durableJournal) EvidenceDir(id EvidenceIdent) string { return j.evidenceDir(id) }

// EvidenceFragment appends one captured fragment to the record's spool
// while the source is still live, exactly as a launch spools its raw
// streams. Best-effort by design: a fragment failure is a named gap, never
// a producer failure.
func (j *durableJournal) EvidenceFragment(id EvidenceIdent, rel string, p []byte) error {
	dir := j.evidenceDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	target := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(p)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// EvidenceRecord closes one completed evidence record: it writes the
// bodies and the bounded metadata, hands every spool file to the original
// store under pre-allocated event IDs, logs the summary event, and removes
// the spool only on a confirmed handoff — the identical end-of-record path
// a launch takes. ctx is the team's whole-run context, so a record can
// finish even when its own capture attempt timed out.
func (j *durableJournal) EvidenceRecord(rec EvidenceRecord) {
	ctx := j.t.wctx
	if ctx == nil {
		ctx = context.Background()
	}
	id := rec.Ident
	if !validEvidenceIdent(id) {
		if id.Member != "" {
			j.t.note(id.Member, "Evidence record refused: unknown producer kind "+id.Kind)
		}
		return
	}
	dir := j.evidenceDir(id)
	if j.t.dir == "" {
		j.evidenceSummarize(ctx, rec, nil, []string{"evidence spool unavailable: the claim directory is unknown"})
		return
	}
	if err := j.EvidenceBegin(id); err != nil {
		j.evidenceSummarize(ctx, rec, nil, []string{"evidence spool unavailable: " + protocol.Diagnostic(err.Error())})
		return
	}
	var gaps []string
	gaps = append(gaps, rec.Gaps...)
	// Bodies are written in a stable order, so a replayed record produces
	// byte-identical metadata listings.
	names := make([]string, 0, len(rec.Bodies))
	for rel := range rec.Bodies {
		// An empty body is an absent fact, never an original: skipping it keeps
		// the store free of zero-byte entries the contract refuses.
		if rec.Bodies[rel] == "" {
			continue
		}
		names = append(names, rel)
	}
	sort.Strings(names)
	for _, rel := range names {
		if _, err := writeSpoolFile(dir, rel, []byte(rec.Bodies[rel])); err != nil {
			gaps = append(gaps, "capture "+rel+": "+protocol.Diagnostic(err.Error()))
		}
	}
	// The persisted metadata is the archive-boundary form from birth: the
	// meta.json is handed off to the original store with the bodies and is
	// downloadable there, so its Cause and gaps pass the same scrub every
	// producer shares. Evidence records have no NativeSource — that is a
	// launch concept — so only the scrub applies.
	meta := j.evidenceMeta(rec, withoutSelf(spoolFileEntries(dir)), gaps)
	mb, err := json.Marshal(j.core().archiveMeta(meta))
	if err == nil {
		_, err = writeSpoolFile(dir, protocol.JournalMetaName, mb)
	}
	if err != nil {
		// Without metadata the spool has no complete record: keep the open
		// marker so recovery never touches it, summarize honestly.
		j.evidenceSummarize(ctx, rec, nil, append(gaps, "evidence metadata: "+protocol.Diagnostic(err.Error())))
		return
	}
	os.Remove(filepath.Join(dir, protocol.JournalOpenName))
	files := spoolFileEntries(dir)
	j.evidenceSummarize(ctx, rec, files, gaps)
	if err := j.core().handoff(ctx, dir, files, metaIdent(meta), meta.Role, meta.Kind); err != nil {
		j.t.note(id.Member, "Evidence handoff for "+evidenceDirName(id)+" not confirmed; the spool is kept: "+j.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	if journalArchivedMode(dir) != "store" {
		// No store exists to hand off to: the spool is the only copy of
		// the bytes, so it stays — ended, guarded until the claim is
		// reclaimed, its absence from the store recorded in the summary.
		return
	}
	os.RemoveAll(dir)
}

// writeEvidenceMeta persists the record identity into the spool the moment
// it is created, before any fragment is captured. An empty member is the
// caller's bug, caught by EvidenceBegin.
func (j *durableJournal) writeEvidenceMeta(dir string, id EvidenceIdent, files []protocol.JournalEntry, gaps []string) error {
	m := protocol.JournalSummary{
		Version: 1, Kind: id.Kind, Session: id.Session, Member: id.Member,
		Role: id.Role, Delegation: id.Deleg, Launch: id.Seq, Instance: id.Inst,
		Files: files, Gaps: gaps,
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = writeSpoolFile(dir, protocol.JournalMetaName, b)
	return err
}

// evidenceMeta builds the bounded metadata for one evidence record. There
// is no native source and no CLI argv: those are launch concepts.
func (j *durableJournal) evidenceMeta(rec EvidenceRecord, files []protocol.JournalEntry, gaps []string) protocol.JournalSummary {
	return protocol.JournalSummary{
		Version:    1,
		Kind:       rec.Ident.Kind,
		Session:    rec.Ident.Session,
		Member:     rec.Ident.Member,
		Role:       rec.Ident.Role,
		Delegation: rec.Ident.Deleg,
		Launch:     rec.Ident.Seq,
		Instance:   rec.Ident.Inst,
		StartedAt:  rec.StartedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:    rec.EndedAt.UTC().Format(time.RFC3339Nano),
		Outcome:    rec.Outcome,
		Cause:      rec.Cause,
		Files:      files,
		Gaps:       gaps,
	}
}

// evidenceSummarize logs the bounded JournalKind event for one evidence
// record, tied to its dispatch identity and producer kind, with the same
// replay-stable event ID derivation the launch summary uses.
func (j *durableJournal) evidenceSummarize(ctx context.Context, rec EvidenceRecord, files []protocol.JournalEntry, gaps []string) {
	j.core().logMeta(ctx, j.evidenceMeta(rec, files, gaps))
}
