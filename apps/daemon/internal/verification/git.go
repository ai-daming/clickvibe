package verification

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

const (
	gitReadTimeout   = 15 * time.Second
	maxGitListing    = 8 << 20
	maxGitDiagnostic = 8 << 10
	maxObjectBytes   = 256 << 20
	capturePhase     = "verification capture"
	evaluationPhase  = "verification candidate"
)

var errGitOutputLimit = errors.New("Git output exceeded the read limit")

type gitDiagnosticKey struct{}

// WithGitDiagnostic supplies the daemon's bounded secret-redaction policy.
// Git subprocess output stays private when no sanitizer is available.
func WithGitDiagnostic(ctx context.Context, summarize func(string) string) context.Context {
	return context.WithValue(ctx, gitDiagnosticKey{}, summarize)
}

type gitDiagnostic struct {
	output   bytes.Buffer
	overflow bool
}

func (d *gitDiagnostic) Write(p []byte) (int, error) {
	if len(p) > maxGitDiagnostic-d.output.Len() {
		d.overflow = true
	}
	if !d.overflow {
		_, _ = d.output.Write(p)
	}
	return len(p), nil
}

func (d *gitDiagnostic) sanitized(ctx context.Context) string {
	summarize, _ := ctx.Value(gitDiagnosticKey{}).(func(string) string)
	if summarize == nil || d.overflow {
		return ""
	}
	return summarize(d.output.String())
}

// Capture observes the daemon-owned worktree root. Dirty or unstable worktrees
// are rejected. Callers should serialize worktree mutations with verification
// where possible, including between execution and evidence capture.
func Capture(ctx context.Context, worktree, issueDigest string, scopes []string) (Binding, error) {
	if !filepath.IsAbs(worktree) {
		return Binding{}, errors.New("verification capture: expected an absolute worktree path")
	}
	if !validHex(issueDigest, 64) {
		return Binding{}, errors.New("verification capture: invalid Issue digest")
	}
	sorted, err := normalizeScopes(scopes)
	if err != nil {
		return Binding{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, gitReadTimeout)
	defer cancel()
	git := gitReader{worktree, capturePhase}
	root, err := git.read(ctx, "inspect worktree root", "rev-parse", "--is-inside-work-tree", "--show-prefix")
	if err != nil {
		return Binding{}, err
	}
	if string(root) != "true\n\n" {
		return Binding{}, git.cause("expected a worktree root")
	}
	if err := git.verifyWorktreeRegistration(ctx); err != nil {
		return Binding{}, err
	}
	// Git status can invoke a configured external clean filter. Refuse those
	// configurations before examining the worktree.
	filter := git.command(ctx, "config", "--name-only", "--get-regexp", "^filter\\.")
	var filterDiagnostic gitDiagnostic
	filter.Stderr = &filterDiagnostic
	err = filter.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil {
		return Binding{}, git.failure(ctx, "inspect filter configuration", err, filterDiagnostic.sanitized(ctx))
	}
	if err == nil {
		return Binding{}, git.cause("configured Git filters prevent a safe worktree read")
	}
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		return Binding{}, git.failure(ctx, "inspect filter configuration", err, filterDiagnostic.sanitized(ctx))
	}
	head, err := git.head(ctx)
	if err != nil {
		return Binding{}, err
	}
	if err := git.clean(ctx); err != nil {
		return Binding{}, err
	}
	objects, err := git.objects(ctx, head, sorted)
	if err != nil {
		return Binding{}, err
	}
	if err := git.clean(ctx); err != nil {
		return Binding{}, err
	}
	finalHead, err := git.head(ctx)
	if err != nil {
		return Binding{}, err
	}
	if finalHead != head {
		return Binding{}, git.cause("HEAD changed during capture")
	}
	if err := git.verifyWorktreeRegistration(ctx); err != nil {
		return Binding{}, err
	}
	return Binding{ObservedCommit: head, IssueDigest: issueDigest, Objects: objects}, nil
}

// The linked worktree metadata points back to its own checkout. Refuse
// redirects through another checkout's .git file, even within the same cache.
func (git gitReader) verifyWorktreeRegistration(ctx context.Context) error {
	path := filepath.Join(git.dir, ".git")
	info, err := os.Lstat(path)
	if err != nil {
		return git.cause("worktree Git metadata is unavailable")
	}
	if info.IsDir() {
		return nil
	}
	if !info.Mode().IsRegular() {
		return git.cause("worktree Git metadata must be a regular file")
	}
	out, err := git.read(ctx, "resolve worktree registration", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	gitDir := strings.TrimSuffix(string(out), "\n")
	if !filepath.IsAbs(gitDir) {
		return git.cause("invalid worktree registration location")
	}
	backlink := filepath.Join(gitDir, "gitdir")
	info, err = os.Lstat(backlink)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return git.cause("worktree registration is unavailable")
	}
	data, err := os.ReadFile(backlink)
	if err != nil {
		return git.cause("cannot read worktree registration")
	}
	registered := strings.TrimSuffix(string(data), "\n")
	if !filepath.IsAbs(registered) {
		registered = filepath.Join(gitDir, registered)
	}
	if filepath.Clean(registered) != filepath.Clean(path) {
		return git.cause("worktree registration points to a different checkout")
	}
	return nil
}

func candidateObjects(ctx context.Context, repository, commit string, scopes []string) ([]ScopeObject, error) {
	if !filepath.IsAbs(repository) {
		return nil, errors.New("verification candidate: expected an absolute repository path")
	}
	sorted, err := normalizeScopes(scopes)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, gitReadTimeout)
	defer cancel()
	return (gitReader{repository, evaluationPhase}).objects(ctx, commit, sorted)
}

type gitReader struct {
	dir   string
	phase string
}

func (git gitReader) cause(message string) error {
	return errors.New(git.phase + ": " + message)
}

func (git gitReader) command(ctx context.Context, args ...string) *exec.Cmd {
	flags := []string{"--no-optional-locks", "--no-replace-objects", "--literal-pathspecs",
		"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"-c", "core.ignoreStat=false", "-c", "core.fileMode=true",
		"-c", "core.trustctime=true", "-c", "core.checkStat=default"}
	cmd := gitexec.Command(ctx, append(flags, args...)...)
	cmd.Dir = git.dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ATTR_NOSYSTEM=1",
		"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_TERMINAL_PROMPT=0",
	}
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd
}

func (git gitReader) failure(ctx context.Context, operation string, err error, detail string) error {
	if cause := ctx.Err(); cause != nil {
		return fmt.Errorf("%s: %s: %w", git.phase, operation, cause)
	}
	if errors.Is(err, errGitOutputLimit) {
		return git.cause(operation + ": Git output exceeded the read limit")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if detail != "" {
			return git.cause(operation + ": " + detail)
		}
		return fmt.Errorf("%s: %s: Git exited with status %d", git.phase, operation, exit.ExitCode())
	}
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return git.cause(operation + ": Git executable is unavailable")
	case errors.Is(err, os.ErrNotExist):
		return git.cause(operation + ": repository path is unavailable")
	case errors.Is(err, os.ErrPermission):
		return git.cause(operation + ": permission denied")
	default:
		return git.cause(operation + ": could not read with Git")
	}
}

type gitBuffer struct{ buffer bytes.Buffer }

func (b *gitBuffer) Write(p []byte) (int, error) {
	if len(p) > maxGitListing-b.buffer.Len() {
		return 0, errGitOutputLimit
	}
	return b.buffer.Write(p)
}

func (git gitReader) read(ctx context.Context, operation string, args ...string) ([]byte, error) {
	cmd := git.command(ctx, args...)
	var output gitBuffer
	var stderr gitDiagnostic
	cmd.Stdout, cmd.Stderr = &output, &stderr
	if err := cmd.Run(); err != nil {
		return nil, git.failure(ctx, operation, err, stderr.sanitized(ctx))
	}
	return output.buffer.Bytes(), nil
}

func (git gitReader) head(ctx context.Context) (string, error) {
	out, err := git.read(ctx, "resolve HEAD", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	head := strings.TrimSuffix(string(out), "\n")
	if !validOID(head) {
		return "", git.cause("Git returned an invalid HEAD")
	}
	return head, nil
}

func (git gitReader) clean(ctx context.Context) error {
	out, err := git.read(ctx, "inspect index visibility", "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for len(out) > 0 {
		entry, rest, found := bytes.Cut(out, []byte{0})
		if !found || len(entry) < 3 || entry[0] != 'H' || entry[1] != ' ' {
			return git.cause("index contains entries hidden from status or an unresolved merge")
		}
		out = rest
	}
	out, err = git.read(ctx, "inspect worktree status", "status", "--porcelain=v1", "-z",
		"--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if len(out) > 0 {
		return git.cause("worktree is dirty (staged, unstaged or untracked changes)")
	}
	return nil
}

func (git gitReader) objects(ctx context.Context, commit string, scopes []string) ([]ScopeObject, error) {
	resolved, err := git.read(ctx, "resolve committed root tree", "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return nil, err
	}
	root := strings.TrimSuffix(string(resolved), "\n")
	if !validHex(root, len(commit)) {
		return nil, git.cause("invalid committed root tree")
	}
	args := []string{"ls-tree", "-r", "-t", "-z", "--full-tree", commit, "--"}
	if !slices.Contains(scopes, ".") {
		args = append(args, scopes...)
	}
	out, err := git.read(ctx, "list committed scope objects", args...)
	if err != nil {
		return nil, err
	}
	entries := map[string]ScopeObject{".": {Path: ".", OID: root, Mode: "040000"}}
	types := map[string]string{commit: "commit", root: "tree"}
	for len(out) > 0 {
		entry, rest, found := bytes.Cut(out, []byte{0})
		header, path, hasPath := bytes.Cut(entry, []byte{'\t'})
		fields := strings.Split(string(header), " ")
		name := string(path)
		if !found || !hasPath || len(fields) != 3 || !validScopePath(name) || name == "." {
			return nil, git.cause("malformed committed tree entry")
		}
		mode, kind, oid := fields[0], fields[1], fields[2]
		if !supportedMode(mode) || (mode == "040000" && kind != "tree") ||
			(mode != "040000" && kind != "blob") || !validHex(oid, len(commit)) {
			return nil, git.cause("unsafe or invalid committed scope entry (symlink, gitlink or bad object)")
		}
		if _, exists := entries[name]; exists {
			return nil, git.cause("duplicate committed tree entry")
		}
		if previous, exists := types[oid]; exists && previous != kind {
			return nil, git.cause("inconsistent committed object type")
		}
		entries[name] = ScopeObject{Path: name, OID: oid, Mode: mode}
		types[oid] = kind
		out = rest
	}
	objects := make([]ScopeObject, 0, len(scopes))
	for _, scope := range scopes {
		object, exists := entries[scope]
		if !exists {
			return nil, git.cause("scope is absent from the committed tree")
		}
		objects = append(objects, object)
	}
	if err := git.verifyObjects(ctx, types); err != nil {
		return nil, err
	}
	return objects, nil
}

// Git's regular reads can accept a loose object installed under a different
// object's name. Verify the canonical content of each relevant object by hash.
func (git gitReader) verifyObjects(ctx context.Context, objects map[string]string) error {
	cmd := git.command(ctx, "cat-file", "--batch")
	var stderr gitDiagnostic
	cmd.Stderr = &stderr
	oids := make([]string, 0, len(objects))
	for oid := range objects {
		oids = append(oids, oid)
	}
	slices.Sort(oids)
	cmd.Stdin = strings.NewReader(strings.Join(oids, "\n") + "\n")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return git.failure(ctx, "open object reader", err, "")
	}
	defer out.Close()
	if err := cmd.Start(); err != nil {
		return git.failure(ctx, "start object reader", err, "")
	}
	err = verifyBatch(bufio.NewReader(out), oids, objects)
	if err != nil {
		// A rejected header or oversized object can leave Git writing.
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	switch {
	case ctx.Err() != nil:
		return git.failure(ctx, "verify committed objects", ctx.Err(), "")
	case err != nil:
		if waitErr != nil {
			if detail := stderr.sanitized(ctx); detail != "" {
				return git.cause(err.Error() + ": " + detail)
			}
		}
		return git.cause(err.Error())
	case waitErr != nil:
		return git.failure(ctx, "verify committed objects", waitErr, stderr.sanitized(ctx))
	default:
		return nil
	}
}

func verifyBatch(out *bufio.Reader, oids []string, types map[string]string) error {
	remaining := int64(maxObjectBytes)
	for _, oid := range oids {
		header, err := out.ReadSlice('\n')
		fields := strings.Fields(string(header))
		if err != nil || len(fields) != 3 || fields[0] != oid || fields[1] != types[oid] {
			return errors.New("committed object missing, unreadable or wrong type")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return errors.New("invalid committed object size")
		}
		if size > remaining {
			return errors.New("committed objects exceeded the read limit")
		}
		remaining -= size
		var digest hash.Hash = sha1.New()
		if len(oid) == 64 {
			digest = sha256.New()
		}
		_, _ = fmt.Fprintf(digest, "%s %d\x00", fields[1], size)
		if _, err := io.CopyN(digest, out, size); err != nil {
			return errors.New("committed object contents are unreadable")
		}
		if end, err := out.ReadByte(); err != nil || end != '\n' {
			return errors.New("invalid committed object framing")
		}
		if hex.EncodeToString(digest.Sum(nil)) != oid {
			return errors.New("committed object hash mismatch")
		}
	}
	if _, err := out.ReadByte(); err != io.EOF {
		return errors.New("unexpected data from committed object reader")
	}
	return nil
}
