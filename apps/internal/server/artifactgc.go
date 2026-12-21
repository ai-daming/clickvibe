package server

// #599 artifact retention. Every archived output lives under its content
// digest in the issue's artifact directory; the digest's category comes
// only from the managed relative path an artifact event recorded — never
// from an extension, a file mtime or a missing reference. Members publish
// temporary material under temporary/, tests/ or screenshots/ (kept 30
// days past the issue's confirmed end) and formal acceptance or delivery
// material under acceptance/ or delivery/ (kept 180 days). Anything
// without such a managed path — every legacy top-level file, every
// unreferenced file — is conservatively kept forever. A digest referenced
// by several paths follows the longest retention among its references,
// so one expired screenshot reference can never reclaim a delivery's
// content of the same digest. Important results can be marked for
// explicit long-term keep through the authenticated keep action.
//
// Reclaim order is verify-first: a formal artifact is compressed, the
// compressed copy is atomically staged and read back — full decompression
// with a digest match — before the original is removed; a temporary
// artifact is read back and digest-verified in place before its tombstone
// and removal. Team writers hold the directory's shared reflock while a
// digest rename is protected by a pending flag bound to that publish's
// identity — digest, relative path, session marker and the pre-allocated
// event ID — and the Server removes that flag only once the artifact
// event itself is durably archived, so a runner crash between rename and
// log leaves the output protected, and a late replay can never clear
// another round's or another team's protection. Expired temporaries
// answer 410 Gone, compressed formals keep downloading as their
// decompressed content, and a corrupt archive is a distinct diagnostic —
// never silently served as another category.

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	// artifactTempKeep: temporary screenshots and test outputs are kept
	// this long past the issue's confirmed end.
	artifactTempKeep = 30 * 24 * time.Hour
	// artifactFormalKeep: formal acceptance and delivery material is kept
	// this long past the issue's confirmed end.
	artifactFormalKeep = 180 * 24 * time.Hour
	// artifactFormalCompress: formal material is compressed at this point
	// past the confirmed end but stays downloadable until its full
	// retention ends — compression never shortens a formal artifact's
	// life, and expiry never means a compressed-only forever.
	artifactFormalCompress = artifactTempKeep

	artifactReflock  = ".reflock"
	artifactPending  = ".pending"
	artifactKeeps    = "keeps"
	artifactArchive  = "archive"
	artifactExpired  = "expired"
	artifactTmpGzExt = ".gz"
)

// artifactTempCategories are the managed relative-path roots of temporary
// material; artifactFormalCategories the formal ones. The first path
// segment decides — nothing else ever guesses a category.
var (
	artifactTempCategories   = map[string]bool{"temporary": true, "tests": true, "screenshots": true}
	artifactFormalCategories = map[string]bool{"acceptance": true, "delivery": true}
)

// reflockPath is the shared, same-host serialization point between the
// Team's digest renames plus pending flags and the Server's reference
// re-check and reclaim commits.
func reflockPath(adir string) string { return filepath.Join(adir, artifactReflock) }

// managedSubdir reports whether a directory directly under the issue's
// artifact directory is a real directory — never a symlink or a special
// file — so no pending, keep, archive or expired operation ever follows
// a planted link out of the managed archive.
func managedSubdir(adir, name string) bool {
	info, err := os.Lstat(filepath.Join(adir, name))
	return err == nil && info.Mode().IsDir()
}

// ensureManagedDirUnder creates path (directly or nested under the
// already-verified base) and verifies every component from base down is
// a real directory, never a symlink or a special file. Any component
// that is not one refuses the operation: originals stay exactly where
// they are, and nothing is ever created or renamed behind a link.
func ensureManagedDirUnder(base, path string) error {
	if info, err := os.Lstat(base); err != nil || !info.Mode().IsDir() {
		if err == nil {
			err = fmt.Errorf("archive base is not a managed directory")
		}
		return err
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	cur := base
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		if err := os.MkdirAll(cur, 0o700); err != nil {
			return err
		}
		info, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if !info.Mode().IsDir() {
			return fmt.Errorf("archive directory is not a managed directory")
		}
	}
	return nil
}

// holdReflock takes the directory's exclusive reflock; blocking, because
// every holder finishes a short, bounded critical section. The lock file
// itself is never followed through a link: a planted symlink or FIFO
// refuses the lock — and with it every reclaim — instead of being
// taken over.
func holdReflock(adir string) (*os.File, error) {
	if err := ensureManagedDirUnder(filepath.Dir(adir), adir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(reflockPath(adir), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("reflock is not a regular file")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// pendingName names a pending flag after everything that binds one actual
// publish — digest, relative path, session marker and pre-allocated event
// ID — the same scheme the Team writer and the Server both derive.
func pendingName(digest, rel, session, evID string) string {
	return p.ArtifactPendingName(digest, rel, session, evID)
}

// artifactPendingFlag records, under the reflock, that this publish's
// rename is not yet covered by a durably archived event.
func artifactPendingFlag(adir, digest, rel, session, evID string) error {
	unlock, err := holdReflock(adir)
	if err != nil {
		return err
	}
	defer unlock.Close()
	pdir := filepath.Join(adir, artifactPending)
	if err := ensureManagedDirUnder(adir, pdir); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(pdir, pendingName(digest, rel, session, evID)), nil, 0o600)
}

// clearArtifactPending lifts one confirmed publish's pending protection —
// exactly its digest, path, session and event ID, never a merely similar
// publish. The locked variant is for callers already holding the reflock.
func clearArtifactPending(adir, digest, rel, session, evID string) error {
	unlock, err := holdReflock(adir)
	if err != nil {
		return err
	}
	defer unlock.Close()
	if err := os.Remove(filepath.Join(adir, artifactPending, pendingName(digest, rel, session, evID))); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// hasArtifactPendingLocked reports, under an already-held reflock, whether
// any pending flag of this digest still awaits its durable event —
// whichever path or publish it was written under, including one no logged
// event mentions yet.
func hasArtifactPendingLocked(adir, digest string) (bool, error) {
	if !managedSubdir(adir, artifactPending) {
		// A missing pending directory holds no flag; a directory that is
		// a link or a special file is unreadable protection — a damaged
		// marker is never "unmarked".
		if _, err := os.Lstat(filepath.Join(adir, artifactPending)); os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("pending directory is not a managed directory")
	}
	files, err := os.ReadDir(filepath.Join(adir, artifactPending))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	prefix := digest + "-"
	for _, f := range files {
		if strings.HasPrefix(f.Name(), prefix) {
			return true, nil
		}
	}
	return false, nil
}

// hasArtifactPending is the locked form for callers that hold no reflock
// yet.
func hasArtifactPending(adir, digest string) (bool, error) {
	unlock, err := holdReflock(adir)
	if err != nil {
		return false, err
	}
	defer unlock.Close()
	return hasArtifactPendingLocked(adir, digest)
}

// hasArtifactPendingName is the locked form that checks exactly one
// publish's identity-bound flag.
func hasArtifactPendingName(adir, digest, rel, session, evID string) (bool, error) {
	unlock, err := holdReflock(adir)
	if err != nil {
		return false, err
	}
	defer unlock.Close()
	_, err = os.Lstat(filepath.Join(adir, artifactPending, pendingName(digest, rel, session, evID)))
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// Pin errors: an expired artifact is gone, a damaged one is a distinct
// failure — the console and the connector map each to its own status.
var (
	ErrArtifactGone    = p.ErrArtifactGone
	ErrArtifactCorrupt = p.ErrArtifactCorrupt
)

// PinArtifact marks one digest for explicit long-term keep. Ownership is
// verified against the persisted artifact references of exactly this
// issue — a digest nothing published here is never marked. An expired
// digest is refused as gone and a damaged archive as corrupt, each with
// its own sentinel the caller maps to a distinct status. Idempotent: a
// digest already pinned is confirmed without rewriting the record.
func (s *Server) PinArtifact(project, issue, digest string) error {
	if _, hosted := s.projects[project]; !hosted {
		return os.ErrNotExist
	}
	adir := s.artifactDir(project, issue)
	// One lock order — the archive lock, then this issue's reflock —
	// covers the whole decision: reference ownership, content state,
	// verification and the keep write all commit under the same lock a
	// concurrent reclaim or Team rename must respect, so a pin can never
	// race a reclaim into a torn state.
	s.archive.Lock()
	defer s.archive.Unlock()
	unlock, err := holdReflock(adir)
	if err != nil {
		return err
	}
	defer unlock.Close()
	rels, err := s.artifactRefsOf(project, issue, digest)
	if err != nil {
		return err
	}
	if len(rels) == 0 {
		return os.ErrNotExist
	}
	switch st := s.artifactStatus(project, issue, digest); st {
	case "expired":
		return ErrArtifactGone
	case "corrupt":
		return ErrArtifactCorrupt
	case "missing":
		return os.ErrNotExist
	case "compressed":
		if err := verifyCompressedArtifact(adir, digest); err != nil {
			return err
		}
	}
	kdir := filepath.Join(adir, artifactKeeps)
	path := filepath.Join(kdir, digest)
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		return nil
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := ensureManagedDirUnder(adir, kdir); err != nil {
		return err
	}
	return s.atomicWrite(path, keepRecord{Digest: digest, At: s.now().UTC()})
}

// keepRecord is the persisted explicit long-term keep decision.
type keepRecord struct {
	Digest string    `json:"digest"`
	At     time.Time `json:"at"`
}

// artifactKept reports the explicit long-term keep marker: only a
// regular marker file counts — a planted link or FIFO is never a keep
// decision. A marker that cannot be read — an unreadable or linked
// keeps directory — conservatively counts as kept: a damaged marker is
// never "unmarked".
func artifactKept(adir, digest string) bool {
	if _, err := os.Lstat(filepath.Join(adir, artifactKeeps)); err == nil && !managedSubdir(adir, artifactKeeps) {
		return true
	}
	info, err := os.Lstat(filepath.Join(adir, artifactKeeps, digest))
	if err != nil {
		return !os.IsNotExist(err)
	}
	return info.Mode().IsRegular()
}

// artifactExpiredRecord is the tombstone an expired temporary leaves:
// its content is gone, and the download answers 410 with this bounded
// fact instead of a bare 404.
type artifactExpiredRecord struct {
	Digest   string    `json:"digest"`
	Category string    `json:"category"`
	At       time.Time `json:"at"`
}

// artifactExpiredTombstone reads one digest's expired tombstone. Only
// a valid record — a regular file, well-formed JSON naming exactly this
// digest with a non-empty time — counts as expired. A corrupt,
// unreadable or foreign marker is never "expired": it is a distinct
// failure that conservatively protects whatever remains.
func artifactExpiredTombstone(adir, digest string) (artifactExpiredRecord, bool, error) {
	path := filepath.Join(adir, artifactExpired, digest)
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return artifactExpiredRecord{}, false, nil
		}
		return artifactExpiredRecord{}, false, err
	}
	if !info.Mode().IsRegular() {
		return artifactExpiredRecord{}, false, fmt.Errorf("expired marker is not a regular file")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return artifactExpiredRecord{}, false, err
	}
	var rec artifactExpiredRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return artifactExpiredRecord{}, false, err
	}
	if rec.Digest != digest || rec.At.IsZero() {
		return artifactExpiredRecord{}, false, fmt.Errorf("expired marker does not name this digest or carries no time")
	}
	return rec, true, nil
}

// artifactStatus is the per-artifact state the console shows: keep,
// online, compressed, expired, corrupt or missing. A compressed entry
// that is not a regular file is corrupt — never silently another state.
// No read follows a link or opens a FIFO: every object is checked with
// Lstat or opened without following its final symlink.
func (s *Server) artifactStatus(project, issue, digest string) string {
	adir := s.artifactDir(project, issue)
	if artifactKept(adir, digest) {
		return "keep"
	}
	return artifactContentStatus(adir, digest)
}

// artifactContentStatus reports one digest's content state alone —
// online, compressed, corrupt, expired or missing — ignoring any
// explicit long-term keep marker, so the keep decision can never hide
// what physically holds on disk.
func artifactContentStatus(adir, digest string) string {
	if info, err := os.Lstat(filepath.Join(adir, digest)); err == nil && info.Mode().IsRegular() {
		return "online"
	}
	// A directory that is a link or a special file is a damaged archive:
	// never read through it, never call it another state.
	if _, err := os.Lstat(filepath.Join(adir, artifactArchive)); err == nil && !managedSubdir(adir, artifactArchive) {
		return "corrupt"
	}
	if _, err := os.Lstat(filepath.Join(adir, artifactExpired)); err == nil && !managedSubdir(adir, artifactExpired) {
		return "corrupt"
	}
	gzPath := filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)
	if info, err := os.Lstat(gzPath); err == nil {
		if !info.Mode().IsRegular() {
			return "corrupt"
		}
		// A cheap header check distinguishes a damaged entry in the
		// listing — never silently downloadable; the download and the pin
		// still verify the whole stream. A symlinked entry refuses to
		// open and is corrupt, never followed.
		f, _, err := openRegularNoFollow(gzPath)
		if err != nil {
			return "corrupt"
		}
		var magic [2]byte
		_, err = io.ReadFull(f, magic[:])
		f.Close()
		if err != nil || magic[0] != 0x1f || magic[1] != 0x8b {
			return "corrupt"
		}
		return "compressed"
	}
	if _, ok, err := artifactExpiredTombstone(adir, digest); err == nil && ok {
		return "expired"
	}
	if _, _, err := artifactExpiredTombstone(adir, digest); err != nil {
		// A corrupt or unreadable marker is conservatively a damaged
		// archive — never silently "missing" while it protects content.
		if info, lerr := os.Lstat(filepath.Join(adir, artifactExpired, digest)); lerr == nil && info.Mode().IsRegular() {
			return "corrupt"
		}
	}
	return "missing"
}

// artifactDisplayStatus maps the internal state to the artifact_status
// value the console shows: a kept artifact is still whatever its content
// state is, and a compressed one is archived — still downloadable.
func artifactDisplayStatus(st string) string {
	switch st {
	case "keep", "online":
		return "online"
	case "compressed":
		return "archived"
	default:
		return st
	}
}

// artifactProjection is the one projection the log query and the
// collaboration view share: the display status is the digest's real
// content state — a pinned compressed artifact stays "archived" — while
// the pinned flag carries only the explicit long-term keep decision.
func artifactProjection(adir, digest string) (string, bool) {
	return artifactDisplayStatus(artifactContentStatus(adir, digest)), artifactKept(adir, digest)
}

// artifactProjectionOf is the Server-bound form the collaboration view
// receives.
func (s *Server) artifactProjectionOf(project, issue, digest string) (string, bool) {
	return artifactProjection(s.artifactDir(project, issue), digest)
}

// artifactDigest reports whether to is a genuine lowercase 64-hex
// content digest — the only string that may enter a pending-flag name
// or any archive metadata path.
func artifactDigest(to string) bool {
	if len(to) != 64 {
		return false
	}
	for _, c := range to {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// artifactCategory classifies one recorded relative path. The second
// return is the retention from the issue's confirmed end; an empty
// category means no managed classification — always conservative keep.
func artifactCategory(rel string) (string, time.Duration) {
	first := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
	if artifactTempCategories[first] {
		return first, artifactTempKeep
	}
	if artifactFormalCategories[first] {
		return first, artifactFormalKeep
	}
	return "", 0
}

// artifactRefs collects every persisted artifact reference of one issue —
// archived and still-online events alike — mapping each digest to its
// recorded relative paths. A malformed online artifact event is an error:
// a half-written reference must never enable a reclaim.
func (s *Server) artifactRefs(project, issue string, a *issueArchive) (map[string][]string, error) {
	refs := map[string][]string{}
	add := func(e p.Event) error {
		if e.Kind != "artifact" {
			return nil
		}
		if len(e.To) != 64 || e.Text == "" {
			return fmt.Errorf("artifact event %s has no digest or path", e.ID)
		}
		if _, err := hex.DecodeString(e.To); err != nil {
			return fmt.Errorf("artifact event %s has a malformed digest", e.ID)
		}
		for _, r := range refs[e.To] {
			if r == filepath.ToSlash(e.Text) {
				return nil
			}
		}
		refs[e.To] = append(refs[e.To], filepath.ToSlash(e.Text))
		return nil
	}
	for _, e := range a.Events {
		if err := add(e); err != nil {
			return nil, err
		}
	}
	dir := s.logdir(project, issue)
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return refs, nil
	}
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			return nil, err
		}
		var e p.Event
		if err := json.Unmarshal(b, &e); err != nil {
			return nil, err
		}
		if err := add(e); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

// artifactRefsOf answers one digest's references for the keep action.
func (s *Server) artifactRefsOf(project, issue, digest string) ([]string, error) {
	a, _, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		return nil, err
	}
	refs, err := s.artifactRefs(project, issue, &a)
	if err != nil {
		return nil, err
	}
	return refs[digest], nil
}

// openRegularNoFollow opens one archive object without following its
// final symlink and without blocking on a FIFO, and insists on a regular
// file: a planted link or a special file is refused, so no read — serving,
// verification or reclaim — can be redirected outside the managed
// directory or hang on a pipe.
func openRegularNoFollow(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("not a regular file")
	}
	return f, info, nil
}

// artifactWorkPossible reports, from the already-read self-contained
// archive, the end mark's time and the delivered decision, whether any
// recorded digest still has a reachable retention transition — a
// compression due, an expiry due or a compressed formal at its full
// retention. It never scans the directory: an unmanaged, unknown or
// explicitly pinned digest is never a reason to wake the sweep or the
// host, and neither is a digest whose work is already done — a valid
// expired tombstone, or no operable copy left at all.
func (s *Server) artifactWorkPossible(m endMark, refs map[string][]string, d *decision) bool {
	now := s.now()
	adir := s.artifactDir(m.Project, m.Issue)
	formalExtra := confirmedFormalDigests(d)
	for digest, rels := range refs {
		if artifactKept(adir, digest) {
			continue
		}
		formal, retention, _ := artifactRefsRetention(rels)
		if formalExtra[digest] {
			formal = true
			retention = artifactFormalKeep
		}
		if retention == 0 {
			continue // unmanaged: conservatively kept, never work
		}
		if formal {
			// Expiry due at 180 days — but only while a usable copy still
			// exists: an already expired digest or one with no operable
			// copy left never wakes the sweep or the host again. Between
			// the 30-day compression and the 180-day expiry, work exists
			// only while the original is still there to compress; a local
			// Lstat, never a host read.
			if !now.Before(m.EndedAt.Add(artifactFormalKeep)) {
				switch artifactContentStatus(adir, digest) {
				case "expired", "missing", "corrupt":
					continue
				}
				return true
			}
			if !now.Before(m.EndedAt.Add(artifactFormalCompress)) {
				if _, err := os.Lstat(filepath.Join(adir, digest)); err == nil {
					return true
				}
			}
			continue
		}
		if !now.Before(m.EndedAt.Add(retention)) {
			// A temporary past its retention is work only while its verified
			// original is still there to reclaim: a valid tombstone or a
			// digest with nothing left never wakes the sweep.
			if artifactContentStatus(adir, digest) == "online" {
				return true
			}
			continue
		}
	}
	return false
}

// artifactRefsRetention returns the managed classification of one
// digest's references: whether any formal reference exists and the
// longest retention among them. A zero retention means no managed
// classification — always conservative keep, one unmanaged reference
// keeps the whole digest.
func artifactRefsRetention(rels []string) (formal bool, retention time.Duration, category string) {
	for _, rel := range rels {
		c, keep := artifactCategory(rel)
		if c == "" {
			return false, 0, ""
		}
		if keep > retention {
			retention, category = keep, c
		}
		if artifactFormalCategories[c] {
			formal = true
		}
	}
	return formal, retention, category
}

// confirmedFormalDigests collects the digests of confirmed review objects
// and the delivered round's review: any recorded, non-invite, non-reset
// round's object digest, plus the delivered review's. These are formal
// references — they keep formal retention even when an artifact event
// also recorded them under a temporary path.
func confirmedFormalDigests(d *decision) map[string]bool {
	out := map[string]bool{}
	if d == nil {
		return out
	}
	add := func(r p.Review) {
		if len(r.ObjectDigest) != 64 {
			return
		}
		if _, err := hex.DecodeString(r.ObjectDigest); err == nil {
			out[r.ObjectDigest] = true
		}
	}
	for _, r := range d.Rounds {
		if r.Decision == p.DecisionInvite || r.Decision == p.DecisionReset {
			continue
		}
		add(r)
	}
	if d.Delivery != nil {
		add(d.Delivery.Review)
		// A delivery evidence that names an exact lowercase 64-hex digest
		// records that content as formal: the acceptance or delivery fact
		// the evidence carries outlives any temporary path it was also
		// published under.
		for _, tok := range strings.Fields(d.Delivery.Evidence) {
			if artifactDigest(tok) {
				out[tok] = true
			}
		}
	}
	return out
}

// reclaimArtifacts runs the retention sweep for one ended issue. The
// caller holds the project lock and the archive lock; the archived
// events are already packed, so the references are read once, judged in
// full, and only verified content is ever reclaimed. Per digest, the
// issue's reflock is held from the pending re-check through the verified
// commit — compression or removal — so a concurrent Team rename or pin
// can never interleave; every helper inside is lock-free, no lock is
// re-entered, and no network happens under the lock.
func (s *Server) reclaimArtifacts(ctx context.Context, m endMark, a *issueArchive, d *decision) error {
	adir := s.artifactDir(m.Project, m.Issue)
	refs, err := s.artifactRefs(m.Project, m.Issue, a)
	if err != nil {
		return err
	}
	formalExtra := confirmedFormalDigests(d)
	now := s.now()
	for digest, rels := range refs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if artifactKept(adir, digest) {
			continue
		}
		formal, retention, category := artifactRefsRetention(rels)
		if retention == 0 {
			continue
		}
		if formalExtra[digest] {
			formal = true
			// The elevated formal retention is only real when the reclaim
			// also names a formal category: a digest recorded only under a
			// temporary path would otherwise compress as formal and then
			// never expire its compressed copy under the temporary one.
			if !artifactFormalCategories[category] {
				category = "delivery"
			}
		}
		var action func() error
		if formal {
			if now.Before(m.EndedAt.Add(artifactFormalCompress)) {
				continue
			}
			if now.Before(m.EndedAt.Add(artifactFormalKeep)) {
				action = func() error { return s.compressOne(adir, digest) }
			} else {
				action = func() error {
					return s.reclaimOne(adir, filepath.Join(adir, digest), digest, category)
				}
			}
		} else if now.Before(m.EndedAt.Add(retention)) {
			continue
		} else {
			action = func() error {
				return s.reclaimOne(adir, filepath.Join(adir, digest), digest, category)
			}
		}
		// Hold this issue's reflock from the pending re-check through the
		// verified commit: the pending flags, the keep marker and the
		// digest files are judged and changed under one lock, the same
		// lock the Team's rename and the pin action hold.
		unlock, err := holdReflock(adir)
		if err != nil {
			return err
		}
		pending, err := hasArtifactPendingLocked(adir, digest)
		if err == nil && !pending && !artifactKept(adir, digest) {
			// The keep marker is re-checked under the same lock it is
			// written under: a pin that lands first always wins, a pin
			// that loses the race sees the reclaim's tombstone — never a
			// torn half-kept, half-reclaimed digest.
			err = action()
		}
		unlock.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// verifyCompressedArtifact fully verifies one compressed artifact: full
// decompression plus a digest match, streamed — nothing whole in memory.
func verifyCompressedArtifact(adir, digest string) error {
	if err := decompressArtifact(adir, digest, io.Discard); err != nil {
		return fmt.Errorf("%w: %s.gz: %v", ErrArtifactCorrupt, digest, Safe(err))
	}
	return nil
}

// decompressArtifact streams one compressed artifact's decompressed
// content into w, verifying the digest on the way.
func decompressArtifact(adir, digest string, w io.Writer) error {
	f, _, err := openRegularNoFollow(filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt))
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(w, h), gz)
	if err == nil {
		err = gz.Close()
	}
	if err == nil && fmt.Sprintf("%x", h.Sum(nil)) != digest {
		err = fmt.Errorf("content does not match its digest")
	}
	return err
}

// compressOne moves one still-retained formal artifact into its verified
// compressed form: the original is streamed through a gzip writer into
// the shared tempwrite staging — never whole in memory — the staged copy
// is read back with a full digest match, and only then is the original
// atomically replaced. A verified original always survives a failure.
func (s *Server) compressOne(adir, digest string) error {
	stage := filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)
	if _, err := os.Lstat(stage); err == nil {
		return nil // already compressed in an earlier round
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := ensureManagedDirUnder(adir, filepath.Join(adir, artifactArchive)); err != nil {
		return err
	}
	tmp := stage + ".new"
	if err := tempwrite.Save(tmp, filepath.Join(s.root, "tmp"), 0o600, func(w io.Writer) error {
		f, _, err := openRegularNoFollow(filepath.Join(adir, digest))
		if err != nil {
			return err
		}
		defer f.Close()
		gz := gzip.NewWriter(w)
		if _, err := io.Copy(gz, f); err != nil {
			return err
		}
		return gz.Close()
	}); err != nil {
		return err
	}
	// Read the staged copy back: full decompression plus a digest match.
	back, err := os.Open(tmp)
	if err != nil {
		return err
	}
	dec, err := gzip.NewReader(back)
	if err != nil {
		back.Close()
		os.Remove(tmp)
		return err
	}
	h := sha256.New()
	_, err = io.Copy(h, dec)
	if err == nil {
		err = dec.Close()
	}
	if err == nil {
		err = back.Close()
	}
	if err == nil && fmt.Sprintf("%x", h.Sum(nil)) != digest {
		err = fmt.Errorf("staged artifact copy does not match its digest")
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// The verified compressed copy is committed first; only then is the
	// verified original removed — the decompressed download serves from
	// the compressed copy from here on.
	if err := os.Rename(tmp, stage); err != nil {
		return err
	}
	orig, _, err := openRegularNoFollow(filepath.Join(adir, digest))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	h.Reset()
	_, err = io.Copy(h, orig)
	orig.Close()
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != digest {
		return fmt.Errorf("artifact %s content does not match its digest; kept", digest)
	}
	return os.Remove(filepath.Join(adir, digest))
}

// reclaimOne verifies first and reclaims only what verified. An expired
// formal artifact loses its compressed copy only after the same full
// read-back verification that once compressed it, and its tombstone is
// written before anything is removed, so a crash never falsely reports
// expiry; a temporary artifact is verified in place and tombstoned, so
// its download distinguishes expired from missing.
func (s *Server) reclaimOne(adir, src, digest, category string) error {
	f, _, err := openRegularNoFollow(src)
	if err != nil {
		if os.IsNotExist(err) {
			// Already reclaimed: only the compressed copy of a formal
			// artifact remains to expire.
			if artifactFormalCategories[category] {
				return s.expireCompressed(adir, digest, category)
			}
			return nil
		}
		return err
	}
	h := sha256.New()
	if category == "" || !artifactFormalCategories[category] {
		// Temporary: verify in place, tombstone, remove.
		if _, err = io.Copy(h, f); err != nil {
			f.Close()
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
		if fmt.Sprintf("%x", h.Sum(nil)) != digest {
			return fmt.Errorf("artifact %s content does not match its digest; kept", digest)
		}
		if err := ensureManagedDirUnder(adir, filepath.Join(adir, artifactExpired)); err != nil {
			return err
		}
		if err := s.atomicWrite(filepath.Join(adir, artifactExpired, digest), artifactExpiredRecord{Digest: digest, Category: category, At: s.now().UTC()}); err != nil {
			return err
		}
		return os.Remove(src)
	}
	// Formal at full retention: verify the compressed copy end to end
	// before anything is removed; if compression never happened, do it
	// now through the same verified path.
	if err = f.Close(); err != nil {
		return err
	}
	if err := s.compressOne(adir, digest); err != nil {
		return err
	}
	if err := s.expireCompressed(adir, digest, category); err != nil {
		return err
	}
	return os.Remove(src)
}

// expireCompressed writes the verified tombstone first and removes the
// compressed copy second — a download answered 410 is one whose content
// is genuinely gone. Expiry is never fabricated: it is recorded only from
// a verified compressed copy, or — when compression never happened — from
// an original read back and digest-verified in place; anything else is an
// error that keeps the digest and is diagnosed, never a false tombstone.
func (s *Server) expireCompressed(adir, digest, category string) error {
	gz := filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)
	if _, err := os.Lstat(gz); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		// No compressed copy: expiry needs a verified original, read
		// without following any link, or it is refused outright.
		f, _, err := openRegularNoFollow(filepath.Join(adir, digest))
		if err != nil {
			return fmt.Errorf("refusing to record expiry of %s: no verified compressed copy and no readable original: %v", digest, Safe(err))
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", h.Sum(nil)) != digest {
			return fmt.Errorf("artifact %s content does not match its digest; expiry refused", digest)
		}
	} else if err := verifyCompressedArtifact(adir, digest); err != nil {
		return err
	}
	if err := ensureManagedDirUnder(adir, filepath.Join(adir, artifactExpired)); err != nil {
		return err
	}
	if err := s.atomicWrite(filepath.Join(adir, artifactExpired, digest), artifactExpiredRecord{Digest: digest, Category: category, At: s.now().UTC()}); err != nil {
		return err
	}
	if err := os.Remove(gz); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// serveArtifact answers the authenticated download with the exact state:
// an online or kept digest serves its original bytes (Range and headers
// preserved by ServeContent), a compressed formal serves its verified
// decompressed content through a streamed temp file, an expired temporary
// answers 410 Gone, a corrupt archive answers 500 with a bounded redacted
// diagnostic, and anything missing answers 404 — each state distinct.
func (s *Server) serveArtifact(w http.ResponseWriter, r *http.Request, project, issue, digest string) {
	adir := s.artifactDir(project, issue)
	// The download answers in the same precedence the console listing
	// shows (keep/online, then compressed, then expired): a verified
	// compressed copy outranks a tombstone the sweep still owes its
	// final removal on, so the console and the download can never
	// disagree. Every read refuses a planted link or FIFO.
	if f, info, err := openRegularNoFollow(filepath.Join(adir, digest)); err == nil {
		defer f.Close()
		s.artifactHeaders(w)
		http.ServeContent(w, r, digest, info.ModTime(), f)
		return
	} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
		artifactServeNote(w, "open", err)
		return
	}
	// A streamed original lives as a manifest-and-segments directory, so
	// it never collides with a single-file artifact's digest name: check
	// it after the online file, before the compressed copy.
	if info, err := os.Lstat(filepath.Join(adir, p.OriginalsRoot, digest)); err == nil && info.IsDir() {
		s.serveOriginal(w, r, adir, digest)
		return
	}
	gzPath := filepath.Join(adir, artifactArchive, digest+artifactTmpGzExt)
	if info, err := os.Lstat(gzPath); err == nil && info.Mode().IsRegular() && managedSubdir(adir, artifactArchive) {
		s.serveCompressedArtifact(w, r, adir, digest)
		return
	}
	if _, ok, err := artifactExpiredTombstone(adir, digest); err != nil {
		// A corrupt, unreadable or foreign expired marker is never
		// "expired": the answer is a distinct failure with its cause.
		artifactServeNote(w, "expired marker", err)
		return
	} else if ok {
		http.Error(w, "artifact expired", http.StatusGone)
		return
	}
	http.NotFound(w, r)
}

// serveCompressedArtifact streams one compressed artifact's decompressed
// content: the copy is decompressed into the Server's own temp directory
// — the same streaming scheme a large original already uses — verified
// against the digest while it streams, then served with the original
// response headers intact. Nothing is buffered whole in memory.
func (s *Server) serveCompressedArtifact(w http.ResponseWriter, r *http.Request, adir, digest string) {
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "artifact-*")
	if err != nil {
		artifactServeNote(w, "temp", err)
		return
	}
	defer os.Remove(tmp.Name())
	err = decompressArtifact(adir, digest, tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if err == nil {
		_, err = tmp.Seek(0, io.SeekStart)
	}
	if err != nil {
		tmp.Close()
		artifactServeNote(w, "verify", err)
		return
	}
	info, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		artifactServeNote(w, "stat", err)
		return
	}
	s.artifactHeaders(w)
	http.ServeContent(w, r, digest, info.ModTime(), tmp)
	tmp.Close()
}

func (s *Server) artifactHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// artifactServeNote answers a damaged archive with a distinct 500 and one
// bounded, redacted diagnostic line — never a silent other-state.
func artifactServeNote(w http.ResponseWriter, what string, err error) {
	if err == nil {
		err = errors.New("failed")
	}
	msg := Safe(err)
	if len(msg) > 200 {
		msg = msg[:200]
	}
	http.Error(w, "artifact archive "+what+": "+msg, http.StatusInternalServerError)
}
