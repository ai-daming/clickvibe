//go:build windows

package team

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// procTimes carries the ownership facts sampled for one process: its parent
// PID, real creation time, and accumulated kernel+user CPU time.
type procTimes struct {
	ppid     int
	creation time.Time
	cpu      time.Duration
}

// sampleProcessTree returns CPU times for rootPID and every descendant
// reachable through the Windows parent-PID tree. Parent links whose child
// was created before the parent are treated as PID reuse and rejected, so
// a reused parent PID never attributes a stranger's process to the command
// tree.
func sampleProcessTree(rootPID int) (map[int]time.Duration, error) {
	if rootPID <= 0 {
		return nil, errors.New("process activity probe: invalid root pid")
	}
	parents, err := snapshotProcessParents()
	if err != nil {
		return nil, err
	}
	if _, ok := parents[rootPID]; !ok {
		return nil, fmt.Errorf("process activity probe: root pid %d not found", rootPID)
	}
	samples := make([]procSample, 0, len(parents))
	for pid, ppid := range parents {
		samples = append(samples, procSample{pid: pid, ppid: ppid})
	}
	selected := selectProcessTree(samples, rootPID)
	if len(selected) == 0 {
		return nil, fmt.Errorf("process activity probe: no reachable process tree for root pid %d", rootPID)
	}
	entries := make(map[int]procTimes, len(selected))
	for pid := range selected {
		creation, cpu, err := readProcessTimes(pid)
		if err != nil {
			if pid == rootPID {
				return nil, fmt.Errorf("process activity probe: %w", err)
			}
			// A descendant that already exited cannot attest activity.
			continue
		}
		entries[pid] = procTimes{ppid: parents[pid], creation: creation, cpu: cpu}
	}
	return filterAdoptedTree(entries, rootPID), nil
}

// snapshotProcessParents maps every current process PID to its parent PID via
// a single Toolhelp32 snapshot.
func snapshotProcessParents() (map[int]int, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("process activity probe: process snapshot: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	parents := make(map[int]int, 256)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	if err := windows.Process32First(snapshot, &entry); err != nil {
		return nil, fmt.Errorf("process activity probe: process snapshot iteration: %w", err)
	}
	for {
		parents[int(entry.ProcessID)] = int(entry.ParentProcessID)
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				return nil, fmt.Errorf("process activity probe: process snapshot iteration: %w", err)
			}
			break
		}
	}
	return parents, nil
}

// readProcessTimes opens a process with limited query rights and returns its
// real creation time and kernel+user CPU time.
func readProcessTimes(pid int) (time.Time, time.Duration, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("open process %d: %w", pid, err)
	}
	defer windows.CloseHandle(handle)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return time.Time{}, 0, fmt.Errorf("process %d times: %w", pid, err)
	}
	// CPU is a duration of raw 100ns ticks; Filetime.Nanoseconds() must never
	// be used here because it subtracts the 1601→1970 epoch offset.
	cpu := cpuFromTicks(kernel.HighDateTime, kernel.LowDateTime) +
		cpuFromTicks(user.HighDateTime, user.LowDateTime)
	// Only the creation time is a wall-clock instant, so the epoch-adjusting
	// Nanoseconds() conversion is valid for it alone.
	return time.Unix(0, creation.Nanoseconds()), cpu, nil
}

// cpuFromTicks combines the raw FILETIME high/low parts into a CPU duration:
// each tick is 100ns of accumulated kernel or user time.
func cpuFromTicks(high, low uint32) time.Duration {
	ticks := uint64(high)<<32 | uint64(low)
	return time.Duration(ticks) * 100 * time.Nanosecond
}

// filterAdoptedTree keeps the root and only those descendants whose parent
// exists in the sampled entries and whose creation time is not before their
// parent's creation time, so reused PIDs cannot smuggle foreign processes
// into the tree. Traversal is delegated to selectProcessTree (pgid_activity.go)
// instead of a private BFS: the sampled creation times let two PIDs claim the
// same parent at the same instant, and a hand-rolled parent walk could cycle
// there and never terminate. An edge survives only when the parent is itself
// in the entries and not newer than the child, so the shared seen-check walks
// each PID at most once.
func filterAdoptedTree(entries map[int]procTimes, rootPID int) map[int]time.Duration {
	if rootPID <= 0 || len(entries) == 0 {
		return nil
	}
	if _, ok := entries[rootPID]; !ok {
		return nil
	}
	samples := make([]procSample, 0, len(entries))
	for pid, entry := range entries {
		if pid != rootPID {
			parent, ok := entries[entry.ppid]
			if !ok || entry.creation.Before(parent.creation) {
				continue
			}
		}
		samples = append(samples, procSample{pid: pid, ppid: entry.ppid, cpu: entry.cpu})
	}
	return selectProcessTree(samples, rootPID)
}
