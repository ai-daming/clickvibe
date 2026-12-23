package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// limitedBuffer keeps bounded command output while still consuming all stdin
// data so a child process never blocks on a closed pipe.
type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if b.limit <= 0 {
		_, _ = b.Buffer.Write(data)
		return len(data), nil
	}
	if remaining := b.limit - b.Len(); remaining > 0 {
		if len(data) > remaining {
			data = data[:remaining]
		}
		_, _ = b.Buffer.Write(data)
	}
	return len(data), nil
}

func (c *Client) validateProgressMeta(ctx context.Context, repo string, meta p.ProgressCommitMeta) error {
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		return err
	}
	if meta.Target != "" {
		return errors.New("progress: target must be empty")
	}
	if len(meta.Sources) == 0 {
		return errors.New("progress: missing contribution sources")
	}
	if len(meta.Sources) > 32 {
		return errors.New("progress: too many contribution sources")
	}
	if err := c.requireProgressCommit(ctx, repo, meta.Candidate, "candidate"); err != nil {
		return err
	}
	if err := c.requireProgressCommit(ctx, repo, meta.Base, "baseline"); err != nil {
		return err
	}
	ok, err := c.isAncestor(ctx, repo, meta.Base, meta.Candidate)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("progress: baseline is not an ancestor of the candidate")
	}
	seen := make(map[string]bool, len(meta.Sources))
	for _, src := range meta.Sources {
		if !p.GitOID(src) {
			return errors.New("progress: invalid contribution source revision")
		}
		if seen[src] {
			return errors.New("progress: duplicate contribution source")
		}
		seen[src] = true
		if err := c.requireProgressCommit(ctx, repo, src, "source"); err != nil {
			return err
		}
		ok, err := c.isAncestor(ctx, repo, src, meta.Candidate)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("progress: contribution source is not an ancestor of the candidate")
		}
	}
	return nil
}

func (c *Client) requireProgressCommit(ctx context.Context, repo, rev, role string) error {
	out, err := c.localGitOutput(ctx, "inspect progress "+role, "-C", repo, "cat-file", "-t", rev)
	if err != nil {
		return fmt.Errorf("progress: %s is not present as a commit", role)
	}
	if strings.TrimSpace(out) != "commit" {
		return fmt.Errorf("progress: %s is not a commit", role)
	}
	return nil
}

func (c *Client) isAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	cmd := gitexec.Command(ctx, "-C", repo, "merge-base", "--is-ancestor", ancestor, descendant)
	var diag gitDiagnostic
	cmd.Stderr = &diag
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return false, fmt.Errorf("git merge-base: %w: %s", err, diag.String())
}

func (c *Client) localGitOutput(ctx context.Context, phase string, args ...string) (string, error) {
	cmd := gitexec.Command(ctx, args...)
	var out limitedBuffer
	out.limit = progressMaxLocalBytes
	var diag gitDiagnostic
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%s: %w: %s", phase, err, diag.String())
	}
	return out.String(), nil
}

func (c *Client) localGitRun(ctx context.Context, phase string, args ...string) error {
	_, err := c.localGitOutput(ctx, phase, args...)
	return err
}

func (c *Client) packProgress(ctx context.Context, repo string, meta p.ProgressCommitMeta) (version, bundle string, cleanup func(), err error) {
	cleanup = func() {}
	msg := p.ProgressCommitMessage(meta)
	cmd := gitexec.Command(ctx, "-C", repo,
		"-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "-c", "commit.gpgsign=false",
		"commit-tree", p.EmptyTreeOID, "-p", meta.Candidate, "-F", "-")
	cmd.Stdin = strings.NewReader(msg)
	var out limitedBuffer
	out.limit = progressMaxLocalBytes
	var diag gitDiagnostic
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", "", cleanup, ctx.Err()
		}
		return "", "", cleanup, fmt.Errorf("create progress commit: %w: %s", err, diag.String())
	}
	version = strings.TrimSpace(out.String())
	if !p.GitOID(version) {
		return "", "", cleanup, errors.New("create progress commit: invalid revision")
	}
	if _, err := c.readProgressCommit(ctx, repo, version); err != nil {
		return "", "", cleanup, fmt.Errorf("verify progress commit: %w", err)
	}
	f, err := os.CreateTemp(c.dir, "progress-*.bundle")
	if err != nil {
		return "", "", cleanup, fmt.Errorf("create progress bundle staging: %w", err)
	}
	bundle = f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(bundle)
		return "", "", cleanup, fmt.Errorf("close progress bundle staging: %w", err)
	}
	if err := os.Remove(bundle); err != nil {
		return "", "", cleanup, fmt.Errorf("prepare progress bundle staging: %w", err)
	}
	cleanup = func() { _ = os.Remove(bundle) }
	if err := c.localGitRun(ctx, "pin progress bundle", "-C", repo, "update-ref", progressPinRef, version); err != nil {
		cleanup()
		return "", "", func() {}, err
	}
	clearPin := func() {
		clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = c.localGitOutput(clearCtx, "clear progress bundle ref", "-C", repo, "update-ref", "-d", progressPinRef, version)
	}
	if err := c.localGitRun(ctx, "create progress bundle", "-C", repo, "bundle", "create", bundle, progressPinRef, "^"+meta.Base); err != nil {
		clearPin()
		cleanup()
		return "", "", func() {}, err
	}
	clearPin()
	st, err := os.Stat(bundle)
	if err != nil {
		cleanup()
		return "", "", func() {}, fmt.Errorf("inspect progress bundle: %w", err)
	}
	if st.Size() > p.MaxGitBundleBytes {
		cleanup()
		return "", "", func() {}, errors.New("progress bundle exceeds size limit")
	}
	return version, bundle, cleanup, nil
}

func (c *Client) readProgressCommit(ctx context.Context, repo, version string) (p.ProgressCommitMeta, error) {
	kind, err := c.localGitOutput(ctx, "inspect progress tip", "-C", repo, "cat-file", "-t", version)
	if err != nil {
		return p.ProgressCommitMeta{}, err
	}
	if strings.TrimSpace(kind) != "commit" {
		return p.ProgressCommitMeta{}, errors.New("progress tip is not a commit")
	}
	parents, err := c.localGitOutput(ctx, "inspect progress parent", "-C", repo, "rev-list", "--parents", "-n", "1", version)
	if err != nil {
		return p.ProgressCommitMeta{}, err
	}
	fields := strings.Fields(parents)
	if len(fields) != 2 || fields[0] != version {
		return p.ProgressCommitMeta{}, errors.New("progress commit must have exactly one parent")
	}
	parent := fields[1]
	tree, err := c.localGitOutput(ctx, "inspect progress tree", "-C", repo, "show", "-s", "--format=%T", version)
	if err != nil {
		return p.ProgressCommitMeta{}, err
	}
	if strings.TrimSpace(tree) != p.EmptyTreeOID {
		return p.ProgressCommitMeta{}, errors.New("progress commit must use the empty tree")
	}
	message, err := c.localGitOutput(ctx, "read progress message", "-C", repo, "show", "-s", "--format=%B", version)
	if err != nil {
		return p.ProgressCommitMeta{}, err
	}
	meta, ok := p.ParseProgressCommitMessage(message)
	if !ok {
		return p.ProgressCommitMeta{}, errors.New("progress commit metadata is invalid")
	}
	if meta.Candidate != parent {
		return p.ProgressCommitMeta{}, errors.New("progress candidate does not match the commit parent")
	}
	return meta, nil
}

func (c *Client) readProgressRef(ctx context.Context, repo string) (string, bool, error) {
	if c.progressRef == "" {
		return "", false, errors.New("progress ref unavailable")
	}
	attempt, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
	defer cancel()
	url := c.server + "/api/v1/exec/" + strings.TrimSuffix(p.ExecGitPath, "/")
	cmd := gitexec.Command(attempt, "ls-remote", "--refs", url, c.progressRef)
	cmd.Env = append(cmd.Env, c.remoteGitEnv()...)
	var out limitedBuffer
	out.limit = progressMaxLocalBytes
	var diag gitDiagnostic
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if strings.Contains(diag.String(), "The requested URL returned error: 409") {
			return "", false, ErrRevoked
		}
		if attempt.Err() != nil {
			return "", false, errors.New("read progress ref: timed out")
		}
		return "", false, fmt.Errorf("read progress ref: %w: %s", err, diag.String())
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == c.progressRef {
			if !p.GitOID(fields[0]) {
				return "", false, errors.New("progress ref has invalid revision")
			}
			return fields[0], true, nil
		}
	}
	return "", false, nil
}

func (c *Client) fetchProgressRef(ctx context.Context, repo string) error {
	attempt, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
	defer cancel()
	url := c.server + "/api/v1/exec/" + strings.TrimSuffix(p.ExecGitPath, "/")
	refspec := "+" + c.progressRef + ":" + c.progressRef
	err := c.runGitRemote(attempt, "fetch progress", "-C", repo, "fetch",
		"--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--", url, refspec)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && attempt.Err() != nil {
		return errors.New("fetch progress: timed out")
	}
	return err
}

func (c *Client) runGitRemote(ctx context.Context, phase string, args ...string) error {
	cmd := gitexec.Command(ctx, args...)
	cmd.Env = append(cmd.Env, c.remoteGitEnv()...)
	var diag gitDiagnostic
	cmd.Stderr = &diag
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.Contains(diag.String(), "The requested URL returned error: 409") {
			return ErrRevoked
		}
		return fmt.Errorf("%s: %w: %s", phase, err, diag.String())
	}
	return nil
}
