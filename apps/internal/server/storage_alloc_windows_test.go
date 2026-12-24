//go:build windows

package server

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSegment(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestWindowsMeasureAllocationHardLink verifies handle-based file
// metering: physical allocation, per-file identity and link counts, and
// the unknown outcomes for missing files and non-regular files.
func TestWindowsMeasureAllocationHardLink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "segment.log")
	writeSegment(t, path, 4096)

	a, err := measureAllocation(path)
	if err != nil {
		t.Fatalf("measureAllocation: %v", err)
	}
	if a.links != 1 {
		t.Fatalf("links = %d, want 1", a.links)
	}
	if a.key[0] == 0 && a.key[1] == 0 {
		t.Fatalf("key = %v, want a real volume/file identity, never unknown", a.key)
	}
	again, err := measureAllocation(path)
	if err != nil || again.key != a.key {
		t.Fatalf("second measure key = %v, %v; want the same identity %v", again.key, err, a.key)
	}
	if a.bytes <= 0 {
		t.Fatalf("physical allocation = %d, want the real allocated bytes", a.bytes)
	}

	link := filepath.Join(dir, "segment-link.log")
	if err := os.Link(path, link); err != nil {
		t.Fatalf("os.Link: %v", err)
	}
	b, err := measureAllocation(link)
	if err != nil {
		t.Fatalf("measureAllocation(link): %v", err)
	}
	if b.key != a.key {
		t.Fatalf("hard link identity differs: %+v vs %+v", a.key, b.key)
	}
	if b.links != 2 {
		t.Fatalf("links after os.Link = %d, want 2", b.links)
	}
	if b.bytes != a.bytes {
		t.Fatalf("hard link allocation changed: %d vs %d", b.bytes, a.bytes)
	}

	if _, err := measureAllocation(filepath.Join(dir, "missing.log")); !os.IsNotExist(err) {
		t.Fatalf("missing file error = %v, want not-exist", err)
	}
	if _, err := measureAllocation(dir); err == nil {
		t.Fatal("directory must be reported unavailable, not measured")
	}
}

// TestWindowsObservationReleased verifies that the held handle keeps
// judging the original: after the path is removed the observed inode's
// link count drops and released() reports its full allocation, never a
// pathname re-read.
func TestWindowsObservationReleased(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "segment.log")
	writeSegment(t, path, 8192)

	o := observeAllocation([]string{path})
	if !o.complete {
		t.Fatal("observation incomplete")
	}
	t.Cleanup(o.close)
	before := o.before
	if len(before) != 1 {
		t.Fatalf("observed files = %d, want 1", len(before))
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	delta := o.released([]string{path})
	if delta == nil {
		t.Fatal("released = nil, want the removed original's allocation")
	}
	var want int64
	for _, a := range before {
		want = a.bytes
	}
	if *delta != want {
		t.Fatalf("released = %d, want %d", *delta, want)
	}
}

// TestWindowsWalkMeasuredHardLinkDedup verifies that walkMeasured counts
// a hard-linked file once: both names resolve to a verified volume/file
// identity, so the second site is a dedup hit, not an independent file,
// and the walk reports no error.
func TestWindowsWalkMeasuredHardLinkDedup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "segment.log")
	writeSegment(t, path, 4096)
	link := filepath.Join(dir, "segment-link.log")
	if err := os.Link(path, link); err != nil {
		t.Fatalf("os.Link: %v", err)
	}
	total, err := walkMeasured(dir, map[[2]uint64]bool{})
	if err != nil {
		t.Fatalf("walkMeasured: %v", err)
	}
	if total != 4096 {
		t.Fatalf("total = %d, want 4096 counted once", total)
	}
}

// TestWindowsFsBlockSize verifies the GetDiskFreeSpaceW allocation-unit
// reading through the real volume root: a usable directory reports a
// positive block size, an unusable path is a failure, never zero.
func TestWindowsFsBlockSize(t *testing.T) {
	block, ok := fsBlockSize(t.TempDir())
	if !ok || block <= 0 {
		t.Fatalf("fsBlockSize = %d, %v; want a positive block size", block, ok)
	}
	if block, ok := fsBlockSize(filepath.Join(t.TempDir(), "missing")); ok || block != 0 {
		t.Fatalf("fsBlockSize(missing) = %d, %v; want unknown", block, ok)
	}
}

// TestWindowsAllocationForBinding verifies that allocationFor binds the
// facts to the caller's own FileInfo: the caller's Lstat must still name
// the file the handle was opened for, and a directory or a replaced
// path is never measured.
func TestWindowsAllocationForBinding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "segment.log")
	writeSegment(t, path, 4096)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	a, ok := allocationFor(path, info)
	if !ok || a.bytes <= 0 || a.links != 1 {
		t.Fatalf("allocationFor = %+v, %v; want measured regular file", a, ok)
	}
	if _, ok := allocationFor(dir, dirInfo(t, dir)); ok {
		t.Fatal("directory must be unmeasurable")
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if _, ok := allocationFor(path, info); ok {
		t.Fatal("stale FileInfo must not measure the replacement")
	}
}

func dirInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(dir): %v", err)
	}
	return info
}

// TestWindowsReadStorageDisk verifies the GetDiskFreeSpaceExW capacity
// reading: free is the space available to this caller, and the inode
// counters stay zero (unknown) so inode pressure is skipped.
func TestWindowsReadStorageDisk(t *testing.T) {
	dir := t.TempDir()
	disk, err := readStorageDisk(dir)
	if err != nil {
		t.Fatalf("readStorageDisk: %v", err)
	}
	if disk.State != "measured" || disk.TotalBytes <= 0 {
		t.Fatalf("disk = %+v, want measured with a positive total", disk)
	}
	if disk.FreeBytes <= 0 || disk.FreeBytes > disk.TotalBytes {
		t.Fatalf("free = %d, want within (0, %d]", disk.FreeBytes, disk.TotalBytes)
	}
	if disk.InodesTotal != 0 || disk.InodesFree != 0 {
		t.Fatalf("inode counters = %d/%d, want unknown (0/0)", disk.InodesFree, disk.InodesTotal)
	}
	if block, ok := fsBlockSize(dir); !ok || block <= 0 {
		t.Fatalf("fsBlockSize = %d, %v; want a positive allocation unit", block, ok)
	}
	if _, err := readStorageDisk(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("readStorageDisk(missing) must fail, never report a fake volume")
	}
}
