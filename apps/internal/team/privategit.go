package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// isolatedCommand is the sandbox launch boundary used by private Git and
// project checks. Production passes sandboxCommand; tests pass a local stub.
type isolatedCommand func(ctx context.Context, argv []string, dir string, writable, env []string, duplex bool) (*exec.Cmd, func() error, error)

// gitCommand builds a private-clone git command through the boundary with
// the pinned safety overrides and the scrubbed host environment.
func (build isolatedCommand) gitCommand(ctx context.Context, args []string, wt string) (*exec.Cmd, func() error, error) {
	argv := append(append([]string{"git"}, privateGitOverrides...), args...)
	ctx = withSandboxReadOnly(ctx, trustedCloneObjectDirs(wt)...)
	return build(ctx, argv, wt, nil, privateGitEnv(wt), false)
}

// trustedGitCommand builds a plain trusted-repository git command.
func trustedGitCommand(ctx context.Context, argv []string, dir string) (*exec.Cmd, func() error, error) {
	return newCommand(ctx, argv, dir, nil), func() error { return nil }, nil
}

func innerLaunchFailure(err error) error {
	return fmt.Errorf("git sandbox launch: %s", redactSecrets(oneLine(err.Error())))
}

func privateGit(ctx context.Context, wt, stdin string, args ...string) (string, error) {
	return isolatedCommand(sandboxCommand).privateGit(ctx, wt, stdin, args...)
}

func (build isolatedCommand) privateGit(ctx context.Context, wt, stdin string, args ...string) (string, error) {
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, waitStarted, err := build.gitCommand(dctx, args, wt)
	if err != nil {
		return "", err
	}
	return runDuplexCmd(dctx, cancel, cmd, waitStarted, []string{"git"}, nil, stdin, nil, nil, nil, nil, nil)
}

func fullGitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// preparePrivateRepo keeps a cloned member checkout self-contained: its git
// identity and visible local branches mirror the source repository, but the
// remote is dropped so no private operation can update source refs. The
// detached checkout and its fidelity verification are checkoutPrivateCopy
// and verifyPrivateCheckout; they carry the platform's own semantics
// (privategit_checkout_*.go) and nothing else.
func preparePrivateRepo(ctx context.Context, repo, wt, at string) error {
	recordTrustedClone(repo, wt)
	if err := preservePrivateIdentity(ctx, repo, wt); err != nil {
		return err
	}
	if err := copyPrivateRefs(ctx, repo, wt); err != nil {
		return err
	}
	if _, err := runCmd(ctx, []string{"git", "-C", wt, "remote", "remove", "origin"}, wt, ""); err != nil {
		return fmt.Errorf("remove clone remote: %v", err)
	}
	if err := checkoutPrivateCopy(ctx, wt, at); err != nil {
		return err
	}
	if err := verifyPrivateCheckout(ctx, wt); err != nil {
		return err
	}
	rememberClone(repo, wt)
	return nil
}

func preservePrivateIdentity(ctx context.Context, repo, wt string) error {
	for _, identity := range []struct{ key, fallback string }{
		{"user.name", "clickvibe"},
		{"user.email", "clickvibe@local"},
	} {
		value := ""
		if out, err := runCmd(ctx, []string{"git", "-C", repo, "config", "--local", "--get", identity.key}, repo, ""); err == nil {
			value = strings.TrimSpace(out)
		}
		if value == "" {
			value = identity.fallback
		}
		if _, err := runCmd(ctx, []string{"git", "-C", wt, "config", "--local", "--", identity.key, value}, wt, ""); err != nil {
			return fmt.Errorf("retain %s: %v", identity.key, err)
		}
	}
	return nil
}

// Snapshot local branch names for baseline comparisons, including projects
// whose target branch is not the project's current checkout.
func copyPrivateRefs(ctx context.Context, repo, wt string) error {
	refs, err := runCmd(ctx, []string{"git", "for-each-ref", "--format=update %(refname) %(objectname)", "refs/heads/"}, repo, "")
	if err != nil {
		return fmt.Errorf("inspect project branches: %w", err)
	}
	_, err = runCmd(ctx, []string{"git", "update-ref", "--stdin"}, wt, refs)
	return err
}

const privateGitStderrCap = 4 << 10

// limitedBuffer retains only the leading diagnostic bytes from a child.
type limitedBuffer struct {
	data []byte
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := privateGitStderrCap - len(b.data); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		b.data = append(b.data, p...)
	}
	return n, nil
}

func (b *limitedBuffer) String() string {
	return string(b.data)
}

func privateGitCommandFailure(label string, err error, stderr string) string {
	cause := err.Error()
	if s := strings.TrimSpace(stderr); s != "" {
		cause += ": " + s
	}
	return label + ": " + oneLine(redactSecrets(cause))
}

// importPrivateCommits streams head ^base from the isolated private clone
// into the trusted project repository without accumulating the pack.
func importPrivateCommits(ctx context.Context, repo, wt, base, head string) error {
	return isolatedCommand(sandboxCommand).importPrivateCommits(ctx, repo, wt, base, head)
}

func (build isolatedCommand) importPrivateCommits(ctx context.Context, repo, wt, base, head string) error {
	return pipePack(ctx,
		func(ctx context.Context) (*exec.Cmd, func() error, error) {
			return build.gitCommand(ctx, []string{"pack-objects", "--stdout", "--revs"}, wt)
		},
		func(ctx context.Context) (*exec.Cmd, func() error, error) {
			return trustedGitCommand(ctx, []string{"git", "-C", repo, "index-pack", "--stdin", "--strict"}, repo)
		},
		head+"\n^"+base+"\n")
}

// pipeSide builds one process of a binary pack pipe under the shared
// cancellation scope.
type pipeSide func(ctx context.Context) (*exec.Cmd, func() error, error)

// pipePack streams a git pack through a connected pair of processes and
// keeps every failure bounded, redacted and single-line.
func pipePack(ctx context.Context, pack, index pipeSide, revs string) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("pack pipe: %v", err)
	}

	pipeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	packCmd, packStarted, err := pack(pipeCtx)
	if err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return fmt.Errorf("pack-objects argv: %s", redactSecrets(oneLine(err.Error())))
	}
	packCmd.Stdin = strings.NewReader(revs)
	packCmd.Stdout = pw
	var packErr limitedBuffer
	packCmd.Stderr = &packErr

	if err := packCmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return fmt.Errorf("pack-objects start: %s", redactSecrets(oneLine(err.Error())))
	}
	if err := packStarted(); err != nil {
		cancel()
		_ = pw.Close()
		_ = pr.Close()
		_ = packCmd.Wait()
		return fmt.Errorf("pack-objects start: %s", redactSecrets(oneLine(err.Error())))
	}

	indexCmd, indexStarted, err := index(pipeCtx)
	if err != nil {
		cancel()
		_ = pw.Close()
		_ = pr.Close()
		_ = packCmd.Wait()
		return fmt.Errorf("index-pack argv: %s", redactSecrets(oneLine(err.Error())))
	}
	indexCmd.Stdin = pr
	var indexOut, indexErr limitedBuffer
	indexCmd.Stdout = &indexOut
	indexCmd.Stderr = &indexErr

	if err := indexCmd.Start(); err != nil {
		cancel()
		_ = pw.Close()
		_ = pr.Close()
		_ = packCmd.Wait()
		return fmt.Errorf("index-pack start: %s", redactSecrets(oneLine(err.Error())))
	}
	if err := indexStarted(); err != nil {
		cancel()
		_ = pw.Close()
		_ = pr.Close()
		_ = packCmd.Wait()
		_ = indexCmd.Wait()
		return fmt.Errorf("index-pack start: %s", redactSecrets(oneLine(err.Error())))
	}
	// Only the children need the pipe ends now; closing the parent's copies
	// makes EOF and broken-pipe propagation prompt.
	_ = pw.Close()
	_ = pr.Close()

	packWait := packCmd.Wait()
	indexWait := indexCmd.Wait()
	var failures []string
	if packWait != nil {
		failures = append(failures, privateGitCommandFailure("pack-objects", packWait, packErr.String()))
	}
	if indexWait != nil {
		failures = append(failures, privateGitCommandFailure("index-pack", indexWait, indexErr.String()))
	}
	if len(failures) > 0 {
		return fmt.Errorf("%s", oneLine(strings.Join(failures, "; ")))
	}
	return nil
}
