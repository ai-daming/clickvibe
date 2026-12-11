//go:build darwin

package runlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// cloneArtifact is the fast path of one retention on darwin: fclonefileat(2)
// makes an APFS copy-on-write clone of the open source, so a GB-scale sparse
// source stays sparse on the log volume and the bytes are faithful without
// streaming. The source is named by its descriptor and the destination by
// the directory the root resolves, so the clone is a snapshot of exactly the
// file that was opened and is created exactly where the retention puts its
// temp file, whatever now lives at the source path.
//
// A clone carries every attribute of its source, so the fast path is taken
// only for a plain regular file without file flags: an inherited immutable
// or append-only flag would put the temp file beyond the reach of the step
// that normalizes it and of the removal a failed attempt needs.
//
// Every error means the caller has no usable clone. A refusal before a clone
// exists — another volume, a volume without clones, any other error — and a
// clone that does not hold the recorded size are reported with
// errArtifactCloneUnavailable; a failure to normalize or persist an existing
// clone is reported as the retention failure it is. Either way the caller
// removes what is left and falls back to the streaming copy. A success means
// the temp file holds exactly the recorded size and reads like a streamed
// copy.
func cloneArtifact(scope *os.Root, tmpRel string, src *os.File, size int64) error {
	unavailable := func(cause error) error {
		return fmt.Errorf("%w: %s", errArtifactCloneUnavailable, artifactCauseLine(cause.Error()))
	}
	info, err := src.Stat()
	if err != nil {
		return unavailable(err)
	}
	if !info.Mode().IsRegular() {
		return unavailable(errors.New("source is not a regular file"))
	}
	if flags := darwinFileFlags(info); flags != 0 {
		return unavailable(fmt.Errorf("source carries file flags %#x", flags))
	}
	// The directory is resolved inside the root; the clone is then created
	// in it under the leaf name, which must not exist yet.
	dir, err := scope.Open(filepath.Dir(tmpRel))
	if err != nil {
		return unavailable(err)
	}
	defer dir.Close()
	if err := unix.Fclonefileat(int(src.Fd()), int(dir.Fd()), filepath.Base(tmpRel), unix.CLONE_NOOWNERCOPY); err != nil {
		return unavailable(err)
	}
	dst, err := scope.OpenFile(tmpRel, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("runlog: open cloned artifact temp file: %w", err)
	}
	// A clone is a whole-file snapshot: it holds exactly the recorded size
	// or the source moved under the retention. There is no trailing hole to
	// materialize and nothing is padded.
	if stored, err := dst.Stat(); err != nil || stored.Size() != size {
		_ = dst.Close()
		return unavailable(errors.New("clone does not hold the recorded size"))
	}
	if err := dst.Chmod(0o600); err != nil {
		_ = dst.Close()
		return fmt.Errorf("runlog: set cloned artifact mode: %w", err)
	}
	if err := errors.Join(dst.Sync(), dst.Close()); err != nil {
		return fmt.Errorf("runlog: persist cloned artifact temp file: %w", err)
	}
	return nil
}

// darwinFileFlags reports the file flags (chflags(2)) of a source. A stat
// result that does not carry them reads as flagged, so the fast path stays
// off wherever it cannot be judged.
func darwinFileFlags(info os.FileInfo) uint32 {
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		return sys.Flags
	}
	return ^uint32(0)
}
