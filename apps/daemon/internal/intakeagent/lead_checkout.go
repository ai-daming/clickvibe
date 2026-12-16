package intakeagent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// checkout materializes the committed tree of sha into the existing turn
// checkout directory (l.snap) through a private index. The bare repository
// path never appears in returned errors.
func (l *leadTurn) checkout(ctx context.Context, bare, sha string) error {
	history, err := l.p.gitOutput(ctx, l.req.GHConfigDir, "-C", bare, "log", "-5", "--format=%h %<(100,trunc)%s", sha, "--")
	if err != nil {
		return errors.New("checkout: failed to read commit history")
	}
	lines := strings.Split(strings.TrimSpace(history), "\n")
	for i, line := range lines {
		lines[i] = ghDiagnostic(line)
	}
	l.history = strings.Join(lines, "\n")
	if l.restoreCheckout(sha) {
		l.sha = sha
		return nil
	}

	bare, err = filepath.Abs(bare)
	if err != nil {
		return errors.New("checkout: git directory unavailable")
	}
	work := filepath.Dir(l.snap)
	idx := filepath.Join(work, "index")
	_ = os.Remove(idx)
	_ = os.Remove(idx + ".lock")

	run := func(stdin []byte, args ...string) (*limitedBuffer, error) {
		cctx, cancel := context.WithTimeout(ctx, l.p.timeout)
		defer cancel()
		cmd := gitexec.Command(cctx, append([]string{"--git-dir=" + bare, "--work-tree=" + l.snap}, args...)...)
		cmd.Dir = l.snap
		cmd.Env = append(gitEnv(""), "GIT_INDEX_FILE="+idx)
		cmd.WaitDelay = piWaitDelay
		cmd.Stdin = bytes.NewReader(stdin)
		out := &limitedBuffer{limit: 32 << 20}
		cmd.Stdout = out
		if err := cmd.Run(); err != nil {
			return nil, errors.New("checkout: git command failed")
		}
		return out, nil
	}

	const (
		maxFileSize  = int64(10 << 20)
		maxTotalSize = int64(200 << 20)
	)
	listed, err := run(nil, "ls-tree", "-rzl", sha)
	if err != nil {
		return err
	}
	var files bytes.Buffer
	var total int64
	for _, row := range bytes.Split(listed.b, []byte{0}) {
		if len(row) == 0 {
			continue
		}
		meta, name, ok := bytes.Cut(row, []byte("\t"))
		if !ok {
			return errors.New("checkout: unexpected ls-tree entry")
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 4 {
			return errors.New("checkout: unexpected ls-tree entry")
		}
		mode, kind, sizeField := fields[0], fields[1], fields[3]
		if kind != "blob" || (mode != "100644" && mode != "100755") {
			continue
		}
		if !filepath.IsLocal(string(name)) {
			return errors.New("checkout: entry path escapes work tree")
		}
		size, err := strconv.ParseInt(sizeField, 10, 64)
		if err != nil || size < 0 {
			return errors.New("checkout: unexpected ls-tree entry")
		}
		if size > maxFileSize {
			continue
		}
		total += size
		if total > maxTotalSize {
			return errors.New("checkout: checkout exceeds total size limit")
		}
		files.Write(name)
		files.WriteByte(0)
	}

	if _, err := run(nil, "read-tree", sha); err != nil {
		return err
	}
	if _, err := run(files.Bytes(), "checkout-index", "-z", "--stdin"); err != nil {
		return err
	}
	l.sha = sha
	return nil
}
