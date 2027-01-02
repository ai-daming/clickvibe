package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// journalCore is the journal's handoff-and-recovery engine, shared by the
// team run and the Runner's sweep. It carries only the facts the recovery
// needs — the claim directory, the original upload spool,
// the event sink that delivers journal and original
// events, and the note channel — so the run's own recovery and the
// sweep's recovery of a dead claim drive byte-identical logic: settle
// closes out complete records, salvage archives an interrupted launch's
// spooled fragments, and the per-launch ledger keeps every replay
// idempotent. The claim directory's path never travels outbound.
type journalCore struct {
	claimDir string // the claim directory the spools live in; its path is local only
	publish  protocol.ArtifactPublisher
	session  string // the claim's non-secret session marker; original events carry it
	sink     func(context.Context, protocol.Event) error
	note     func(member, text string)
	// scrub applies the archive-boundary credential rules — the claim path
	// and key with their realpath, configured credential environment values,
	// each with JSON escapes — to outbound text; nil falls back to the plain
	// claim-scoped rules of claimDir. The run's engine binds its team's
	// scrubber, so every Cause and gap of every JournalKind summary — launch,
	// evidence and recovery — shares one outbound boundary.
	scrub func(string) string
}

// core exposes the engine bound to this run: the run's own log sink and
// note channel, its claim directory and upload spool.
func (j *durableJournal) core() *journalCore {
	return &journalCore{
		claimDir: j.t.dir,
		publish:  j.t.publishArtifact,
		session:  j.t.session,
		sink:     j.t.logOutboundEvent,
		note:     j.t.note,
		scrub:    j.t.archiveScrubText,
	}
}

// RecoverClaimSpools re-attempts the handoff of every unarchived journal
// spool in a claim directory that no live run owns — the Runner's sweep
// calls it for a dead claim, under the claim's spool lock. It is the
// run's own recovery path, unchanged: only bytes already on disk travel
// and the CLI is never re-run. sink delivers the events the recovery
// produces exactly as the run's log sink would — the sweep hands a sink
// that durably spools into the claim's pending store, so the drain owns
// delivery and the Server's same-ID dedupe keeps a replay from
// double-counting. note receives one bounded, claim-redacted line per
// spool kept or handed off, so the round is queryable.
func RecoverClaimSpools(ctx context.Context, claimDir string, publish protocol.ArtifactPublisher, sink func(context.Context, protocol.Event) error, note func(member, text string)) {
	recoverClaimSpools(ctx, &journalCore{
		claimDir: claimDir,
		publish:  publish,
		session:  protocol.RunSession(filepath.Base(claimDir)),
		sink:     sink,
		note:     note,
	})
}

// recoverClaimSpools re-attempts the handoff of every spool a previous
// crash left behind. It runs before any new launch of this run starts, so
// every open spool it sees is stale (a strong kill of the previous run),
// never an active writer of this one; a launch that opens a spool after
// recovery owns it alone until its own Record.
// The per-launch ledger makes every retry replay-safe — entries already
// handed off are skipped, so a resumed handoff never double-logs. A
// failure leaves the spool for the sweep guard and never delays the run.
func recoverClaimSpools(ctx context.Context, c *journalCore) {
	root := filepath.Join(c.claimDir, protocol.JournalRoot)
	entries, err := os.ReadDir(root)
	if err != nil {
		return // no spool at all is the normal, quiet case
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if _, err := os.Lstat(filepath.Join(dir, protocol.JournalArchivedName)); err == nil {
			continue // already ended
		}
		_, openErr := os.Lstat(filepath.Join(dir, protocol.JournalOpenName))
		if openErr != nil && !errors.Is(openErr, fs.ErrNotExist) {
			c.note("", "Journal spool "+e.Name()+" is unreadable and is kept: "+c.redactClaim(protocol.Diagnostic(openErr.Error())))
			continue
		}
		if errors.Is(openErr, fs.ErrNotExist) {
			c.settle(ctx, dir, e.Name())
			continue
		}
		// A stale open marker: the launch was killed before its record
		// completed. Whatever fragments were already spooled — the native
		// session files harvested before the private CLI directory went
		// away, any partial bodies — are handed off under an explicitly
		// interrupted summary. The CLI is never re-run for this: recovery
		// only archives what exists on disk.
		c.salvage(ctx, dir, e.Name())
	}
}

// redactClaim applies the archive-boundary credential scrub to a bounded
// outbound text: the claim directory's path and key (the directory name is
// the claim credential), their realpath, and configured credential
// environment values — each also in JSON-escaped form — never travel
// outbound. Journal diagnostics and summary causes quote underlying OS
// errors and producer free text that carry such values; when no live team
// owns the claim (a recovered dead claim), the claim's own scoped rules
// apply. The plain claim-path replacement stays as the final net.
func (c *journalCore) redactClaim(text string) string {
	scrub := c.scrub
	if scrub == nil && c.claimDir != "" {
		scrub = claimScrubber(c.claimDir)
	}
	if scrub != nil {
		text = scrub(text)
	}
	if c.claimDir == "" {
		return text
	}
	return strings.ReplaceAll(text, c.claimDir, "[claim]")
}

// outbound prepares a summary for the JournalKind event: the private CLI
// state dir's path is local recovery metadata only, and any claim-scoped
// path a free-text field quotes is replaced. The event keeps every identity,
// timing, outcome, digest, size and file listing — the facts a reader needs
// — without the paths or credential values that would leak the claim.
func (c *journalCore) outbound(m protocol.JournalSummary) protocol.JournalSummary {
	m.NativeSource = ""
	// Redact before marshaling to preserve structural fields. Copy the
	// slices so handoff still uses the original file paths.
	m.Cause = c.redactClaim(m.Cause)
	m.Model = c.redactClaim(m.Model)
	m.CLI = c.redactClaim(m.CLI)
	m.Gaps = slices.Clone(m.Gaps)
	for i, g := range m.Gaps {
		m.Gaps[i] = c.redactClaim(g)
	}
	m.Files = slices.Clone(m.Files)
	for i, f := range m.Files {
		m.Files[i].Rel = c.redactClaim(f.Rel)
	}
	return m
}

// archiveMeta prepares the metadata copy the spool's meta.json carries
// once its record ends: exactly the outbound shape, because the meta.json
// is handed off to the original store with the rest of the record and is
// downloadable there — the same claim-scoped paths and credential values
// never travel, and NativeSource is dropped after recovery had its one
// chance to harvest from it. Idempotent, so recovery re-applying it to an
// already clean persisted copy changes nothing.
func (c *journalCore) archiveMeta(m protocol.JournalSummary) protocol.JournalSummary {
	return c.outbound(m)
}

// persistArchiveMeta rewrites the spool's meta.json into its
// archive-boundary form. It returns the exact bytes now on disk; a failed
// write leaves the spool unarchived and the caller keeps it.
func (c *journalCore) persistArchiveMeta(dir string, m protocol.JournalSummary) ([]byte, error) {
	b := mustMetaJSON(c.archiveMeta(m))
	if _, err := writeSpoolFile(dir, protocol.JournalMetaName, b); err != nil {
		return nil, err
	}
	return b, nil
}

// logMeta logs one JournalKind event from a launch's bounded metadata. The
// event ID is deterministic and derives from the identity only, so a
// replayed summary is the standing one and the redaction below never
// changes it.
func (c *journalCore) logMeta(ctx context.Context, m protocol.JournalSummary) {
	m = c.outbound(m)
	body, err := json.Marshal(m)
	if err != nil {
		return
	}
	id := evidenceEventID(m.Kind, metaIdent(m), "summary")
	ev := protocol.Event{Kind: protocol.JournalKind, ID: id, Text: string(body)}
	if m.Member != "" {
		ev.Agent, ev.Role, ev.Delegation = m.Member, m.Role, m.Delegation
	}
	if err := c.sink(ctx, ev); err != nil {
		// A transient sink failure still notes the cause, but the diagnostic
		// is redacted like every other: an OS error from the claim-scoped
		// sink (a pending-*.json write) quotes the claim's absolute path,
		// which never travels outbound.
		noun := "launch"
		if m.Kind != "" {
			noun = "evidence record"
		}
		c.note(m.Member, "Journal summary for "+noun+" "+spoolName(m)+" not logged: "+c.redactClaim(protocol.Diagnostic(err.Error())))
	}
}

// settle closes out a spool whose record was complete but whose handoff a
// crash interrupted: directories with a full record but no archived
// marker.
func (c *journalCore) settle(ctx context.Context, dir, name string) {
	// A spool without its identity may still hold the only evidence.
	if _, merr := os.Lstat(filepath.Join(dir, protocol.JournalMetaName)); errors.Is(merr, fs.ErrNotExist) {
		entries, err := os.ReadDir(dir)
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dir)
		} else {
			c.note("", "Journal spool "+name+" has no launch record and is kept")
		}
		return
	}
	var meta protocol.JournalSummary
	b, err := os.ReadFile(filepath.Join(dir, protocol.JournalMetaName))
	if err == nil {
		err = json.Unmarshal(b, &meta)
	}
	if err != nil {
		c.note("", "Journal spool "+name+" has an unreadable record and is kept: "+c.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	// The stored meta.json travels to the original store with the record,
	// so it must satisfy the archive boundary before its listing is taken:
	// a spool written before the persisted metadata carried the scrubbed
	// form is rewritten here, and a clean copy rewrites to identical bytes.
	if _, err := c.persistArchiveMeta(dir, meta); err != nil {
		c.note(meta.Member, "Journal spool "+name+" metadata not rewritten into its archive form and is kept: "+c.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	// The spool's own listing is authoritative, exactly as in Record: the
	// recovered metadata may predate the last captured file, and the
	// ledger still decides what is already handed off. The summary event
	// lands before its originals are published, matching Record: an upload
	// that waits for the summary event can proceed, and a retry after a
	// failed handoff re-logs the same deterministic summary event ID.
	files := spoolFileEntries(dir)
	meta.Files = files
	c.logMeta(ctx, meta)
	if err := c.handoff(ctx, dir, files, metaIdent(meta), meta.Role, meta.Kind); err != nil {
		c.note(meta.Member, "Journal handoff for launch "+name+" not confirmed; the spool is kept: "+c.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	if journalArchivedMode(dir) != "store" {
		return // no store: ended, the sweep may reclaim the claim
	}
	os.RemoveAll(dir)
}

// appendGapUnique appends one named gap only when the summary does not
// already carry it: a salvage retried after a failed handoff re-reads the
// meta.json an earlier attempt rewrote in its archive form, and the
// interrupted record must not grow duplicate gap lines per retry.
func appendGapUnique(gaps []string, gap string) []string {
	for _, g := range gaps {
		if g == gap {
			return gaps
		}
	}
	return append(gaps, gap)
}

// salvage hands off the fragments of a launch a strong kill interrupted:
// everything already spooled — native session files and any partial
// bodies — travels to the original store exactly once (the ledger is
// replay-safe), the summary names the launch explicitly as interrupted
// with its recorded gap, and the spool ends so the sweep can reclaim the
// claim. Nothing is inferred and the CLI is never re-run: only the bytes
// on disk travel, and whatever was never captured stays a named gap.
func (c *journalCore) salvage(ctx context.Context, dir, name string) {
	var meta protocol.JournalSummary
	b, err := os.ReadFile(filepath.Join(dir, protocol.JournalMetaName))
	if err == nil {
		err = json.Unmarshal(b, &meta)
	}
	if err != nil || meta.Member == "" {
		// No attributable identity was ever recorded: the fragments cannot
		// be tied to a dispatch identity, so they stay in place for the
		// sweep guard rather than being archived under a guess.
		cause := ""
		switch {
		case err != nil:
			cause = c.redactClaim(protocol.Diagnostic(err.Error()))
		case meta.Member == "":
			cause = "the recorded identity has no member"
		}
		c.note("", "Journal spool "+name+" was interrupted before its identity was recorded and is kept: "+cause)
		return
	}
	// If the launch recorded its private CLI state directory before exec
	// and that directory survived the kill, its allowlisted native session
	// files travel with the fragments now — no CLI is re-run, only the
	// bytes still on disk move. A real harvest failure with the source
	// still on disk (unreadable source, failed copy) is not a genuine
	// capture gap: the original bytes have not been captured anywhere, so
	// the spool and its recorded NativeSource stay for a later attempt —
	// the sweep's scratch release keeps the cli-* generation the meta
	// still names, and recovery retries the harvest instead of archiving
	// a record that silently loses the only local copy. An absent source
	// is the genuine gap it names, and a successful harvest archives.
	cause, keepSource := harvestNativeSource(dir, meta)
	// Only a named gap travels: a retry re-reads the archive-form meta.json
	// an earlier attempt persisted (NativeSource already dropped), so the
	// harvest legitimately finds nothing to recover and returns an empty
	// cause. Appending that empty string would grow the persisted bytes and
	// change the summary event replay logs under the same deterministic ID.
	if cause != "" {
		meta.Gaps = appendGapUnique(meta.Gaps, cause)
	}
	if keepSource {
		c.note(meta.Member, "Journal spool "+name+" native session source harvest failed and the spool is kept with its recorded source for a later attempt: "+c.redactClaim(protocol.Diagnostic(cause)))
		return
	}
	// The interrupted record is honest about what it is: an outcome of its
	// own, no invented end time, and the gap named in words.
	meta.Outcome = LaunchInterrupted
	meta.EndedAt = ""
	meta.Cause = ""
	meta.Files = nil
	meta.Gaps = appendGapUnique(meta.Gaps, "the launch was interrupted before its record completed; only the fragments already spooled are preserved")
	files := spoolFileEntries(dir)
	if len(withoutSelf(files)) == 0 {
		// Identity was recorded but the kill landed before any fragment,
		// body or native file was captured: name the empty pool instead of
		// letting the archived summary look silently bare.
		meta.Gaps = appendGapUnique(meta.Gaps, "the launch was interrupted before any capture was recorded")
	}
	// The persisted meta.json still carries the NativeSource the harvest
	// above consumed and whatever an earlier write recorded: rewrite it in
	// its archive-boundary form before the listing, so the meta.json the
	// store receives carries neither the private CLI state dir nor any
	// unscrubbed cause or gap.
	if _, err := c.persistArchiveMeta(dir, meta); err != nil {
		c.note(meta.Member, "Journal spool "+name+" metadata not rewritten into its archive form and is kept: "+c.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	files = spoolFileEntries(dir)
	meta.Files = files
	// Log the summary before publishing its originals, exactly as Record
	// does: an upload that depends on the summary event does not deadlock,
	// and a retry after an interrupted handoff re-logs the same
	// deterministic summary ID.
	c.logMeta(ctx, meta)
	if err := c.handoff(ctx, dir, files, metaIdent(meta), meta.Role, meta.Kind); err != nil {
		c.note(meta.Member, "Journal handoff for interrupted launch "+name+" not confirmed; the spool is kept: "+c.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	if journalArchivedMode(dir) != "store" {
		return // no store: ended, the sweep may reclaim the claim
	}
	os.RemoveAll(dir)
}

// harvestNativeSource salvages the allowlisted native session files from
// a private CLI state directory a killed launch recorded before exec and
// that survived the kill. It spools them into the interrupted launch's
// spool exactly as a completed launch would have, without re-running the
// CLI. The returned cause is empty on success or when there is nothing to
// recover, and a bounded gap otherwise. The second result reports that the
// source still exists on disk but this attempt failed to read or copy it:
// the original native bytes are captured nowhere yet, so the caller keeps
// the spool and its recorded NativeSource for a later attempt instead of
// ending the record. A source that no longer exists is an ordinary genuine
// gap, not a failure.
//
// The classification is shared with the capture itself: spoolNativeCapture
// returns a typed nativeCaptureOutcome whose kind says whether the source
// may still yield uncaptured bytes — any discovery or copy read failure,
// whether or not other files were spooled — while an expected absence (a
// clean discovery that found no allowlisted files, a disabled flag, an
// unsupported CLI) is final and never pins an empty source. The outcome is
// never inferred from the diagnostic wording.
func harvestNativeSource(spoolDir string, meta protocol.JournalSummary) (string, bool) {
	if meta.NativeSource == "" {
		return "", false
	}
	if _, err := os.Lstat(meta.NativeSource); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "the private CLI state directory recorded before the launch no longer exists; its native session files could not be recovered", false
		}
		return "the private CLI state directory recorded before the launch is unreadable: " + protocol.Diagnostic(err.Error()), true
	}
	ev, err := spoolNativeCapture(spoolDir, nativeCapturePlan{
		CLI:         meta.CLI,
		StateDir:    meta.NativeSource,
		Roots:       nativeJournalRoots(meta.CLI),
		Persistence: meta.CLI != "",
		// No HostOS/HostArch: recovery runs on whatever machine salvages
		// the spool, and its platform is not a fact about where the CLI
		// ran. The launch-time record, when one was archived, already
		// carries the launcher's platform; an absent one stays absent.
		// Recovery regenerates the interrupted launch's usage.json under
		// that dead launch's own identity — never the recovering run's —
		// so its bytes stay bound to the spool it was salvaged for.
		Launch: metaIdent(meta),
	}, nil)
	if err != nil {
		// A bare error (a hard spool error) cannot prove the source is
		// spent, so it stays retryable like a read failure; only the
		// capture's own outcome decides that the source is spent.
		retryable := true
		var outcome *nativeCaptureOutcome
		if errors.As(err, &outcome) {
			retryable = outcome.retryable()
		}
		return "recovery from the recorded private CLI state directory: " + protocol.Diagnostic(err.Error()), retryable
	}
	if len(ev.NativeFiles) > 0 {
		return strconv.Itoa(len(ev.NativeFiles)) + " native session file(s) were recovered from the private CLI state directory that survived the interruption", false
	}
	return "", false
}

// handoff streams the spool's files into the issue's original store and
// logs the original events, then writes the archived marker. Replay-safe
// by construction: the ledger names every entry already handed off with
// its standing digest, and the Server deduplicates content by digest
// — a resumed or repeated handoff adds nothing. A configured store that
// cannot take the bytes is a temporary refusal: the marker is not written
// and the spool stays behind.
func (c *journalCore) handoff(ctx context.Context, dir string, files []protocol.JournalEntry, ident LaunchIdent, role, kind string) error {
	ledger := loadJournalLedger(dir)
	done := map[string]string{}
	for _, en := range ledger.Entries {
		done[en.Rel] = en.Digest
	}
	for _, en := range files {
		if done[en.Rel] == en.Digest {
			continue // already handed off under its standing event ID
		}
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(en.Rel)))
		if err != nil {
			return fmt.Errorf("open spool %s: %w", en.Rel, err)
		}
		evID := evidenceEventID(kind, ident, en.Rel)
		ev := protocol.Event{Kind: protocol.OriginalKind, ID: evID, Session: c.session}
		// #1194: the launch's credential-selection sidecar is admin-only at
		// the archive boundary. The marking comes from the known spool role
		// of the file — never from its content — and travels as the
		// private ingress kind the old Servers reject before writing. Both
		// durable names are marked: the version-safe private spool name and
		// the plain "selection.json" an earlier build of this extension
		// already wrote into surviving spools, so a spool written before
		// the rename still archives privately on this Runner.
		if en.Rel == protocol.CredentialSelectionName || en.Rel == protocol.CredentialSelectionSpoolName {
			ev.Private = true
		}
		if ident.Member != "" {
			ev.Agent, ev.Role, ev.Delegation = ident.Member, role, ident.Deleg
		}
		digest, err := c.publish(ctx, ev, f, "")
		f.Close()
		if err != nil {
			return fmt.Errorf("spool original %s: %w", en.Rel, err)
		}
		ledger.Entries = append(ledger.Entries, protocol.JournalEntry{Rel: en.Rel, Digest: digest, Size: en.Size})
		if err := saveJournalLedger(dir, ledger); err != nil {
			return fmt.Errorf("record handoff of %s: %w", en.Rel, err)
		}
	}
	markJournalArchived(dir, "store")
	return nil
}

func loadJournalLedger(dir string) protocol.JournalLedger {
	var l protocol.JournalLedger
	b, err := os.ReadFile(filepath.Join(dir, protocol.JournalLedgerName))
	if err == nil {
		_ = json.Unmarshal(b, &l)
	}
	l.Version = 1
	return l
}

func saveJournalLedger(dir string, l protocol.JournalLedger) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, protocol.JournalLedgerName+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, protocol.JournalLedgerName))
}

// markJournalArchived writes the spool's end-state marker. mode "store"
// means all originals are durably in the upload spool or already delivered.
// A temporary failure to queue the handoff never writes this marker.
func markJournalArchived(dir, mode string) {
	b, _ := json.Marshal(map[string]string{"mode": mode, "at": time.Now().UTC().Format(time.RFC3339Nano)})
	tmp := filepath.Join(dir, protocol.JournalArchivedName+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(dir, protocol.JournalArchivedName))
}
