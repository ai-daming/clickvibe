package runlog

import (
	"bytes"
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
	"unicode"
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

var (
	// ErrArtifactNameRetained marks a refused publication: the managed name
	// already holds a different, completed entry. The worker layer renders
	// the rename-or-reuse recovery for this exact condition.
	ErrArtifactNameRetained = errors.New("managed artifact name is already retained")
	// ErrArtifactEntryNotPublishable marks a refused publication over an
	// entry that exists but cannot be a retained artifact.
	ErrArtifactEntryNotPublishable = errors.New("artifact entry is not publishable")
	// ErrArtifactEntryMissing marks a consumption-time read whose managed
	// entry no longer exists under its recorded reference. Its text is the
	// compact read-phase cause for the bounded diagnostic.
	ErrArtifactEntryMissing = errors.New("entry is missing")
	// ErrArtifactEntryUnusable marks a consumption-time read whose managed
	// entry exists but cannot serve as the recorded evidence (identity,
	// file type or size mismatch). Permanent, never retryable.
	ErrArtifactEntryUnusable = errors.New("managed artifact entry is unusable")
	// ErrArtifactOffsetInvalid marks a consumption-time read whose offset
	// lies outside the retained content. A caller input error, never
	// retryable: only a corrected range can make progress.
	ErrArtifactOffsetInvalid = errors.New("managed artifact offset is outside the retained content")
	// ErrArtifactRootUnavailable marks a consumption-time read whose task
	// log root is not configured or cannot be opened at all. Evidence stays
	// missing, but the condition stays distinguishable from an ordinary
	// missing entry: no listing of the same root can help until access is
	// restored, so callers render recovery for the root itself instead of
	// an entry listing or a retry against the same closed root.
	ErrArtifactRootUnavailable = errors.New("log root is unavailable")
)

const (
	// maxArtifactCauseRunes bounds one resolution cause line at the source
	// so every downstream diagnostic stays inside its own budget.
	maxArtifactCauseRunes = 512
	// artifactCompareChunk bounds one comparison step of an equal-size
	// collision; a collision never reads more than one retained artifact.
	artifactCompareChunk = 64 << 10
)

// errArtifactCloneUnavailable marks a refused whole-file clone attempt: the
// platform offers no clone facility (the fast path is darwin APFS CoW via
// fclonefileat(2)), the source is not a plain unflagged regular file, the
// clone was refused for any other reason, or its result does not hold the
// recorded size. Callers must fall back to the streaming copy, never fail
// the retention because the fast path is gone.
var errArtifactCloneUnavailable = errors.New("runlog: whole-file clone is unavailable")

// cloneArtifactFn is the whole-file clone attempt of one retention, a seam
// for exercising the streaming fallback directly.
var cloneArtifactFn = cloneArtifact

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

// artifactCauseLine collapses one underlying failure to a bounded single
// line so runlog causes stay safe to embed in any downstream diagnostic.
// Secret redaction stays at the boundary that knows its token vocabulary
// (worker and runner render causes through their own redacting summaries).
func artifactCauseLine(detail string) string {
	line := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)), " ")
	runes := []rune(line)
	if len(runes) > maxArtifactCauseRunes {
		return string(runes[:maxArtifactCauseRunes]) + "..."
	}
	return line
}

// RetainArtifact copies the open regular source file into the managed
// artifact store of one worker turn and returns its reference. Publication
// is create-if-absent: a completed reference is never overwritten. Equal
// size never stands for equal content, so a collision against an existing
// entry is resolved by comparing the actual bytes: a byte-identical retry
// (the uncertain-completion recovery of the same publication) succeeds
// idempotently with the completed reference, and different content fails
// with ErrArtifactNameRetained while naming the existing entry so the
// caller can rename or keep citing it. The copy preserves sparseness where
// the platform offers a whole-file clone (APFS CoW) or filesystem extent
// discovery (Linux SEEK_DATA/SEEK_HOLE), falls back to one dense pass
// elsewhere, and never reads the source twice beyond one collision
// comparison.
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
	switch same, conflict, err := checkRetainedEntry(scope, finalRel, ref, name, src); {
	case err != nil:
		return ArtifactRef{}, err
	case conflict != nil:
		return ArtifactRef{}, conflict
	case same:
		return ref, nil
	}
	tmpRel := filepath.Join(relDir, ".retain-"+uuid.NewString()+".tmp")
	// Best-effort whole-file clone first (APFS CoW on darwin): it preserves
	// the source sparseness and bytes without streaming. Every refusal — a
	// platform without the facility, a different volume, any other error —
	// falls back to the streaming copy below, so a clone failure can never
	// fail a retention that the streaming copy can complete. The temp file
	// never survives a failed attempt: the clone is created atomically or
	// not at all, and the remove covers the finalize steps.
	if err := cloneArtifactFn(scope, tmpRel, src, size); err != nil {
		_ = scope.Remove(tmpRel)
		dst, err := scope.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return ArtifactRef{}, fmt.Errorf("runlog: create artifact temp file: %w", err)
		}
		copyErr := copyArtifactContent(dst, src, size)
		syncErr := errors.Join(dst.Sync(), dst.Close())
		if copyErr != nil {
			_ = scope.Remove(tmpRel)
			return ArtifactRef{}, fmt.Errorf("runlog: retain artifact content: %s",
				artifactCauseLine(errors.Join(copyErr, syncErr).Error()))
		}
		if syncErr != nil {
			_ = scope.Remove(tmpRel)
			return ArtifactRef{}, fmt.Errorf("runlog: persist artifact temp file: %w", syncErr)
		}
	}
	// Create-if-absent publication: link(2) fails with EEXIST when another
	// publisher completed this slot first, so no path ever overwrites a
	// completed reference. The collision is resolved by comparing bytes
	// against the winning entry: identical content is the same publication
	// (idempotent success), different content is a refused independent
	// publish that never touches the completed entry.
	if err := scope.Link(tmpRel, finalRel); err != nil {
		_ = scope.Remove(tmpRel)
		if errors.Is(err, syscall.EEXIST) {
			switch same, conflict, err := checkRetainedEntry(scope, finalRel, ref, name, src); {
			case err != nil:
				return ArtifactRef{}, fmt.Errorf("runlog: artifact name %q was retained concurrently and its entry cannot be resolved; retry to resolve the entry: %w", name, err)
			case conflict != nil:
				return ArtifactRef{}, conflict
			case same:
				return ref, nil
			default:
				return ArtifactRef{}, fmt.Errorf("runlog: artifact name %q was retained concurrently and its entry disappeared; retry to resolve the entry", name)
			}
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

// checkRetainedEntry resolves an existing managed entry against an incoming
// publication of the same name. It returns same=true when the entry already
// holds exactly the incoming bytes (the idempotent completion of this very
// publication), conflict when a different completed entry is retained — the
// error carries the existing reference and wraps ErrArtifactNameRetained —
// and a nil pair when the name is free again after the existence check, so
// the caller can proceed with its own create-if-absent publication. Size is
// never treated as content: equal-size collisions are decided by comparing
// the actual bytes.
func checkRetainedEntry(scope *os.Root, finalRel string, incoming ArtifactRef, name string, src *os.File) (same bool, conflict error, err error) {
	existing, err := scope.Lstat(finalRel)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("runlog: inspect artifact entry %s: %s", incoming.String(), artifactCauseLine(err.Error()))
	}
	if !existing.Mode().IsRegular() {
		return false, fmt.Errorf("runlog: artifact entry %q is not a regular file; publication refused: %w",
			name, ErrArtifactEntryNotPublishable), nil
	}
	if existing.Size() != incoming.Size {
		existingRef := ArtifactRef{TaskID: incoming.TaskID, WorkerID: incoming.WorkerID, TurnID: incoming.TurnID,
			Size: existing.Size(), PubID: artifactPubID(incoming.TaskID, incoming.WorkerID, incoming.TurnID, existing.Size()), Name: name}
		return false, fmt.Errorf("runlog: retained artifact %s already holds this name with size %d: %w",
			existingRef.String(), existing.Size(), ErrArtifactNameRetained), nil
	}
	matches, err := artifactContentMatches(scope, finalRel, src, incoming.Size)
	if errors.Is(err, os.ErrNotExist) {
		// The entry vanished after the existence check: the slot is free
		// again and the caller proceeds with its own publication.
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if matches {
		return true, nil, nil
	}
	return false, fmt.Errorf("runlog: retained artifact %s already holds this name with different content: %w",
		incoming.String(), ErrArtifactNameRetained), nil
}

// artifactContentMatches reports whether the retained entry holds exactly
// the first size bytes of src. The comparison streams both sides in bounded
// chunks and ends only when both sides end at size together; a source that
// changed during the comparison is an error, never a silent match.
func artifactContentMatches(scope *os.Root, finalRel string, src *os.File, size int64) (bool, error) {
	retained, err := scope.OpenFile(finalRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		// A raced-away entry surfaces as ErrNotExist so the caller can
		// treat the slot as free again instead of a content conflict.
		return false, fmt.Errorf("runlog: open retained artifact for comparison: %w", err)
	}
	defer retained.Close()
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return false, fmt.Errorf("runlog: rewind artifact source: %w", err)
	}
	incoming := make([]byte, artifactCompareChunk)
	stored := make([]byte, artifactCompareChunk)
	var compared int64
	for compared < size {
		want := int(min(int64(len(incoming)), size-compared))
		nIn, errIn := io.ReadFull(src, incoming[:want])
		nStored, errStored := io.ReadFull(retained, stored[:want])
		if errIn != nil || errStored != nil {
			// A short side means the entry no longer holds the recorded
			// size of this publication.
			return false, nil
		}
		if !bytes.Equal(incoming[:nIn], stored[:nStored]) {
			return false, nil
		}
		compared += int64(nIn)
	}
	// The retained entry must end exactly at size; a longer tail is a
	// different entry.
	var tail [1]byte
	if n, err := retained.Read(tail[:]); n > 0 {
		return false, nil
	} else if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("runlog: compare retained artifact tail: %w", err)
	}
	if info, err := src.Stat(); err != nil || info.Size() != size {
		return false, errors.New("runlog: artifact source changed during retention")
	}
	return true, nil
}

// copyArtifactContent produces exactly size bytes at the destination,
// skipping holes when the filesystem can report extents so a GB-scale
// sparse fixture stays sparse on disk. Platforms without extent discovery
// take one dense pass. They must not be probed with the Linux whences:
// darwin numbers them the other way round (SEEK_HOLE 3, SEEK_DATA 4 against
// Linux's SEEK_DATA 3, SEEK_HOLE 4), so the probe asked for a hole first,
// copied nothing, and retentions published files of pure zeros.
func copyArtifactContent(dst, src *os.File, size int64) error {
	_, holeErr := copyDataExtents(dst, src, size)
	if holeErr == nil {
		return finalizeArtifactCopy(dst, src, size)
	}
	// Extent discovery is unsupported or failed here: fall back to one dense pass.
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
	// The dense pass ends on the same check as the extent pass, so a source
	// that moved under the copy fails the retention on every platform.
	return finalizeArtifactCopy(dst, src, size)
}

// finalizeArtifactCopy materializes a trailing hole and verifies that the
// destination holds exactly the recorded size of an unchanged source. Every
// deviation is an error: a destination past the recorded size or a source
// that moved under the copy must fail the retention, never publish short or
// padded evidence. Its causes are bounded single lines like every other
// runlog failure, whatever the underlying PathError carries.
func finalizeArtifactCopy(dst, src *os.File, size int64) error {
	if info, err := dst.Stat(); err != nil {
		return fmt.Errorf("runlog: stat artifact copy: %s", artifactCauseLine(err.Error()))
	} else if info.Size() > size {
		return errors.New("runlog: artifact destination grew beyond the recorded size")
	} else if info.Size() < size {
		if err := dst.Truncate(size); err != nil {
			return fmt.Errorf("runlog: size artifact copy: %s", artifactCauseLine(err.Error()))
		}
	}
	if info, err := src.Stat(); err != nil || info.Size() != size {
		return errors.New("runlog: artifact source changed during retention")
	}
	return nil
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
		detail := "cannot open the log root: " + artifactErrnoDetail(err)
		if root == "" {
			detail = "log root is not configured"
		}
		return nil, false, fmt.Errorf("runlog: list artifact entries: %w", &ArtifactRootError{Detail: detail})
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
	// RootUnavailable reports that resolution could not reach the log scope
	// at all: the root is not configured or cannot be opened. The status
	// stays Missing — an unavailable root never proves or disproves an
	// entry — while the flag lets callers offer recovery for the root
	// instead of an entry listing that would hit the same closed root.
	RootUnavailable bool
}

const (
	ArtifactStatusOK      = "ok"
	ArtifactStatusMissing = "missing"
	ArtifactStatusInvalid = "invalid"
)

// ArtifactRootError carries the bounded, path-free detail of one
// root-unavailable read: the concrete errno text of the actual open
// failure, or the notice that the root is not configured at all. It always
// unwraps to ErrArtifactRootUnavailable, so callers classify the condition
// with errors.Is while errors.As yields the concrete detail for
// task-authenticated diagnostics.
type ArtifactRootError struct {
	// Detail is the bounded, single-line, path-free root failure cause.
	Detail string
}

func (e *ArtifactRootError) Error() string {
	return ErrArtifactRootUnavailable.Error() + ": " + e.Detail
}

func (e *ArtifactRootError) Unwrap() error { return ErrArtifactRootUnavailable }

// ResolveArtifact resolves the exact managed entry of ref under the task's
// log scope. It is metadata-only and never reads content. The cause names
// the resolution phase and the actual distinguishable failure — a missing
// entry is ArtifactStatusMissing, a root that is not configured or cannot
// be opened is ArtifactStatusMissing with RootUnavailable set, and any
// other inspection or open failure is ArtifactStatusInvalid with the
// bounded concrete cause — while the exact reference is supplied by the
// caller's rendering (runlog range-read errors and worker diagnostics carry
// it once). A missing, unreachable or unreadable entry is a resolution
// result, not a proof: callers must treat it as missing evidence.
func ResolveArtifact(root string, task store.Task, ref ArtifactRef) ArtifactResolution {
	resolution, _ := resolveArtifactEntry(root, task, ref)
	return resolution
}

// resolveArtifactEntry performs the metadata-only entry check and returns
// the caller-facing resolution plus the compact entry detail used by the
// bounded range-read errors: one line that distinguishes not-found from any
// other I/O failure without naming paths or repeating the reference.
func resolveArtifactEntry(root string, task store.Task, ref ArtifactRef) (ArtifactResolution, string) {
	if root == "" {
		return ArtifactResolution{Status: ArtifactStatusMissing, RootUnavailable: true,
			Cause: "managed artifact resolution is unavailable: log root is not configured"}, "log root is not configured"
	}
	relDir, err := artifactRelDir(task, ref.WorkerID, ref.TurnID)
	if err != nil {
		return ArtifactResolution{Status: ArtifactStatusInvalid,
			Cause: "managed artifact resolution identity is invalid"}, "reference identity is invalid"
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		detail := "cannot open the log root: " + artifactErrnoDetail(err)
		return ArtifactResolution{Status: ArtifactStatusMissing, RootUnavailable: true,
			Cause: "managed artifact resolution " + detail}, detail
	}
	defer scope.Close()
	finalRel := filepath.Join(relDir, ref.Name)
	info, err := scope.Lstat(finalRel)
	if errors.Is(err, os.ErrNotExist) {
		return ArtifactResolution{Status: ArtifactStatusMissing,
			Cause: "managed artifact resolution: entry is missing"}, "entry is missing"
	}
	if err != nil {
		detail := "cannot inspect the entry: " + artifactErrnoDetail(err)
		return ArtifactResolution{Status: ArtifactStatusInvalid,
			Cause: "managed artifact resolution " + detail}, detail
	}
	if !info.Mode().IsRegular() {
		return ArtifactResolution{Status: ArtifactStatusInvalid,
			Cause: "managed artifact resolution: entry is not a regular file"}, "entry is not a regular file"
	}
	if info.Size() != ref.Size {
		detail := fmt.Sprintf("entry size %d does not match the recorded size %d", info.Size(), ref.Size)
		return ArtifactResolution{Status: ArtifactStatusInvalid,
			Cause: "managed artifact resolution: " + detail}, detail
	}
	// Openability is the last check; no content is read.
	file, err := scope.OpenFile(finalRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		detail := "cannot open the entry: " + artifactErrnoDetail(err)
		return ArtifactResolution{Status: ArtifactStatusInvalid,
			Cause: "managed artifact resolution " + detail}, detail
	}
	_ = file.Close()
	return ArtifactResolution{Status: ArtifactStatusOK, Size: ref.Size}, ""
}

// artifactErrnoDetail reduces an I/O failure to its concrete, bounded,
// path-free cause: the errno text when one is available, otherwise the
// folded single-line error of the innermost cause. Not-found therefore
// stays distinguishable from every other I/O failure without leaking local
// paths into shared evidence — including open-root failures whose concrete
// errno text rides plain wrappers instead of an exposed errno value.
func artifactErrnoDetail(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	for inner := errors.Unwrap(err); inner != nil; inner = errors.Unwrap(inner) {
		err = inner
	}
	return artifactCauseLine(err.Error())
}

// ReadArtifactRange reads one bounded range of the managed entry, offset
// and length clamped to the recorded size. It reports whether content
// remains after the returned chunk so consumers page through large
// evidence with repeated bounded reads. Errors name the phase, the exact
// reference and the concrete cause; a missing entry wraps
// ErrArtifactEntryMissing so callers can distinguish not-found from any
// other I/O failure.
func ReadArtifactRange(root string, task store.Task, ref ArtifactRef, offset, length int64) ([]byte, bool, error) {
	reference := ref.String()
	if offset < 0 {
		return nil, false, fmt.Errorf("runlog: managed artifact read of %s: %w", reference, ErrArtifactOffsetInvalid)
	}
	if length <= 0 {
		length = DefaultArtifactReadLength
	}
	length = min(length, MaxArtifactReadLength)
	resolved, detail := resolveArtifactEntry(root, task, ref)
	if resolved.Status != ArtifactStatusOK {
		if resolved.RootUnavailable {
			// An unavailable root keeps the evidence missing but stays
			// distinguishable from an ordinary missing entry: the bounded
			// path-free cause rides a classified error so no caller can
			// mistake a closed root for an entry a listing could still find.
			return nil, false, fmt.Errorf("runlog: managed artifact read of %s: %w",
				reference, &ArtifactRootError{Detail: detail})
		}
		if resolved.Status == ArtifactStatusMissing {
			return nil, false, fmt.Errorf("runlog: managed artifact read of %s: %w", reference, ErrArtifactEntryMissing)
		}
		return nil, false, fmt.Errorf("runlog: managed artifact read of %s: %s: %w", reference, detail, ErrArtifactEntryUnusable)
	}
	if offset > ref.Size {
		return nil, false, fmt.Errorf("runlog: managed artifact read of %s: offset %d is past the retained size %d: %w",
			reference, offset, ref.Size, ErrArtifactOffsetInvalid)
	}
	relDir, err := artifactRelDir(task, ref.WorkerID, ref.TurnID)
	if err != nil {
		return nil, false, err
	}
	scope, err := os.OpenRoot(root)
	if err != nil {
		// The root closed between resolution and the range open: the same
		// classified root-unavailable condition as the resolution phase,
		// with the same bounded path-free errno cause.
		return nil, false, fmt.Errorf("runlog: managed artifact read of %s: %w",
			reference, &ArtifactRootError{Detail: "cannot open the log root: " + artifactErrnoDetail(err)})
	}
	defer scope.Close()
	file, err := scope.OpenFile(filepath.Join(relDir, ref.Name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, fmt.Errorf("runlog: managed artifact read of %s cannot open the entry: %w", reference, err)
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, false, fmt.Errorf("runlog: managed artifact read of %s cannot seek: %w", reference, err)
	}
	read := min(length, ref.Size-offset)
	data, err := io.ReadAll(io.LimitReader(file, read))
	if err != nil {
		return nil, false, fmt.Errorf("runlog: managed artifact read of %s failed: %w", reference, err)
	}
	return data, offset+int64(len(data)) < ref.Size, nil
}
