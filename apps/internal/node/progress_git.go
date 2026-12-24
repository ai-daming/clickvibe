package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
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
	if meta.Start != "" {
		return c.validateParallelProgress(ctx, repo, meta)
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

func (c *Client) validateParallelProgress(ctx context.Context, repo string, meta p.ProgressCommitMeta) error {
	seen := make(map[string]bool)
	checkCode := func(oid, role string) error {
		if seen[oid] {
			return nil
		}
		if err := c.requireProgressCommit(ctx, repo, oid, role); err != nil {
			return err
		}
		message, err := c.localGitOutput(ctx, "inspect progress "+role, "-C", repo, "show", "-s", "--format=%s", oid)
		if err != nil {
			return err
		}
		if strings.HasPrefix(message, p.ProgressMessageType+" ") {
			return fmt.Errorf("progress: %s is an internal progress commit", role)
		}
		seen[oid] = true
		return nil
	}
	type relation struct{ ancestor, aRole, descendant, dRole string }
	relations := []relation{{meta.Base, "baseline", meta.ResumeHead(), "resume head"}}
	if meta.Candidate != "" {
		relations = append(relations, relation{meta.Start, "start", meta.Candidate, "candidate"})
	}
	for i, worker := range meta.Workers {
		name := fmt.Sprintf("Worker %d ", i)
		relations = append(relations, relation{worker.Start, name + "start", worker.Head, name + "head"})
		if worker.AdoptedBy != "" {
			relations = append(relations,
				relation{worker.Head, name + "head", worker.AdoptedBy, name + "adoption"},
				relation{worker.AdoptedBy, name + "adoption", meta.Candidate, "candidate"})
		}
	}
	for _, r := range relations {
		if err := checkCode(r.ancestor, r.aRole); err != nil {
			return err
		}
		if err := checkCode(r.descendant, r.dRole); err != nil {
			return err
		}
		if r.ancestor == r.descendant {
			continue
		}
		ok, err := c.isAncestor(ctx, repo, r.ancestor, r.descendant)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("progress: %s is not an ancestor of %s", r.aRole, r.dRole)
		}
	}
	return nil
}

func (c *Client) requireProgressCommit(ctx context.Context, repo, rev, role string) error {
	out, err := c.localGitOutput(ctx, "inspect progress "+role, "-C", repo, "cat-file", "-t", rev)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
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
	if out.Len() == out.limit {
		return "", fmt.Errorf("%s: output exceeds limit", phase)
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
	args := []string{"-C", repo,
		"-c", "user.name=clickvibe", "-c", "user.email=clickvibe@local", "-c", "commit.gpgsign=false",
		"commit-tree", p.EmptyTreeOID}
	for _, parent := range meta.Parents() {
		args = append(args, "-p", parent)
	}
	cmd := gitexec.Command(ctx, append(args, "-F", "-")...)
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
	raw, err := c.localGitOutput(ctx, "read progress commit", "-C", repo, "cat-file", "commit", version)
	if err != nil {
		return p.ProgressCommitMeta{}, err
	}
	header, message, found := strings.Cut(raw, "\n\n")
	if !found {
		return p.ProgressCommitMeta{}, errors.New("progress commit message is missing")
	}
	var trees int
	var parents []string
	for _, line := range strings.Split(header, "\n") {
		switch field, value, _ := strings.Cut(line, " "); field {
		case "tree":
			trees++
			if value != p.EmptyTreeOID {
				return p.ProgressCommitMeta{}, errors.New("progress commit must use the empty tree")
			}
		case "parent":
			parents = append(parents, value)
		}
	}
	if trees != 1 {
		return p.ProgressCommitMeta{}, errors.New("progress commit must record one empty tree")
	}
	meta, ok := p.ParseProgressCommitMessage(message)
	if !ok {
		return p.ProgressCommitMeta{}, errors.New("progress commit metadata is invalid")
	}
	if !slices.Equal(parents, meta.Parents()) {
		return p.ProgressCommitMeta{}, errors.New("progress commit parents differ from its metadata")
	}
	return meta, nil
}

func (c *Client) readProgressRef(ctx context.Context) (string, bool, error) {
	var oid string
	var exists bool
	err := c.withProgressGitLease(ctx, func() error {
		var err error
		oid, exists, err = c.readProgressRefOnce(ctx)
		return err
	})
	return oid, exists, err
}

func (c *Client) readProgressRefOnce(ctx context.Context) (string, bool, error) {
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
			return "", false, errLeaseExpired
		}
		if attempt.Err() != nil {
			return "", false, errors.New("read progress ref: timed out")
		}
		return "", false, fmt.Errorf("read progress ref: %w: %s", err, diag.String())
	}
	line := strings.TrimSuffix(out.String(), "\n")
	if line == "" {
		return "", false, nil
	}
	oid, ref, ok := strings.Cut(line, "\t")
	if !ok || ref != c.progressRef || !p.GitOID(oid) {
		return "", false, errors.New("invalid progress ref advertisement")
	}
	return oid, true, nil
}

func (c *Client) fetchProgressRef(ctx context.Context, repo string) error {
	return c.withProgressGitLease(ctx, func() error { return c.fetchProgressRefOnce(ctx, repo) })
}

func (c *Client) withProgressGitLease(ctx context.Context, run func() error) error {
	err := run()
	if !errors.Is(err, errLeaseExpired) {
		return err
	}
	if err := c.tick(ctx); err != nil {
		return err
	}
	if err := run(); errors.Is(err, errLeaseExpired) {
		return ErrRevoked
	} else {
		return err
	}
}

func (c *Client) fetchProgressRefOnce(ctx context.Context, repo string) error {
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
			return errLeaseExpired
		}
		return fmt.Errorf("%s: %w: %s", phase, err, diag.String())
	}
	return nil
}
