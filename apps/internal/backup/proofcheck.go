package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// ErrNotIndependent is returned when a backup destination cannot be
// proven independent of another location (typically the tiering
// destination). Fail closed: keep the local source.
var ErrNotIndependent = errors.New("backup destination independence cannot be established")

// ErrProofMismatch is returned when a release-time proof check does not
// hold: wrong source, stale manifest, missing segment coverage or a
// lost or corrupt backup object. Fail closed: keep the local source.
var ErrProofMismatch = errors.New("independent backup proof does not cover this release")

// SegmentWant names one specific pending-release segment in
// data-dir-relative slash form (for example
// "tier/segments/demo/opaque/seg-000001.json.zst") together with the
// digest and size the local catalog records for it. A release may only
// proceed when the marked manifest still covers exactly these bytes and
// the backup store can still produce them.
type SegmentWant struct {
	Path   string
	Digest string
	Size   int64
}

// CheckIndependent reports whether backupDest is provably independent
// of other (in practice the tiering destination, but any second storage
// location is checked the same way). Three rules, all failing closed:
//
//  1. the paths must be disjoint — equal or nested destinations are the
//     same storage by construction;
//  2. both must exist and sit on different filesystem devices. An
//     independently provisioned mounted filesystem has its own device;
//     two plain directories of one filesystem share a device, so
//     independence cannot be determined and the source is preserved;
//  3. a path that cannot be stat'ed is undeterminable, not independent.
//
// CheckIndependent is the single shared implementation: the Server's
// release gate and the backup CLI must call this, not re-derive it.
func CheckIndependent(backupDest, other string) error {
	a, b := mustAbs(backupDest), mustAbs(other)
	if filepath.Clean(a) == filepath.Clean(b) {
		return fmt.Errorf("%w: %s is the same path as %s", ErrNotIndependent, backupDest, other)
	}
	as, bs := filepath.Clean(a)+string(filepath.Separator), filepath.Clean(b)+string(filepath.Separator)
	if strings.HasPrefix(bs, as) || strings.HasPrefix(as, bs) {
		return fmt.Errorf("%w: %s contains or is contained by %s", ErrNotIndependent, backupDest, other)
	}
	ia, err := os.Stat(a)
	if err != nil {
		return fmt.Errorf("%w: backup destination %s: %v", ErrNotIndependent, backupDest, err)
	}
	ib, err := os.Stat(b)
	if err != nil {
		return fmt.Errorf("%w: other location %s: %v", ErrNotIndependent, other, err)
	}
	da, db := deviceID(ia), deviceID(ib)
	if da != 0 && db != 0 && da == db {
		return fmt.Errorf("%w: %s and %s are on the same filesystem device %d", ErrNotIndependent, backupDest, other, da)
	}
	return nil
}

// deviceID extracts the st_dev of a stat'ed path; 0 means unknown.
func deviceID(info os.FileInfo) uint64 {
	if s, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Dev)
	}
	return 0
}

// VerifyReleaseProof is the release-time re-check behind the marker:
// before any redundant local copy may be dropped, it confirms that the
// proof marker in dataDir is bound to this exact source, that its
// manifest still exists in dest, that every pending-release segment is
// covered by that manifest with the digest and size the caller's
// catalog records now, and that each covered backup object is still
// readable and hash-true. Anything else — a legacy marker without a
// bound source, a marker from a different data directory, a stale
// snapshot that predates the current segment bytes, a deleted backup —
// fails closed with ErrProofMismatch or ErrNotIndependent so the local
// source is preserved.
func VerifyReleaseProof(dest, dataDir string, segments []SegmentWant) error {
	if len(segments) == 0 {
		return fmt.Errorf("%w: no pending-release segments given", ErrProofMismatch)
	}
	proof, err := ReadProof(dataDir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProofMismatch, err)
	}
	if proof.SourceDataDir == "" {
		return fmt.Errorf("%w: proof marker predates source binding, cannot attribute it to %s", ErrProofMismatch, dataDir)
	}
	if filepath.Clean(proof.SourceDataDir) != filepath.Clean(mustAbs(dataDir)) {
		return fmt.Errorf("%w: proof marker was taken from source %s, not %s", ErrProofMismatch, proof.SourceDataDir, dataDir)
	}
	if filepath.Clean(proof.BackupDest) != filepath.Clean(mustAbs(dest)) {
		return fmt.Errorf("%w: proof marker names backup destination %s, not %s", ErrProofMismatch, proof.BackupDest, dest)
	}
	m, err := resolveManifest(dest, proof.Manifest)
	if err != nil {
		return fmt.Errorf("%w: marked manifest unavailable: %v", ErrProofMismatch, err)
	}
	entries := m.entryByPath()
	sorted := append([]SegmentWant(nil), segments...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	for _, s := range sorted {
		if !validDigest(s.Digest) {
			return fmt.Errorf("%w: segment %s catalog digest is not a sha256", ErrProofMismatch, s.Path)
		}
		e, ok := entries[dataEntryPath(s.Path)]
		if !ok {
			return fmt.Errorf("%w: manifest %s has no entry for segment %s", ErrProofMismatch, m.ID, s.Path)
		}
		if e.Digest != s.Digest || e.Size != s.Size {
			return fmt.Errorf("%w: manifest %s covers segment %s as %s/%d bytes, local catalog records %s/%d — snapshot is stale",
				ErrProofMismatch, m.ID, s.Path, e.Digest, e.Size, s.Digest, s.Size)
		}
		if err := verifyFile(objectPath(dest, e.Digest), e.Digest); err != nil {
			return fmt.Errorf("%w: backup object for segment %s: %v", ErrProofMismatch, s.Path, err)
		}
	}
	return nil
}

// dataEntryPath maps a data-dir-relative path onto its manifest entry
// path (manifests store the data directory under the leading "data/"
// segment).
func dataEntryPath(rel string) string {
	return "data/" + strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+rel)), "/")
}
