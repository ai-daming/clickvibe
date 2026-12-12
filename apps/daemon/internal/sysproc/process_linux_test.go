//go:build linux

package sysproc

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

// TestInspectProcessWithReadFileClassifiesTerminalStates pins the state
// character classification against deterministic procfs input. A task
// sampled between death and its reaping release carries its exact
// recorded identity in one of two terminal states, 'Z' (EXIT_ZOMBIE) or
// 'X' (EXIT_DEAD); both are terminated and must classify as zombie so a
// single-shot identity check can never report them as live. Every other
// observed state stays live.
func TestInspectProcessWithReadFileClassifiesTerminalStates(t *testing.T) {
	const pid = 4242
	const startTicks = "10929118"
	stat := func(state string) []byte {
		// fields[19] after the comm parenthesis is starttime (field 22).
		line := fmt.Sprintf("%d (fixture) %s", pid, state)
		for i := 0; i < 18; i++ {
			line += " 0"
		}
		return []byte(line + " " + startTicks)
	}
	id, err := bootID()
	if err != nil {
		t.Fatalf("read boot id: %v", err)
	}
	for _, tc := range []struct {
		state      string
		wantZombie bool
	}{
		{"X", true},
		{"Z", true},
		{"R", false},
		{"S", false},
		{"D", false},
		{"T", false},
	} {
		t.Run(fmt.Sprintf("state_%s", tc.state), func(t *testing.T) {
			state, err := inspectProcessWithReadFile(pid, func(string) ([]byte, error) {
				return stat(tc.state), nil
			})
			if err != nil {
				t.Fatalf("err = %v, want a parsed state", err)
			}
			if state.zombie != tc.wantZombie {
				t.Fatalf("state %q classified zombie = %t, want %t", tc.state, state.zombie, tc.wantZombie)
			}
			wantMarker := "linux/" + id + "/" + startTicks
			if state.marker != wantMarker {
				t.Fatalf("marker = %q, want %q", state.marker, wantMarker)
			}
		})
	}
}

// TestInspectProcessWithReadFilePathErrors injects realistic procfs
// *os.PathError values into inspectProcessWithReadFile. Read ESRCH (the
// process exits between open and read) and open ENOENT (already reaped)
// mean the process is absent; other failures must fail closed while
// retaining the original PathError with the sysproc stat path context.
func TestInspectProcessWithReadFilePathErrors(t *testing.T) {
	const pid = 4242
	wantPath := fmt.Sprintf("/proc/%d/stat", pid)
	for _, tc := range []struct {
		name   string
		op     string
		err    error
		absent bool
	}{
		{"read ESRCH means absent", "read", syscall.ESRCH, true},
		{"open ENOENT means absent", "open", syscall.ENOENT, true},
		{"read EIO fails closed", "read", syscall.EIO, false},
		{"open EACCES fails closed", "open", syscall.EACCES, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pathErr := &os.PathError{Op: tc.op, Path: wantPath, Err: tc.err}
			var gotPath string
			state, err := inspectProcessWithReadFile(pid, func(p string) ([]byte, error) {
				gotPath = p
				return nil, pathErr
			})
			if gotPath != wantPath {
				t.Fatalf("readFile path = %q, want %q", gotPath, wantPath)
			}
			if state.zombie || state.marker != "" || !state.start.IsZero() {
				t.Fatalf("state = %+v, want zero state on failure", state)
			}
			if tc.absent {
				if !errors.Is(err, ErrProcessAbsent) {
					t.Fatalf("err = %v, want ErrProcessAbsent", err)
				}
				return
			}
			if errors.Is(err, ErrProcessAbsent) {
				t.Fatalf("err = %v, must not be ErrProcessAbsent", err)
			}
			if !errors.Is(err, pathErr) || !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want it to retain the injected %s PathError (%v)", err, tc.op, pathErr)
			}
			wantCtx := "sysproc: read " + wantPath
			if !strings.Contains(err.Error(), wantCtx) {
				t.Fatalf("err = %q, want it to keep %q context", err, wantCtx)
			}
		})
	}
}
