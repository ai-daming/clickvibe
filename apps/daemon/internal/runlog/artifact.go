package runlog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/google/uuid"
)

// Managed retained artifacts give Workers a durable, task-scoped place for
// large evidence files (logs, reports, traces) that must outlive the Worker
// worktree. They reuse the existing run-log root: entries live under the
// per-issue directory next to the run logs and are never written to GitHub.
//
// A retained file is published immutably under
//
//	<LogRoot>/<owner>__<name>/issue-<N>/artifacts/<worker-id>/<turn-id>/<name>
//
// and is referenced by a managed reference of the form
//
//	cv-artifact:v1:<task-id>:<worker-id>:<turn-id>:<size>:<pub-id>:<name>
//
// The reference is opaque to the verification ledger except for the managed
// prefix: legacy artifact_index strings keep working unchanged. The pub-id
// is a daemon-derived publication identifier for the (task, worker, turn,
// name, size) slot; it identifies the publication, not the content, so
// consumers never hash gigabytes to validate a bounded range read. The
// consumer binds an entry by comparing task, worker and turn segments plus
// the recorded size; a mismatched entry is never reusable as proof.

const (
	// ArtifactRefPrefix marks a managed artifact reference inside the
	// otherwise opaque artifact_index field of verification evidence.
	ArtifactRefPrefix = "cv-artifact:v1:"
	// MaxArtifactBytes bounds one retained artifact so a single retention
	// cannot exhaust the log volume. GB-scale sparse files fit.
	MaxArtifactBytes = 16 << 30
	// DefaultArtifactReadLength is the bounded range length used when a
	// consumer does not pick one explicitly.
	DefaultArtifactReadLength = 4096
	// MaxArtifactReadLength bounds one range read; larger evidence is
	// consumed through repeated offset reads, never one unbounded transfer.
	MaxArtifactReadLength = 64 << 10
	// MaxArtifactReferenceBytes matches the ledger's opaque artifact_index
	// text limit so a managed reference always fits the existing schema.
	MaxArtifactReferenceBytes = 2048
	maxArtifactName           = 128
	maxArtifactSegment        = 128
)

// MaxArtifactListEntries bounds one exact-run artifact listing page so a
// discovery read stays proportional to the page, never to a turn's whole
// artifact set; consumers continue with repeated bounded pages.
const MaxArtifactListEntries = 16

const (
	seekData = 3 // lseek whence: next data extent
	seekHole = 4 // lseek whence: next hole extent
)

// ArtifactRef is a parsed managed artifact reference.
type ArtifactRef struct {
	TaskID   string
	WorkerID string
	TurnID   int64
	Size     int64
	PubID    string
	Name     string
}

// ParseArtifactRef recognizes only well-formed managed references. Any
// other string — including every legacy artifact_index value — is reported
// as unmanaged and stays opaque metadata.
func ParseArtifactRef(value string) (ArtifactRef, bool) {
	if len(value) > MaxArtifactReferenceBytes || !utf8.ValidString(value) {
		return ArtifactRef{}, false
	}
	rest, ok := strings.CutPrefix(value, ArtifactRefPrefix)
	if !ok {
		return ArtifactRef{}, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 6 {
		return ArtifactRef{}, false
	}
	ref := ArtifactRef{
		TaskID: parts[0], WorkerID: parts[1], Name: parts[5], PubID: parts[4],
	}
	if !validArtifactSegment(ref.TaskID, maxArtifactSegment) ||
		!validArtifactSegment(strings.TrimPrefix(ref.WorkerID, "w-"), maxArtifactSegment) ||
		!strings.HasPrefix(ref.WorkerID, "w-") || !ValidArtifactName(ref.Name) {
		return ArtifactRef{}, false
	}
	turn, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || turn <= 0 {
		return ArtifactRef{}, false
	}
	ref.TurnID = turn
	size, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || size < 0 || size > MaxArtifactBytes {
		return ArtifactRef{}, false
	}
	ref.Size = size
	if len(ref.PubID) != 32 {
		return ArtifactRef{}, false
	}
	if _, err := hex.DecodeString(ref.PubID); err != nil || strings.ToLower(ref.PubID) != ref.PubID {
		return ArtifactRef{}, false
	}
	return ref, true
}

// String renders the canonical reference carried in artifact_index.
func (r ArtifactRef) String() string {
	return ArtifactRefPrefix + strings.Join([]string{
		r.TaskID, r.WorkerID, strconv.FormatInt(r.TurnID, 10),
		strconv.FormatInt(r.Size, 10), r.PubID, r.Name,
	}, ":")
}

// ValidArtifactName reports whether name is a single safe path component
// for a retained artifact: visible, traversal-free and bounded.
func ValidArtifactName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > maxArtifactName || !utf8.ValidString(name) {
		return false
	}
	// Reject hidden files and leading punctuation: the first character
	// must be a letter or digit.
	if c := name[0]; (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
		return false
	}
	return validArtifactSegment(name, maxArtifactName)
}

// validArtifactSegment accepts bounded path components made of repository
// safe characters only: no separators, no control characters, never "." or
// "..".
func validArtifactSegment(value string, limit int) bool {
	if value == "" || value == "." || value == ".." || len(value) > limit || !utf8.ValidString(value) {
		return false
	}
	return !strings.ContainsFunc(value, func(r rune) bool {
		return r <= ' ' || r >= 0x7f || strings.IndexByte(value, '/') >= 0 || strings.IndexByte(value, ':') >= 0 || strings.IndexByte(value, '\\') >= 0
	})
}

// artifactPubID derives the daemon publication identifier of one artifact
// slot. It identifies the slot, not the content: validating a bounded read
// never requires hashing the retained file.
func artifactPubID(taskID, workerID string, turnID, size int64) string {
	sum := sha256.Sum256([]byte("cv-artifact/pub-v1\x00" + taskID + "\x00" + workerID + "\x00" +
		strconv.FormatInt(turnID, 10) + "\x00" + strconv.FormatInt(size, 10)))
	return hex.EncodeToString(sum[:])[:32]
}

// artifactRelDir is the artifact directory of one worker turn relative to
// the log root.
func artifactRelDir(task store.Task, workerID string, turnID int64) (string, error) {
	dir, err := issueLogDir(task)
	if err != nil {
		return "", err
	}
	if !validArtifactSegment(strings.TrimPrefix(workerID, "w-"), maxArtifactSegment) ||
		!strings.HasPrefix(workerID, "w-") || turnID <= 0 {
		return "", errors.New("runlog: invalid artifact owner identity")
	}
	return filepath.Join(dir, "artifacts", workerID, strconv.FormatInt(turnID, 10)), nil
}

// RetainArtifact copies the open regular source file into the managed
// artifact store of one worker turn and returns its reference. Publication
// is create-if-absent: a completed reference is never overwritten. A retry
// of the same content (same name and size) is an idempotent success, and a
// different content under a retained name fails while naming the existing
// entry so the caller can reuse or rename it. The copy preserves sparseness
// where the filesystem offers extent discovery and never reads the source
// twice.
func RetainArtifact(root string, task store.Task, workerID string, turnID int64, name string, src *os.File) (ArtifactRef, error) {
	if root == "" {
		return ArtifactRef{}, errors.New("runlog: artifact log root is unavailable")
	}
	if !ValidArtifactName(name) {
		return ArtifactRef{}, errors.New("runlog: invalid artifact name")
	}
	info, err := src.Stat()
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("runlog: stat artifact source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return ArtifactRef{}, errors.New("runlog: artifact source must be a regular file")
	}
	if info.Size() < 0 || info.Size() > MaxArtifactBytes {
		return ArtifactRef{}, errors.New("runlog: artifact source exceeds the retained size limit")
	}
	size := info.Size()
	ref := ArtifactRef{
		TaskID: task.ID, WorkerID: workerID, TurnID: turnID, Size: size,
		PubID: artifactPubID(task.ID, workerID, turnID, size), Name: name,
	}
	relDir, err := artifactRelDir(task, workerID, turnID)
	if err != nil {
		return ArtifactRef{}, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return ArtifactRef{}, err
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		return ArtifactRef{}, err
	}
	defer scope.Close()
	if err := scope.MkdirAll(relDir, 0o700); err != nil {
		return ArtifactRef{}, fmt.Errorf("runlog: create artifact directory: %w", err)
	}
	finalRel := filepath.Join(relDir, name)
	if existing, err := scope.Lstat(finalRel); err == nil {
		if !existing.Mode().IsRegular() {
			return ArtifactRef{}, fmt.Errorf("runlog: artifact entry %q is not a regular file; publication refused", name)
		}
		if existing.Size() == size {
			// Idempotent retry of the same content slot.
			return ref, nil
		}
		existingSize := existing.Size()
		existingRef := ArtifactRef{TaskID: task.ID, WorkerID: workerID, TurnID: turnID,
			Size: existingSize, PubID: artifactPubID(task.ID, workerID, turnID, existingSize), Name: name}
		return ArtifactRef{}, fmt.Errorf("runlog: artifact name %q is already retained with size %d; choose a new name or reuse %s",
			name, existingSize, existingRef.String())
	} else if !errors.Is(err, os.ErrNotExist) {
		return ArtifactRef{}, fmt.Errorf("runlog: inspect artifact entry: %w", err)
	}
	tmpRel := filepath.Join(relDir, ".retain-"+uuid.NewString()+".tmp")
	dst, err := scope.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ArtifactRef{}, fmt.Errorf("runlog: create artifact temp file: %w", err)
	}
	copyErr := copyArtifactContent(dst, src, size)
	syncErr := errors.Join(dst.Sync(), dst.Close())
	if copyErr != nil {
		_ = scope.Remove(tmpRel)
		return ArtifactRef{}, errors.Join(copyErr, syncErr)
	}
	if syncErr != nil {
		_ = scope.Remove(tmpRel)
		return ArtifactRef{}, fmt.Errorf("runlog: persist artifact temp file: %w", syncErr)
	}
	// Create-if-absent publication: link(2) fails with EEXIST when another
	// publisher completed this slot first, so no path ever overwrites a
	// completed reference.
	if err := scope.Link(tmpRel, finalRel); err != nil {
		_ = scope.Remove(tmpRel)
		if errors.Is(err, syscall.EEXIST) {
			return ArtifactRef{}, fmt.Errorf("runlog: artifact name %q was retained concurrently; retry to resolve the entry", name)
		}
		return ArtifactRef{}, fmt.Errorf("runlog: publish artifact: %w", err)
	}
	if err := scope.Remove(tmpRel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ArtifactRef{}, fmt.Errorf("runlog: clean artifact temp file: %w", err)
	}
	if err := syncArtifactDir(scope, relDir); err != nil {
		return ArtifactRef{}, fmt.Errorf("runlog: sync artifact directory: %w", err)
	}
	return ref, nil
}

// copyArtifactContent produces exactly size bytes at the destination,
// skipping holes when the filesystem can report extents so a GB-scale
// sparse fixture stays sparse on disk.
func copyArtifactContent(dst, src *os.File, size int64) error {
	_, holeErr := copyDataExtents(dst, src, size)
	if holeErr == nil {
		// Materialize a trailing hole and verify the resulting size.
		if info, err := dst.Stat(); err != nil {
			return holeErr
		} else if info.Size() > size {
			return errors.New("runlog: artifact destination grew beyond the recorded size")
		} else if info.Size() < size {
			if err := dst.Truncate(size); err != nil {
				return holeErr
			}
		}
		if info, err := src.Stat(); err != nil || info.Size() != size {
			return errors.New("runlog: artifact source changed during retention")
		}
		return nil
	}
	// Extent discovery is unsupported here: fall back to one dense pass.
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return holeErr
	}
	if _, err := dst.Seek(0, io.SeekStart); err != nil {
		return holeErr
	}
	if err := dst.Truncate(0); err != nil {
		return holeErr
	}
	if _, err := io.CopyN(dst, src, size); err != nil {
		return fmt.Errorf("runlog: copy artifact content: %w", err)
	}
	return nil
}

// copyDataExtents copies the data extents of the first size bytes and
// reports the total written. Any seek error means extent discovery is not
// available and the caller must fall back to a dense copy.
func copyDataExtents(dst, src *os.File, size int64) (int64, error) {
	srcFD := int(src.Fd())
	dstFD := int(dst.Fd())
	var written int64
	for pos := int64(0); pos < size; {
		dataStart, err := syscall.Seek(srcFD, pos, seekData)
		if err != nil {
			return written, err
		}
		if dataStart >= size {
			break // only holes remain
		}
		holeEnd, err := syscall.Seek(srcFD, dataStart, seekHole)
		if err != nil {
			return written, err
		}
		if holeEnd > size {
			holeEnd = size
		}
		if _, err := src.Seek(dataStart, io.SeekStart); err != nil {
			return written, err
		}
		if _, err := syscall.Seek(dstFD, dataStart, io.SeekStart); err != nil {
			return written, err
		}
		n, err := io.CopyN(dst, src, holeEnd-dataStart)
		written += n
		if err != nil {
			return written, err
		}
		pos = holeEnd
	}
	return written, nil
}

func syncArtifactDir(scope *os.Root, relDir string) error {
	dir, err := scope.Open(relDir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// ListArtifacts returns one bounded page of the managed artifact references
// retained by one worker turn, ordered by name. It reads directory entries
// and file sizes only — never content — and skips anything that is not a
// publishable regular artifact entry, including in-flight retention temps.
// offset selects the first entry of the page and more reports entries beyond
// it, so consumers page with repeated bounded reads instead of one
// unbounded listing. A turn without retained artifacts is an empty page,
// not an error.
func ListArtifacts(root string, task store.Task, workerID string, turnID int64, offset, limit int) ([]ArtifactRef, bool, error) {
	if offset < 0 || limit <= 0 {
		return nil, false, errors.New("runlog: artifact listing needs a non-negative offset and a positive page size")
	}
	relDir, err := artifactRelDir(task, workerID, turnID)
	if err != nil {
		return nil, false, err
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		return nil, false, fmt.Errorf("runlog: open artifact scope: %w", err)
	}
	defer scope.Close()
	entries, err := func() ([]os.DirEntry, error) {
		dir, err := scope.Open(relDir)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		return dir.ReadDir(-1)
	}()
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("runlog: list artifact entries: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !ValidArtifactName(entry.Name()) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if offset >= len(names) {
		return nil, false, nil
	}
	end := min(offset+limit, len(names))
	refs := make([]ArtifactRef, 0, end-offset)
	for _, name := range names[offset:end] {
		info, err := scope.Lstat(filepath.Join(relDir, name))
		if err != nil {
			return nil, false, fmt.Errorf("runlog: inspect artifact entry: %w", err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		refs = append(refs, ArtifactRef{
			TaskID: task.ID, WorkerID: workerID, TurnID: turnID,
			Size: info.Size(), PubID: artifactPubID(task.ID, workerID, turnID, info.Size()), Name: name,
		})
	}
	return refs, end < len(names), nil
}

// ArtifactResolution is the consumption-time check of one managed entry.
// It never reads content: existence, file type and recorded size are the
// whole check, so resolving evidence stays proportional to the reference,
// not the artifact.
type ArtifactResolution struct {
	// Status is "ok", "missing" or "invalid"; empty means the reference is
	// not managed (legacy artifact_index) and needs no resolution.
	Status string
	Size   int64
	Cause  string
}

const (
	ArtifactStatusOK      = "ok"
	ArtifactStatusMissing = "missing"
	ArtifactStatusInvalid = "invalid"
)

// ResolveArtifact resolves the exact managed entry of ref under the task's
// log scope. A missing or unreadable entry is a resolution result, not a
// proof: callers must treat it as missing evidence.
func ResolveArtifact(root string, task store.Task, ref ArtifactRef) ArtifactResolution {
	if root == "" {
		return ArtifactResolution{Status: ArtifactStatusMissing,
			Cause: "managed artifact log root is unavailable"}
	}
	relDir, err := artifactRelDir(task, ref.WorkerID, ref.TurnID)
	if err != nil {
		return ArtifactResolution{Status: ArtifactStatusInvalid, Cause: "managed artifact identity is invalid"}
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		return ArtifactResolution{Status: ArtifactStatusMissing, Cause: "managed artifact log root is unavailable"}
	}
	defer scope.Close()
	finalRel := filepath.Join(relDir, ref.Name)
	info, err := scope.Lstat(finalRel)
	if errors.Is(err, os.ErrNotExist) {
		return ArtifactResolution{Status: ArtifactStatusMissing, Cause: "managed artifact entry is missing"}
	}
	if err != nil {
		return ArtifactResolution{Status: ArtifactStatusInvalid, Cause: "managed artifact entry cannot be inspected"}
	}
	if !info.Mode().IsRegular() {
		return ArtifactResolution{Status: ArtifactStatusInvalid, Cause: "managed artifact entry is not a regular file"}
	}
	if info.Size() != ref.Size {
		return ArtifactResolution{Status: ArtifactStatusInvalid,
			Cause: fmt.Sprintf("managed artifact entry size %d does not match the recorded size %d", info.Size(), ref.Size)}
	}
	// Openability is the last check; no content is read.
	file, err := scope.OpenFile(finalRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ArtifactResolution{Status: ArtifactStatusInvalid, Cause: "managed artifact entry is unreadable"}
	}
	_ = file.Close()
	return ArtifactResolution{Status: ArtifactStatusOK, Size: ref.Size}
}

// ReadArtifactRange reads one bounded range of the managed entry, offset
// and length clamped to the recorded size. It reports whether content
// remains after the returned chunk so consumers page through large
// evidence with repeated bounded reads.
func ReadArtifactRange(root string, task store.Task, ref ArtifactRef, offset, length int64) ([]byte, bool, error) {
	if offset < 0 {
		return nil, false, errors.New("runlog: artifact offset must not be negative")
	}
	if length <= 0 {
		length = DefaultArtifactReadLength
	}
	length = min(length, MaxArtifactReadLength)
	resolved := ResolveArtifact(root, task, ref)
	if resolved.Status != ArtifactStatusOK {
		return nil, false, errors.New("runlog: " + resolved.Cause)
	}
	if offset > ref.Size {
		return nil, false, errors.New("runlog: artifact offset is past the retained content")
	}
	relDir, err := artifactRelDir(task, ref.WorkerID, ref.TurnID)
	if err != nil {
		return nil, false, err
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		return nil, false, err
	}
	defer scope.Close()
	file, err := scope.OpenFile(filepath.Join(relDir, ref.Name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, fmt.Errorf("runlog: open managed artifact: %w", err)
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, false, fmt.Errorf("runlog: seek managed artifact: %w", err)
	}
	read := min(length, ref.Size-offset)
	data, err := io.ReadAll(io.LimitReader(file, read))
	if err != nil {
		return nil, false, fmt.Errorf("runlog: read managed artifact: %w", err)
	}
	return data, offset+int64(len(data)) < ref.Size, nil
}
