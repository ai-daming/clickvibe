package node

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// progressPinRef is a claim-local staging ref used only while packing one
	// progress bundle. It never collides with formal delivery's bundle ref.
	progressPinRef = "refs/clickvibe/progress-bundle"
	// progressMaxAttempts bounds one logical save across transient failures.
	progressMaxAttempts   = 3
	progressMaxLocalBytes = 64 << 10
)

var _ p.ProgressSaver = (*Client)(nil)

type progressOutcome int

const (
	progressUploadSaved progressOutcome = iota
	progressUploadRejected
	progressUploadMismatch
	progressUploadUnknown
)

func (c *Client) initProgress(j p.Job) {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	if ref, err := p.ProgressRef(j.Issue.ID); err == nil {
		c.progressRef = ref
	} else {
		c.progressRef = ""
	}
	initial := ""
	c.progressFormat = j.ProgressFormat
	c.progressClaimed = nil
	c.progressSaved = nil
	c.progressParallel = false
	if j.Progress != nil {
		initial = j.Progress.Version
		claimed := *j.Progress
		claimed.Sources = slices.Clone(claimed.Sources)
		c.progressClaimed = &claimed
		c.progressParallel = claimed.Start != ""
		saved := claimed
		saved.Expect = ""
		c.progressSaved = &saved
	}
	c.progressExpected = initial
	c.progressConfigured = true
}

func (c *Client) validateProgressClaim() error {
	switch c.progressFormat {
	case "":
		if c.progressClaimed != nil && c.progressClaimed.Start != "" {
			return errors.New("parallel progress was not negotiated")
		}
	case p.ProgressFormatV2:
		if claimed := c.progressClaimed; claimed != nil {
			if claimed.Ref != c.progressRef || claimed.Expect != "" {
				return errors.New("invalid claimed progress reference")
			}
			return claimed.Valid()
		}
	default:
		return errors.New("unsupported claim progress format")
	}
	return nil
}

func (c *Client) progressSecrets(extra ...string) []string {
	secrets := []string{c.server, c.token}
	add := func(v string) {
		if v != "" && v != "." && v != "/" {
			secrets = append(secrets, v)
		}
	}
	add(filepath.Dir(c.dir))
	add(c.dir)
	if validClaimName(c.key) {
		add(c.key)
	}
	for _, v := range extra {
		add(v)
	}
	return secrets
}

func (c *Client) progressSanitize(text string, extra ...string) string {
	return p.ExecutionDiagnosticText(text, c.progressSecrets(extra...)...)
}

func (c *Client) progressError(phase, repo string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, p.ErrProgressExpectMismatch) {
		return fmt.Errorf("progress %s: %w", phase, p.ErrProgressExpectMismatch)
	}
	if errors.Is(err, ErrRevoked) {
		return fmt.Errorf("progress %s: %w", phase, ErrRevoked)
	}
	if errors.Is(err, errLeaseExpired) {
		return fmt.Errorf("progress %s: %w", phase, errLeaseExpired)
	}
	text := c.progressSanitize(err.Error(), repo)
	if text == "" {
		text = "failed"
	}
	return fmt.Errorf("progress %s: %s", phase, text)
}

func (c *Client) progressMismatch(repo, detail string) error {
	detail = c.progressSanitize(detail, repo)
	if detail == "" {
		return fmt.Errorf("progress save: %w", p.ErrProgressExpectMismatch)
	}
	return fmt.Errorf("progress save: %s: %w", detail, p.ErrProgressExpectMismatch)
}

func progressCause(err error, detail string) error {
	if err != nil {
		return err
	}
	if strings.TrimSpace(detail) == "" {
		return errors.New("upload failed")
	}
	return errors.New(detail)
}

func progressMatchesExpected(current string, exists bool, expected string) bool {
	if expected == "" {
		return !exists
	}
	return exists && current == expected
}

func progressConflictDetail(detail, current string, exists bool, expected string) string {
	var b strings.Builder
	if d := strings.TrimSpace(detail); d != "" {
		b.WriteString(d)
		b.WriteString(": ")
	}
	if exists {
		fmt.Fprintf(&b, "progress ref is %s", current)
	} else {
		b.WriteString("progress ref is absent")
	}
	fmt.Fprintf(&b, ", expected %q", expected)
	return b.String()
}

// SaveProgress persists a development snapshot. It validates and packs an
// empty-tree metadata commit whose parents retain the code heads, uploads the
// progress JSON plus a single-head bundle through the existing Git bundle
// endpoint, and advances the claim's internal expected version only after the
// Server confirmed the write (HTTP 200 or exact Git-channel readback of this
// attempt's version). A 412 or unknown result is reconciled by reading the
// progress ref precisely; retries happen only when the readback still shows
// the expected old value and the failure is transient.
func (c *Client) SaveProgress(ctx context.Context, repo string, meta p.ProgressCommitMeta, expect string) error {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	if !c.progressConfigured || c.progressRef == "" {
		return c.progressError("save", repo, errors.New("claim progress ref unavailable"))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if repo == "" {
		return c.progressError("save", repo, errors.New("missing repository"))
	}
	if err := c.validateProgressClaim(); err != nil {
		return c.progressError("save", repo, err)
	}
	if meta.Start != "" && c.progressFormat != p.ProgressFormatV2 {
		return c.progressError("save", repo, errors.New("parallel progress was not negotiated"))
	}
	if meta.Start == "" && c.progressParallel {
		return c.progressError("save", repo, errors.New("cannot replace parallel progress with v1"))
	}
	_ = expect // the claim's initial version is captured in initProgress
	if err := c.validateProgressMeta(ctx, repo, meta); err != nil {
		return c.progressError("save", repo, err)
	}
	version, bundle, cleanup, err := c.packProgress(ctx, repo, meta)
	if err != nil {
		return c.progressError("save", repo, err)
	}
	defer cleanup()
	expected := c.progressExpected

	renewed := false
	for attempt := 1; attempt <= progressMaxAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
		outcome, detail, uploadErr := c.uploadProgress(attemptCtx, meta, version, expected, bundle)
		cancel()
		if errors.Is(uploadErr, errLeaseExpired) {
			if renewed {
				return c.progressError("save", repo, ErrRevoked)
			}
			if err := c.tick(ctx); err != nil {
				return c.progressError("save renew lease", repo, err)
			}
			renewed = true
			// The expired-lease response explicitly rejected this attempt
			// before the write. Retry the same payload after renewal.
			attempt--
			continue
		}
		if outcome == progressUploadSaved {
			c.progressExpected = version
			c.progressParallel = meta.Start != ""
			c.progressSaved = progressSnapshot(c.progressRef, meta, version)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if outcome == progressUploadRejected {
			return c.progressError("save", repo, progressCause(uploadErr, detail))
		}

		// 412 and unknown outcomes are reconciled by reading the real ref
		// through the Git channel before deciding anything.
		current, exists, readErr := c.readProgressRef(ctx)
		if readErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return c.progressError("save read back", repo, readErr)
		}
		if exists && current == version {
			c.progressExpected = version
			c.progressParallel = meta.Start != ""
			c.progressSaved = progressSnapshot(c.progressRef, meta, version)
			return nil
		}
		if !progressMatchesExpected(current, exists, expected) {
			return c.progressMismatch(repo, progressConflictDetail(detail, current, exists, expected))
		}
		if outcome != progressUploadUnknown {
			// A definitive 412 while the ref still equals the expected old
			// value is not a transient fault; never retry over it.
			return c.progressMismatch(repo, progressConflictDetail(detail, current, exists, expected))
		}
		if attempt == progressMaxAttempts {
			return c.progressError("save", repo, progressCause(uploadErr, detail))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
		}
	}
	return c.progressError("save", repo, errors.New("progress save retries exhausted"))
}

// progressSnapshot renders one confirmed upload as the read-only
// JobProgress wire snapshot: the exact ref, metadata and version the Server
// acknowledged, without the upload-only Expect CAS value.
func progressSnapshot(ref string, meta p.ProgressCommitMeta, version string) *p.JobProgress {
	saved := p.JobProgress{
		Ref:       ref,
		Start:     meta.Start,
		Candidate: meta.Candidate,
		Base:      meta.Base,
		Target:    meta.Target,
		Digest:    meta.Digest,
		Sources:   slices.Clone(meta.Sources),
		Version:   version,
	}
	return &saved
}

// LoadProgress verifies the saved code heads through Smart HTTP. Negotiated
// claims pin the exact ref revision and summary issued by the Server. Legacy
// claims retain the existing latest-ref behavior.
func (c *Client) LoadProgress(ctx context.Context, repo string) (p.ProgressCommitMeta, string, error) {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	if !c.progressConfigured || c.progressRef == "" {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, errors.New("claim progress ref unavailable"))
	}
	if err := ctx.Err(); err != nil {
		return p.ProgressCommitMeta{}, "", err
	}
	if repo == "" {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, errors.New("missing repository"))
	}
	if err := c.validateProgressClaim(); err != nil {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, err)
	}
	claimed := c.progressClaimed
	if c.progressFormat == p.ProgressFormatV2 && claimed == nil {
		return p.ProgressCommitMeta{}, "", p.ErrProgressAbsent
	}
	current, exists, err := c.readProgressRef(ctx)
	if err != nil {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, err)
	}
	if !exists {
		if claimed != nil {
			return p.ProgressCommitMeta{}, "", c.progressError("load", repo, errors.New("claimed progress ref is absent"))
		}
		return p.ProgressCommitMeta{}, "", p.ErrProgressAbsent
	}
	exact := c.progressFormat == p.ProgressFormatV2
	if exact && current != claimed.Version {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, p.ErrProgressExpectMismatch)
	}
	if err := c.fetchProgressRef(ctx, repo); err != nil {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, err)
	}
	version, err := c.localGitOutput(ctx, "resolve progress ref", "-C", repo, "rev-parse", "--verify", c.progressRef)
	if err != nil {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, err)
	}
	version = strings.TrimSpace(version)
	if !p.GitOID(version) {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, errors.New("progress ref has invalid revision"))
	}
	if exact && version != claimed.Version {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, p.ErrProgressExpectMismatch)
	}
	meta, err := c.readProgressCommit(ctx, repo, version)
	if err != nil {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, err)
	}
	if !exact && meta.Start != "" {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, errors.New("parallel progress was not negotiated"))
	}
	if exact && (meta.Start != claimed.Start || meta.Candidate != claimed.Candidate ||
		meta.Base != claimed.Base || meta.Target != claimed.Target || meta.Digest != claimed.Digest ||
		!slices.Equal(meta.Sources, claimed.Sources)) {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, errors.New("progress commit differs from claim summary"))
	}
	if err := c.validateProgressMeta(ctx, repo, meta); err != nil {
		return p.ProgressCommitMeta{}, "", c.progressError("load", repo, err)
	}
	// The loaded candidate is the new base for the next save's CAS old value.
	c.progressExpected = version
	c.progressSaved = progressSnapshot(c.progressRef, meta, version)
	return meta, version, nil
}
