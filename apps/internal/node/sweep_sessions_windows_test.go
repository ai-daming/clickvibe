package node

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/winproc"
	"golang.org/x/sys/windows"
)

// Windows exposes normal files as 0666 regardless of their source mode.
const storagePrivateFileMode = 0666

func storageTestSessionID() int { return os.Getpid() }

func storageTestSpecial(path string, _ uint32) error { return os.Mkdir(path, 0700) }

// Junctions exercise real reparse-point handling as an ordinary user,
// without enabling developer mode or requiring symlink privileges.
func storageTestLink(t *testing.T, target, name string) error {
	t.Helper()
	if info, err := os.Lstat(target); !filepath.IsAbs(target) || (err == nil && !info.IsDir()) {
		target = t.TempDir()
	}
	cmd := exec.Command("cmd", "/d", "/c", "mklink", "/J", filepath.Base(name), target)
	cmd.Dir = filepath.Dir(name)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mklink /J: %w: %s", err, out)
	}
	return nil
}

func storageJournalCommand(t *testing.T, name string, args ...string) *exec.Cmd {
	return winproc.CommandContext(t.Context(), name, args...)
}

func stopStorageProcess(cmd *exec.Cmd) { _ = cmd.Cancel() }

func storageProcessKilled(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == int(windows.ERROR_CANCELLED)
}

func TestWindowsStorageChild(t *testing.T) {
	if os.Getenv("CV_NODE_STORAGE_CHILD") == "1" {
		time.Sleep(30 * time.Second)
	}
}

func storageStrayCommand(t *testing.T) *exec.Cmd {
	cmd := storageJournalCommand(t, os.Args[0], "-test.run=^TestWindowsStorageChild$")
	cmd.Env = append(os.Environ(), "CV_NODE_STORAGE_CHILD=1")
	return cmd
}

// The launcher owns its job. A stale sessions file alone cannot grant
// the sweep permission to terminate an arbitrary live process.
func TestWindowsSweepRespectsLiveSessionAndRetries(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			root := t.TempDir()
			dir := oldClaim(t, root, strings.Repeat("cd", 24), 2*time.Hour)
			cmd := startStrayGroup(t, dir, "")
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					stopStorageProcess(cmd)
					cmd.Wait()
				}
			})
			file := filepath.Join(dir, "pending-00000000000000000001.json")
			if pending {
				must(t, os.WriteFile(file, []byte("{\"id\":\"n1\",\"kind\":\"talk\"}"), 0600))
			}
			ageDir(t, dir, 2*time.Hour)
			notes := runSweep(t, root)
			if !strings.Contains(strings.Join(notes, " "), "ownership cannot be verified") {
				t.Fatalf("unverified session must keep its claim: %v", notes)
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatal(err)
			}
			if _, alive, err := probeSession(cmd.Process.Pid, nil); !alive || err != nil {
				t.Fatalf("sweep touched a live session: %v", err)
			}
			stopStorageProcess(cmd)
			if err := cmd.Wait(); !storageProcessKilled(err) {
				t.Fatalf("launcher must stop the job: %v", err)
			}
			if pending {
				ageDir(t, dir, 2*time.Hour)
				runSweep(t, root)
				if _, err := os.Stat(file); err != nil {
					t.Fatal("must retain pending event", err)
				}
				must(t, os.Remove(file))
			}
			ageDir(t, dir, 2*time.Hour)
			notes = runSweep(t, root)
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("reclaim after exit and acknowledgement: %v %v", err, notes)
			}
		})
	}
}

func TestWindowsSweepCannotVerifySession(t *testing.T) {
	if _, alive, err := probeSession(-1, nil); !alive || err == nil {
		t.Fatalf("invalid pid is not proof of process exit: alive=%t err=%v", alive, err)
	}
	root := t.TempDir()
	dir := oldClaim(t, root, strings.Repeat("ab", 24), 2*time.Hour)
	record := p.FormatSessionRecord(os.Getpid(), "marker")
	must(t, os.WriteFile(filepath.Join(dir, p.SessionsFile), []byte(record), 0600))
	cfg := Config{Runtime: root, startOverride: func(int) (string, error) { return "", windows.ERROR_ACCESS_DENIED }}
	if !straySessionsUnresolved(cfg, dir) {
		t.Fatal("unreadable process creation time must protect claim")
	}
}

func storageUnstatableCache(t *testing.T) string {
	t.Helper()
	// Windows ignores directory mode bits; a NUL byte in the final path
	// component makes Win32 UTF-16 conversion fail with EINVAL, so Stat
	// errors even though the parent directory exists.
	dir := filepath.Join(t.TempDir(), "go\x00build")
	if _, err := os.Stat(dir); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture needs a stat error other than a missing path: %v", err)
	}
	return dir
}
