//go:build darwin

package runlog

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// writeSparseSource writes head and tail into an otherwise empty file of
// the given size and returns its path.
func writeSparseSource(t *testing.T, size int64, head, tail string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sparse.bin")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte(head), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte(tail), size-int64(len(tail))); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRetainArtifactCloneKeepsSparseSourceSparse pins what the whole-file
// clone is for on darwin: a sparse source stays sparse in the managed copy
// instead of taking a dense pass's disk space, and the bytes between the
// head and the tail read back as the hole they are.
func TestRetainArtifactCloneKeepsSparseSourceSparse(t *testing.T) {
	// Large enough for the volume to keep the middle a hole.
	const size = 64 << 20
	head, tail := "sparse-head\n", "sparse-tail\n"
	source := writeSparseSource(t, size, head, tail)
	// The clone is a volume facility; a volume without it streams densely.
	if err := unix.Clonefile(source, filepath.Join(filepath.Dir(source), "probe"), 0); err != nil {
		t.Skipf("the temporary volume offers no clone: %v", err)
	}
	const dense = size / 512
	if blocks := allocatedBlocks(t, source); blocks >= dense/16 {
		t.Fatalf("the fixture is not sparse on this volume: %d blocks of %d", blocks, dense)
	}

	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	ref, err := RetainArtifact(root, task, "w-abc", 11, "sparse.bin", openArtifactSource(t, source))
	if err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "11", "sparse.bin")
	if blocks := allocatedBlocks(t, managed); blocks >= dense/16 {
		t.Fatalf("the managed copy of a sparse source takes %d blocks; a dense copy would take %d", blocks, dense)
	}
	if data, more, err := ReadArtifactRange(root, task, ref, 4096, 16); err != nil || !more || !bytes.Equal(data, make([]byte, 16)) {
		t.Fatalf("hole range of a cloned entry: %q more=%t (%v)", data, more, err)
	}
	if data, more, err := ReadArtifactRange(root, task, ref, 0, int64(len(head))); err != nil || !more || string(data) != head {
		t.Fatalf("head range: %q more=%t (%v)", data, more, err)
	}
	if data, more, err := ReadArtifactRange(root, task, ref, size-int64(len(tail)), MaxArtifactReadLength); err != nil || more || string(data) != tail {
		t.Fatalf("tail range: %q more=%t (%v)", data, more, err)
	}
	if info, err := os.Stat(managed); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cloned entry mode: %v (%v)", info, err)
	}
}

// TestRetainArtifactFlaggedSourceIsStreamedWithoutLeftovers pins the guard
// of the whole-file clone: a source that carries file flags is not cloned,
// because the clone would inherit them and could then neither be
// normalized nor removed. It is retained by the streaming copy, the
// published entry is a plain file, and no temp file is left behind.
func TestRetainArtifactFlaggedSourceIsStreamedWithoutLeftovers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	path := filepath.Join(t.TempDir(), "flagged.txt")
	const body = "flagged-evidence\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chflags(path, unix.UF_IMMUTABLE); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Chflags(path, 0) })

	ref, err := RetainArtifact(root, task, "w-abc", 12, "flagged.txt", openArtifactSource(t, path))
	if err != nil {
		t.Fatalf("a source with file flags was not retained: %v", err)
	}
	turn := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "12")
	info, err := os.Stat(filepath.Join(turn, "flagged.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if flags := darwinFileFlags(info); flags != 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("published entry carries flags %#x and mode %o; want none and 0600", flags, info.Mode().Perm())
	}
	if data, _, err := ReadArtifactRange(root, task, ref, 0, ref.Size); err != nil || string(data) != body {
		t.Fatalf("retained %q, want the flagged source's bytes (%v)", data, err)
	}
	if entries, err := os.ReadDir(turn); err != nil || len(entries) != 1 {
		t.Fatalf("the turn slot after retaining a flagged source: %+v (%v)", entries, err)
	}
}
