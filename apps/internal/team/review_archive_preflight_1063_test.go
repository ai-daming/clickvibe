package team

import (
	"errors"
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

// TestPreflightConflictRefusesWithoutImplicitPublish: a conflicting archive
// name is refused with an explicit instruction to have the owner publish the
// intended file under a unique archive name and retry. The Lead's own file is
// never published implicitly under an alias or the conflicting name.
func TestPreflightConflictRefusesWithoutImplicitPublish(t *testing.T) {
	sink := &memSink{artifactRoot: t.TempDir()}
	tm := &team{
		dir:     t.TempDir(),
		sink:    sink,
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead"}
	tm.members[lead.id] = lead
	digests := map[string]string{}
	for id, body := range map[string]string{"a": "a version\n", "b": "b version\n"} {
		digest := archiveReferenceDigest(body)
		digests[id] = digest
		tm.members[id] = &member{id: id, role: "worker", archived: map[string]string{"design.md": digest}}
	}
	path := filepath.Join(tm.dir, "artifacts", lead.id, "design.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("lead version\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := tm.validateReviewObjectInput(t.Context(), lead, "design.md")
	if err == nil || !strings.Contains(err.Error(), "matches several archived contents") ||
		!strings.Contains(err.Error(), "have the owner publish the intended file under a unique archive name and retry") ||
		!strings.Contains(err.Error(), "conflicting members") ||
		!strings.Contains(err.Error(), "a=") || !strings.Contains(err.Error(), "b=") {
		t.Fatalf("conflict must name the members and tell the caller how to correct it: %v", err)
	}
	if len(lead.archived) != 0 {
		t.Fatalf("conflict must not publish the Lead's copy or any alias: %+v", lead.archived)
	}
	if len(sink.events) != 0 {
		t.Fatalf("conflict must not publish any artifact event: %+v", sink.events)
	}
	for id, want := range digests {
		if got := tm.members[id].archived["design.md"]; got != want {
			t.Fatalf("conflicting member %s changed: %q, want %q", id, got, want)
		}
	}
}

// TestPreflightSameNameArchivedByOtherRefuses: when the requested name is
// already archived by another member and the Lead also has a local output at
// that name, the preflight refuses the ambiguity instead of publishing over
// the shared name or inventing an alias.
func TestPreflightSameNameArchivedByOtherRefuses(t *testing.T) {
	sink := &memSink{artifactRoot: t.TempDir()}
	tm := &team{
		dir:     t.TempDir(),
		sink:    sink,
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead"}
	sharingDigest := archiveReferenceDigest("sharing version\n")
	sharing := &member{id: "sharing", role: "worker", archived: map[string]string{"design.md": sharingDigest}}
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
	if err == nil || !strings.Contains(err.Error(), "sharing") ||
		!strings.Contains(err.Error(), "unique archive name") || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("same-name archived content must refuse with an actionable ambiguity: %v", err)
	}
	if len(lead.archived) != 0 || len(sharing.archived) != 1 || len(sink.events) != 0 {
		t.Fatalf("ambiguity must not publish or alter the archive: lead=%+v sharing=%+v events=%+v", lead.archived, sharing.archived, sink.events)
	}
	if got, rerr := tm.resolveArtifact("design.md"); rerr != nil || got != sharingDigest {
		t.Fatalf("the existing archived reference must stay unchanged: %q, %v", got, rerr)
	}
}

// TestPreflightOverwritesLeadOwnNameWithSameTurnOutput: when the Lead itself
// archived the name earlier and rewrote that exact output this turn, preflight
// publishes precisely the provided name again and re-resolves to the current
// content, with no alias entry.
func TestPreflightOverwritesLeadOwnNameWithSameTurnOutput(t *testing.T) {
	sink := &memSink{artifactRoot: t.TempDir()}
	tm := &team{
		dir:     t.TempDir(),
		sink:    sink,
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	const object = "acceptance/report.md"
	lead := &member{id: "lead", role: "lead", archived: map[string]string{
		object: archiveReferenceDigest("old lead report\n"),
	}}
	tm.members[lead.id] = lead
	path := filepath.Join(tm.dir, "artifacts", lead.id, "acceptance", "report.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("new lead report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tm.validateReviewObjectInput(t.Context(), lead, object); err != nil {
		t.Fatalf("eligible same-turn Lead output must publish under its provided name: %v", err)
	}
	want := archiveReferenceDigest("new lead report\n")
	if got, err := tm.resolveArtifact(object); err != nil || got != want {
		t.Fatalf("re-resolved reference = %q, %v; want %q", got, err, want)
	}
	if len(lead.archived) != 1 || lead.archived[object] != want {
		t.Fatalf("publication must use precisely the provided name: %+v", lead.archived)
	}
	if len(sink.events) != 1 || sink.events[0].Kind != "artifact" || sink.events[0].Text != object || sink.events[0].To != want {
		t.Fatalf("publication event must carry the provided name and new digest: %+v", sink.events)
	}
}

// TestPreflightRejectsInteriorSymlinkLikeArchiveWalk: a symlinked directory
// under the member artifacts is not descended by the archive walk, so
// preflight refuses a path through it (as does openArtifact) and never
// publishes the linked file; a real nested file still publishes.
func TestPreflightRejectsInteriorSymlinkLikeArchiveWalk(t *testing.T) {
	sink := &memSink{artifactRoot: t.TempDir()}
	tm := &team{
		dir:     t.TempDir(),
		sink:    sink,
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead"}
	tm.members[lead.id] = lead
	root := filepath.Join(tm.dir, "artifacts", lead.id)
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := "nested through symlink\n"
	if err := os.WriteFile(filepath.Join(realDir, "report.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	err := tm.validateReviewObjectInput(t.Context(), lead, "linked/report.md")
	if err == nil || !strings.Contains(err.Error(), "linked/report.md") || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("interior symlink path must be refused as ineligible: %v", err)
	}
	f, err := openArtifact(tm.dir, lead.id, "linked/report.md")
	if err == nil {
		f.Close()
		t.Fatal("openArtifact followed an interior symlink directory")
	}
	var ineligible *artifactIneligibleError
	if !errors.As(err, &ineligible) {
		t.Fatalf("interior symlink must report ineligibility: %v", err)
	}
	if len(lead.archived) != 0 || len(sink.events) != 0 {
		t.Fatalf("interior symlink must not publish: %+v %+v", lead.archived, sink.events)
	}
	if err := tm.validateReviewObjectInput(t.Context(), lead, "real/report.md"); err != nil {
		t.Fatalf("real nested output must still publish: %v", err)
	}
	if got, err := tm.resolveArtifact("real/report.md"); err != nil || got != archiveReferenceDigest(body) {
		t.Fatalf("real nested reference = %q, %v", got, err)
	}
}

// TestPreflightRejectsInvalidReferenceBeforeFilesystemUse: a malformed
// relative reference is refused before any filesystem lookup, so a file
// outside the member artifacts cannot be inspected or reported through
// preflight.
func TestPreflightRejectsInvalidReferenceBeforeFilesystemUse(t *testing.T) {
	sink := &memSink{artifactRoot: t.TempDir()}
	tm := &team{
		dir:     t.TempDir(),
		sink:    sink,
		job:     baseJob("repo"),
		members: map[string]*member{},
	}
	lead := &member{id: "lead", role: "lead"}
	tm.members[lead.id] = lead
	if err := os.MkdirAll(filepath.Join(tm.dir, "artifacts", lead.id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tm.dir, "outside.md"), []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := tm.validateReviewObjectInput(t.Context(), lead, "../outside.md")
	if err == nil || !strings.Contains(err.Error(), "not a valid shared archive reference") {
		t.Fatalf("invalid reference must be refused as invalid: %v", err)
	}
	if strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("invalid reference must not reach filesystem eligibility: %v", err)
	}
	if len(lead.archived) != 0 || len(sink.events) != 0 {
		t.Fatalf("invalid reference must not publish: %+v %+v", lead.archived, sink.events)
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

// TestCurrentPublishFailureBeatsStaleMemberMapDigest: the same protection
// applies when the previous digest is still in a member's archived map, not
// only in the recorded review history. A bound conclusion still refers to its
// invitation content.
func TestCurrentPublishFailureBeatsStaleMemberMapDigest(t *testing.T) {
	stale := strings.Repeat("b", 64)
	sharing := &member{id: "sharing", role: "worker", archived: map[string]string{"design.md": stale}}
	rev := &member{id: "rev", role: "reviewer", mustObject: "design.md", mustObjectDigest: stale, invite: 1}
	tm := &team{
		job: baseJob("repo"),
		members: map[string]*member{
			"sharing": sharing,
			"rev":     rev,
		},
	}
	op := operation{Action: "approve", Summary: "still valid"}
	if err := tm.validateReviewHandoff(rev, &op); err != nil || op.lockedDigest != stale {
		t.Fatalf("bound conclusion before failure must lock the invitation digest: %+v %v", op, err)
	}
	tm.recordArchiveFailure("sharing", "design.md", os.ErrPermission)
	if _, err := tm.resolveArtifact("design.md"); err == nil || !strings.Contains(err.Error(), "publishing its output failed") {
		t.Fatalf("a new review must not bind the stale member map digest: %v", err)
	}
	op = operation{Action: "approve", Summary: "invitation still holds"}
	if err := tm.validateReviewHandoff(rev, &op); err != nil || op.lockedDigest != stale {
		t.Fatalf("an already bound conclusion must keep referring to its invitation content: %+v %v", op, err)
	}
	rec, err := tm.buildReviewRecord(rev, op, "cand000", "approve")
	if err != nil || rec.Object != "design.md" || rec.ObjectDigest != stale {
		t.Fatalf("the bound record must keep the invitation digest: %+v %v", rec, err)
	}
}
