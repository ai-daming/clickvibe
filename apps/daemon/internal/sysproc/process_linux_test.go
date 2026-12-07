//go:build linux

package sysproc

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestInspectProcessStatReadError(t *testing.T) {
	const pid = 123
	const statPath = "/proc/123/stat"
	for _, tc := range []struct {
		name       string
		op         string
		errno      syscall.Errno
		wantAbsent bool
	}{
		{"missing", "open", syscall.ENOENT, true},
		{"exited_during_read", "read", syscall.ESRCH, true},
		{"permission_denied", "open", syscall.EACCES, false},
		{"io_error", "read", syscall.EIO, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readErr := &os.PathError{Op: tc.op, Path: statPath, Err: tc.errno}
			_, err := inspectProcessWithStatReader(pid, func(path string) ([]byte, error) {
				if path != statPath {
					t.Fatalf("stat path = %q, want %q", path, statPath)
				}
				return nil, readErr
			})
			if absent := errors.Is(err, ErrProcessAbsent); absent != tc.wantAbsent {
				t.Fatalf("inspectProcessWithStatReader() = %v, want absence = %t", err, tc.wantAbsent)
			}
			if !tc.wantAbsent && (!errors.Is(err, readErr) || !strings.Contains(err.Error(), readErr.Error())) {
				t.Fatalf("inspectProcessWithStatReader() = %v, want original diagnostic %q", err, readErr)
			}
		})
	}
}
