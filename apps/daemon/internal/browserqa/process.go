package browserqa

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

type clippedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *clippedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	limit := b.limit
	if limit == 0 {
		limit = 16 << 10
	}
	n := min(len(p), limit-b.buf.Len())
	_, _ = b.buf.Write(p[:n])
	return len(p), nil
}

func (b *clippedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type localProcess struct {
	pid      int
	done     chan struct{}
	err      error
	stderr   clippedBuffer
	stopOnce sync.Once
}

func startLocal(cmd *exec.Cmd, stdout io.Writer) (*localProcess, error) {
	p := &localProcess{done: make(chan struct{})}
	cmd.WaitDelay = time.Second
	cmd.Stdout, cmd.Stderr = stdout, &p.stderr
	sysproc.SetProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p.pid = cmd.Process.Pid
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *localProcess) stop(grace time.Duration) {
	p.stopOnce.Do(func() { p.stopGroup(grace) })
}

func (p *localProcess) stopGroup(grace time.Duration) {
	if err := sysproc.SignalGroup(p.pid, syscall.SIGTERM); errors.Is(err, sysproc.ErrProcessAbsent) {
		<-p.done
		return
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-p.done:
		// A launcher can exit sooner than a child that still owns the port.
		// The remaining group belongs to this run.
	case <-timer.C:
	}
	_ = sysproc.SignalGroup(p.pid, syscall.SIGKILL)
	<-p.done
}

var (
	authValue = regexp.MustCompile(`(?i)\b(bearer|token)\s+[\w.+~/=-]+`)
	keyValue  = regexp.MustCompile(`(?i)\b([\w.-]*(?:password|passwd|token|secret|api[_-]?key|authorization))\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s&;,]+)`)
	userInfo  = regexp.MustCompile(`(?i)\b((?:https?|socks5h?)://)[^/\s?#"<>]+@`)
	ghToken   = regexp.MustCompile(`\b(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
)

func diagnostic(raw string) string {
	raw = strings.Join(strings.Fields(raw), " ")
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if len(value) >= 4 && credentialKey(key) {
			raw = strings.ReplaceAll(raw, value, "[REDACTED]")
		}
	}
	raw = authValue.ReplaceAllString(raw, "${1} [REDACTED]")
	raw = keyValue.ReplaceAllString(raw, "${1}=[REDACTED]")
	raw = userInfo.ReplaceAllString(raw, "${1}[REDACTED]@")
	raw = ghToken.ReplaceAllString(raw, "[REDACTED]")
	runes := []rune(raw)
	if len(runes) > 320 {
		return string(runes[:320]) + "…"
	}
	return raw
}

func credentialKey(key string) bool {
	upper := strings.ToUpper(key)
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "API_KEY", "APIKEY", "AUTHORIZATION", "WORKER_CONTEXT"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

func commandError(phase string, err error, stderr string) error {
	if detail := diagnostic(stderr); detail != "" {
		return fmt.Errorf("%s: %s", phase, detail)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Errorf("%s: %s; the process wrote no diagnostic to stderr", phase, err)
	}
	if err == nil {
		return fmt.Errorf("%s: the process exited before its work finished", phase)
	}
	return fmt.Errorf("%s: %s", phase, diagnostic(err.Error()))
}
