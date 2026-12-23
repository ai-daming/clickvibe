package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type fileAllocation struct {
	key   [2]uint64
	bytes int64
	links uint64
}

func allocatedFile(info fs.FileInfo) (fileAllocation, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Blocks < 0 {
		return fileAllocation{}, false
	}
	return fileAllocation{
		key:   [2]uint64{uint64(st.Dev), uint64(st.Ino)},
		bytes: st.Blocks * 512, // stat reports 512-byte blocks on macOS and Linux.
		links: uint64(st.Nlink),
	}, true
}

func measureAllocation(path string) (fileAllocation, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileAllocation{}, err
	}
	allocation, ok := allocatedFile(info)
	if !info.Mode().IsRegular() || !ok {
		return fileAllocation{}, fmt.Errorf("file allocation unavailable")
	}
	return allocation, nil
}

func physicalReclaimEstimate(paths []string) *int64 {
	allocations := map[[2]uint64]fileAllocation{}
	targetLinks := map[[2]uint64]uint64{}
	for _, path := range paths {
		if err := checkInventoryParents(resolveHostAlias(filepath.Dir(path))); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return nil
		}
		allocation, err := measureAllocation(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil
		}
		allocations[allocation.key] = allocation
		targetLinks[allocation.key]++
	}
	var total int64
	for key, allocation := range allocations {
		if targetLinks[key] == allocation.links {
			total += allocation.bytes
		}
	}
	return &total
}

// Rewriting typically allocates whole filesystem blocks. This is a
// preview. The executor measures the actual replacement's allocation.
func physicalRewriteEstimate(path string, replacement int64) *int64 {
	allocated := physicalReclaimEstimate([]string{path})
	if allocated == nil || *allocated == 0 {
		return allocated
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(filepath.Dir(path), &stat); err != nil || stat.Bsize == 0 {
		return nil
	}
	block := int64(stat.Bsize)
	projected := (replacement + block - 1) / block * block
	estimate := max(0, *allocated-projected)
	return &estimate
}

// Retain a descriptor for every distinct original inode. After the operation
// fstat can still tell whether its final link was removed, even if an outside
// directory shares it or the target path now names a replacement.
type allocationObservation struct {
	files    map[[2]uint64]*os.File
	before   map[[2]uint64]fileAllocation
	complete bool
}

func observeAllocation(paths []string) allocationObservation {
	o := allocationObservation{
		files: map[[2]uint64]*os.File{}, before: map[[2]uint64]fileAllocation{}, complete: true,
	}
	for _, path := range paths {
		if err := checkInventoryParents(resolveHostAlias(filepath.Dir(path))); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				o.complete = false
			}
			continue
		}
		f, info, err := openRegularNoFollow(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			o.complete = false
			continue
		}
		a, ok := allocatedFile(info)
		if !ok {
			o.complete = false
		}
		if !ok || o.files[a.key] != nil {
			f.Close()
			continue
		}
		o.files[a.key], o.before[a.key] = f, a
	}
	return o
}

func (o allocationObservation) close() {
	for key, f := range o.files {
		f.Close()
		delete(o.files, key)
	}
}

// released verifies the allocation delta of the affected content. A new
// replacement reduces the release; removing a link to a kept inode adds
// nothing. Interrupted operations without the original descriptors cannot
// reconstruct the same evidence from expected bytes or a missing pathname.
func (o allocationObservation) released(paths []string) *int64 {
	if !o.complete {
		return nil
	}
	var delta int64
	for key, f := range o.files {
		info, err := f.Stat()
		if err != nil {
			return nil
		}
		current, ok := allocatedFile(info)
		if !ok {
			return nil
		}
		if current.links == 0 {
			delta += o.before[key].bytes
		}
	}
	seen := map[[2]uint64]bool{}
	for _, path := range paths {
		if err := checkInventoryParents(resolveHostAlias(filepath.Dir(path))); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			continue
		}
		a, err := measureAllocation(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil
		}
		if _, existed := o.before[a.key]; !existed && !seen[a.key] {
			delta -= a.bytes
			seen[a.key] = true
		}
	}
	delta = max(0, delta)
	return &delta
}

func (s *Server) noteCleanupPersistence(err error, runs []p.CleanupBatch) {
	for _, run := range runs {
		if err != nil {
			run.Failure = "cleanup record write failed: " + Safe(err)
			s.recordStorageReclaimWriteFailure(run)
		} else {
			s.recordStorageReclaim(run)
		}
	}
}

// The bounded preview history may discard a settled batch only after its
// durable timeline fact is acknowledged. Upserts of existing runs can
// always proceed, including reconciliation of an interrupted batch.
func upsertCleanupHistory(runs []p.CleanupBatch, run p.CleanupBatch, limit int, preserve func(p.CleanupBatch) bool) ([]p.CleanupBatch, error) {
	for i := range runs {
		if runs[i].Batch == run.Batch {
			runs[i] = run
			return runs, nil
		}
	}
	for len(runs) >= limit {
		if runs[0].State == "started" || !preserve(runs[0]) {
			return nil, errors.New("cleanup history is full and its oldest batch could not be preserved")
		}
		runs = runs[1:]
	}
	return append(runs, run), nil
}
