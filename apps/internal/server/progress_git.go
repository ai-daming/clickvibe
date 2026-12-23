package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Development progress (#689): one already integrated candidate per issue,
// saved under a single progress ref. The write path is strictly validated
// in an isolated import under the issue lock and a live ordinary lease,
// installed behind a compare-and-swap on the ref, and never touches the
// formal delivery state: no task branch move, no Handoff, no Finish, no
// lease release.

// The ref transaction was attempted, or succeeded before the write failed.
// Its HTTP response must not invite a blind retry: the caller reads the ref
// back through the Git channel first.
type progressOutcomeError struct{ cause error }

func (e *progressOutcomeError) Error() string { return e.cause.Error() }
func (e *progressOutcomeError) Unwrap() error { return e.cause }

// The ref write failed before installing the new version and the read-back
// still showed the expected old value. Only a clearly temporary Git ref
// lock conflict is classified this way; a permanent write refusal stays a
// 422 and is never retried.
type progressRetryableError struct{ cause error }

func (e *progressRetryableError) Error() string { return e.cause.Error() }
func (e *progressRetryableError) Unwrap() error { return e.cause }

// saveProgress installs one integrated candidate as development progress.
// It requires the live ordinary lease of the issue; queue re-verification
// never saves progress. On success only the progress ref has moved.
func (s *Server) saveProgress(ctx context.Context, key string, jp p.JobProgress, x *candidateTransfer) error {
	j, unlock, err := s.locked(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	if j.Queue != nil {
		return errors.New("progress: queue verification cannot save development progress")
	}
	pr, ok := s.projects[j.Project.Name]
	if !ok || pr.Path != j.Project.Path {
		return ErrStale
	}
	issued, err := s.claimIssuedVersions(key, j)
	if err != nil {
		return err
	}
	ref, err := validateProgressUpload(j, jp, issued...)
	if err != nil {
		return err
	}
	if x == nil || x.bundle == "" {
		return errors.New("progress: candidate requires its Git bundle")
	}
	// The declared baseline must already exist in the project: only
	// candidate commits are introduced by the bundle, never the authority
	// for their baseline. It must also follow the claimed target history.
	if kind, err := git(ctx, pr.Path, nil, "cat-file", "-t", jp.Base); err != nil || kind != "commit" {
		return errors.New("progress: baseline commit is absent from the project")
	}
	if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", j.Base, jp.Base); err != nil {
		return errors.New("progress: declared baseline is outside the claimed target history")
	}
	// Isolated strict import: unbundle into a disposable repo whose
	// alternate is the project object database, then verify the pack.
	staged, err := x.stageHead(ctx, pr, jp.Version)
	if err != nil {
		return fmt.Errorf("progress: %w", err)
	}
	if kind, err := git(ctx, staged.Path, nil, "cat-file", "-t", jp.Candidate); err != nil || kind != "commit" {
		return errors.New("progress: candidate is not a commit")
	}
	if err := verifyProgressCommit(ctx, staged.Path, jp.Version, &jp); err != nil {
		return fmt.Errorf("progress: %w", err)
	}
	// The candidate must sit on its declared integration baseline and
	// preserve the claimed starting commit (the formal head when present,
	// otherwise the claimed target baseline).
	if _, err := git(ctx, staged.Path, nil, "merge-base", "--is-ancestor", jp.Base, jp.Candidate); err != nil {
		return errors.New("progress: candidate does not build on its declared baseline")
	}
	anchor := j.Head
	if anchor == "" {
		anchor = j.Base
	}
	if _, err := git(ctx, staged.Path, nil, "merge-base", "--is-ancestor", anchor, jp.Candidate); err != nil {
		return errors.New("progress: candidate does not preserve the claimed starting commit")
	}
	if err := verifyProgressSources(ctx, staged.Path, jp); err != nil {
		return fmt.Errorf("progress: %w", err)
	}
	// Compare-and-swap under the lease: a late or replayed write whose
	// Expect no longer matches must not overwrite the confirmed version.
	expected := jp.Expect
	if expected == "" {
		expected = strings.Repeat("0", len(jp.Version))
	}
	actual, err := readProgressRef(ctx, pr.Path, ref)
	if err != nil {
		return fmt.Errorf("progress: read current ref: %w", err)
	}
	if normalizeProgressRef(actual, jp.Version) != expected {
		return fmt.Errorf("progress: %w", p.ErrProgressExpectMismatch)
	}
	if _, err := s.current(key, false); err != nil {
		return err
	}
	if err := x.promote(ctx, pr); err != nil {
		return fmt.Errorf("progress: %w", err)
	}
	if _, err := s.current(key, false); err != nil {
		return err
	}
	if _, err := git(ctx, pr.Path, nil, "update-ref", "--no-deref", ref, jp.Version, expected); err != nil {
		return s.progressWriteUncertain(ctx, pr, ref, jp.Version, expected, err)
	}
	return nil
}

// progressWriteUncertain reads the progress ref back under the held issue
// lock after an update-ref failure. A lost acknowledgement whose version
// landed is a success; a still-expected old value proves the write did not
// happen and only a clear temporary lock conflict is marked retryable; any
// other confirmed version means the compare-and-swap lost; an unreadable
// ref leaves the outcome unknown.
func (s *Server) progressWriteUncertain(ctx context.Context, pr p.Project, ref, version, expected string, writeErr error) error {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	tip, tipErr := readProgressRef(readCtx, pr.Path, ref)
	switch {
	case tipErr == nil && tip == version:
		// The write had landed before the acknowledgement was lost.
		return nil
	case tipErr == nil && normalizeProgressRef(tip, version) == expected:
		if errors.Is(writeErr, context.DeadlineExceeded) || errors.Is(writeErr, os.ErrDeadlineExceeded) {
			return fmt.Errorf("progress: install development progress: %w", writeErr)
		}
		if progressRefLockConflict(readCtx, pr.Path, ref) {
			return &progressRetryableError{cause: fmt.Errorf("progress: ref temporarily locked: %w", writeErr)}
		}
		return fmt.Errorf("progress: install development progress: %w", writeErr)
	case tipErr == nil:
		// Another confirmed version owns the ref: the compare-and-swap lost
		// and this write never overwrote it.
		return fmt.Errorf("progress: %w", p.ErrProgressExpectMismatch)
	default:
		return &progressOutcomeError{cause: fmt.Errorf("progress: install outcome unconfirmed: %w", writeErr)}
	}
}

// readProgressRef returns the exact ref's object name, or "" when that ref
// does not exist. Listing with a pattern can also match nested refs, so the
// full refname is compared instead of trusting the first output line.
func readProgressRef(ctx context.Context, repo, ref string) (string, error) {
	out, err := git(ctx, repo, nil, "for-each-ref", "--format=%(refname)%00%(objectname)", ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		name, oid, ok := strings.Cut(line, "\x00")
		if ok && name == ref {
			return oid, nil
		}
	}
	return "", nil
}

// normalizeProgressRef maps an absent ref to the all-zero old value Git
// uses for a create-only compare-and-swap.
func normalizeProgressRef(tip, version string) string {
	if tip != "" {
		return tip
	}
	return strings.Repeat("0", len(version))
}

// progressRefLockConflict reports the production shape of a transient
// lock already held by another process: a failed ref write that left the
// old value in place plus a still-present lock file for that ref. It
// probes the filesystem instead of matching stderr wording, because the
// bounded redacted diagnostic drops the trailing cause when a long managed
// path fills the line. Permission failures and malformed refusals leave no
// lock behind and stay permanent.
func progressRefLockConflict(ctx context.Context, repo, ref string) bool {
	rel, err := git(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-path", ref)
	if err != nil || !filepath.IsAbs(rel) {
		return false
	}
	lock, err := os.Stat(rel + ".lock")
	return err == nil && !lock.IsDir()
}

// validateProgressUpload checks the uploaded progress block against the
// claimed job and the requirement versions actually issued to that claim
// before any Git object is installed.
func validateProgressUpload(j p.Job, jp p.JobProgress, issued ...string) (string, error) {
	ref, err := p.ProgressRef(j.Issue.ID)
	if err != nil {
		return "", fmt.Errorf("progress: %w", err)
	}
	if jp.Ref != ref {
		return "", errors.New("progress: ref does not match the claimed issue")
	}
	if err := validateProgressSources(jp.Sources); err != nil {
		return "", err
	}
	if err := jp.Valid(); err != nil {
		return "", fmt.Errorf("progress: %w", err)
	}
	// This wave saves only candidates integrated directly on their target:
	// a diverging target must be re-integrated before the next save.
	if jp.Target != "" {
		return "", errors.New("progress: this wave keeps the target field empty")
	}
	if jp.Digest != j.Digest && !slices.Contains(issued, jp.Digest) {
		return "", errors.New("progress: digest does not match the claimed issue version")
	}
	return ref, nil
}

// verifyProgressCommit checks the internal metadata commit itself: an
// empty-tree commit whose single parent is the declared candidate and whose
// message mirrors the uploaded progress fields exactly.
func verifyProgressCommit(ctx context.Context, repo, version string, jp *p.JobProgress) error {
	meta, err := parseProgressCommit(ctx, repo, version)
	if err != nil {
		return err
	}
	if jp == nil {
		return nil
	}
	if meta.Candidate != jp.Candidate || meta.Base != jp.Base || meta.Target != jp.Target ||
		meta.Digest != jp.Digest || !slices.Equal(meta.Sources, jp.Sources) {
		return errors.New("progress commit metadata does not match the uploaded progress")
	}
	return nil
}

// parseProgressCommit reads back the metadata of the internal progress
// commit: an empty-tree commit whose single parent is the actual candidate
// and whose message is exactly a known progress metadata message.
func parseProgressCommit(ctx context.Context, repo, version string) (p.ProgressCommitMeta, error) {
	raw, err := git(ctx, repo, nil, "cat-file", "commit", version)
	if err != nil {
		return p.ProgressCommitMeta{}, errors.New("progress version is not a commit")
	}
	header, message, found := strings.Cut(raw, "\n\n")
	if !found {
		return p.ProgressCommitMeta{}, errors.New("progress commit message is missing")
	}
	trees, parents, parent := 0, 0, ""
	for _, line := range strings.Split(header, "\n") {
		name, value, ok := strings.Cut(line, " ")
		if !ok {
			if strings.HasPrefix(line, " ") {
				continue // signature continuation line
			}
			return p.ProgressCommitMeta{}, errors.New("progress commit header is malformed")
		}
		switch name {
		case "tree":
			trees++
			if value != p.EmptyTreeOID {
				return p.ProgressCommitMeta{}, errors.New("progress commit is not an empty-tree commit")
			}
		case "parent":
			parents++
			parent = value
		}
	}
	if trees != 1 {
		return p.ProgressCommitMeta{}, errors.New("progress commit must record its empty tree")
	}
	if parents != 1 {
		return p.ProgressCommitMeta{}, errors.New("progress commit must have exactly the candidate as parent")
	}
	meta, ok := p.ParseProgressCommitMessage(message)
	if !ok {
		return p.ProgressCommitMeta{}, errors.New("progress commit message is not a valid progress metadata message")
	}
	if parent != meta.Candidate {
		return p.ProgressCommitMeta{}, errors.New("progress commit parent is not the candidate")
	}
	if err := p.ProgressCommitMetaValid(meta); err != nil {
		return p.ProgressCommitMeta{}, fmt.Errorf("progress commit metadata: %w", err)
	}
	return meta, nil
}

// validateProgressSources checks the structural contract of the
// contribution list before the Git ancestry check runs.
func validateProgressSources(sources []string) error {
	if len(sources) == 0 {
		return errors.New("progress: at least one contribution source is required")
	}
	if len(sources) > 32 {
		return errors.New("progress: too many contribution sources")
	}
	seen := make(map[string]bool, len(sources))
	for _, src := range sources {
		if !p.GitOID(src) {
			return errors.New("progress: contribution source is not a valid revision")
		}
		if seen[src] {
			return errors.New("progress: duplicate contribution source")
		}
		seen[src] = true
	}
	return nil
}

// verifyProgressSources requires every declared contribution source to be
// an ancestor of the candidate in the staged repository.
func verifyProgressSources(ctx context.Context, repo string, jp p.JobProgress) error {
	if err := validateProgressSources(jp.Sources); err != nil {
		return err
	}
	for _, src := range jp.Sources {
		if _, err := git(ctx, repo, nil, "merge-base", "--is-ancestor", src, jp.Candidate); err != nil {
			return errors.New("progress: contribution source is not an ancestor of the candidate")
		}
	}
	return nil
}

// readJobProgress reads the issue's development progress back from the
// project repository. A missing ref returns (nil, nil) — the normal
// no-progress state. An existing ref is always strictly validated: a ref
// that cannot be read back or fails validation is an error, never silently
// reported as no progress, so a caller never overwrites progress it could
// not see.
func readJobProgress(ctx context.Context, repo, issueID string) (*p.JobProgress, error) {
	ref, err := p.ProgressRef(issueID)
	if err != nil {
		return nil, fmt.Errorf("progress: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
	defer cancel()
	version, err := readProgressRef(ctx, repo, ref)
	if err != nil {
		return nil, fmt.Errorf("progress: read ref: %w", err)
	}
	if version == "" {
		return nil, nil
	}
	jp, err := progressFromRef(ctx, repo, ref, version)
	if err != nil {
		return nil, err
	}
	return jp, nil
}

// progressFromRef validates one existing progress ref target: a commit
// whose shape and message are exactly the internal progress metadata and
// whose declared candidate and baseline objects exist in the repository.
// Expect is deliberately left empty on read: it is an upload-only field.
func progressFromRef(ctx context.Context, repo, ref, version string) (*p.JobProgress, error) {
	if !p.GitOID(version) {
		return nil, errors.New("progress: ref holds an invalid revision")
	}
	if kind, err := git(ctx, repo, nil, "cat-file", "-t", version); err != nil || kind != "commit" {
		return nil, errors.New("progress: ref does not hold a commit")
	}
	jp := &p.JobProgress{Ref: ref, Version: version}
	meta, err := parseProgressCommit(ctx, repo, version)
	if err != nil {
		return nil, err
	}
	jp.Candidate, jp.Base, jp.Target, jp.Digest, jp.Sources = meta.Candidate, meta.Base, meta.Target, meta.Digest, meta.Sources
	if err := jp.Valid(); err != nil {
		return nil, fmt.Errorf("progress: %w", err)
	}
	if jp.Target != "" {
		return nil, errors.New("progress: this wave keeps the target field empty")
	}
	if err := validateProgressSources(jp.Sources); err != nil {
		return nil, err
	}
	for _, oid := range []struct{ role, value string }{{"candidate", jp.Candidate}, {"baseline", jp.Base}} {
		if kind, err := git(ctx, repo, nil, "cat-file", "-t", oid.value); err != nil || kind != "commit" {
			return nil, fmt.Errorf("progress: %s is not a commit", oid.role)
		}
	}
	return jp, nil
}
