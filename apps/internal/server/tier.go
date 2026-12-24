package server

// #644 history segment tiering (低频归档转存). The Server keeps every
// original locally by default; only an operator-configured destination
// (CV_TIER_DEST, an authorized mounted filesystem) enables offload, and
// only the separate CV_TIER_RELEASE=1 enablement plus a verified,
// independently restorable backup marker (written by the #639 backup
// tool at tier/backup-proof.json, pointing at a destination distinct
// from the tier destination) ever allows releasing a redundant local
// segment copy. Offload and independent backup are separate: a tier
// copy alone never justifies deleting the local original.
//
// The catalog (tier/catalog.json) records, per segment file, where the
// verified copy lives, its compressed-byte digest and its state
// (offloaded / released). Offload is incremental and resumable: entries
// already recorded with a verified destination copy are skipped, an
// interrupted transfer leaves at most a staged ".new" file that the next
// round replaces, and a failed round never changes the header, the
// catalog state or the local source. Retrieval verifies the destination
// copy digest, restores the file through the same staged-rename path as
// the archive, and is wired into the single segment decode entry point
// so every existing reader (query, search, index rebuild, expansion)
// finds an offloaded segment on demand by its original identity.
//
// Failure contract: unreachable destination, corrupt copy, digest
// mismatch or a single remaining copy is a loud, fixed-reason error.
// Nothing is deleted and no success is reported unless the bytes have
// been verified end to end; a retried round never produces duplicate
// catalog records because entries are keyed by their original path.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/backup"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	tierDir                = "tier"
	tierCatalogFile        = "catalog.json"
	tierStageSuffix        = ".new"
	tierStateOffloaded     = "offloaded"
	tierStateReleased      = "released"
	tierDestTemp           = ".tier-tmp"
	reasonDestUnset        = "tier_destination_unset"
	reasonDestUnusable     = "tier_destination_unusable"
	reasonCopyFailed       = "tier_copy_failed"
	reasonDigestMismatch   = "tier_digest_mismatch"
	reasonCatalogFailed    = "tier_catalog_failed"
	reasonNotOffloaded     = "tier_not_offloaded"
	reasonDestMissing      = "tier_dest_copy_missing"
	reasonReleaseOff       = "tier_release_disabled"
	reasonBackupUnverified = "independent_backup_unverified"
	reasonNotIndependent   = "backup_destination_not_independent"
	reasonProofMismatch    = "independent_backup_proof_mismatch"
)

// fixedErr builds an error carrying a fixed, reportable reason plus the
// bounded underlying cause.
func fixedErr(reason, format string, args ...any) error {
	return fmt.Errorf("%s: %w", reason, errors.New(fmt.Sprintf(format, args...)))
}

// tierEntry is one offloaded segment file's catalog record. Key is the
// segment's original server-relative path — the same identity every
// reader uses — so retries and lookups can never fork a second record.
type tierEntry struct {
	Key         string    `json:"key"`
	Project     string    `json:"project"`
	Issue       string    `json:"issue"`
	File        string    `json:"file"`
	SHA256      string    `json:"sha256"`
	Size        int64     `json:"size"`
	Dest        string    `json:"dest"`
	State       string    `json:"state"`
	OffloadedAt time.Time `json:"offloaded_at"`
	ReleasedAt  time.Time `json:"released_at,omitempty"`
}

// tierCatalog is the whole catalog file, rewritten atomically. LastError
// keeps the most recent fixed failure reason so an operator sees a
// failed round without reading logs.
type tierCatalog struct {
	Version     int         `json:"version"`
	Entries     []tierEntry `json:"entries"`
	LastError   string      `json:"last_error,omitempty"`
	LastErrorAt time.Time   `json:"last_error_at,omitempty"`
}

// tierBackupProof is gone: the marker format and its release-time
// verification are owned by internal/backup (backup.Proof,
// backup.ReadProof, backup.VerifyReleaseProof); the Server only calls
// them. Segment identity, digest and size come from the tier catalog.

// TierStatus is the operator-visible state: capacity, what has been
// offloaded and released, the last operation and failure, and the
// independent backup proof the release gate last accepted.
type TierStatus struct {
	Destination      string `json:"destination"`
	ReleaseEnabled   bool   `json:"release_enabled"`
	CapacityBytes    int64  `json:"capacity_bytes"`
	FreeBytes        int64  `json:"free_bytes"`
	LocalRoot        string `json:"local_root"`
	LocalFreeBytes   int64  `json:"local_free_bytes"`
	OffloadedCount   int    `json:"offloaded_count"`
	OffloadedBytes   int64  `json:"offloaded_bytes"`
	ReleasedCount    int    `json:"released_count"`
	ReleasedBytes    int64  `json:"released_bytes"`
	BackupDest       string `json:"backup_dest,omitempty"`
	BackupManifest   string `json:"backup_manifest,omitempty"`
	BackupVerified   bool   `json:"backup_verified"`
	BackupVerifiedAt string `json:"backup_verified_at,omitempty"`
	LastError        string `json:"last_error,omitempty"`
	LastErrorAt      string `json:"last_error_at,omitempty"`
	LastOp           string `json:"last_op,omitempty"`
	LastOpBytes      int64  `json:"last_op_bytes,omitempty"`
	LastOpAt         string `json:"last_op_at,omitempty"`
}

// tierServers lets the shared segment decode entry point find the Server
// that owns a segment path when the local file is missing. Production
// runs one Server; the registry only avoids binding the hook to whichever
// instance was constructed last in tests.
var tierServers sync.Map

func (s *Server) tierDirPath() string { return filepath.Join(s.root, tierDir) }
func (s *Server) tierCatalogPath() string {
	return filepath.Join(s.tierDirPath(), tierCatalogFile)
}
func (s *Server) tierProofPath() string {
	return filepath.Join(s.root, filepath.FromSlash(backup.ProofMarkerName))
}

// TierSetDestination configures the authorized offload destination. It
// must be an absolute directory path; the Server creates it plus its
// managed temp root, refusing anything it cannot use outright so a
// misconfiguration fails at configuration time instead of mid-transfer.
func (s *Server) TierSetDestination(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("tier destination must be an absolute path")
	}
	clean := filepath.Clean(path)
	// Containment via filepath.Rel: equal or nested destinations are
	// inside the server data directory. filepath.Abs already cleans, so
	// the root needs no second Clean. A Rel of "." is local (the same
	// directory); ".." and "../x" are not, and a Rel error means a
	// different volume, which reads as outside (allowed). Rel compares
	// volumes case-insensitively on Windows, so case-variant nested paths
	// are still refused.
	absRoot, err := filepath.Abs(s.root)
	if err != nil {
		return fmt.Errorf("tier destination: %w", err)
	}
	if rel, relErr := filepath.Rel(absRoot, clean); relErr == nil && filepath.IsLocal(rel) {
		return errors.New("tier destination must be outside the server data directory")
	}
	if info, err := os.Lstat(clean); err != nil {
		if err := os.MkdirAll(clean, 0700); err != nil {
			return fmt.Errorf("tier destination: %w", err)
		}
	} else if !info.IsDir() {
		return errors.New("tier destination is not a directory")
	}
	tmp := filepath.Join(clean, tierDestTemp)
	if info, err := os.Lstat(tmp); err != nil {
		if err := os.MkdirAll(tmp, 0700); err != nil {
			return fmt.Errorf("tier temp root: %w", err)
		}
	} else if !info.IsDir() {
		return errors.New("tier temp root is not a directory")
	}
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	s.tierDest = clean
	tierServers.Store(cleanOf(s.root), s)
	return nil
}

// TierSetReleaseEnabled is the explicit enablement for releasing
// redundant local segment copies. Without it a release attempt fails
// closed regardless of any backup proof.
func (s *Server) TierSetReleaseEnabled(enabled bool) {
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	s.tierRelease = enabled
}

func cleanOf(path string) string { return filepath.Clean(path) }

// tierState loads the catalog under the tier lock. A missing file is an
// empty catalog; a corrupt one is retained and reported as an error on
// every operation — the catalog is authoritative for release decisions,
// so a corrupt one must never read as empty.
func (s *Server) tierState() (tierCatalog, error) {
	var c tierCatalog
	b, err := os.ReadFile(s.tierCatalogPath())
	if os.IsNotExist(err) {
		return c, nil
	} else if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("tier catalog corrupt: %w", err)
	}
	return c, nil
}

// tierSave rewrites the catalog atomically through the server's tmp root
// (same filesystem as the catalog itself).
func (s *Server) tierSave(c tierCatalog) error {
	if err := os.MkdirAll(s.tierDirPath(), 0o700); err != nil {
		return err
	}
	return s.atomicWrite(s.tierCatalogPath(), c)
}
func tierKey(project, issue, file string) string {
	return strings.Join([]string{"issuearchive", hash(project, issue), "segments", file}, "/")
}

// segKeyFromPath maps a local segment path back to its catalog key. Only
// managed paths (root/issuearchive/<hash>/segments/<file>) resolve.
func (s *Server) segKeyFromPath(path string) string {
	rel, err := filepath.Rel(s.root, path)
	if err != nil {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 4 || parts[0] != "issuearchive" || parts[2] != "segments" {
		return ""
	}
	return strings.Join(parts, "/")
}

// TierOffloadAll walks every archived issue and offloads its segments.
// Per-issue failures are recorded and reported, never fatal for the
// remaining issues, and never touch the local originals.
func (s *Server) TierOffloadAll(ctx context.Context) (TierStatus, error) {
	ents, err := os.ReadDir(filepath.Join(s.root, "issuearchive"))
	if err != nil {
		return TierStatus{}, err
	}
	var firstErr error
	for _, e := range ents {
		if ctx.Err() != nil {
			return s.TierStatus(), ctx.Err()
		}
		if !e.IsDir() {
			continue
		}
		a, have, err := loadArchiveHeader(filepath.Join(s.root, "issuearchive", e.Name(), issueArchiveFile))
		if err != nil || !have || len(a.Segments) == 0 {
			continue
		}
		if _, err := s.TierOffloadIssue(ctx, a.Project, a.Issue); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	st := s.TierStatus()
	return st, firstErr
}

// TierOffloadIssue copies every not-yet-offloaded segment of one issue
// to the destination, verifying each copy byte-for-byte before it is
// renamed into place and before the catalog records it. An entry already
// recorded as offloaded or released is skipped: subsequent rounds are
// incremental, and a retry after any failure never duplicates records.
func (s *Server) TierOffloadIssue(ctx context.Context, project, issue string) (TierStatus, error) {
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	if s.tierDest == "" {
		return s.statusLocked(), fixedErr(reasonDestUnset, "tier destination is not configured")
	}
	a, have, err := loadArchiveHeader(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		return s.statusLocked(), fmt.Errorf("tier: read archive header: %w", err)
	}
	if !have {
		return s.statusLocked(), fixedErr(reasonNotOffloaded, "tier: no archive for issue")
	}
	c, err := s.tierState()
	if err != nil {
		return s.statusLocked(), err
	}
	byKey := map[string]int{}
	for i := range c.Entries {
		byKey[c.Entries[i].Key] = i
	}
	dir := s.segDir(project, issue)
	var copied int64
	for _, seg := range a.Segments {
		if err := ctx.Err(); err != nil {
			return s.statusLocked(), err
		}
		key := tierKey(project, issue, seg.File)
		if i, ok := byKey[key]; ok && (c.Entries[i].State == tierStateOffloaded || c.Entries[i].State == tierStateReleased) {
			continue
		}
		n, err := s.tierCopyLocked(dir, seg.File, project, issue, &c, byKey)
		if err != nil {
			s.tierRecordErrLocked(&c, err)
			return s.statusLocked(), err
		}
		copied += n
	}
	if err := s.tierSave(c); err != nil {
		s.tierRecordErrLocked(&c, fixedErr(reasonCatalogFailed, "tier: save catalog: %v", err))
		return s.statusLocked(), err
	}
	s.lastOpLocked("offload", copied)
	return s.statusLocked(), nil
}

// tierRecordErrLocked persists the failure reason so an operator sees
// the failed round in the status without reading logs. Best-effort: the
// returned error carries the cause even if the record cannot be saved.
func (s *Server) tierRecordErrLocked(c *tierCatalog, err error) {
	c.LastError = err.Error()
	c.LastErrorAt = s.now().UTC()
	s.tierSave(*c)
}

// tierCopyLocked copies one segment file to the destination with digest
// verification, appending its catalog entry. The caller holds tierMu and
// owns the catalog c/byKey pair.
func (s *Server) tierCopyLocked(localDir, file, project, issue string, c *tierCatalog, byKey map[string]int) (int64, error) {
	local := filepath.Join(localDir, file)
	f, err := os.Open(local)
	if err != nil {
		return 0, fixedErr(reasonCopyFailed, "tier: open %s: %v", file, err)
	}
	defer f.Close()
	h := sha256.New()
	var n int64
	if n, err = io.Copy(h, f); err != nil {
		return 0, fixedErr(reasonCopyFailed, "tier: read %s: %v", file, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	dest := filepath.Join(s.tierDest, "issuearchive", hash(project, issue), "segments", file)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return 0, fixedErr(reasonDestUnusable, "tier: destination: %v", err)
	}
	if err := tempwrite.Save(dest, filepath.Join(s.tierDest, tierDestTemp), 0o600, func(w io.Writer) error {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h2 := sha256.New()
		if _, err := io.Copy(io.MultiWriter(w, h2), f); err != nil {
			return err
		}
		if got := hex.EncodeToString(h2.Sum(nil)); got != sum {
			return fmt.Errorf("staged copy digest %s does not match source %s", got, sum)
		}
		return nil
	}); err != nil {
		return 0, fixedErr(reasonCopyFailed, "tier: copy %s: %v", file, err)
	}
	entry := tierEntry{
		Key: tierKey(project, issue, file), Project: project, Issue: issue, File: file,
		SHA256: sum, Size: n, Dest: dest, State: tierStateOffloaded, OffloadedAt: s.now().UTC(),
	}
	if i, ok := byKey[entry.Key]; ok {
		entry.ReleasedAt = c.Entries[i].ReleasedAt
		c.Entries[i] = entry
	} else {
		c.Entries = append(c.Entries, entry)
		byKey[entry.Key] = len(c.Entries) - 1
	}
	if err := s.tierSave(*c); err != nil {
		return 0, fixedErr(reasonCatalogFailed, "tier: save catalog: %v", err)
	}
	return n, nil
}

// TierRetrieve fetches one offloaded segment back from the destination,
// verifies its digest, and restores it to its original local path
// through a staged rename. It reports the bytes moved; a missing or
// corrupt destination copy is a loud error that leaves the catalog and
// the local state unchanged, so a later retry cannot fork records.
func (s *Server) TierRetrieve(project, issue, file string) (int64, error) {
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	return s.tierRetrieveLocked(project, issue, file)
}

func (s *Server) tierRetrieveLocked(project, issue, file string) (int64, error) {
	c, err := s.tierState()
	if err != nil {
		return 0, err
	}
	key := tierKey(project, issue, file)
	var e *tierEntry
	for i := range c.Entries {
		if c.Entries[i].Key == key {
			e = &c.Entries[i]
			break
		}
	}
	if e == nil {
		return 0, fixedErr(reasonNotOffloaded, "tier: %s has no offloaded copy", key)
	}
	if e.State != tierStateOffloaded && e.State != tierStateReleased {
		return 0, fixedErr(reasonNotOffloaded, "tier: %s is in state %s", key, e.State)
	}
	f, err := os.Open(e.Dest)
	if err != nil {
		return 0, fixedErr(reasonDestMissing, "tier: destination copy %s: %v", e.Dest, err)
	}
	defer f.Close()
	local := filepath.Join(s.segDir(project, issue), file)
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		return 0, fixedErr(reasonCopyFailed, "tier: local directory: %v", err)
	}
	if err := tempwrite.Save(local, filepath.Join(s.root, "tmp"), 0o600, func(w io.Writer) error {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h := sha256.New()
		_, err := io.Copy(io.MultiWriter(w, h), f)
		if err != nil {
			return err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != e.SHA256 {
			return fmt.Errorf("destination copy digest %s does not match catalog %s", got, e.SHA256)
		}
		return nil
	}); err != nil {
		return 0, fixedErr(reasonDigestMismatch, "tier: restore %s: %v", file, err)
	}
	s.lastOpLocked("retrieve", e.Size)
	return e.Size, nil
}

// TierReleaseIssue releases the local copies of this issue's offloaded
// segments. The gate is the backup package's shared implementation, not
// a server-side re-derivation: the proof marker must be bound to this
// exact data_dir (backup.ReadProof), the backup destination must be
// provably independent of the tier destination (backup.CheckIndependent:
// disjoint paths on different filesystem devices, undeterminable means
// no), every pending-release segment must still be covered by the
// marked manifest by its current bytes with its object restorable live
// (backup.VerifyReleaseProof), and each tier destination copy must
// re-verify. Any miss fails closed with the local original untouched.
func (s *Server) TierReleaseIssue(project, issue string) (TierStatus, error) {
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	fail := func(err error) (TierStatus, error) {
		if c, err2 := s.tierState(); err2 == nil {
			s.tierRecordErrLocked(&c, err)
		}
		return s.statusLocked(), err
	}
	if !s.tierRelease {
		return fail(fixedErr(reasonReleaseOff, "tier: local release is not enabled"))
	}
	c, err := s.tierState()
	if err != nil {
		return s.statusLocked(), err
	}
	proof, err := backup.ReadProof(s.root)
	if err != nil {
		return fail(fixedErr(reasonBackupUnverified, "tier: %v", err))
	}
	if s.tierDest == "" {
		return fail(fixedErr(reasonDestUnset, "tier: destination is not configured"))
	}
	if err := backup.CheckIndependent(proof.BackupDest, s.tierDest); err != nil {
		return fail(fixedErr(reasonNotIndependent, "tier: %v", err))
	}
	var wants []backup.SegmentWant
	var pending []int
	for i := range c.Entries {
		e := &c.Entries[i]
		if e.Project != project || e.Issue != issue || e.State != tierStateOffloaded {
			continue
		}
		pending = append(pending, i)
		wants = append(wants, backup.SegmentWant{Path: e.Key, Digest: e.SHA256, Size: e.Size})
	}
	if len(pending) == 0 {
		// Nothing pending: a repeat release is a no-op, never a new record.
		return s.statusLocked(), nil
	}
	if err := backup.VerifyReleaseProof(proof.BackupDest, s.root, wants); err != nil {
		return fail(fixedErr(reasonProofMismatch, "tier: %v", err))
	}
	var freed int64
	for _, i := range pending {
		e := &c.Entries[i]
		// The bytes on disk must still be the ones every later check
		// vouches for: a segment rewritten after the backup is not covered
		// by any proof and is never released.
		local := filepath.Join(s.segDir(project, issue), e.File)
		if ld, lerr := fileDigest(local); lerr != nil {
			return fail(fixedErr(reasonDigestMismatch, "tier: %s: %v", e.File, lerr))
		} else if ld != e.SHA256 {
			return fail(fixedErr(reasonDigestMismatch, "tier: segment %s bytes do not match the catalog and no proof covers them", e.File))
		}
		if err := verifyTierCopy(e.Dest, e.SHA256, e.Size); err != nil {
			return fail(fixedErr(reasonDigestMismatch, "tier: %s: %v", e.File, err))
		}
		if err := os.Remove(local); err != nil && !os.IsNotExist(err) {
			return fail(fixedErr(reasonCopyFailed, "tier: remove local %s: %v", e.File, err))
		}
		e.State = tierStateReleased
		e.ReleasedAt = s.now().UTC()
		freed += e.Size
	}
	if err := s.tierSave(c); err != nil {
		return s.statusLocked(), fixedErr(reasonCatalogFailed, "tier: save catalog: %v", err)
	}
	s.lastOpLocked("release", freed)
	return s.statusLocked(), nil
}

// fileDigest digests one file's bytes.
func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifyTierCopy re-verifies a destination copy end to end before the
// local original may be released.
func verifyTierCopy(dest, want string, size int64) error {
	f, err := os.Open(dest)
	if err != nil {
		return fmt.Errorf("destination copy: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return fmt.Errorf("destination copy read: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("destination copy digest %s does not match catalog %s", got, want)
	}
	if n != size {
		return fmt.Errorf("destination copy is %d bytes, catalog records %d", n, size)
	}
	return nil
}

// TierStatus reports the operator-visible tiering state. Local retention
// and destination capacity are always reported; with no destination the
// summary simply reads local-only.
func (s *Server) TierStatus() TierStatus {
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	return s.statusLocked()
}

func (s *Server) statusLocked() TierStatus {
	st := TierStatus{
		Destination: s.tierDest, ReleaseEnabled: s.tierRelease,
		LocalRoot: s.root,
	}
	c, err := s.tierState()
	if err == nil {
		for _, e := range c.Entries {
			switch e.State {
			case tierStateOffloaded:
				st.OffloadedCount++
				st.OffloadedBytes += e.Size
			case tierStateReleased:
				st.ReleasedCount++
				st.ReleasedBytes += e.Size
			}
		}
		st.LastError = c.LastError
		if !c.LastErrorAt.IsZero() {
			st.LastErrorAt = c.LastErrorAt.Format(time.RFC3339)
		}
	}
	if proof, err := backup.ReadProof(s.root); err == nil {
		st.BackupDest, st.BackupManifest, st.BackupVerified = proof.BackupDest, proof.Manifest, true
		at, perr := time.Parse(time.RFC3339, proof.VerifiedAt)
		if perr == nil {
			st.BackupVerifiedAt = at.UTC().Format(time.RFC3339)
		}
	}
	if s.tierDest != "" {
		st.CapacityBytes, st.FreeBytes = statCapacity(s.tierDest)
	}
	_, st.LocalFreeBytes = statCapacity(s.root)
	if !s.tierLastOpAt.IsZero() {
		st.LastOp, st.LastOpBytes = s.tierLastOp, s.tierLastOpBytes
		st.LastOpAt = s.tierLastOpAt.UTC().Format(time.RFC3339)
	}
	return st
}

func (s *Server) lastOpLocked(op string, bytes int64) {
	s.tierLastOp, s.tierLastOpBytes, s.tierLastOpAt = op, bytes, s.now().UTC()
}

// tierRetrieveHook routes a missing local segment file to the Server
// that owns it so every reader transparently fetches an offloaded copy
// on demand. A test may swap it.
var tierRetrieveHook = tierRetrieveHookFn

func tierRetrieveHookFn(path string) error {
	sroot := path
	for i := 0; i < 4; i++ {
		sroot = filepath.Dir(sroot)
	}
	v, ok := tierServers.Load(cleanOf(sroot))
	if !ok {
		return fmt.Errorf("segment %s is missing locally and no tier owner serves it", filepath.Base(path))
	}
	s := v.(*Server)
	key := s.segKeyFromPath(path)
	if key == "" {
		return fmt.Errorf("segment %s is outside the managed layout", path)
	}
	s.tierMu.Lock()
	defer s.tierMu.Unlock()
	c, err := s.tierState()
	if err != nil {
		return err
	}
	for i := range c.Entries {
		if c.Entries[i].Key == key {
			_, err := s.tierRetrieveLocked(c.Entries[i].Project, c.Entries[i].Issue, c.Entries[i].File)
			return err
		}
	}
	return fmt.Errorf("segment %s is missing locally and has no offloaded copy", filepath.Base(path))
}

// tierRequest is the POST /api/tier body.
type tierRequest struct {
	Op      string `json:"op"`
	Project string `json:"project,omitempty"`
	Issue   string `json:"issue,omitempty"`
	File    string `json:"file,omitempty"`
}

// serveTier is the operator-facing HTTP entry point behind the console
// authentication: GET /api/tier reports TierStatus; POST /api/tier runs
// op "offload" (whole archive, or one project/issue), "retrieve"
// (project, issue, file) or "release" (project, issue) and answers with
// the resulting status or the fixed failure reason.
func (s *Server) serveTier(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet {
		json.NewEncoder(w).Encode(s.TierStatus())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	var req tierRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || json.Unmarshal(body, &req) != nil || req.Op == "" {
		http.Error(w, "invalid tier request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	switch req.Op {
	case "offload":
		var st TierStatus
		var oerr error
		if req.Issue != "" {
			st, oerr = s.TierOffloadIssue(ctx, req.Project, req.Issue)
		} else {
			st, oerr = s.TierOffloadAll(ctx)
		}
		writeTierResult(w, st, oerr)
	case "retrieve":
		if req.Project == "" || req.Issue == "" || req.File == "" {
			http.Error(w, "retrieve needs project, issue and file", http.StatusBadRequest)
			return
		}
		n, rerr := s.TierRetrieve(req.Project, req.Issue, req.File)
		if rerr != nil {
			writeTierResult(w, s.TierStatus(), rerr)
			return
		}
		st := s.TierStatus()
		st.LastOpBytes = n
		json.NewEncoder(w).Encode(st)
	case "release":
		if req.Issue == "" {
			http.Error(w, "release needs project and issue", http.StatusBadRequest)
			return
		}
		st, rerr := s.TierReleaseIssue(req.Project, req.Issue)
		writeTierResult(w, st, rerr)
	default:
		http.Error(w, "unknown tier op", http.StatusBadRequest)
	}
}

func writeTierResult(w http.ResponseWriter, st TierStatus, err error) {
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		st.LastError = err.Error()
	}
	json.NewEncoder(w).Encode(st)
}
