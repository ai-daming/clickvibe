//go:build windows

package protocol

import (
	"math"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestProcessStartMatchesSameProcessWindows: the start marker of the current
// process is stable across reads — repeated reads of the same live process
// must return the identical non-empty marker.
func TestProcessStartMatchesSameProcessWindows(t *testing.T) {
	pid := windows.GetCurrentProcessId()
	first, err := ProcessStart(int(pid))
	if err != nil || first == "" {
		t.Fatalf("ProcessStart(%d): %q %v", pid, first, err)
	}
	second, err := ProcessStart(int(pid))
	if err != nil || second != first {
		t.Fatalf("the start marker must be stable: %q vs %q (%v)", first, second, err)
	}
	for _, ch := range first {
		if ch < '0' || ch > '9' {
			t.Fatalf("the start marker must be decimal ticks: %q", first)
		}
	}
}

// TestProcessStartMatchesRealHandleWindows: the pid path and a real handle
// to the same process must agree on the start marker.
func TestProcessStartMatchesRealHandleWindows(t *testing.T) {
	pid := int(windows.GetCurrentProcessId())
	byPid, err := ProcessStart(pid)
	if err != nil {
		t.Fatalf("ProcessStart(%d): %v", pid, err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d): %v", pid, err)
	}
	defer windows.CloseHandle(h)
	byHandle, err := ProcessStartHandle(h)
	if err != nil {
		t.Fatalf("ProcessStartHandle: %v", err)
	}
	if byHandle != byPid {
		t.Fatalf("handle and pid markers must match: %q vs %q", byPid, byHandle)
	}
}

// TestProcessStartRecordRoundTripWindows: the marker survives the session
// record format unchanged.
func TestProcessStartRecordRoundTripWindows(t *testing.T) {
	started, err := ProcessStart(int(windows.GetCurrentProcessId()))
	if err != nil {
		t.Fatalf("ProcessStart: %v", err)
	}
	line := FormatSessionRecord(42, started)
	recs := ParseSessionRecords([]byte(line))
	if len(recs) != 1 {
		t.Fatalf("ParseSessionRecords: got %d records, want 1 (%q)", len(recs), line)
	}
	if recs[0].Pgid != 42 || recs[0].Started != started {
		t.Fatalf("round trip: got %+v, want pgid 42 started %q", recs[0], started)
	}
	if strings.TrimSpace(line) != strings.TrimSpace("pgid 42 "+started) {
		t.Fatalf("unexpected record format: %q", line)
	}
}

// TestProcessStartRejectsInvalidPidWindows: out-of-range and non-existent
// pids must fail with a diagnosable error.
func TestProcessStartRejectsInvalidPidWindows(t *testing.T) {
	for _, pid := range []int{0, -1, int(uint64(math.MaxUint32) + 1), math.MaxInt32} {
		if _, err := ProcessStart(pid); err == nil {
			t.Fatalf("ProcessStart(%d) must fail", pid)
		}
	}
	// A pid in range but not a live process must also fail. Use a real
	// short-lived process: this test binary re-invoked with -test.run=^$
	// matches no test and exits immediately. After Wait, the pid is verified
	// to be truly unavailable within a bounded time before asserting.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start short-lived process: %v", err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("short-lived process Wait: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err != nil {
			// Independently confirmed gone: the pid path must refuse it.
			if _, err := ProcessStart(pid); err == nil {
				t.Fatalf("ProcessStart(%d) must fail for a confirmed-exited process", pid)
			}
			return
		}
		windows.CloseHandle(h)
		if time.Now().After(deadline) {
			t.Fatalf("pid %d was still openable 5s after Wait: cannot verify the process exited", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestProcessStartHandleRejectsInvalidHandleWindows: a handle that does not
// refer to a readable process must fail with a diagnosable error.
func TestProcessStartHandleRejectsInvalidHandleWindows(t *testing.T) {
	if _, err := ProcessStartHandle(windows.Handle(0)); err == nil {
		t.Fatal("ProcessStartHandle(0) must fail")
	}
}
