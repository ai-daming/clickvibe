package team

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// privateGitArgv builds the sandboxed git command line for work inside a
// member's private clone. Private repository configuration must not disable
// the safety overrides or run hooks from the member-controlled checkout.
func privateGitArgv(args []string, wt string) ([]string, error) {
	argv := append([]string{
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "commit.gpgsign=false",
	}, args...)
	return sandboxArgv(argv, wt, nil)
}

func privateGit(ctx context.Context, wt, stdin string, args ...string) (string, error) {
	argv, err := privateGitArgv(args, wt)
	if err != nil {
		return "", err
	}
	return runCmd(ctx, argv, wt, stdin)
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
// remote is dropped so no private operation can update source refs.
func preparePrivateRepo(ctx context.Context, repo, wt, at string) error {
	if err := preservePrivateIdentity(ctx, repo, wt); err != nil {
		return err
	}
	if err := copyPrivateRefs(ctx, repo, wt); err != nil {
		return err
	}
	if _, err := runCmd(ctx, []string{"git", "-C", wt, "remote", "remove", "origin"}, wt, ""); err != nil {
		return fmt.Errorf("remove clone remote: %v", err)
	}
	if _, err := runCmd(ctx, []string{"git", "-C", wt, "checkout", "--detach", at}, wt, ""); err != nil {
		return fmt.Errorf("detach checkout: %v", err)
	}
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

// importPrivateCommits streams the pack for head ^base from the sandboxed
// private clone directly into the trusted project repository. The pack never
// accumulates in memory and the trusted index-pack process reads no private
// repository configuration.
func importPrivateCommits(ctx context.Context, repo, wt, base, head string) error {
	argv, err := privateGitArgv([]string{"pack-objects", "--stdout", "--revs"}, wt)
	if err != nil {
		return fmt.Errorf("pack-objects argv: %s", redactSecrets(oneLine(err.Error())))
	}
	return pipePack(ctx, argv, wt, head+"\n^"+base+"\n", []string{"git", "-C", repo, "index-pack", "--stdin", "--strict"}, repo)
}

// pipePack streams a git pack through a connected pair of processes: the
// pack side runs in packDir with revs on its stdin writing the pack into
// the pipe, the index side runs in indexDir reading it. Both processes
// share one cancellation scope, the pack never accumulates in memory, and
// every failure keeps its bounded, redacted single-line cause. The
// directional argv and directories are the caller's choice, so the same
// helper serves both import directions (worker → repo, repo → worker).
func pipePack(ctx context.Context, packArgv []string, packDir, revs string, indexArgv []string, indexDir string) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("pack pipe: %v", err)
	}

	pipeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pack := newCommand(pipeCtx, packArgv, packDir, nil)
	pack.Stdin = strings.NewReader(revs)
	pack.Stdout = pw
	var packErr limitedBuffer
	pack.Stderr = &packErr

	index := newCommand(pipeCtx, indexArgv, indexDir, nil)
	index.Stdin = pr
	var indexOut, indexErr limitedBuffer
	index.Stdout = &indexOut
	index.Stderr = &indexErr

	if err := pack.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return fmt.Errorf("pack-objects start: %s", redactSecrets(oneLine(err.Error())))
	}
	if err := index.Start(); err != nil {
		cancel()
		_ = pw.Close()
		_ = pr.Close()
		_ = pack.Wait()
		return fmt.Errorf("index-pack start: %s", redactSecrets(oneLine(err.Error())))
	}
	// Only the children need the pipe ends now; closing the parent's copies
	// makes EOF and broken-pipe propagation prompt.
	_ = pw.Close()
	_ = pr.Close()

	packWait := pack.Wait()
	indexWait := index.Wait()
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
