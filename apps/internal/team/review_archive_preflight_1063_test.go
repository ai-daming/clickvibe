package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestPreflightPublishesOnlyRequestedLeadOutput: a Lead requesting review of
// one of its own outputs gets exactly that file published at preflight, even
// when an unrelated output in its workspace cannot be archived; the review
// reference resolves and the unrelated failure keeps its own diagnosis.
func TestPreflightPublishesOnlyRequestedLeadOutput(t *testing.T) {
	tm := &team{
		dir:     t.TempDir(),
		sink:    &memSink{artifactRoot: t.TempDir()},
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead"}
	tm.members[lead.id] = lead
	good := filepath.Join(tm.dir, "artifacts", lead.id, "acceptance", "report.md")
	if err := os.MkdirAll(filepath.Dir(good), 0o700); err != nil {
		t.Fatal(err)
	}
	body := "lead round 2 verification\n"
	if err := os.WriteFile(good, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// An unrelated output that cannot be archived: a symlink is never an
	// eligible archived file.
	if err := os.Symlink(filepath.Join(tm.dir, "elsewhere.txt"), filepath.Join(tm.dir, "artifacts", lead.id, "notes.link")); err != nil {
		t.Fatal(err)
	}
	if err := tm.validateReviewObjectInput(t.Context(), lead, "acceptance/report.md"); err != nil {
		t.Fatalf("the requested output must publish at preflight despite the unrelated failure: %v", err)
	}
	want := archiveReferenceDigest(body)
	got, err := tm.resolveArtifact("acceptance/report.md")
	if err != nil || got != want {
		t.Fatalf("requested reference = %q, %v; want %q", got, err, want)
	}
	tm.mu.Lock()
	n := len(lead.archived)
	tm.mu.Unlock()
	if n != 1 {
		t.Fatalf("only the requested file may be published at preflight: %d entries", n)
	}
	// The unrelated broken output was never archived and never attempted
	// here; referencing it directly surfaces its real per-file cause.
	_, err = tm.resolveArtifact("notes.link")
	if err == nil || !strings.Contains(err.Error(), "notes.link") {
		t.Fatalf("unrelated failing output must keep its own diagnosis: %v", err)
	}
	err = tm.validateReviewObjectInput(t.Context(), lead, "notes.link")
	if err == nil || !strings.Contains(err.Error(), "notes.link") || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("referencing the ineligible output must report its own cause: %v", err)
	}
}

// TestPreflightSameNamePublishesLeadCopyUnderUniqueName: when the requested
// reference names archived content the Lead did not write while the Lead
// holds its own file with the same exact name, the reference must not
// silently bind the other member's content. The Lead's copy is published
// under a unique archive name and the diagnostic points there for the
// corrected retry.
func TestPreflightSameNamePublishesLeadCopyUnderUniqueName(t *testing.T) {
	tm := &team{
		dir:     t.TempDir(),
		sink:    &memSink{artifactRoot: t.TempDir()},
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead"}
	sharing := &member{id: "sharing", role: "worker", archived: map[string]string{
		"design.md": archiveReferenceDigest("sharing version\n"),
	}}
	tm.members[lead.id] = lead
	tm.members[sharing.id] = sharing
	path := filepath.Join(tm.dir, "artifacts", lead.id, "design.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("lead version\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := tm.validateReviewObjectInput(t.Context(), lead, "design.md")
	if err == nil || !strings.Contains(err.Error(), "design-copy-1.md") || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("same-name collision must not silently bind the other member's content: %v", err)
	}
	got, rerr := tm.resolveArtifact("design-copy-1.md")
	if want := archiveReferenceDigest("lead version\n"); rerr != nil || got != want {
		t.Fatalf("lead copy reference = %q, %v; want %q", got, rerr, want)
	}
	// The shared name still resolves to the other member's archived content:
	// nothing was overwritten or guessed.
	if got, rerr := tm.resolveArtifact("design.md"); rerr != nil || got != archiveReferenceDigest("sharing version\n") {
		t.Fatalf("original reference disturbed: %q, %v", got, rerr)
	}
}

// TestPreflightConflictingNameNamesMembersAndPublishesLeadCopy: when the
// requested name is already archived by several members with different
// contents and the Lead holds its own copy, the diagnostic names the
// conflicting members, the Lead's copy lands under a unique archive name,
// and that reference resolves to the Lead's content.
func TestPreflightConflictingNameNamesMembersAndPublishesLeadCopy(t *testing.T) {
	tm := &team{
		dir:     t.TempDir(),
		sink:    &memSink{artifactRoot: t.TempDir()},
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead"}
	tm.members[lead.id] = lead
	for id, body := range map[string]string{"a": "a version\n", "b": "b version\n"} {
		tm.members[id] = &member{id: id, role: "worker", archived: map[string]string{
			"design.md": archiveReferenceDigest(body),
		}}
	}
	path := filepath.Join(tm.dir, "artifacts", lead.id, "design.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("lead version\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := tm.validateReviewObjectInput(t.Context(), lead, "design.md")
	if err == nil || !strings.Contains(err.Error(), "conflicting members") || !strings.Contains(err.Error(), "design-copy-1.md") {
		t.Fatalf("conflict must name the members and the unique retry reference: %v", err)
	}
	if got, rerr := tm.resolveArtifact("design-copy-1.md"); rerr != nil || got != archiveReferenceDigest("lead version\n") {
		t.Fatalf("lead copy reference = %q, %v", got, rerr)
	}
}

// TestCurrentPublishFailureBeatsStaleHistoryDigest: a recorded historical
// digest stays readable when nothing currently fails, but a live publication
// failure for the same reference must not let a new review silently bind the
// previous digest.
func TestCurrentPublishFailureBeatsStaleHistoryDigest(t *testing.T) {
	stale := strings.Repeat("a", 64)
	tm := &team{
		dir:     t.TempDir(),
		sink:    &memSink{artifactRoot: t.TempDir()},
		job:     baseJob("repo"),
		members: map[string]*member{},
		rounds:  []p.Review{{Object: "report.md", ObjectDigest: stale}},
	}
	tm.members["sharing"] = &member{id: "sharing", role: "worker"}
	got, err := tm.resolveArtifact("report.md")
	if err != nil || got != stale {
		t.Fatalf("intentional historical read must keep the recorded digest: %q, %v", got, err)
	}
	tm.recordArchiveFailure("sharing", "report.md", os.ErrPermission)
	_, err = tm.resolveArtifact("report.md")
	if err == nil || !strings.Contains(err.Error(), "publishing its output failed") {
		t.Fatalf("a current failed publish must surface instead of the stale digest: %v", err)
	}
	if strings.Contains(err.Error(), stale) {
		t.Fatalf("the stale recorded digest must not be returned: %v", err)
	}
}
