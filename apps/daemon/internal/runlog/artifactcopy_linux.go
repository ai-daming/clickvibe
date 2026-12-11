//go:build linux

package runlog

import (
	"io"
	"os"
	"syscall"
)

// Extent discovery is a Linux lseek facility: SEEK_DATA (3) and SEEK_HOLE
// (4) locate the next data extent and the next hole from a start offset,
// and unsupported filesystems report the request as an error the caller can
// classify. The whences must stay behind this build tag: other platforms
// either lack them or silently reinterpret them — darwin treats whence 3 as
// SEEK_END and whence 4 as SEEK_SET — so a probe there reports a sparse
// source as all holes and a retention would publish a file of pure holes.
const (
	seekData = 3 // lseek whence: next data extent
	seekHole = 4 // lseek whence: next hole extent
)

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
