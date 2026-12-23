package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const gitCacheDir = "repos"

type claimGit struct {
	cache, repo, target, head, base string
}

func (c *Client) prepareGit(ctx context.Context, runtime string, j p.Job) error {
	if !p.GitOID(j.Base) || (j.Head != "" && !p.GitOID(j.Head)) {
		return errors.New("prepare Git: invalid claim revision")
	}
	root := filepath.Join(runtime, gitCacheDir)
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create Git cache directory: %s", redact(runtime, err))
	}
	if st, err := os.Lstat(root); err != nil || !st.IsDir() {
		return errors.New("Git cache root is not a directory")
	}
	// Names are user-configured; a stable digest is also safe on
	// case-insensitive filesystems and for projects with very long names.
	cache := filepath.Join(root, gitCacheName(j.Project.Name))
	g := &claimGit{cache: cache, repo: filepath.Join(c.dir, "repo.git"), target: j.Project.Base, head: j.Head}
	ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
	defer cancel()
	// The claim owns its refs and hard-links the cache's existing objects.
	// Both remain valid if another claim starts or the cache is deleted.
	if err := c.withGitCache(ctx, g, j.Base, func() error {
		return c.runGit(ctx, "clone claim repository", "clone", "--bare", "--local", "--no-tags", "--", g.cache, g.repo)
	}); err != nil {
		return err
	}
	if err := c.updateTarget(ctx, g, j.Base); err != nil {
		return err
	}
	if err := c.runGit(ctx, "set claim repository HEAD", "-C", g.repo, "symbolic-ref", "HEAD", "refs/heads/"+g.target); err != nil {
		return err
	}
	if j.Head != "" {
		if err := c.runGit(ctx, "set claim task branch", "-C", g.repo, "update-ref", "refs/heads/"+j.Branch, j.Head); err != nil {
			return err
		}
	}
	c.git = g
	return nil
}

func gitCacheName(project string) string {
	return fmt.Sprintf("%x.git", sha256.Sum256([]byte(project)))
}

func (c *Client) updateTarget(ctx context.Context, g *claimGit, base string) error {
	if err := c.runGit(ctx, "set claim target branch", "-C", g.repo, "update-ref", "refs/heads/"+g.target, base); err != nil {
		return err
	}
	g.base = base
	return nil
}

func (c *Client) syncGit(ctx context.Context, base string) error {
	g := c.git
	if g == nil || g.base == base {
		return nil
	}
	if !p.GitOID(base) {
		return errors.New("sync Git: invalid target revision")
	}
	ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
	defer cancel()
	if err := c.withGitCache(ctx, g, base, func() error {
		return c.runGit(ctx, "sync claim Git objects", "-C", g.repo, "fetch", "--no-tags",
			"--no-write-fetch-head", "--no-recurse-submodules", "--", g.cache,
			"refs/clickvibe/fetched/"+base)
	}); err != nil {
		return err
	}
	return c.updateTarget(ctx, g, base)
}

func (c *Client) withGitCache(ctx context.Context, g *claimGit, base string, use func() error) error {
	lock, err := os.OpenFile(g.cache+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return fmt.Errorf("open Git cache lock: %s", redact(filepath.Dir(g.cache), err))
	}
	defer lock.Close()
	for {
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("lock Git cache: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if st, err := os.Lstat(g.cache); errors.Is(err, os.ErrNotExist) {
		format := "sha1"
		if len(base) == 64 {
			format = "sha256"
		}
		tmp, err := os.MkdirTemp(filepath.Dir(g.cache), ".git-cache-")
		if err != nil {
			return fmt.Errorf("stage Git cache: %s", redact(filepath.Dir(g.cache), err))
		}
		defer os.RemoveAll(tmp)
		if err := c.runGit(ctx, "initialize Git cache", "init", "--bare", "--template=", "--object-format="+format, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, g.cache); err != nil {
			return fmt.Errorf("install Git cache: %s", redact(filepath.Dir(g.cache), err))
		}
	} else if err != nil || !st.IsDir() {
		return errors.New("Git cache is not a directory")
	}
	if err := c.fetchGit(ctx, g, base); err != nil {
		return err
	}
	return use()
}

func (c *Client) fetchGit(ctx context.Context, g *claimGit, base string) error {
	args := []string{"-C", g.cache, "-c", "maintenance.autoDetach=false", "-c", "gc.autoDetach=false", "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--",
		c.server + "/api/v1/exec/" + strings.TrimSuffix(p.ExecGitPath, "/")}
	args = append(args, base+":refs/clickvibe/fetched/"+base)
	if g.head != "" && g.head != base {
		args = append(args, g.head+":refs/clickvibe/fetched/"+g.head)
	}
	err := c.fetchGitOnce(ctx, args)
	if !errors.Is(err, errLeaseExpired) {
		return err
	}
	if err := c.tick(ctx); err != nil {
		return err
	}
	if err := c.fetchGitOnce(ctx, args); errors.Is(err, errLeaseExpired) {
		return ErrRevoked
	} else {
		return err
	}
}

// remoteGitEnv scopes the transport credentials to one Git subprocess. They
// never enter argv, the cache config, clone remotes, or a model's environment.
func (c *Client) remoteGitEnv() []string {
	return []string{"GIT_CONFIG_COUNT=6",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + c.token,
		"GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=X-ClickVibe-Claim: " + c.key,
		"GIT_CONFIG_KEY_2=http.followRedirects", "GIT_CONFIG_VALUE_2=false",
		"GIT_CONFIG_KEY_3=protocol.allow", "GIT_CONFIG_VALUE_3=never",
		"GIT_CONFIG_KEY_4=protocol.http.allow", "GIT_CONFIG_VALUE_4=always",
		"GIT_CONFIG_KEY_5=protocol.https.allow", "GIT_CONFIG_VALUE_5=always"}
}

func (c *Client) fetchGitOnce(ctx context.Context, args []string) error {
	cmd := gitexec.Command(ctx, args...)
	cmd.Env = append(cmd.Env, c.remoteGitEnv()...)
	var diag gitDiagnostic
	cmd.Stderr = &diag
	if err := cmd.Run(); err != nil {
		if strings.Contains(diag.String(), "The requested URL returned error: 409") {
			return errLeaseExpired
		}
		return c.gitFailure(ctx, "fetch Git", err, &diag)
	}
	return nil
}

type gitDiagnostic struct{ bytes.Buffer }

func (b *gitDiagnostic) Write(data []byte) (int, error) {
	if remaining := 4096 - b.Len(); remaining > 0 {
		_, _ = b.Buffer.Write(data[:min(remaining, len(data))])
	}
	return len(data), nil
}

func (c *Client) runGit(ctx context.Context, phase string, args ...string) error {
	cmd := gitexec.Command(ctx, args...)
	var diag gitDiagnostic
	cmd.Stderr = &diag
	if err := cmd.Run(); err != nil {
		return c.gitFailure(ctx, phase, err, &diag)
	}
	return nil
}

func (c *Client) gitFailure(ctx context.Context, phase string, err error, diag *gitDiagnostic) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cause := strings.NewReplacer(c.server, "[server]", filepath.Dir(c.dir), "[runtime]").Replace(diag.String())
	return c.localFailure(fmt.Errorf("%s: %w: %s", phase, err, cause))
}

func (c *Client) submitGit(ctx context.Context, j p.Job, r p.Result) error {
	if c.git == nil || !p.GitOID(r.Head) {
		return errors.New("candidate delivery: invalid Git result")
	}
	bundle := ""
	base := r.Review.Base
	if j.Queue != nil {
		base = j.Queue.Base
	}
	if r.Head != j.Head {
		if !p.GitOID(base) || base == r.Head {
			return errors.New("candidate delivery: invalid bundle baseline")
		}
		bundle = filepath.Join(c.dir, "candidate.bundle")
		packCtx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
		defer cancel()
		const ref = "refs/clickvibe/bundle"
		if err := c.runGit(packCtx, "pin bundle candidate", "-C", c.git.repo, "update-ref", ref, r.Head); err != nil {
			return err
		}
		args := []string{"-C", c.git.repo, "bundle", "create", bundle, ref, "^" + base}
		if j.Head != "" && j.Head != base {
			args = append(args, "^"+j.Head)
		}
		if err := c.runGit(packCtx, "create candidate bundle", args...); err != nil {
			return err
		}
		defer os.Remove(bundle)
	}
	err := c.uploadBundle(ctx, r, bundle)
	if errors.Is(err, errLeaseExpired) {
		if err := c.tick(ctx); err != nil {
			return err
		}
		err = c.uploadBundle(ctx, r, bundle)
		if errors.Is(err, errLeaseExpired) {
			return ErrRevoked
		}
	}
	return err
}

// bundleTransportError marks a bundle upload whose failure happened before
// the Server produced a response, so neither formal delivery nor a progress
// save knows whether the write landed.
type bundleTransportError struct{ err error }

func (e *bundleTransportError) Error() string { return e.err.Error() }

func (e *bundleTransportError) Unwrap() error { return e.err }

// postBundle uploads the multipart shape shared by formal result delivery and
// progress saves — a JSON meta field followed by one bundle file part,
// streamed from disk. Callers own the response semantics and the context
// budget; the helper only builds the request and performs the exchange.
func (c *Client) postBundle(ctx context.Context, phase, field, filename string, meta []byte, bundlePath string) (*http.Response, func(), error) {
	if len(meta) > p.MaxGitResultBytes {
		return nil, nil, fmt.Errorf("%s: metadata exceeds size limit", phase)
	}
	var envelope bytes.Buffer
	w := multipart.NewWriter(&envelope)
	part, err := w.CreateFormField(field)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", phase, err)
	}
	if _, err := part.Write(meta); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", phase, err)
	}
	var payload io.Reader = http.NoBody
	var size int64
	var f *os.File
	if bundlePath != "" {
		var st os.FileInfo
		f, st, err = openLocalArtifact(bundlePath)
		if err != nil {
			return nil, nil, c.localFailure(err)
		}
		size = st.Size()
		if size > p.MaxGitBundleBytes {
			f.Close()
			return nil, nil, fmt.Errorf("%s: bundle exceeds size limit", phase)
		}
		if _, err := w.CreateFormFile("bundle", filename); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", phase, err)
		}
		payload = f
	}
	prefix := bytes.Clone(envelope.Bytes())
	envelope.Reset()
	if err := w.Close(); err != nil {
		if f != nil {
			f.Close()
		}
		return nil, nil, fmt.Errorf("%s: %w", phase, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.server+"/api/v1/exec/"+p.ExecBundlePath,
		io.MultiReader(bytes.NewReader(prefix), payload, &envelope))
	if err != nil {
		if f != nil {
			f.Close()
		}
		return nil, nil, fmt.Errorf("create %s request", phase)
	}
	req.ContentLength = int64(len(prefix)+envelope.Len()) + size
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-ClickVibe-Claim", c.key)
	// The Server rejects a revoked claim before reading the streamed body and
	// then closes the connection. Without 100-continue the Runner may still be
	// writing the bundle when that close lands, turning the revocation into a
	// transport error instead of the 409 that maps to ErrRevoked. With the
	// Expect header the transport holds the body until the Server asks for it,
	// so an early 409 arrives before any bundle bytes cross the wire.
	req.Header.Set("Expect", "100-continue")
	resp, err := c.http.Do(req)
	if err != nil {
		if f != nil {
			f.Close()
		}
		return nil, nil, &bundleTransportError{err}
	}
	return resp, func() {
		if f != nil {
			f.Close()
		}
		resp.Body.Close()
	}, nil
}

func (c *Client) uploadBundle(ctx context.Context, r p.Result, bundle string) error {
	meta, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("candidate delivery: encode result: %w", err)
	}
	// Delivery still has the normal result route's budget for publication.
	ctx, cancel := context.WithTimeout(ctx, 31*time.Minute)
	defer cancel()
	resp, cleanup, err := c.postBundle(ctx, "candidate delivery", "result", "candidate.bundle", meta, bundle)
	if err != nil {
		var transport *bundleTransportError
		if errors.As(err, &transport) {
			return c.localFailure(fmt.Errorf("bundle delivery: %w", transport.err))
		}
		return err
	}
	defer cleanup()
	if resp.StatusCode == http.StatusConflict {
		if resp.Header.Get("X-ClickVibe-Lease-Expired") == "1" {
			return errLeaseExpired
		}
		return ErrRevoked
	}
	if resp.StatusCode != http.StatusOK {
		diag, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return c.localFailure(fmt.Errorf("bundle delivery: HTTP %d: %s", resp.StatusCode, diag))
	}
	return nil
}
