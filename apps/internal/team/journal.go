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
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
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

// SpoolSelection receives one actual launch's configured-selection facts
// (#1194) before exec, so a crash mid-launch still leaves the spool's
// selection record joinable to the launch identity when recovery salvages
// it. The proven facts bind durably here: the configured position, the
// skipped candidates and the start time land in the spool's selection.json
// the moment they exist, with the credential unknown (recognition has not
// run — nothing is provable about provisioning before the CLI starts) and
// the outcome unknown with no request count. BindLaunchCredential then
// binds the recognized credential over the same durable file immediately
// before exec, and SpoolNative carries the request evidence over it; a
// recovery rescan preserves the pre-exec record's proven facts as they
// are. The durable file is the selection's only state: the journal keeps
// no in-memory copy of it. It lives under the version-safe private spool
// name (CredentialSelectionSpoolName) so a rolled-back Runner's legacy
// scanner can never enumerate it as ordinary input.
func (j *durableJournal) SpoolSelection(id LaunchIdent, sel launchSelection, sw launchSwitch) error {
	sel.Ident = id
	sel.Project, sel.Issue = j.t.job.Project.Name, j.t.job.Issue.ID
	sel.Session = j.t.session
	sel.Device = j.t.device
	// The credential is not yet observable here: recognition binds at
	// BindLaunchCredential time, immediately before exec. The zero
	// evidence derives the fixed unknown reference — never a guess.
	sel.Ref = sel.Recognized.Ref(j.t.credKey)
	if j.t.dir == "" {
		return nil
	}
	rec := selectionRecord(sel, id.Attempt, sw, usageCounts{}, nil)
	if err := rec.Validate(); err != nil {
		return err
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = writeSpoolFile(j.spoolDir(id), selectionName, body)
	return err
}

// BindLaunchCredential recognizes the credential actually in effect for
// one launch (#1194) and binds it durably before exec. It runs immediately
// before the CLI process starts — after provisioning (privateCLI's env
// login mapping), Codex auth refresh and every launch preparation that can
// change the credential inputs — against the launch's own post-provisioning
// private CLI state and the effective exec argv. Recognition here reads the
// state exactly as provisioned, never the ambient configuration: whatever
// identity is provable at this moment is what the record names, and an
// identity that cannot be proven stays unknown with its fixed reason.
//
// The bound credential is written into the spool's selection.json at once,
// so a crash mid-launch leaves the confirmed launch identifier durable —
// with the outcome still unknown and no request claimed. Harvest and
// recovery never re-recognize: a credential the CLI or another writer
// changed during the run stays the one bound at launch.
func (j *durableJournal) BindLaunchCredential(id LaunchIdent, argv []string, stateDir string) error {
	if stateDir == "" || j.t.dir == "" {
		return nil // no private state or spool: the record stays unknown
	}
	ev := credrecog.RecognizeIn(argv, stateDir)
	return bindSelectionCredential(j.spoolDir(id), ev, j.t.credKey)
}

// recover re-attempts the handoff of every spool a previous crash of this
// claim left behind, on the shared recovery engine — the identical path
// the Runner's sweep drives for a claim no live run owns.
func (j *durableJournal) recover() {
	ctx := j.t.wctx
	if ctx == nil {
		ctx = context.Background()
	}
	recoverClaimSpools(ctx, j.core())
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

// evidenceDirName is the spool directory name of one shared evidence
// record: derived from the producer kind and the existing dispatch
// identity, exactly as dirName derives a launch's, with the "evd-"
// prefix and a sequence instead of a launch/attempt pair. The run
// instance scopes the name for the same reason dirName does: a resumption
// must never write into a dead run's spool.
func evidenceDirName(id EvidenceIdent) string {
	name := "evd-" + id.Kind + "-" + id.Member + "-d" + strconv.Itoa(id.Deleg) +
		"-s" + strconv.Itoa(id.Seq)
	if id.Inst != "" {
		name = id.Inst + "-" + name
	}
	return name
}

// spoolName names a spool directory from its persisted summary, so note
// lines during recovery quote the name the bytes actually live under.
func spoolName(m protocol.JournalSummary) string {
	if m.Kind == "" {
		return dirName(metaIdent(m))
	}
	return evidenceDirName(evidenceIdentFromMeta(m))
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
	return evidenceEventID("", id, rel)
}

// evidenceEventID derives the standing event ID of one journal event from
// its producer kind, the dispatch identity and the spool-relative name. A
// launch (kind "") hashes exactly the identity fields it always hashed,
// so every standing ID already in flight stays byte-identical; an evidence
// kind joins the hash, so two producers of the same member and sequence
// never collide.
func evidenceEventID(kind string, id LaunchIdent, rel string) string {
	fields := []string{id.Session, id.Inst, id.Member,
		strconv.Itoa(id.Deleg), strconv.Itoa(id.Launch), strconv.Itoa(id.Attempt), rel}
	if kind != "" {
		fields = append([]string{kind}, fields...)
	}
	h := sha256.New()
	for _, s := range fields {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return "jrnl-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// evidenceIdentFromMeta reads an evidence record's persisted summary back
// into the EvidenceIdent its deterministic IDs and directory derive from.
func evidenceIdentFromMeta(m protocol.JournalSummary) EvidenceIdent {
	return EvidenceIdent{Kind: m.Kind, Session: m.Session, Inst: m.Instance,
		Member: m.Member, Role: m.Role, Deleg: m.Delegation, Seq: m.Launch}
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
func (j *durableJournal) SpoolNative(id LaunchIdent, argv []string, stateDir string, rawStdout []byte, sw ...launchSwitch) error {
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
	plan := planNativeCapture(argv, stateDir)
	// The attempt number is the launch identity's own field; the switch
	// facts travel from the round loop when this launch is a fallback. The
	// whole launch identity also binds usage.json to this launch alone.
	plan.Launch = id
	plan.Attempt = id.Attempt
	if len(sw) > 0 {
		plan.PreviousProvider = sw[0].PreviousProvider
		plan.PreviousModel = sw[0].PreviousModel
		plan.SwitchReason = sw[0].SwitchReason
	}
	// The selection facts (#1194): the round loop delivered them before
	// exec and the credential was bound durably at BindLaunchCredential
	// time, immediately before the CLI started — against the launch's own
	// post-provisioning state and the effective exec argv. The spool's
	// own selection.json is the selection's only state: harvest carries
	// the request evidence over that durable record and never
	// re-recognizes, so a credential the CLI or another writer changed
	// during the run stays the one bound at launch. A spool without a
	// selection record (a journal without the pre-exec writes, a recovery
	// rescan) never fabricates one.
	if sel, ok := spooledSelection(dir); ok {
		sel.Ident = id
		plan.Sel = &sel
	}
	_, err := spoolNativeCapture(dir, plan, rawStdout)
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
	{"bodies/stdin.raw", func(r *LaunchRecord) string { return r.RawStdin }},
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
	// The launch's own lifecycle (#1194): a known CLI/startup failure with
	// no request evidence re-classifies the spooled selection from unknown
	// to failed. It runs before the metadata listing so the archived Files
	// entry digests exactly the bound bytes.
	if err := bindSelectionLaunchOutcome(dir, rec.Outcome); err != nil {
		gaps = append(gaps, "selection outcome: "+protocol.Diagnostic(err.Error()))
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
	// The persisted copy is the archive-boundary form from birth: meta.json
	// is handed off to the original store with the rest of the record, so
	// its Cause and gaps meet the same scrub every producer shares and its
	// NativeSource is dropped — the private CLI state dir was already
	// consumed by a recovery that needed it while the spool was open.
	meta := j.meta(rec, withoutSelf(spoolFileEntries(dir)), gaps)
	mb, err := json.Marshal(j.core().archiveMeta(meta))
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
	if err := j.handoff(ctx, dir, files, rec.Ident, rec.Role, ""); err != nil {
		// The spool stays behind — unarchived — so the sweep keeps the
		// claim and a resumption re-attempts exactly what is missing.
		j.t.note(rec.Ident.Member, "Journal handoff for launch "+dirName(rec.Ident)+" not confirmed; the spool is kept: "+j.redactClaim(protocol.Diagnostic(err.Error())))
		return
	}
	if journalArchivedMode(dir) != "store" {
		// An unrecorded handoff leaves the original spool for recovery.
		return
	}
	os.RemoveAll(dir)
}

// spoolFileEntries lists every captured file in a spool directory — the
// bodies, the native session files, the metadata and the credential-
// selection sidecar — with digests taken from the bytes on disk.
// Bookkeeping files (markers, ledger) are never listed; an unreadable file
// becomes no entry, so a torn file cannot sneak a wrong digest into the
// record. The selection sidecar's durable name ends in ".tmp" so a
// rolled-back Runner's legacy scanner never enumerates it; this scanner
// names it explicitly, and its handoff marks the entry admin-private —
// never an ordinary original.
func spoolFileEntries(dir string) []protocol.JournalEntry {
	var out []protocol.JournalEntry
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(dir, path)
		if rerr != nil || rel == protocol.JournalOpenName ||
			rel == protocol.JournalLedgerName || rel == protocol.JournalArchivedName ||
			(strings.HasSuffix(rel, ".tmp") && rel != protocol.CredentialSelectionSpoolName) {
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
// a local recovery fact: writePartialMeta persists it into the spool's
// open meta.json so recovery can salvage from a surviving source; the
// persisted end-of-record copy (archiveMeta) and the outbound events
// (logMeta) strip it, because the private CLI state dir and any
// claim-scoped path are never archived or server facts.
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
		Tools:        rec.Tools,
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
	return j.core().redactClaim(text)
}

// handoff and logMeta run on the shared engine, exactly as recovery does.
func (j *durableJournal) handoff(ctx context.Context, dir string, files []protocol.JournalEntry, ident LaunchIdent, role, kind string) error {
	return j.core().handoff(ctx, dir, files, ident, role, kind)
}

func (j *durableJournal) logMeta(ctx context.Context, m protocol.JournalSummary) {
	j.core().logMeta(ctx, m)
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
