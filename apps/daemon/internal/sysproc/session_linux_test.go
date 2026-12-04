//go:build linux

package sysproc

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// assertNewSession verifies the child became the leader of a new
// session (Setsid): /proc/<pid>/stat field 6 (session id) equals the
// child pid. Field order after the comm paren: state, ppid, pgrp, sid.
func assertNewSession(t *testing.T, pid int) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatalf("read /proc/%d/stat: %v", pid, err)
	}
	i := strings.LastIndex(string(raw), ")")
	if i < 0 {
		t.Fatalf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(string(raw)[i+1:])
	if len(fields) < 4 {
		t.Fatalf("short /proc/%d/stat", pid)
	}
	if got, want := fields[3], fmt.Sprint(pid); got != want {
		t.Fatalf("detached child sid = %q, want %q", got, want)
	}
}
