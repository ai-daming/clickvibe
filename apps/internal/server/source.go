package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	intakeMaxBytes  = 16 << 10
	intakeTailBytes = len("\n... (truncated)")
	intakeReadLimit = 2 << 20   // per-file blob read cap
	intakeGrepLimit = 128 << 10 // grep output cap before clipping
	intakeTimeout   = 20 * time.Second
	intakeTruncated = "\n... (truncated)"
)

// IntakeSource reads the commit reported by the project host. Base may fetch
// new objects, but the snapshot never checks out files or reads the worktree.
func (s *Server) IntakeSource(ctx context.Context, project string) (p.Source, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pr, ok := s.projects[project]
	if !ok {
		return nil, errors.New("intake: unknown project")
	}
	if err := intakeCheckToplevel(ctx, pr.Path); err != nil {
		return nil, err
	}
	unlock := s.pl(project)
	unlock.Lock()
	sha, err := s.projectBase(ctx, pr)
	unlock.Unlock()
	if err != nil {
		return nil, fmt.Errorf("intake: base: %s", Safe(err))
	}
	return s.fixedCommitSnapshot(ctx, pr, sha)
}

// fixedCommitSnapshot reads the immutable file table of one exact commit
// or tree object. It never refreshes the base and never checks out or reads
// a worktree, so callers that already selected the object to judge — the
// claim path's chosen baseline, a resumed candidate's head or a merge
// queue's synthesized tree — reuse it without re-resolving anything.
func (s *Server) fixedCommitSnapshot(ctx context.Context, pr p.Project, sha string) (*intakeSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	typ, err := git(ctx, pr.Path, nil, "--no-replace-objects", "cat-file", "-t", sha)
	if err != nil {
		return nil, fmt.Errorf("intake: cat-file -t: %s", Safe(err))
	}
	if typ != "commit" && typ != "tree" {
		return nil, errors.New("intake: judged object is neither a commit nor a tree")
	}
	out, err := git(ctx, pr.Path, nil, "-c", "core.quotePath=false",
		"--no-replace-objects", "ls-tree", "-r", "-z", sha)
	if err != nil {
		return nil, fmt.Errorf("intake: ls-tree: %s", Safe(err))
	}
	files := map[string]string{}
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 || f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
			continue // symlinks, submodules and other types are excluded
		}
		if !intakeSafePath(path) {
			continue
		}
		files[path] = f[2]
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return &intakeSnapshot{dir: pr.Path, sha: sha, files: files, paths: paths}, nil
}

func intakeSafePath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || path == ".." ||
		strings.HasPrefix(path, "../") || strings.Contains(path, "/../") ||
		strings.ContainsAny(path, "\n\r") {
		return false
	}
	return true
}

// intakeCheckToplevel refuses directories that are not a worktree toplevel,
// so nested repository subdirectories can never be served.
func intakeCheckToplevel(ctx context.Context, dir string) error {
	out, err := git(ctx, dir, nil, "rev-parse", "--is-inside-work-tree", "--show-prefix")
	if err != nil {
		return fmt.Errorf("intake: not a git checkout: %s", Safe(err))
	}
	lines := strings.Split(out, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "true" {
		return errors.New("intake: not a git worktree")
	}
	prefix := strings.TrimSpace(strings.Join(lines[1:], "\n"))
	if prefix != "" {
		return errors.New("intake: refusing subdirectory of repository")
	}
	return nil
}

// intakeBuf is a bounded writer: once the limit is hit it discards further
// input and records that the stream was truncated.
type intakeBuf struct {
	b     bytes.Buffer
	limit int
	full  bool
}

func (w *intakeBuf) Write(p []byte) (int, error) {
	if w.full {
		return len(p), nil
	}
	room := w.limit - w.b.Len()
	if len(p) > room {
		w.b.Write(p[:room])
		w.full = true
	} else {
		w.b.Write(p)
	}
	return len(p), nil
}

// intakeRun runs git with a hard timeout and bounded stdout/stderr buffers.
// Process errors keep %w wrapping so callers can errors.As into *exec.ExitError
// and treat exit code 1 as "no results".
func intakeRun(ctx context.Context, dir string, limit int, args ...string) (string, bool, error) {
	c, cancel := context.WithTimeout(ctx, intakeTimeout)
	defer cancel()
	cmd := exec.CommandContext(c, "git", append([]string{"-C", dir}, args...)...)
	var buf intakeBuf
	buf.limit = limit
	cmd.Stdout = &buf
	var diag intakeBuf
	diag.limit = 4096
	cmd.Stderr = &diag
	start := time.Now()
	err := cmd.Run()
	obs.External(c, "git "+args[0], "", start, err)
	if err != nil {
		if c.Err() != nil {
			return "", false, c.Err()
		}
		return "", false, fmt.Errorf("%s: %w", Safe(errors.New(diag.b.String())), err)
	}
	return buf.b.String(), buf.full, nil
}

// intakeClip enforces the 16 KiB output limit without breaking UTF-8 and
// marks truncation.
func intakeClip(s string, truncated bool) string {
	if !truncated && len(s) <= intakeMaxBytes {
		return s
	}
	cut := intakeMaxBytes - intakeTailBytes
	if cut > len(s) {
		cut = len(s)
	}
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	if i := strings.LastIndexByte(s[:cut], '\n'); i > 0 {
		cut = i
	}
	return s[:cut] + intakeTruncated
}

type intakeSnapshot struct {
	dir   string
	sha   string
	files map[string]string
	paths []string
}

func (s *intakeSnapshot) Files(ctx context.Context, filter string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, path := range s.paths {
		if filter != "" && !strings.Contains(path, filter) {
			continue
		}
		b.WriteString(path)
		b.WriteByte('\n')
	}
	return intakeClip(strings.TrimSuffix(b.String(), "\n"), false), nil
}

func (s *intakeSnapshot) Search(ctx context.Context, query string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if query == "" || strings.ContainsAny(query, "\n\r") {
		return "", errors.New("intake: empty or multiline query")
	}
	out, truncated, err := intakeRun(ctx, s.dir, intakeGrepLimit,
		"-c", "core.quotePath=false",
		"--no-replace-objects", "grep", "-I", "-H", "-n", "-F",
		"--no-textconv", "--no-recurse-submodules",
		"-e", query, s.sha, "--")
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return "", nil // no matches
		}
		return "", fmt.Errorf("intake: grep: %s", Safe(err))
	}
	var b strings.Builder
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		b.WriteString(strings.TrimPrefix(line, s.sha+":"))
		b.WriteByte('\n')
	}
	return intakeClip(strings.TrimSuffix(b.String(), "\n"), truncated), nil
}

func (s *intakeSnapshot) Read(ctx context.Context, path string, start int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if start < 0 {
		return "", errors.New("intake: negative start")
	}
	oid, ok := s.files[path]
	if !ok {
		return "", errors.New("intake: path not in snapshot")
	}
	out, full, err := intakeRun(ctx, s.dir, intakeReadLimit,
		"--no-replace-objects", "cat-file", "blob", oid)
	if err != nil {
		return "", fmt.Errorf("intake: cat-file: %s", Safe(err))
	}
	if full {
		return "", errors.New("intake: file too large")
	}
	if strings.ContainsRune(out, '\x00') {
		return "", errors.New("intake: binary file")
	}
	content := strings.TrimSuffix(out, "\n") // drop the trailing newline only
	if start > 0 {
		lines := strings.Split(content, "\n")
		if start > len(lines) {
			return "", nil
		}
		content = strings.Join(lines[start-1:], "\n")
	}
	return intakeClip(content, false), nil
}
