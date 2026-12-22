package team

// The durable implementation of LaunchJournal (#637). Every actual CLI
// launch gets one spool directory under the claim's journal root: the raw
// stdout/stderr before any parsing, the original prompt, the final text
// the member received, and — harvested while the private CLI state
// directory still exists — the CLI's native session files. After the
// launch ends, every spool file is streamed into the issue's permanent
// original store as a digest-bound original event under a pre-allocated,
// ledgered identity, a bounded JournalKind event ties the launch to its
// existing member dispatch identity, and only a confirmed handoff (or an
// honestly impossible one) removes the spool.
//
// Capture is fail-open: no spool or capture failure ever changes an
// inference — it becomes a recorded gap. The handoff is fail-closed for
// cleanup: an unarchived spool keeps the whole claim alive against the
// Runner's sweep, and a resumption re-attempts exactly what the ledger
// says is missing, never logging or storing anything twice.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// durableJournal is the production LaunchJournal bound to one team run.
// LaunchInterrupted is the outcome of a launch whose process (or the whole
// run) was killed before its record completed: the spooled fragments are
// real, the missing parts are named gaps, and nothing pretends the launch
// finished. It lives beside the journal because only the journal's
// recovery produces it.
const LaunchInterrupted = "interrupted"

type durableJournal struct {
	t *team
	// inst scopes this run instance's spool directories and event IDs: the
	// session marker is deterministic per claim, so a resumption that could
	// not archive an interrupted launch must never re-derive the dead
	// launch's identities for its own fresh launches.
	inst string
}

// newDurableJournal builds the journal a team attaches at construction.
// It also re-attempts the handoff of any spool a previous crash of this
// claim left behind, so a resumed run never loses native evidence and
// never double-logs it.
func newDurableJournal(t *team) LaunchJournal {
	j := &durableJournal{t: t, inst: hexID(8)}
	j.recover()
	return j
}

// journalInstance exposes this run instance's scope to the launch layer.
func (j *durableJournal) journalInstance() string { return j.inst }

// dirName is the spool directory name of one launch: derived from the
// existing dispatch identity, so the same launch on a replay maps to the
// same directory and its digests decide what is already archived. The run
// instance scopes the name: a resumption of the same claim launches the
// same member with the same per-member sequence, so a name without it
// would have the fresh run overwrite the killed run's captured prompt and
// append its own stream to the dead spool's fragments.
func dirName(id LaunchIdent) string {
	name := id.Member + "-d" + strconv.Itoa(id.Deleg) +
		"-l" + strconv.Itoa(id.Launch) + "-a" + strconv.Itoa(id.Attempt)
	if id.Inst != "" {
		name = id.Inst + "-" + name
	}
	return name
}

// journalEventID is the pre-allocated, deterministic event ID of one
// journal event from one launch: derived from the existing dispatch
// identity and the spool-relative name, so a replayed handoff or summary
// carries exactly the standing ID the first handoff used and the Server's
// same-ID dedupe keeps a resend from double-counting. The identity's run
// instance is part of the hash: a resumption of the same claim must mint
// its own IDs, while a recovery that reads a dead run's persisted metadata
// re-derives exactly that dead run's IDs.
func journalEventID(id LaunchIdent, rel string) string {
	h := sha256.New()
	for _, s := range []string{id.Session, id.Inst, id.Member, strconv.Itoa(id.Deleg), strconv.Itoa(id.Launch), strconv.Itoa(id.Attempt), rel} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return "jrnl-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// metaIdent reads a recovered record's identity back into the LaunchIdent
// its deterministic event IDs derive from.
func metaIdent(m protocol.JournalSummary) LaunchIdent {
	return LaunchIdent{Session: m.Session, Member: m.Member, Deleg: m.Delegation, Launch: m.Launch, Attempt: m.Attempt, Inst: m.Instance}
}

func (j *durableJournal) spoolDir(id LaunchIdent) string {
	return filepath.Join(j.t.dir, protocol.JournalRoot, dirName(id))
}

// SpoolBegin opens the launch's spool before the CLI process starts:
// from this moment a crash mid-run leaves an open, attributable claim the
// sweep guard keeps and the next run salvages — never a silent hole. The
// partial identity metadata lands beside the marker. Idempotent: a later
// SpoolNative rewrites the same identity.
func (j *durableJournal) SpoolBegin(id LaunchIdent) error {
	dir := j.spoolDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, protocol.JournalOpenName), nil, 0o600); err != nil {
		return err
	}
	return j.writePartialMeta(dir, id, "", "")
}

// SpoolDir returns the launch's spool directory, so the caller can stream
// fragments into it while the CLI runs. A crash then preserves whatever
// was already written, not only what a later, completed launch recorded.
func (j *durableJournal) SpoolDir(id LaunchIdent) string { return j.spoolDir(id) }

// SpoolFragment appends one captured fragment to the launch's spool while
// the CLI is still running. Appends survive a strong kill of the process
// (only a machine crash can lose them), so a killed launch's raw streams
// and prompt are recoverable exactly as far as they got. Best-effort by
// design: a fragment failure is a named gap, never an inference failure.
func (j *durableJournal) SpoolFragment(id LaunchIdent, rel string, p []byte) error {
	dir := j.spoolDir(id)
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

// SpoolSource records, before exec, where the CLI's native session data
// lives. A strong kill mid-execution then leaves recovery a durable
// association to the source: if the private state directory survives
// (the unarchived spool keeps the claim against the sweep), the next run
// salvages the allowlisted native files from it without re-running the
// CLI. Idempotent and best-effort.
func (j *durableJournal) SpoolSource(id LaunchIdent, argv []string, stateDir string) error {
	return j.writePartialMeta(j.spoolDir(id), id, stateDir, nativeCLIFor(argv))
}

// SpoolNative copies the CLI's allowlisted native session files out of
// its private state directory into the launch's spool, with the
// normalized evidence and its explicit gaps (disabled-by-flag flag,
// expected-missing, unsupported CLI). It runs while that directory still
// exists and never follows symlinks: the configuration files privateCLI
// installed stay where they are, unread and uncopied. The returned error
// is bounded and redacted — the caller records it on the launch and
// moves on.
func (j *durableJournal) SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte) error {
	if stateDir == "" {
		return nil
	}
	dir := j.spoolDir(id)
	// The open marker and identity metadata are idempotent: a SpoolBegin
	// before exec already created them, a run that never got there is
	// covered from here.
	if err := j.SpoolBegin(id); err != nil {
		return err
	}
	_, err := spoolNativeCapture(dir, planNativeCapture(argv, stateDir), rawStdout)
	return err
}

// withoutSelf drops the metadata's own entry: the metadata body cannot
// carry a valid self-digest.
func withoutSelf(entries []protocol.JournalEntry) []protocol.JournalEntry {
	out := entries[:0:0]
	for _, en := range entries {
		if en.Rel != protocol.JournalMetaName {
			out = append(out, en)
		}
	}
	return out
}

// bodyFiles names the launch-body spool files Record writes, with the
// record field each holds. Bodies are separate files, never metadata:
// metadata stays bounded and queryable while bodies travel as originals.
var bodyFiles = []struct {
	rel   string
	value func(r *LaunchRecord) string
}{
	{"bodies/input.txt", func(r *LaunchRecord) string { return r.Input }},
	{"bodies/stdout.raw", func(r *LaunchRecord) string { return r.RawStdout }},
	{"bodies/stderr.raw", func(r *LaunchRecord) string { return r.RawStderr }},
	{"bodies/final.txt", func(r *LaunchRecord) string { return r.FinalText }},
}

// Record closes one completed launch: it writes the bodies and the bounded
// metadata, hands every spool file to the original store, logs the summary
// event, and removes the spool only on a confirmed handoff. ctx is the
// team's whole-run context (never a per-attempt one: an attempt that timed
// out must still be able to finish its record). The handoff result never
// changes the launch's own result.
func (j *durableJournal) Record(rec LaunchRecord) {
	ctx := j.t.wctx
	if ctx == nil {
		ctx = context.Background()
	}
	dir := j.spoolDir(rec.Ident)
	if j.t.dir == "" {
		j.summarize(ctx, rec, nil, []string{"journal spool unavailable: the claim directory is unknown"})
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		j.summarize(ctx, rec, nil, []string{"journal spool unavailable: " + protocol.Diagnostic(err.Error())})
		return
	}
	// The open marker separates "launch still running" from "record
	// complete": a crash before this point leaves a spool recovery never
	// half-hands-off, because its metadata may not exist or may be torn.
	if err := os.WriteFile(filepath.Join(dir, protocol.JournalOpenName), nil, 0o600); err != nil {
		j.summarize(ctx, rec, nil, []string{"journal spool unavailable: " + protocol.Diagnostic(err.Error())})
		return
	}
	var gaps []string
	for _, b := range bodyFiles {
		value := b.value(&rec)
		if value == "" {
			continue // an absent body is absent: no empty file, no zero-filled entry
		}
		if _, err := writeSpoolFile(dir, b.rel, []byte(value)); err != nil {
			gaps = append(gaps, "capture "+b.rel+": "+protocol.Diagnostic(err.Error()))
		}
	}
	if rec.SpoolErr != "" {
		gaps = append(gaps, "native session spool: "+rec.SpoolErr)
	}
	// A disabled-persistence launch is already noted by the launch span;
	// its absence of native files is recorded by SpoolNative's error, so
	// the metadata never has to guess from an argv it does not hold.
	// The spool's own listing is authoritative for what was captured —
	// the native files SpoolNative wrote directly are included from disk,
	// never from memory.
	// The metadata body excludes itself: its Files entry can never carry a
	// valid self-digest, and a stale self-entry would make a recovery that
	// re-logs the persisted metadata publish a different body under the
	// same standing event ID.
	meta := j.meta(rec, withoutSelf(spoolFileEntries(dir)), gaps)
	mb, err := json.Marshal(meta)
	if err == nil {
		_, err = writeSpoolFile(dir, protocol.JournalMetaName, mb)
	}
	if err != nil {
		// Without metadata the spool has no complete record: keep the
		// open marker so recovery never touches it, summarize honestly.
		j.summarize(ctx, rec, nil, append(gaps, "launch metadata: "+protocol.Diagnostic(err.Error())))
		return
	}
	os.Remove(filepath.Join(dir, protocol.JournalOpenName))
	// The final listing now includes the metadata file itself; the meta
	// body lists everything but itself (no self-reference in JSON).
	files := spoolFileEntries(dir)
	j.summarize(ctx, rec, files, gaps)
	if err := j.handoff(ctx, dir, files, rec.Ident, rec.Role); err != nil {
		// The spool stays behind — unarchived — so the sweep keeps the
		// claim and a resumption re-attempts exactly what is missing.
		j.t.note(rec.Ident.Member, "Journal handoff for launch "+dirName(rec.Ident)+" not confirmed; the spool is kept: "+j.redactClaim(protocol.Diagnostic(err.Error())))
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

// spoolFileEntries lists every captured file in a spool directory — the
// bodies, the native session files and the metadata — with digests taken
// from the bytes on disk. Bookkeeping files (markers, ledger) are never
// listed; an unreadable file becomes no entry, so a torn file cannot sneak
// a wrong digest into the record.
func spoolFileEntries(dir string) []protocol.JournalEntry {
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

// journalArchivedMode reads a spool's end-state mode; "" means unarchived.
func journalArchivedMode(dir string) string {
	var m struct {
		Mode string `json:"mode"`
	}
	b, err := os.ReadFile(filepath.Join(dir, protocol.JournalArchivedName))
	if err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m.Mode
}

// meta builds the bounded metadata record for one launch. NativeSource is
// written only here — into the spool's local meta.json, which recovery
// reads to salvage from a surviving source; outbound events strip it
// (logMeta), because the claim-scoped path is never a server fact.
func (j *durableJournal) meta(rec LaunchRecord, files []protocol.JournalEntry, gaps []string) protocol.JournalSummary {
	return protocol.JournalSummary{
		Version:      1,
		Session:      rec.Ident.Session,
		Member:       rec.Ident.Member,
		Role:         rec.Role,
		Delegation:   rec.Ident.Deleg,
		Launch:       rec.Ident.Launch,
		Attempt:      rec.Ident.Attempt,
		Instance:     rec.Ident.Inst,
		CLI:          rec.CLI,
		Model:        rec.Model,
		ArgvKey:      rec.ArgvKey,
		NativeSource: rec.NativeSource,
		StartedAt:    rec.StartedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:      rec.EndedAt.UTC().Format(time.RFC3339Nano),
		Outcome:      rec.Outcome,
		Cause:        rec.Cause,
		Files:        files,
		Gaps:         gaps,
	}
}

// summarize logs the bounded JournalKind event that ties this launch to
// its existing dispatch identity and names the originals its evidence
// became. It never carries raw chat, prompts or credentials.
func (j *durableJournal) summarize(ctx context.Context, rec LaunchRecord, files []protocol.JournalEntry, gaps []string) {
	j.logMeta(ctx, j.meta(rec, files, gaps))
}

// redactClaim replaces the claim directory's absolute path in a bounded
// diagnostic with a placeholder. Journal diagnostics quote underlying OS
// errors whose messages carry the full spool or private-CLI-state path —
// both live inside the claim directory, and the claim's path (with its
// credential-bearing name) never travels outbound.
func (j *durableJournal) redactClaim(text string) string {
	if j.t.dir == "" {
		return text
	}
	return strings.ReplaceAll(text, j.t.dir, "[claim]")
}

// outbound prepares a summary for the JournalKind event: the private CLI
// state dir's path is local recovery metadata only, and any claim-scoped
// path a diagnostic quoted is replaced. The event keeps every identity,
// timing, outcome, file listing and worded gap — the facts a reader
// needs — without the paths that would leak the claim.
func (j *durableJournal) outbound(m protocol.JournalSummary) protocol.JournalSummary {
	m.NativeSource = ""
	m.Cause = j.redactClaim(m.Cause)
	for i, g := range m.Gaps {
		m.Gaps[i] = j.redactClaim(g)
	}
	return m
}

// logMeta logs one JournalKind event from a launch's bounded metadata. The
// event ID is deterministic and derives from the identity only, so a
// replayed summary is the standing one and the redaction below never
// changes it.
func (j *durableJournal) logMeta(ctx context.Context, m protocol.JournalSummary) {
	m = j.outbound(m)
	body, err := json.Marshal(m)
	if err != nil {
		return
	}
	id := journalEventID(metaIdent(m), "summary")
	ev := protocol.Event{Kind: protocol.JournalKind, ID: id, Text: string(body)}
	if m.Member != "" {
		ev.Agent, ev.Role, ev.Delegation = m.Member, m.Role, m.Delegation
	}
	if err := j.t.logEvent(ctx, ev); err != nil {
		j.t.note(m.Member, "Journal summary for launch "+dirName(metaIdent(m))+" not logged: "+protocol.Diagnostic(err.Error()))
	}
}

// recover re-attempts the handoff of every spool a previous crash left
// behind. It runs at journal construction — strictly before this run
// starts any launch — so every open spool it sees is stale (a strong kill
// of the previous run), never an active writer of this one; a launch that
// opens a spool after recovery owns it alone until its own Record.
// The per-launch ledger makes every retry replay-safe — entries already
// handed off are skipped, so a resumed handoff never double-logs. A
// failure leaves the spool for the sweep guard and never delays the run.
func (j *durableJournal) recover() {
	ctx := j.t.wctx
	if ctx == nil {
		ctx = context.Background()
	}
	root := filepath.Join(j.t.dir, protocol.JournalRoot)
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
			j.t.note("", "Journal spool "+e.Name()+" is unreadable and is kept: "+j.redactClaim(protocol.Diagnostic(openErr.Error())))
			continue
		}
		if errors.Is(openErr, fs.ErrNotExist) {
			j.settle(ctx, dir, e.Name())
			continue
		}
		// A stale open marker: the launch was killed before its record
		// completed. Whatever fragments were already spooled — the native
		// session files harvested before the private CLI directory went
		// away, any partial bodies — are handed off under an explicitly
		// interrupted summary. The CLI is never re-run for this: recovery
		// only archives what exists on disk.
		j.salvage(ctx, dir, e.Name())
	}
}

// settle closes out a spool whose record was complete but whose handoff a
// crash interrupted: directories with a full record but no archived
// marker.
func (j *durableJournal) settle(ctx context.Context, dir, name string) {
	// A spool with neither an open marker nor a record is an orphan.
	if _, merr := os.Lstat(filepath.Join(dir, protocol.JournalMetaName)); errors.Is(merr, fs.ErrNotExist) {
		os.RemoveAll(dir)
		return
	}
	var meta protocol.JournalSummary
	b, err := os.ReadFile(filepath.Join(dir, protocol.JournalMetaName))
	if err == nil {
		err = json.Unmarshal(b, &meta)
	}
	if err != nil {
		j.t.note("", "Journal spool "+name+" has an unreadable record and is kept: "+j.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	// The spool's own listing is authoritative, exactly as in Record: the
	// recovered metadata may predate the last captured file, and the
	// ledger still decides what is already handed off.
	if err := j.handoff(ctx, dir, spoolFileEntries(dir), metaIdent(meta), meta.Role); err != nil {
		j.t.note(meta.Member, "Journal handoff for launch "+name+" not confirmed; the spool is kept: "+j.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	// The summary must match the one the completing run logged under the
	// same standing event ID: its Files come from the authoritative disk
	// listing, exactly as in Record — never from the persisted body, whose
	// list predates the metadata's own write.
	meta.Files = spoolFileEntries(dir)
	j.logMeta(ctx, meta)
	if journalArchivedMode(dir) != "store" {
		return // no store: ended, the sweep may reclaim the claim
	}
	os.RemoveAll(dir)
}

// salvage hands off the fragments of a launch a strong kill interrupted:
// everything already spooled — native session files and any partial
// bodies — travels to the original store exactly once (the ledger is
// replay-safe), the summary names the launch explicitly as interrupted
// with its recorded gap, and the spool ends so the sweep can reclaim the
// claim. Nothing is inferred and the CLI is never re-run: only the bytes
// on disk travel, and whatever was never captured stays a named gap.
func (j *durableJournal) salvage(ctx context.Context, dir, name string) {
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
			cause = j.redactClaim(protocol.Diagnostic(err.Error()))
		case meta.Member == "":
			cause = "the recorded identity has no member"
		}
		j.t.note("", "Journal spool "+name+" was interrupted before its identity was recorded and is kept: "+cause)
		return
	}
	// If the launch recorded its private CLI state directory before exec
	// and that directory survived the kill, its allowlisted native session
	// files travel with the fragments now — no CLI is re-run, only the
	// bytes still on disk move.
	if cause := harvestNativeSource(dir, meta); cause != "" {
		meta.Gaps = append(meta.Gaps, cause)
	}
	// The interrupted record is honest about what it is: an outcome of its
	// own, no invented end time, and the gap named in words.
	meta.Outcome = LaunchInterrupted
	meta.EndedAt = ""
	meta.Cause = ""
	meta.Files = nil
	meta.Gaps = append(meta.Gaps, "the launch was interrupted before its record completed; only the fragments already spooled are preserved")
	files := spoolFileEntries(dir)
	if len(withoutSelf(files)) == 0 {
		// Identity was recorded but the kill landed before any fragment,
		// body or native file was captured: name the empty pool instead of
		// letting the archived summary look silently bare.
		meta.Gaps = append(meta.Gaps, "the launch was interrupted before any capture was recorded")
	}
	meta.Files = files
	if err := j.handoff(ctx, dir, files, metaIdent(meta), meta.Role); err != nil {
		j.t.note(meta.Member, "Journal handoff for interrupted launch "+name+" not confirmed; the spool is kept: "+j.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	j.logMeta(ctx, meta)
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
// recover, and a bounded gap otherwise.
func harvestNativeSource(spoolDir string, meta protocol.JournalSummary) string {
	if meta.NativeSource == "" {
		return ""
	}
	if _, err := os.Lstat(meta.NativeSource); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "the private CLI state directory recorded before the launch no longer exists; its native session files could not be recovered"
		}
		return "the private CLI state directory recorded before the launch is unreadable: " + protocol.Diagnostic(err.Error())
	}
	ev, err := spoolNativeCapture(spoolDir, nativeCapturePlan{
		CLI:         meta.CLI,
		StateDir:    meta.NativeSource,
		Roots:       nativeJournalRoots(meta.CLI),
		Persistence: meta.CLI != "",
	}, nil)
	if err != nil {
		return "recovery from the recorded private CLI state directory: " + protocol.Diagnostic(err.Error())
	}
	if len(ev.NativeFiles) > 0 {
		return strconv.Itoa(len(ev.NativeFiles)) + " native session file(s) were recovered from the private CLI state directory that survived the interruption"
	}
	return ""
}

// writePartialMeta persists the launch identity into the spool the moment
// it is created, before any fragment is captured. A crash after this point
// leaves every captured fragment attributable: recovery can name the
// member, delegation, launch and attempt without re-running anything. A
// non-empty source or CLI overwrites what was recorded; an empty one
// preserves whatever a previous write recorded.
func (j *durableJournal) writePartialMeta(dir string, id LaunchIdent, source, cli string) error {
	m := protocol.JournalSummary{
		Version: 1, Session: id.Session, Member: id.Member,
		Delegation: id.Deleg, Launch: id.Launch, Attempt: id.Attempt,
		Instance: j.inst,
	}
	var old protocol.JournalSummary
	if b, err := os.ReadFile(filepath.Join(dir, protocol.JournalMetaName)); err == nil && json.Unmarshal(b, &old) == nil {
		m.NativeSource, m.CLI = old.NativeSource, old.CLI
	}
	if source != "" {
		m.NativeSource = source
	}
	if cli != "" {
		m.CLI = cli
	}
	_, err := writeSpoolFile(dir, protocol.JournalMetaName, mustMetaJSON(m))
	return err
}

func mustMetaJSON(m protocol.JournalSummary) []byte {
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// handoff streams the spool's files into the issue's original store and
// logs the original events, then writes the archived marker. Replay-safe
// by construction: the ledger names every entry already handed off with
// its standing digest, and storeOriginal itself skips an identical digest
// — a resumed or repeated handoff adds nothing. A configured store that
// cannot take the bytes is a temporary refusal: the marker is not written
// and the spool stays behind.
func (j *durableJournal) handoff(ctx context.Context, dir string, files []protocol.JournalEntry, ident LaunchIdent, role string) error {
	adir := j.t.job.ArtifactDir
	if adir == "" {
		// No shared artifact store exists to hand off to: the bytes can
		// never travel. The summary event (already logged) carries the
		// bounded facts, and the spool is marked ended so the sweep may
		// reclaim the claim without pretending the bytes survived.
		markJournalArchived(dir, "none")
		return nil
	}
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
		evID := journalEventID(ident, en.Rel)
		manifest, err := storeOriginal(adir, j.t.session, evID, f)
		f.Close()
		if err != nil {
			return fmt.Errorf("store original %s: %w", en.Rel, err)
		}
		ev := protocol.Event{Kind: protocol.OriginalKind, ID: evID, To: manifest.Digest, Text: protocol.OriginalRel(manifest.Digest)}
		if ident.Member != "" {
			ev.Agent, ev.Role, ev.Delegation = ident.Member, role, ident.Deleg
		}
		if err := j.t.logEvent(ctx, ev); err != nil {
			return fmt.Errorf("log original event %s: %w", en.Rel, err)
		}
		ledger.Entries = append(ledger.Entries, protocol.JournalEntry{Rel: en.Rel, Digest: manifest.Digest, Size: manifest.Size})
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
// means the handoff into the original store is confirmed; "none" means no
// store exists to hand off to and the record says so. A temporary archival
// failure never writes this marker.
func markJournalArchived(dir, mode string) {
	b, _ := json.Marshal(map[string]string{"mode": mode, "at": time.Now().UTC().Format(time.RFC3339Nano)})
	tmp := filepath.Join(dir, protocol.JournalArchivedName+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(dir, protocol.JournalArchivedName))
}

// writeSpoolFile writes one complete spool file atomically and returns its
// journal entry (digest and size of exactly the bytes on disk).
func writeSpoolFile(dir, rel string, b []byte) (protocol.JournalEntry, error) {
	var en protocol.JournalEntry
	tmp := filepath.Join(dir, filepath.FromSlash(rel)+".tmp")
	if err := os.MkdirAll(filepath.Dir(tmp), 0o700); err != nil {
		return en, err
	}
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return en, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
		return en, err
	}
	sum := sha256.Sum256(b)
	return protocol.JournalEntry{Rel: rel, Digest: hex.EncodeToString(sum[:]), Size: int64(len(b))}, nil
}

// copySpoolFile copies one regular file into the spool under rel, byte
// exactly, and returns its journal entry.
func copySpoolFile(dir, src, rel string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := filepath.Join(dir, filepath.FromSlash(rel)+".tmp")
	if err := os.MkdirAll(filepath.Dir(tmp), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err = out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err = out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, filepath.FromSlash(rel)))
}
