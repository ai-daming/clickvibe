package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Development progress uses a single progress ref per issue. A snapshot
// can retain an integrated candidate and independent Worker heads.
// The write path is strictly validated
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

// saveProgress installs a development snapshot.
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
	// The bundle can supply work, but cannot establish its own baseline.
	if kind, err := git(ctx, pr.Path, nil, "cat-file", "-t", jp.Base); err != nil || kind != "commit" {
		return errors.New("progress: baseline commit is absent from the project")
	}
	if err := verifyProgressBaseline(ctx, pr, j, jp); err != nil {
		return err
	}
	// Read the exact compare-and-swap basis under the issue lock. Never
	// treat a failed read as an absent ref.
	expected := normalizeProgressRef(jp.Expect, jp.Version)
	actual, err := readProgressRef(ctx, pr.Path, ref)
	if err != nil {
		return fmt.Errorf("progress: read current ref: %w", err)
	}
	if normalizeProgressRef(actual, jp.Version) != expected {
		return fmt.Errorf("progress: %w", p.ErrProgressExpectMismatch)
	}
	var previous p.ProgressCommitMeta
	if actual != "" {
		previous, err = parseProgressCommit(ctx, pr.Path, actual)
		if err != nil {
			return fmt.Errorf("progress: read confirmed snapshot: %w", err)
		}
		if previous.Start != "" && jp.Start == "" {
			return errors.New("progress: v1 upload cannot replace v2 progress")
		}
	}
	// Isolated strict import: unbundle into a disposable repo whose
	// alternate is the project object database, then verify the pack.
	staged, err := x.stageHead(ctx, pr, jp.Version)
	if err != nil {
		return fmt.Errorf("progress: %w", err)
	}
	meta, err := parseProgressCommit(ctx, staged.Path, jp.Version)
	if err != nil {
		return fmt.Errorf("progress: %w", err)
	}
	if meta.Start != jp.Start || meta.Candidate != jp.Candidate || meta.Base != jp.Base ||
		meta.Target != jp.Target || meta.Digest != jp.Digest || !slices.Equal(meta.Sources, jp.Sources) {
		return errors.New("progress: commit metadata does not match the uploaded progress")
	}
	if jp.Start != "" {
		if err := verifyParallelProgressGraph(ctx, staged.Path, meta); err != nil {
			return fmt.Errorf("progress: %w", err)
		}
		if err := s.verifyParallelProgressUpdate(ctx, staged.Path, j, previous, meta); err != nil {
			return fmt.Errorf("progress: %w", err)
		}
	} else if err := verifyLegacyProgress(ctx, staged.Path, j, jp); err != nil {
		return err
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

func verifyProgressBaseline(ctx context.Context, pr p.Project, j p.Job, jp p.JobProgress) error {
	// V2 can resume on an older target baseline when no formal task head
	// exists yet and the target gets new commits between claims.
	if jp.Start != "" && progressAncestor(ctx, pr.Path, jp.Base, j.Base) {
		return nil
	}
	if progressAncestor(ctx, pr.Path, j.Base, jp.Base) {
		if jp.Start == "" {
			return nil
		}
		// An advanced baseline may have been fetched since the claim.
		// Require it to belong to the configured target, not just to an
		// arbitrary descendant already present in the object database.
		target := "refs/heads/" + pr.Base
		if pr.Kind == "github" {
			target = "refs/remotes/origin/" + pr.Base
		}
		if progressAncestor(ctx, pr.Path, jp.Base, target) {
			return nil
		}
	}
	return errors.New("progress: declared baseline is outside the claimed target history")
}

func verifyLegacyProgress(ctx context.Context, repo string, j p.Job, jp p.JobProgress) error {
	if kind, err := git(ctx, repo, nil, "cat-file", "-t", jp.Candidate); err != nil || kind != "commit" {
		return errors.New("progress: candidate is not a commit")
	}
	// The candidate must sit on its declared integration baseline and
	// preserve the claimed starting commit (the formal head when present,
	// otherwise the claimed target baseline).
	if !progressAncestor(ctx, repo, jp.Base, jp.Candidate) {
		return errors.New("progress: candidate does not build on its declared baseline")
	}
	anchor := j.Head
	if anchor == "" {
		anchor = j.Base
	}
	if !progressAncestor(ctx, repo, anchor, jp.Candidate) {
		return errors.New("progress: candidate does not preserve the claimed starting commit")
	}
	if err := verifyProgressSources(ctx, repo, jp); err != nil {
		return fmt.Errorf("progress: %w", err)
	}
	return verifyNoProgressHistory(ctx, repo, j.Base, jp.Candidate)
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
	out, err := git(ctx, repo, nil, "for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)", ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		name, value, ok := strings.Cut(line, "\x00")
		if ok && name == ref {
			oid, target, ok := strings.Cut(value, "\x00")
			if !ok || !p.GitOID(oid) || target != "" {
				return "", errors.New("progress ref is not a direct object reference")
			}
			return oid, nil
		}
	}
	// Git can omit corrupt refs and dangling symrefs from for-each-ref.
	// An exact symbolic-ref probe distinguishes both from genuine absence.
	_, err = git(ctx, repo, nil, "symbolic-ref", "--quiet", "--no-recurse", ref)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return "", errors.New("progress ref is a symbolic reference")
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
	if jp.Start != "" {
		if j.ProgressFormat != p.ProgressFormatV2 {
			return "", errors.New("progress: v2 was not negotiated for this claim")
		}
	} else if err := validateProgressSources(jp.Sources); err != nil {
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

// parseProgressCommit reads back the metadata of the internal progress
// commit. Its empty tree and ordered parents must match the versioned message.
func parseProgressCommit(ctx context.Context, repo, version string) (p.ProgressCommitMeta, error) {
	if kind, err := git(ctx, repo, nil, "cat-file", "-t", version); err != nil || kind != "commit" {
		return p.ProgressCommitMeta{}, errors.New("progress version is not a commit")
	}
	raw, err := git(ctx, repo, nil, "cat-file", "commit", version)
	if err != nil {
		return p.ProgressCommitMeta{}, errors.New("progress version is not a commit")
	}
	header, message, found := strings.Cut(raw, "\n\n")
	if !found {
		return p.ProgressCommitMeta{}, errors.New("progress commit message is missing")
	}
	trees := 0
	var parents []string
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
			parents = append(parents, value)
		}
	}
	if trees != 1 {
		return p.ProgressCommitMeta{}, errors.New("progress commit must record its empty tree")
	}
	meta, ok := p.ParseProgressCommitMessage(message)
	if !ok {
		return p.ProgressCommitMeta{}, errors.New("progress commit message is not a valid progress metadata message")
	}
	if !slices.Equal(parents, meta.Parents()) {
		if meta.Start == "" && len(parents) != 1 {
			return p.ProgressCommitMeta{}, errors.New("progress commit must have exactly the candidate as parent")
		}
		return p.ProgressCommitMeta{}, errors.New("progress commit parents do not match the declared code heads")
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
	jp := &p.JobProgress{Ref: ref, Version: version}
	meta, err := parseProgressCommit(ctx, repo, version)
	if err != nil {
		return nil, err
	}
	jp.Start, jp.Candidate, jp.Base, jp.Target, jp.Digest, jp.Sources = meta.Start, meta.Candidate, meta.Base, meta.Target, meta.Digest, meta.Sources
	if err := jp.Valid(); err != nil {
		return nil, fmt.Errorf("progress: %w", err)
	}
	if jp.Target != "" {
		return nil, errors.New("progress: this wave keeps the target field empty")
	}
	if meta.Start != "" {
		if err := verifyParallelProgressGraph(ctx, repo, meta); err != nil {
			return nil, fmt.Errorf("progress: read snapshot: %w", err)
		}
		return jp, nil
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
