// The detached service launcher shared by both platforms: one bounded
// helper per started service that tracks the real child process lifecycle
// (start, exit detection, bounded redacted log-tail diagnostics) so an
// interrupted or unknown start is reported as such, never guessed.
package bootstrap

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialGrants is the per-service credential grant: which of the
// installation's distinct credential values the child's environment
// receives. Everything else is stripped, so no service can ever act as
// another.
type credentialGrants struct {
	serverToken  string // CV_SERVER_TOKEN (Server, Runner)
	adminPW      string // CV_ADMIN_PASSWORD (Server only)
	intakeToken  string // CV_INTAKE_TOKEN (Server when forwarding, Intake)
	feishuSecret bool   // channel secrets belong to the Server's connectors
}

// serviceEnv builds the child environment: the run's ambient environment
// (PATH, HOME, ...) with every service credential variable removed and only
// the granted ones re-added. Values are never logged.
func serviceEnv(g credentialGrants) []string {
	secretVars := []string{
		"CV_SERVER_TOKEN", "CV_ADMIN_PASSWORD", "CV_INTAKE_TOKEN",
		"CV_FEISHU_SECRET", "CV_FEISHU_VERIFICATION_TOKEN", "CV_TEAM_LOCK_HANDLE",
	}
	var out []string
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		granted := false
		for _, s := range secretVars {
			if name == s {
				granted = true
				break
			}
		}
		if granted {
			continue
		}
		out = append(out, kv)
	}
	if g.serverToken != "" {
		out = append(out, "CV_SERVER_TOKEN="+g.serverToken)
	}
	if g.adminPW != "" {
		out = append(out, "CV_ADMIN_PASSWORD="+g.adminPW)
	}
	if g.intakeToken != "" {
		out = append(out, "CV_INTAKE_TOKEN="+g.intakeToken)
	}
	if g.feishuSecret {
		for _, name := range []string{"CV_FEISHU_SECRET", "CV_FEISHU_VERIFICATION_TOKEN"} {
			if v := os.Getenv(name); v != "" {
				out = append(out, name+"="+v)
			}
		}
	}
	return out
}

// launchProcess is one started service's tracked lifecycle. The waiter
// records the real exit (reaping the child, so a fast failure is observed
// as an exit, not a still-alive zombie); cause() reduces the bounded,
// redacted log tail to one diagnostic line.
type launchProcess struct {
	cmd      *exec.Cmd
	mu       sync.Mutex
	waitErr  error
	done     bool
	doneOnce sync.Once
	logPath  string
}

func (lp *launchProcess) exited() bool {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return lp.done
}

func (lp *launchProcess) describe() string {
	if lp.cmd == nil || lp.cmd.Process == nil {
		return "unknown pid"
	}
	return fmt.Sprintf("pid %d", lp.cmd.Process.Pid)
}

// cause is the bounded, redacted last lines of the service log; the trailing
// cause of a managed-path failure is kept on one line.
func (lp *launchProcess) cause() string {
	data, err := readLaunchLogTail(lp.logPath)
	if err != nil {
		if lp.waitErr != nil {
			return p.Diagnostic(lp.waitErr.Error())
		}
		return "no diagnostic captured (log unreadable)"
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var keep []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			keep = append(keep, l)
		}
	}
	if len(keep) > 3 {
		keep = keep[len(keep)-3:]
	}
	tail := strings.Join(keep, " | ")
	if tail == "" {
		if lp.waitErr != nil {
			return p.Diagnostic(lp.waitErr.Error())
		}
		return "no diagnostic captured (empty log)"
	}
	return p.Diagnostic(tail)
}

// launchLogTailBytes bounds how much of a service log is kept in memory for
// diagnostics.
const launchLogTailBytes = 4 << 10

// readLaunchLogTail reads at most the last launchLogTailBytes of a service
// log, so a long-running service's output never grows a second copy inside
// this entry.
func readLaunchLogTail(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > launchLogTailBytes {
		if _, err := f.Seek(-launchLogTailBytes, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	data := make([]byte, launchLogTailBytes)
	n, err := f.Read(data)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return data[:n], nil
}

// startLaunchService starts one prebuilt service detached with its own
// process session, its output appended to logPath, and the given
// credential-granted environment. The caller re-verifies the running
// identity through the service's own surface afterwards; a start that has
// already failed is reported through exited()/cause(), an unknown outcome
// stays unknown.
func startLaunchService(program string, args []string, env []string, dir, logPath string) (*launchProcess, error) {
	if program == "" {
		return nil, errors.New("prebuilt program path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return nil, fmt.Errorf("create service log directory: %w", err)
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open service log: %w", err)
	}
	cmd := exec.Command(program, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.Stdin = nil
	detachServiceProcess(cmd)
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		return nil, err
	}
	_ = log.Close() // the child holds its own descriptor
	lp := &launchProcess{cmd: cmd, logPath: logPath}
	go func() {
		err := cmd.Wait()
		// Keep at most the bounded tail so a long-running service's log
		// never grows a second copy inside this entry.
		lp.mu.Lock()
		lp.waitErr = err
		lp.done = true
		lp.mu.Unlock()
	}()
	// Give an immediately-failing start one bounded chance to be observed
	// as an exit before the caller's verification loop begins.
	time.Sleep(50 * time.Millisecond)
	return lp, nil
}
