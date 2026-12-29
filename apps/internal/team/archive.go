package team

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func archiveErrKey(member, name string) string { return member + "\x00" + name }

// recordArchiveFailure keeps the real publication failure for one exact
// archive name, so resolving that reference reports why no verified copy is
// in the shared archive instead of calling the file missing.
func (t *team) recordArchiveFailure(member, name string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.archiveErrs == nil {
		t.archiveErrs = make(map[string]string)
	}
	t.archiveErrs[archiveErrKey(member, name)] = protocol.ExecutionDiagnosticText(err.Error(), t.dir, t.job.Claim)
}

// Only files deliberately put in the member's shared output directory leave
// the worktree. Keep immutable content with the Server's issue archive, so a
// log reference survives another turn overwriting an output or Team cleanup.
//
// It runs in the member's own goroutine while a Reviewer session may be
// resolving archived objects through the MCP endpoint on another one, so
// the m.archived map is read and written under t.mu — the same lock the
// read side holds. All IO stays outside the critical section.
func (t *team) archiveOutputs(ctx context.Context, m *member) error {
	src := filepath.Join(t.dir, "artifacts", m.id)
	if _, err := os.Lstat(src); os.IsNotExist(err) {
		return nil
	}
	var firstErr error
	noteFailure := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("expected regular output file: %s", entry.Name())
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		// The archive reference is always slash-relative: the artifact
		// event, cv_team's shared-file listing and the archived map all
		// carry the same name on every platform.
		name := filepath.ToSlash(rel)
		in, err := openArtifact(t.dir, m.id, name)
		if err != nil {
			t.recordArchiveFailure(m.id, name, err)
			noteFailure(err)
			return nil
		}
		t.mu.Lock()
		known := m.archived[name]
		t.mu.Unlock()
		ev := t.memberEvent(m, protocol.Event{Kind: "artifact", Text: name})
		digest, err := t.publishArtifact(ctx, ev, in, known)
		in.Close()
		if err != nil {
			t.recordArchiveFailure(m.id, name, err)
			noteFailure(err)
			return nil
		}
		t.mu.Lock()
		if m.archived == nil {
			m.archived = make(map[string]string)
		}
		m.archived[name] = digest
		if t.archiveErrs != nil {
			delete(t.archiveErrs, archiveErrKey(m.id, name))
		}
		t.mu.Unlock()
		return nil
	})
	if err != nil {
		return errors.New(protocol.ExecutionDiagnosticText(err.Error(), t.dir, t.job.Claim))
	}
	if firstErr != nil {
		return errors.New(protocol.ExecutionDiagnosticText(firstErr.Error(), t.dir, t.job.Claim))
	}
	return nil
}

func (t *team) publishArtifact(ctx context.Context, ev protocol.Event, src io.Reader, known string) (string, error) {
	sink, ok := t.sink.(protocol.ArtifactSink)
	if !ok {
		return "", errors.New("execution artifact transport unavailable")
	}
	return sink.ArchiveArtifact(ctx, t.stampEvent(ev), src, known)
}

// artifactResolutionError classifies a shared archive reference the program
// refused to bind: missing, malformed, conflicting across members, or a real
// publication I/O failure. Each cause stays distinguishable and actionable to
// the caller instead of reading as one generic bad option.
type artifactResolutionError struct {
	name      string
	kind      string
	conflicts []string
	failures  []string
}

func (e *artifactResolutionError) Error() string {
	switch e.kind {
	case "conflict":
		return fmt.Sprintf("object %q matches several archived contents; name the exact file (conflicting members: %s)", e.name, strings.Join(e.conflicts, ", "))
	case "archive":
		return fmt.Sprintf("object %q is not in the shared archive: publishing its output failed (%s); fix the archive failure and publish the file again before requesting review", e.name, strings.Join(e.failures, "; "))
	case "invalid":
		return fmt.Sprintf("object %q is not a valid shared archive reference; name a file a member published through CV_ARTIFACT_DIR using its slash-relative archive name (list shared files with cv_team)", e.name)
	default:
		return fmt.Sprintf("object %q is not in the shared archive; name a file a member published through CV_ARTIFACT_DIR (list a member's shared files with cv_team and pass the exact archive name)", e.name)
	}
}

// reviewObjectError marks an archive reference that could not be resolved
// before a review batch starts. It is caller-correctable input, not a Team
// failure: no invitation or review record was written, so the Lead gets the
// diagnosis back and can correct the reference in the same task.
type reviewObjectError struct{ err error }

func (e *reviewObjectError) Error() string { return e.err.Error() }
func (e *reviewObjectError) Unwrap() error { return e.err }

// resolveArtifact resolves a shared artifact name to its archived content
// digest, so a non-code review object binds the bytes actually published
// instead of the model's transcription. The name must match exactly one
// archived content across members: an unknown name and a name published
// with conflicting contents are both refused — the program binds the
// object, never the model's word.
func (t *team) resolveArtifact(name string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make([]string, 0, len(t.members))
	for id := range t.members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	type match struct{ member, digest string }
	var matches []match
	for _, id := range ids {
		m := t.members[id]
		if m == nil || m.archived == nil {
			continue
		}
		if d, ok := m.archived[name]; ok {
			matches = append(matches, match{id, d})
		}
	}
	if len(matches) > 0 {
		digest := matches[0].digest
		conflict := false
		for _, mt := range matches[1:] {
			if mt.digest != digest {
				conflict = true
			}
		}
		if !conflict {
			return digest, nil
		}
		conflicts := make([]string, 0, len(matches))
		for _, mt := range matches {
			conflicts = append(conflicts, mt.member+"="+short(mt.digest))
		}
		return "", &artifactResolutionError{name: name, kind: "conflict", conflicts: conflicts}
	}
	// A redispatched Team can re-review the last recorded version of
	// an object even though the publishing member's workspace is gone.
	for i := len(t.rounds) - 1; i >= 0; i-- {
		r := t.rounds[i]
		if r.Object == name && protocol.ArtifactDigest(r.ObjectDigest) {
			return r.ObjectDigest, nil
		}
	}
	var failures []string
	for key, cause := range t.archiveErrs {
		member, file, ok := strings.Cut(key, "\x00")
		if ok && file == name {
			failures = append(failures, member+": "+cause)
		}
	}
	if len(failures) > 0 {
		sort.Strings(failures)
		return "", &artifactResolutionError{name: name, kind: "archive", failures: failures}
	}
	if !fs.ValidPath(name) {
		return "", &artifactResolutionError{name: name, kind: "invalid"}
	}
	return "", &artifactResolutionError{name: name, kind: "missing"}
}

// validateReviewObjectInput checks an archive reference at the handoff entry
// point, before any invitation or review record is written, so a bad
// reference returns to the caller in the same session for correction. The
// Lead's own outputs written earlier in this session are archived first, so
// the archive reference it just produced resolves immediately; a real archive
// I/O failure keeps its own cause instead of reading as a bad reference.
func (t *team) validateReviewObjectInput(ctx context.Context, m *member, object string) error {
	if object == "" {
		return nil
	}
	_, err := t.resolveArtifact(object)
	if err == nil {
		return nil
	}
	if m == nil || m.role != "lead" || !fs.ValidPath(object) {
		return err
	}
	var resolution *artifactResolutionError
	if !errors.As(err, &resolution) || (resolution.kind != "missing" && resolution.kind != "invalid" && resolution.kind != "archive") {
		return err
	}
	// A file the Lead itself wrote earlier in this session is archived at
	// turn end today; publish it now only when that exact reference names
	// the Lead's own output, so the reference it just produced resolves
	// immediately without touching unrelated outputs on a bad reference.
	f, openErr := openArtifact(t.dir, m.id, object)
	if openErr != nil {
		return err
	}
	f.Close()
	if archiveErr := t.archiveOutputs(ctx, m); archiveErr != nil {
		return fmt.Errorf("%v; retaining %s outputs failed: %s", err, m.id, protocol.Diagnostic(archiveErr.Error()))
	}
	_, err = t.resolveArtifact(object)
	return err
}
