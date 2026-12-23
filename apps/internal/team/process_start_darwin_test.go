package team

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"golang.org/x/sys/unix"
)

// useProcessStartFixtureIfDenied keeps session records grounded in real
// process identity when a managed test process cannot execute /bin/ps.
func useProcessStartFixtureIfDenied(t *testing.T) bool {
	t.Helper()
	_, err := p.ProcessStart(os.Getpid())
	if !errors.Is(err, syscall.EPERM) {
		return false
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	const script = `#!/bin/sh
if [ "$#" -eq 4 ] && [ "$1" = "-o" ] && [ "$2" = "lstart=" ] && [ "$3" = "-p" ]; then
  GORACE=atexit_sleep_ms=0 exec "$CV_TEST_PROCESS_START_EXE" -test.run='^TestProcessStartFixtureChild$' -- "$4"
fi
exec /bin/ps "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CV_TEST_PROCESS_START_EXE", executable)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Log("using process start fixture: macOS denied executing /bin/ps")
	return true
}

func TestProcessStartFixtureChild(t *testing.T) {
	if len(os.Args) != 4 || os.Args[2] != "--" {
		return
	}
	pid, err := strconv.Atoi(os.Args[3])
	if err != nil || pid <= 0 {
		t.Fatalf("invalid PID %q", os.Args[3])
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		t.Fatal(err)
	}
	start := info.Proc.P_starttime
	fmt.Println(time.Unix(start.Sec, int64(start.Usec)*1000).UTC().Format(time.RFC3339Nano))
	os.Exit(0)
}
