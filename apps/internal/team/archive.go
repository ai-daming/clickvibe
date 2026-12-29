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
		if err := t.publishOutput(ctx, m, name, name); err != nil {
			noteFailure(err)
		}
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

// publishOutput publishes one member output file to the shared archive under
// the archive key archiveName, reading the file at name. openArtifact applies
// the same eligibility as the archive walk (regular files only, symlinks and
// other special files refused), and a real publication failure is recorded
// for that exact archive name so resolving the reference reports its cause.
func (t *team) publishOutput(ctx context.Context, m *member, name, archiveName string) error {
	in, err := openArtifact(t.dir, m.id, name)
	if err != nil {
		t.recordArchiveFailure(m.id, archiveName, err)
		return err
	}
	t.mu.Lock()
	known := m.archived[archiveName]
	t.mu.Unlock()
	ev := t.memberEvent(m, protocol.Event{Kind: "artifact", Text: archiveName})
	digest, err := t.publishArtifact(ctx, ev, in, known)
	in.Close()
	if err != nil {
		t.recordArchiveFailure(m.id, archiveName, err)
		return err
	}
	t.mu.Lock()
	if m.archived == nil {
		m.archived = make(map[string]string)
	}
	m.archived[archiveName] = digest
	if t.archiveErrs != nil {
		delete(t.archiveErrs, archiveErrKey(m.id, archiveName))
	}
	t.mu.Unlock()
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
		return fmt.Sprintf("object %q matches several archived contents; have the owner publish the intended file under a unique archive name and retry (conflicting members: %s)", e.name, strings.Join(e.conflicts, ", "))
	case "ambiguous":
		return fmt.Sprintf("object %q conflicts with archived content from another member (archived by: %s) while the Lead also has a local output at this name; have the owner publish the intended file under a unique archive name and retry", e.name, strings.Join(e.conflicts, ", "))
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

func validArtifactReference(name string) bool {
	return name != "." && fs.ValidPath(name)
}

// resolveArtifact resolves a shared artifact name to its archived content
// digest, so a non-code review object binds the bytes actually published
// instead of the model's transcription. The name must match exactly one
// archived content across members: an unknown name and a name published
// with conflicting contents are both refused — the program binds the
// object, never the model's word. A current publication failure refuses the
// reference before either a member map or the recorded history, so a new
// review can never bind an older digest for content that failed to publish.
func (t *team) resolveArtifact(name string) (string, error) {
	return t.resolveArtifactFor(name, false)
}

// resolveBoundArtifact verifies the content of an already invited object.
// A later failed publication of the same name must not invalidate a bound
// conclusion, which keeps referring to its invitation content; the caller
// still refuses a changed or missing digest. An unmatched name reports the
// real archive failure rather than calling it missing.
func (t *team) resolveBoundArtifact(name string) (string, error) {
	return t.resolveArtifactFor(name, true)
}

func (t *team) resolveArtifactFor(name string, bound bool) (string, error) {
	if !validArtifactReference(name) {
		return "", &artifactResolutionError{name: name, kind: "invalid"}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	failures := func() []string {
		var out []string
		for key, cause := range t.archiveErrs {
			member, file, ok := strings.Cut(key, "\x00")
			if ok && file == name {
				out = append(out, member+": "+cause)
			}
		}
		sort.Strings(out)
		return out
	}
	if !bound {
		if f := failures(); len(f) > 0 {
			return "", &artifactResolutionError{name: name, kind: "archive", failures: f}
		}
	}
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
	// Intentional historical reads without a current publication failure
	// keep this fallback.
	for i := len(t.rounds) - 1; i >= 0; i-- {
		r := t.rounds[i]
		if r.Object == name && protocol.ArtifactDigest(r.ObjectDigest) {
			return r.ObjectDigest, nil
		}
	}
	if bound {
		if f := failures(); len(f) > 0 {
			return "", &artifactResolutionError{name: name, kind: "archive", failures: f}
		}
	}
	return "", &artifactResolutionError{name: name, kind: "missing"}
}

// artifactArchivers returns the sorted member ids whose archived map holds
// name.
func (t *team) artifactArchivers(name string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make([]string, 0, len(t.members))
	for id := range t.members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var owners []string
	for _, id := range ids {
		if m := t.members[id]; m != nil && m.archived != nil {
			if _, ok := m.archived[name]; ok {
				owners = append(owners, id)
			}
		}
	}
	return owners
}

// validateReviewObjectInput checks an archive reference at the handoff entry
// point, before any invitation or review record is written, so a bad
// reference returns to the caller in the same session for correction. The
// Lead's own same-turn output written under that exact archive name is
// published before re-resolving, using the same single-file publication and
// eligibility (regular file, no symlinked path component) as the archive
// walk. An existing conflict or another member's archived copy under the same
// name is refused instead of overwritten or aliased.
func (t *team) validateReviewObjectInput(ctx context.Context, m *member, object string) error {
	if object == "" {
		return nil
	}
	_, resErr := t.resolveArtifact(object)
	if m == nil || m.role != "lead" {
		return resErr
	}
	if !validArtifactReference(object) {
		if resErr != nil {
			return resErr
		}
		return &artifactResolutionError{name: object, kind: "invalid"}
	}
	if resErr != nil {
		var resolution *artifactResolutionError
		if !errors.As(resErr, &resolution) ||
			(resolution.kind != "missing" && resolution.kind != "archive") {
			return resErr
		}
	}
	// Probe the exact lead output before any conditional publication. The
	// handle is closed; eligibility matches the archive walk.
	f, openErr := openArtifact(t.dir, m.id, object)
	eligible := openErr == nil
	if eligible {
		f.Close()
	}
	if resErr == nil && !eligible {
		// Nothing locally changes the already archived or historical object.
		return nil
	}
	if resErr != nil && !eligible {
		var ineligible *artifactIneligibleError
		if errors.As(openErr, &ineligible) {
			return fmt.Errorf("%v; %v and cannot be archived", resErr, openErr)
		}
		return resErr
	}
	if other := t.otherArchivers(object, m.id); len(other) > 0 {
		return &artifactResolutionError{name: object, kind: "ambiguous", conflicts: other}
	}
	if archiveErr := t.publishOutput(ctx, m, object, object); archiveErr != nil {
		if resErr != nil {
			return fmt.Errorf("%v; publishing %s failed: %s", resErr, object, protocol.Diagnostic(archiveErr.Error()))
		}
		return archiveErr
	}
	_, err := t.resolveArtifact(object)
	return err
}

// otherArchivers returns the other members that archived name, so the Lead
// never publishes over or conflicts with another member's archived content.
func (t *team) otherArchivers(name, self string) []string {
	owners := t.artifactArchivers(name)
	other := make([]string, 0, len(owners))
	for _, id := range owners {
		if id != self {
			other = append(other, id)
		}
	}
	return other
}
