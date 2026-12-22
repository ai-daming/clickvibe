package server

// Per-issue event archival. The online event directory stays the record
// until the issue has really ended: the delivery chain marks the end after
// the merge and the issue closure both read back verified and the decision
// saved, and anything active, paused, pending delivery or pending approval
// keeps the issue protected. Thirty days after that real end the online
// events are compressed into one self-describing gzip archive per issue
// and the online source files are reclaimed only after the staged archive
// decompressed fully and verified. After a further 180 days the archive
// compacts in place to the issue's durable evidence — goal, results,
// approvals, commits, key decisions and artifact references — while the
// fingerprints stay for replay dedup and conflict detection. Replay
// semantics never change: the same authored event is always a dedupe and
// writes nothing, the same ID with different authored content is always a
// conflict. Everything is conservative: a corrupt, truncated or wrong-
// scope archive stops the sweep for that issue, deletes nothing and
// reports one bounded line.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// issueOnlineWindow: detailed events stay online this long after the
	// issue's real end, then compress into the per-issue archive.
	issueOnlineWindow = 30 * 24 * time.Hour
	// issueArchiveKeep: the compressed archive is kept this long on top of
	// the online window before compaction (30 + 180).
	issueArchiveKeep = 180 * 24 * time.Hour
	// issueArchiveFile is the one self-describing archive per issue; the
	// ".new" suffix is the staging file verified before the committing
	// rename.
	issueArchiveFile = "archive.json.gz"
)

// endMark is the persisted real terminal time. Its presence — never a
// file mtime or a lease expiry — is the only clock the archival sweep
// trusts. A mark without a time is a legacy record: the sweep's first
// trusted confirmation of the closure stamps it, so the clock never
// derives from an mtime.
type endMark struct {
	Project, Issue string
	EndedAt        time.Time
}

// issueArchive is the single per-issue archive: the whole phase lives in
// one self-describing file, so no separate index or summary can drift
// apart from the events they describe. Since #636 compaction keeps every
// detail event, a written record stays "compressed" for good and only
// gains the rebuildable delivery summary; "compacted" names exactly the
// reduced packages the pre-#636 (#599) compaction wrote, whose missing
// events and bodies read as unknown, never as measured zeros. Prints
// maps every archived event ID to the fingerprint of exactly the fields
// sameTeamEvent judges, so replay dedup and conflict detection survive
// compression and compaction alike.
type issueArchive struct {
	Project, Issue string
	EndedAt        time.Time
	Phase          string // "compressed" or "compacted"
	Events         []p.Event
	Prints         map[string]string
	Goal           string
	// Summarized records that the rebuildable delivery summary for the
	// current cycle (the EndedAt this archive is bound to) has been
	// written. It is the sweep's "done, don't redo" gate and resets when
	// a re-delivery opens a new cycle.
	Summarized bool `json:"summarized,omitempty"`
	// Reduced lists the event IDs a pre-#636 compacted package carried:
	// exactly the events that survived that compaction. Their query
	// projection stays "compacted" whatever the header's phase is now, so
	// a missing guardrail event reads as a lost measurement — never as a
	// real zero — while events of complete records stay provable. Legacy
	// archives leave the field empty and their "compacted" phase names
	// the same fact; the list is stamped once, the first time new code
	// rewrites such a package.
	Reduced []string `json:"reduced,omitempty"`
	// Segments lists the permanently kept body segments (#636): bodies
	// at or above segBodyMin and originals streamed past the transfer
	// limit live in Zstandard-compressed segment files under segments/,
	// described by their own header entries. Legacy archives leave the
	// field empty and read exactly as before.
	Segments []archiveSegment `json:"segments,omitempty"`
}

func (s *Server) iaDir(project, issue string) string {
	return filepath.Join(s.root, "issuearchive", hash(project, issue))
}

func (s *Server) endmarkPath(project, issue string) string {
	return filepath.Join(s.root, "ends", hash(project, issue)+".json")
}

// markIssueEnd records the real terminal time. Best-effort: a lost mark
// only means the issue stays protected, never a lost delivery.
func (s *Server) markIssueEnd(project, issue string, at time.Time) {
	if err := s.atomicWrite(s.endmarkPath(project, issue), endMark{project, issue, at.UTC()}); err != nil {
		fmt.Fprintln(os.Stderr, "issue archive: end mark:", Safe(err))
	}
}

// clearIssueEnd withdraws the mark when an issue reactivates.
func (s *Server) clearIssueEnd(project, issue string) {
	if err := os.Remove(s.endmarkPath(project, issue)); err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "issue archive: end mark:", Safe(err))
	}
}

// readIssueEnd reads the mark; a corrupt one means "no end known".
func (s *Server) readIssueEnd(project, issue string) (endMark, bool) {
	b, err := os.ReadFile(s.endmarkPath(project, issue))
	if err != nil {
		return endMark{}, false
	}
	var m endMark
	if err = json.Unmarshal(b, &m); err != nil || m.Project != project || m.Issue != issue {
		return endMark{}, false
	}
	return m, true
}

// archivedAuthored carries exactly the fields sameTeamEvent judges, in a
// canonical encoding, so fingerprint equality means "the same authored
// event" for replay decisions even after the full record is compressed
// away. Server-filled fields (Time, Profile, Project, Issue, ID) are
// deliberately excluded.
type archivedAuthored struct {
	Agent, Role, Kind, To, Text, Session string
	Delegation, ReviewRound              int
	Candidate                            string
	Commits                              []string
	Member                               *p.MemberInstance
	Call, Provider, Model, Result, PR    string `json:",omitempty"`
	// Audit is the optional structured audit payload. The omitempty tag
	// keeps every pre-#638 event's canonical encoding — and therefore its
	// archived fingerprint — byte-identical.
	Audit *p.Audit `json:"Audit,omitempty"`
}

func eventFingerprint(e p.Event) string {
	a := archivedAuthored{Agent: e.Agent, Role: e.Role, Kind: e.Kind, To: e.To, Text: e.Text,
		Session: e.Session, Delegation: e.Delegation, ReviewRound: e.ReviewRound,
		Candidate: e.Candidate, Commits: e.Commits, Member: e.Member,
		Call: e.Call, Provider: e.Provider, Model: e.Model, Result: e.Result, PR: e.PR,
		Audit: e.Audit}
	if len(a.Commits) == 0 {
		a.Commits = nil // nil and empty mean the same to slices.Equal
	}
	b, err := json.Marshal(a)
	if err != nil {
		return ""
	}
	return hash(string(b))
}

// retainEvent kept the compaction keep-predicate of the age-based
// retention (#599). #636 removes age-based deletion: execution
// originals are kept permanently, so the predicate has no caller any
// more — every packed event joins the archive in full, and only the
// legacy compacted archives written before #636 still contain a
// reduced record.

func (s *Server) issueArchNote(what string, err error) {
	fmt.Fprintln(os.Stderr, "issue archive:", what+":", Safe(err))
}

// loadArchiveHeader decodes and fully CRC-verifies the archive stream
// and its header fields, without the per-event integrity checks: readers
// that must first see a header's own scope to decide whether the record
// may be read at all use it. A corrupt stream or an out-of-scope header
// is still an error here — only the event-level validation is deferred.
func loadArchiveHeader(path string) (issueArchive, bool, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return issueArchive{}, false, nil
	}
	if err != nil {
		return issueArchive{}, false, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return issueArchive{}, false, err
	}
	var a issueArchive
	if err = json.NewDecoder(gz).Decode(&a); err != nil {
		return issueArchive{}, false, err
	}
	// Drain to EOF so the gzip CRC over the full stream is verified, not
	// just the bytes the JSON decoder happened to consume.
	if _, err = io.Copy(io.Discard, gz); err != nil {
		return issueArchive{}, false, err
	}
	if a.Project == "" || a.Issue == "" || (a.Phase != "compressed" && a.Phase != "compacted") {
		return issueArchive{}, false, fmt.Errorf("archive header out of scope or phase")
	}
	return a, true, nil
}

// loadArchiveLenient is loadArchiveHeader plus the per-event integrity
// checks, still without the header-versus-path scope check: a corrupt
// record or an inconsistently fingerprinted event is an error — never
// empty data.
func loadArchiveLenient(path string) (issueArchive, bool, error) {
	a, ok, err := loadArchiveHeader(path)
	if err != nil || !ok {
		return a, ok, err
	}
	// Segment bodies reattach before any per-event integrity check, so
	// a body stored in a segment is verified as exactly the authored
	// event — the same full-fingerprint verdict every online record
	// passes. A corrupt or missing segment fails the whole read.
	if err = verifySegments(filepath.Join(filepath.Dir(path), "segments"), &a); err != nil {
		return issueArchive{}, false, err
	}
	if len(a.Events) > len(a.Prints) {
		return issueArchive{}, false, fmt.Errorf("archive fingerprints cover %d of %d events", len(a.Prints), len(a.Events))
	}
	seen := map[string]bool{}
	for i := range a.Events {
		e := a.Events[i]
		if seen[e.ID] {
			return issueArchive{}, false, fmt.Errorf("archive event %s duplicated", e.ID)
		}
		seen[e.ID] = true
		if e.Project != a.Project || e.Issue != a.Issue {
			return issueArchive{}, false, fmt.Errorf("archive event %s out of the header scope", e.ID)
		}
		// A tampered or stale print can never silently change a replay
		// verdict, so the fingerprint value itself is verified against the
		// full event — model metadata included. The only exemption is the
		// record a compaction deliberately stripped: a model_in/model_out
		// with an emptied body carries the fingerprint of the original
		// full body by design, and that original print is exactly what
		// judges a replay, so for it only presence and non-emptiness can
		// be verified. An intact body — a compressed-phase record or a
		// post-compaction increment — is verified like any other event,
		// which is also what keeps an old stripped entry and a new full
		// entry distinct across delivery cycles.
		fp, ok := a.Prints[e.ID]
		if !ok || fp == "" {
			return issueArchive{}, false, fmt.Errorf("archive event %s unfingerprinted", e.ID)
		}
		stripped := (e.Kind == "model_in" || e.Kind == "model_out") && e.Text == ""
		if !stripped && fp != eventFingerprint(e) {
			return issueArchive{}, false, fmt.Errorf("archive event %s fingerprint mismatch", e.ID)
		}
	}
	return a, true, nil
}

// loadArchive is loadArchiveLenient plus the header-versus-path scope
// check: a renamed or copied archive never serves another issue's record.
func loadArchive(path string) (issueArchive, bool, error) {
	a, ok, err := loadArchiveLenient(path)
	if err != nil || !ok {
		return a, ok, err
	}
	if base := filepath.Base(filepath.Dir(path)); base != "" && base != hash(a.Project, a.Issue) {
		return issueArchive{}, false, fmt.Errorf("archive header scope %s#%s does not match its path", a.Project, a.Issue)
	}
	return a, true, nil
}

// saveArchive stages the compressed archive as a separate file, verifies
// the staging copy end to end — full decompression to EOF plus a byte
// comparison of the fully re-encoded content against the original — and
// only then renames it over the previous generation. The rename is
// atomic, so the only good archive is never overwritten before its
// replacement has verified. A ".new" path occupied by anything — a
// non-empty directory above all — fails the save and keeps every source
// and the good archive untouched; no production hook or test injects
// anything else.
func (s *Server) saveArchive(dir string, a issueArchive) error {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(a); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	stage := filepath.Join(dir, issueArchiveFile+".new")
	if err := tempwrite.Save(stage, filepath.Join(s.root, "tmp"), 0o600, func(w io.Writer) error {
		_, err := w.Write(buf.Bytes())
		return err
	}); err != nil {
		return err
	}
	back, ok, err := loadArchive(stage)
	if err == nil && !ok {
		err = fmt.Errorf("staged archive vanished")
	}
	if err == nil {
		// A full content comparison, not just counts or IDs: map encoding
		// is deterministic (sorted keys), so byte equality is exact. The
		// staged file carries the stored form, whose segment bodies are
		// empty; the readback reattaches them, so the comparison runs
		// against the same reattached form on both sides.
		full := a
		full.Events = append([]p.Event(nil), a.Events...)
		if e := verifySegments(filepath.Join(dir, "segments"), &full); e != nil {
			err = e
		}
		want, e := json.Marshal(full)
		got, e2 := json.Marshal(back)
		if e != nil || e2 != nil || !bytes.Equal(want, got) {
			err = fmt.Errorf("staged archive content mismatch")
		}
	}
	if err != nil {
		os.Remove(stage)
		return err
	}
	return os.Rename(stage, filepath.Join(dir, issueArchiveFile))
}

// onlineNameMatches reports whether an online event file name is a
// managed record of exactly this event ID. Two writers name the files:
// the Log path records the event under its server-side ID itself
// (ID.json), the audit path (s.record) prefixes a nanosecond stamp to
// the ID's hash (%020d-hash(ID).json). Anything else — a Team immutable
// ID.json or a stray file — is never reclaimable residue.
func onlineNameMatches(name, id string) bool {
	if name == id+".json" {
		return true
	}
	return len(name) > 21 && name[20] == '-' && name[21:] == hash(id)+".json"
}

// packOnline compresses every online event file into the archive and
// removes the source files only after the staged archive verified and
// renamed. Every source is read and every conflict — the same ID already
// archived with different authored content — is detected before anything
// is written or deleted, so a bad source or a conflict leaves the record
// exactly as it was. Sources merge in filename order: the original
// relative order of events that share a recorded time survives. A
// source whose fingerprint the archive already carries is reclaimed only
// after its content is confirmed identical; a dedupe-only round reclaims
// without any archive write.
func (s *Server) packOnline(project, issue, online string, ended time.Time, a *issueArchive) (bool, error) {
	files, err := os.ReadDir(online)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var names []string
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			names = append(names, f.Name())
		}
	}
	if len(names) == 0 {
		return false, nil
	}
	sort.Strings(names)
	// A pre-#636 compacted package is being rewritten by new code for the
	// first time — judged on the loaded phase, before any reopen flip
	// below: stamp exactly the events the package already carried as its
	// reduced record, so their query projection keeps naming the lost
	// measurement after the header leaves the "compacted" phase. Events
	// packed from here on are complete originals and never join the list;
	// a crash before the save simply retries the same stamp next round.
	if a.Phase == "compacted" && len(a.Reduced) == 0 {
		for _, e := range a.Events {
			a.Reduced = append(a.Reduced, e.ID)
		}
	}
	// A re-delivered issue opens a new cycle: the archive re-binds to the
	// newly confirmed end. The old summary and every original fingerprint
	// stay untouched; the new cycle's increments rejoin the record in
	// full and re-earn their own 30-day online window — the old cycle's
	// phase never absorbs them, and the summary gate re-arms for the new
	// cycle's own 210-day boundary.
	if !a.EndedAt.Equal(ended) {
		a.EndedAt = ended
		if a.Phase == "compacted" {
			a.Phase = "compressed"
		}
		a.Summarized = false
	}
	changed := false
	reclaim := []string{}
	segBodies := map[string]string{}
	fullBodies := map[string]p.Event{}
	// Phase one — read and judge everything, write and delete nothing:
	// one bad source or one conflicting ID aborts the round with the
	// record untouched.
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(online, name))
		if err != nil {
			return false, err
		}
		var e p.Event
		if err = json.Unmarshal(b, &e); err != nil {
			return false, err
		}
		// Scope and identity are checked before the archive's prints are
		// consulted at all: a wrong-scope or unnamed file is never
		// reclaimable residue, and never joins the archive.
		if e.Project != project || e.Issue != issue || e.ID == "" || !onlineNameMatches(name, e.ID) {
			return false, fmt.Errorf("online event %s out of the issue scope", e.ID)
		}
		if fp, ok := a.Prints[e.ID]; ok {
			if fp != eventFingerprint(e) {
				return false, fmt.Errorf("event ID conflict: %s", e.ID)
			}
			// The archive already carries this exact event: the online
			// copy is a reclaimable residue, not new data.
			reclaim = append(reclaim, name)
			continue
		}
		// Permanently kept originals (#636): a body at or above
		// segBodyMin moves into the issue's segment store. The fingerprint
		// is taken from the full authored event before the body leaves,
		// and the archived record keeps an empty body the segments
		// reattach on every read — the query result stays byte-identical.
		full := e
		if len(e.Text) >= segBodyMin {
			segBodies[e.ID] = e.Text
			e.Text = ""
		}
		fullBodies[e.ID] = full
		a.Prints[e.ID] = eventFingerprint(full)
		// Every increment joins the archive in full: the old compacted
		// phase never deletes new data, and the new cycle's details are
		// permanent originals, not a reduced evidence set.
		a.Events = append(a.Events, e)
		reclaim = append(reclaim, name)
		changed = true
	}
	// Phase two — persist first: segments are written and verified
	// before the header that references them, the staged header is fully
	// verified before the rename, and the sources are only reclaimed
	// after the rename, so any failure leaves every source complete.
	if changed {
		if err = s.appendSegments(s.segDir(project, issue), segScopeIssue, segBodies, a); err != nil {
			return false, err
		}
		if err = s.saveArchive(s.iaDir(project, issue), *a); err != nil {
			return false, err
		}
	}
	for _, name := range reclaim {
		if err = os.Remove(filepath.Join(online, name)); err != nil && !os.IsNotExist(err) {
			return false, err
		}
	}
	if changed || len(reclaim) > 0 {
		s.indexArchiveIssueLocked(project, issue, *a, fullBodies)
	}
	return changed, nil
}

// compactPhase writes the issue's rebuildable delivery summary: the goal
// (the issue title and body from the delivered decision, never the
// runner's start text), results, approvals, commits, decisions, artifact
// references and the #589 model_in/model_out collaboration metadata. It
// deletes and strips nothing (#636): every detail event and body is the
// permanent original. The decision is read by the caller before
// any archive lock is taken — no Git read ever holds the global archive
// lock. One system-authored summary event — its own ID, never an
// approval object — carries the delivered goal, result, evidence, review
// and PR facts in a form the plain log query and export retrieve. The
// same single archive file is rewritten in place, so no pack, index and
// summary can disagree.
func (s *Server) compactPhase(pr p.Project, d decision, m endMark, a *issueArchive) error {
	fullBodies := map[string]p.Event{}
	if d.Delivery == nil {
		return fmt.Errorf("compaction summary: no delivered decision")
	}
	retained := a.Events[:0:0]
	retained = append(retained, a.Events...)
	a.Events = retained
	// #636: compaction no longer deletes or strips anything. The record
	// above is the permanent original; the summary event below is a
	// rebuildable abstract bound to its own delivery cycle, never a
	// replacement. The header stays "compressed": only the pre-#636
	// packages still carry the "compacted" name, and their reduced
	// record keeps reading as unknown, never guessed. The summary is
	// written once per delivery cycle; Summarized gates the sweep.
	a.Summarized = true
	if a.Goal == "" {
		a.Goal = d.Delivery.IssueTitle
	}
	id := hash("issue-summary", m.Project, m.Issue, m.EndedAt.UTC().Format(time.RFC3339Nano))
	if _, ok := a.Prints[id]; !ok {
		x := d.Delivery
		text := fmt.Sprintf("目标：%s\n%s\n结果：%s\n证据：%s\n评审：%s\nPR：%s head=%s base=%s",
			x.IssueTitle, x.IssueBody, x.Summary, x.Evidence, x.Review.Decision, x.PR.URL, x.PR.Head, x.PR.Base)
		e := p.Event{ID: id, Project: m.Project, Issue: m.Issue, Agent: "team", Role: "system", Kind: "summary", Time: m.EndedAt.UTC().Format(time.RFC3339Nano), Text: text}
		a.Events = append(a.Events, e)
		a.Prints[id] = eventFingerprint(e)
		fullBodies[id] = e
	}
	if err := s.saveArchive(s.iaDir(m.Project, m.Issue), *a); err != nil {
		return err
	}
	s.indexArchiveIssueLocked(m.Project, m.Issue, *a, fullBodies)
	return nil
}

// archiveIssue runs the phases for one ended issue. No external host or
// Git read ever holds the archive-wide lock or a project lock: the
// decision and the disk mark are read and re-verified under a TryLock (a
// busy project is simply skipped this round), the bounded host read runs
// with no lock at all, and the decision and mark are re-checked once
// more after it before anything is reclaimed. A failed Git read of the
// decision keeps the mark — only a record that really reads as active,
// pending, waiting, holding, partially delivered or unmerged withdraws
// it. A legacy mark without a time is confirmed once, stamped with the
// trusted now and returns on the spot; the clock never derives from an
// mtime. An issue archived with no online increments that is not yet due
// for compaction, or already summarized for its cycle with no increments,
// skips the expensive host confirmation entirely.
func (s *Server) archiveIssue(ctx context.Context, m endMark) {
	pr, hosted := s.projects[m.Project]
	if !hosted {
		return
	}
	if err := os.MkdirAll(s.iaDir(m.Project, m.Issue), 0700); err != nil {
		s.issueArchNote("prepare "+m.Project+"#"+m.Issue, err)
		return
	}
	// A lease on this issue means it is active again, whatever the mark
	// says.
	s.leases.Lock()
	for _, l := range s.active {
		if l.Job.Project.Name == m.Project && l.Job.Issue.ID == m.Issue {
			s.leases.Unlock()
			return
		}
	}
	s.leases.Unlock()

	unlock := s.pl(m.Project)
	if !unlock.TryLock() {
		// Busy project: this round skips it; the next sweep re-reads.
		return
	}
	if m.EndedAt.IsZero() {
		// Legacy mark without a time: the first trusted confirmation —
		// the decision really closed and merged — stamps it and returns;
		// the full online window starts from the stamp.
		d, err := readDecision(ctx, pr, m.Issue)
		if err == nil && terminalDecision(d) {
			cur, ok := s.readIssueEnd(m.Project, m.Issue)
			if ok && cur.EndedAt.IsZero() {
				s.markIssueEnd(m.Project, m.Issue, s.now().UTC())
			}
		}
		unlock.Unlock()
		return
	}
	due := !s.now().Before(m.EndedAt.Add(issueOnlineWindow))
	compactDue := !s.now().Before(m.EndedAt.Add(issueOnlineWindow + issueArchiveKeep))
	if !due {
		unlock.Unlock()
		return
	}
	// The mark is re-read from the same disk path under the project lock
	// and must still match what the sweep saw, or the round stops.
	cur, ok := s.readIssueEnd(m.Project, m.Issue)
	if !ok || !cur.EndedAt.Equal(m.EndedAt) {
		unlock.Unlock()
		return
	}
	// The decision is the authority on terminal state. A Git read
	// failure keeps the mark for the next round; a record that really
	// reads as active, pending, waiting, holding or partially delivered
	// withdraws it.
	d, err := readDecision(ctx, pr, m.Issue)
	if err != nil {
		unlock.Unlock()
		s.issueArchNote("decision "+m.Project+"#"+m.Issue, err)
		return
	}
	if !terminalDecision(d) {
		unlock.Unlock()
		s.clearIssueEnd(m.Project, m.Issue)
		return
	}
	// Nothing to do: an archived issue with no online increments that is
	// not due for compaction, or already summarized for its cycle, is
	// skipped before any host call.
	a, have, err := loadArchive(filepath.Join(s.iaDir(m.Project, m.Issue), issueArchiveFile))
	if err != nil {
		unlock.Unlock()
		s.issueArchNote(m.Project+"#"+m.Issue, err)
		return
	}
	// The cheap skip is derived from the already-read self-contained
	// archive, the decision's formal references and the end mark's time:
	// a read error conservatively wakes the sweep instead of skipping.
	refState, refErr := s.collectArtifactRefState(m.Project, m.Issue, &a, &d)
	if refErr == nil && have && a.EndedAt.Equal(m.EndedAt) && onlineEventCountDir(s.logdir(m.Project, m.Issue)) == 0 && (a.Summarized || !compactDue) && !s.artifactWorkPossibleState(m, refState) {
		unlock.Unlock()
		return
	}
	unlock.Unlock()

	// Before reclaiming anything, one bounded host read catches an
	// external reopen — with no project or archive lock held, so a slow
	// host never stalls any other project or flow.
	{
		hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		fresh, e := s.hosts[m.Project].Get(hctx, m.Issue)
		cancel()
		if e != nil {
			s.issueArchNote("verify "+m.Project+"#"+m.Issue, e)
			return
		}
		if !fresh.Closed {
			// Externally reopened: withdraw the mark, keep everything.
			s.clearIssueEnd(m.Project, m.Issue)
			return
		}
	}
	// The external read may have taken a while: re-verify the decision
	// and the disk mark under the project lock, and hold that lock from
	// here to the end of the reclaim, so a fresh claim can never interleave
	// with a half-reclaimed record.
	if !unlock.TryLock() {
		return
	}
	cur, ok = s.readIssueEnd(m.Project, m.Issue)
	if !ok || !cur.EndedAt.Equal(m.EndedAt) {
		unlock.Unlock()
		return
	}
	d, err = readDecision(ctx, pr, m.Issue)
	if err != nil || !terminalDecision(d) {
		unlock.Unlock()
		if err != nil {
			s.issueArchNote("decision "+m.Project+"#"+m.Issue, err)
		}
		return
	}
	// The archive is re-read fresh under the project lock: the earlier
	// load only justified the cheap skip and may be stale by now.
	a, have, err = loadArchive(filepath.Join(s.iaDir(m.Project, m.Issue), issueArchiveFile))
	if err != nil {
		unlock.Unlock()
		s.issueArchNote(m.Project+"#"+m.Issue, err)
		return
	}
	if !have {
		a = issueArchive{Project: m.Project, Issue: m.Issue, EndedAt: m.EndedAt, Phase: "compressed", Prints: map[string]string{}}
	}
	// Packing, compaction and artifact reclaim are local, bounded file
	// work under the archive lock only — serialized with queries, replays
	// and audits. No Git read happens here: compactPhase receives the
	// decision already read above.
	s.archive.Lock()
	changed, err := s.packOnline(m.Project, m.Issue, s.logdir(m.Project, m.Issue), m.EndedAt, &a)
	if err == nil && compactDue && (changed || !a.Summarized) {
		err = s.compactPhase(pr, d, m, &a)
	}
	if err == nil && !s.now().Before(m.EndedAt.Add(artifactTempKeep)) {
		err = s.reclaimArtifacts(ctx, m, &a, &d)
	}
	s.archive.Unlock()
	unlock.Unlock()
	if err != nil {
		s.issueArchNote(m.Project+"#"+m.Issue, err)
	}
}

// terminalDecision is the closed record the delivery chain writes only
// after the merge, the closure and the decision save have all verified:
// merged, nothing pending, no armed wait, no open proposal, no hold, no
// partial delivery.
func terminalDecision(d decision) bool {
	return d.Hold == "closed" && d.Delivery != nil && d.Delivery.PR.Merged &&
		d.Delivery.Pending == "" && d.Wait == nil && d.Proposal == nil && d.Partial == ""
}

// onlineEventCountDir counts a directory's online event files: zero
// means no increments await packing. A read error counts as present, so
// a failing directory never enables the cheap skip.
func onlineEventCountDir(dir string) int {
	files, err := os.ReadDir(dir)
	if err != nil {
		return 1
	}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			n++
		}
	}
	return n
}

// sweepIssueArchives runs one maintenance round over the due end marks.
// Driven only by real marks, so it never scans issues that did not end.
// Due issues are grouped by project and each project is processed by one
// goroutine, sequentially inside the project — a project never races
// itself — with a bounded number of projects in flight, so one slow host
// never spawns unbounded concurrency nor stalls other projects' records.
func (s *Server) sweepIssueArchives(ctx context.Context) {
	files, err := os.ReadDir(filepath.Join(s.root, "ends"))
	if err != nil {
		if !os.IsNotExist(err) {
			s.issueArchNote("ends", err)
		}
		return
	}
	now := s.now()
	byProject := map[string][]endMark{}
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.root, "ends", f.Name()))
		if err != nil {
			s.issueArchNote("end mark", err)
			continue
		}
		var m endMark
		if err = json.Unmarshal(b, &m); err != nil {
			s.issueArchNote("end mark", err)
			continue
		}
		// A timed mark is due past the online window; a legacy mark
		// without a time is always due for its first confirmation.
		if !m.EndedAt.IsZero() && now.Before(m.EndedAt.Add(issueOnlineWindow)) {
			continue
		}
		byProject[m.Project] = append(byProject[m.Project], m)
	}
	const sweepProjectsInFlight = 4
	emitted := make(chan string, len(byProject))
	for proj := range byProject {
		emitted <- proj
	}
	close(emitted)
	var wg sync.WaitGroup
	for i := 0; i < sweepProjectsInFlight; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for proj := range emitted {
				for _, m := range byProject[proj] {
					if ctx.Err() != nil {
						return
					}
					s.archiveIssue(ctx, m)
				}
			}
		}()
	}
	wg.Wait()
}

// importLegacyEnds runs once at the first maintenance startup for
// genuinely old deployments whose issue events predate the end marks:
// every hosted project's closed, merged decisions that hold no active
// lease, no existing mark and no existing archive are confirmed against
// the host once and stamped with today's trusted time — never a
// directory age. It never runs again on the hourly ticks, and any issue
// it cannot confirm stays unmarked, which only keeps it protected.
func (s *Server) importLegacyEnds(ctx context.Context) {
	pending := make([]string, 0, len(s.projects))
	for name := range s.projects {
		pending = append(pending, name)
	}
	// The import runs once, but a project whose lock is busy at its first
	// pass is retried instead of missed for good; the retry never blocks
	// another project and gives up bounded, which only keeps the issue
	// protected.
	const busyRetryRounds = 250
	for round := 0; len(pending) > 0 && round < busyRetryRounds; round++ {
		if round > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		var busy []string
		for _, name := range pending {
			if ctx.Err() != nil {
				return
			}
			pr := s.projects[name]
			unlock := s.pl(name)
			if !unlock.TryLock() {
				busy = append(busy, name)
				continue
			}
			records, err := scanDecisions(ctx, pr, "legacy import")
			unlock.Unlock()
			if err != nil {
				s.issueArchNote("legacy import "+name, err)
				continue
			}
			for _, d := range records {
				if ctx.Err() != nil {
					return
				}
				if !terminalDecision(d) || d.Delivery.Issue == "" {
					continue
				}
				issue := d.Delivery.Issue
				if _, ok := s.readIssueEnd(name, issue); ok {
					continue
				}
				if _, have, err := loadArchive(filepath.Join(s.iaDir(name, issue), issueArchiveFile)); err != nil || have {
					if err != nil {
						s.issueArchNote("legacy import "+name+"#"+issue, err)
					}
					continue
				}
				s.leases.Lock()
				active := false
				for _, l := range s.active {
					if l.Job.Project.Name == name && l.Job.Issue.ID == issue {
						active = true
					}
				}
				s.leases.Unlock()
				if active {
					continue
				}
				// Unknown history costs no host read: only an issue with
				// an actual local archival record — online events, an
				// archive or managed artifacts — is confirmed against
				// the host.
				if !s.legacyLocalRecord(name, issue) {
					continue
				}
				// The host still reports the issue closed — with no lock
				// held.
				hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				fresh, e := s.hosts[name].Get(hctx, issue)
				cancel()
				if e != nil || !fresh.Closed {
					if e != nil {
						s.issueArchNote("legacy import "+name+"#"+issue, e)
					}
					continue
				}
				// The mark may have appeared while the host was read; only
				// a still-absent mark is stamped, under a fresh project
				// lock.
				if !unlock.TryLock() {
					continue
				}
				if _, ok := s.readIssueEnd(name, issue); !ok {
					s.markIssueEnd(name, issue, s.now().UTC())
				}
				unlock.Unlock()
			}
		}
		pending = busy
	}
}

// legacyLocalRecord reports whether the ended issue holds any local
// archival record: online event JSON, a per-issue archive or managed
// artifact content under its own hash directory. A missing directory is
// no record; only an unreadable one counts conservatively.
func (s *Server) legacyLocalRecord(project, issue string) bool {
	ents, err := os.ReadDir(s.logdir(project, issue))
	if err != nil && !os.IsNotExist(err) {
		return true
	}
	for _, f := range ents {
		if strings.HasSuffix(f.Name(), ".json") {
			return true
		}
	}
	if _, err := os.Stat(filepath.Join(s.iaDir(project, issue), issueArchiveFile)); err == nil {
		return true
	}
	if ents, err := os.ReadDir(s.artifactDir(project, issue)); err == nil && len(ents) > 0 {
		return true
	}
	return false
}

// MaintainIssueArchives runs the archival maintenance on the server's own
// lifecycle: one sweep at startup and then hourly, until ctx ends. It
// never depends on a human click or a fresh log, never blocks a claim
// (the sweep only ever takes project locks briefly and one bounded host
// read per due issue) and never leaks a goroutine.
func (s *Server) MaintainIssueArchives(ctx context.Context) {
	s.importLegacyEnds(ctx)
	s.sweepIssueArchives(ctx)
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.sweepIssueArchives(ctx)
		}
	}
}

// lookupArchived answers a replay against the archive: the same authored
// event is a dedupe and the same ID with different authored content is a
// conflict. Neither verdict writes anything — the replay itself is the
// record, and no unbounded duplicate or conflict evidence grows.
func (s *Server) lookupArchived(dir, id string, e p.Event) (dedup bool, err error) {
	a, ok, err := loadArchive(filepath.Join(dir, issueArchiveFile))
	if err != nil || !ok {
		return false, err
	}
	fp, ok := a.Prints[id]
	if !ok {
		return false, nil
	}
	if fp == eventFingerprint(e) {
		return true, nil
	}
	return false, fmt.Errorf("event ID conflict")
}

// IssueArchiveStatus is the reusable state view for the console and the
// results round: phase is "" while the issue is active or protected,
// "online" inside the 30-day window and "compressed" afterwards — the
// phase a #636 record keeps for good, summary included. "compacted"
// names only a pre-#636 reduced package still carried as such.
// "corrupt" reports a damaged archive that conservatively stopped the
// sweep.
func (s *Server) IssueArchiveStatus(project, issue string) IssueArchiveStatus {
	st := IssueArchiveStatus{}
	m, ok := s.readIssueEnd(project, issue)
	if !ok {
		return st
	}
	st.EndedAt = m.EndedAt
	a, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		st.Phase = "corrupt"
		return st
	}
	if have && (a.Project != project || a.Issue != issue) {
		st.Phase = "corrupt"
		return st
	}
	if have {
		st.Archived = len(a.Events)
		st.Phase = a.Phase
		// A re-delivered issue has opened a new cycle the archive has not
		// packed yet: the shown phase follows the new cycle's own window,
		// never the old record's stale phase.
		if !a.EndedAt.IsZero() && !a.EndedAt.Equal(m.EndedAt) {
			if s.now().Before(m.EndedAt.Add(issueOnlineWindow)) {
				st.Phase = "online"
			} else {
				st.Phase = "compressed"
			}
		}
		return st
	}
	if m.EndedAt.IsZero() || s.now().Before(m.EndedAt.Add(issueOnlineWindow)) {
		st.Phase = "online"
	} else {
		st.Phase = "compressed"
	}
	return st
}

type IssueArchiveStatus struct {
	Phase    string
	EndedAt  time.Time
	Archived int
}
