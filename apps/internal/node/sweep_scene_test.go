package node

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/artifactstore"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/klauspost/compress/zstd"
)

// stageOriginalPublisher returns a publisher that stages originals into a
// local test store, the way the delivered artifact transport persists a
// journal handoff's originals on the receiving side.
func stageOriginalPublisher(adir string) p.ArtifactPublisher {
	return func(_ context.Context, ev p.Event, src io.Reader, known string) (string, error) {
		if ev.Kind != p.OriginalKind {
			return "", nil
		}
		tmp, err := os.MkdirTemp(adir, "stage-test-")
		if err != nil {
			return "", err
		}
		m, err := artifactstore.StageOriginal(tmp, src, p.OriginalSegmentSize)
		if err != nil {
			os.RemoveAll(tmp)
			return "", err
		}
		if m.Digest == known {
			os.RemoveAll(tmp)
			return m.Digest, nil
		}
		dest := filepath.Join(adir, p.OriginalRel(m.Digest))
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				os.RemoveAll(tmp)
				return "", err
			}
			if err := os.Rename(tmp, dest); err != nil {
				os.RemoveAll(tmp)
				return "", err
			}
		} else {
			os.RemoveAll(tmp)
		}
		return m.Digest, nil
	}
}

// sceneClaimFixture builds a dead claim whose member worktree carries an
// uncommitted, recoverable change.
func sceneClaimFixture(t *testing.T, runtime string) string {
	t.Helper()
	dir := oldClaim(t, runtime, makeClaimName(t), defSweepAfter*2)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(gdir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = gdir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	run(repo, "init", "-q", "-b", "main")
	run(repo, "config", "--local", "user.name", "t")
	run(repo, "config", "--local", "user.email", "t@t")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(repo, "add", ".")
	run(repo, "commit", "-qm", "base")
	wt := filepath.Join(dir, "wt", "api-1")
	if err := os.MkdirAll(filepath.Join(dir, "wt"), 0o700); err != nil {
		t.Fatal(err)
	}
	run(filepath.Join(dir, "wt"), "clone", "-q", "--shared", "--", repo, wt)
	run(wt, "config", "--local", "user.name", "t")
	run(wt, "config", "--local", "user.email", "t@t")
	if err := os.WriteFile(filepath.Join(wt, "wip.txt"), []byte("crashed mid-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A dead claim with a dirty member worktree: one sweep preserves the
// crash scene into the claim's own journal root, hands it to the recorded
// artifact store and keeps the claim only for its recovery events; the
// next sweep reclaims the workspace — while the recoverable diff stays
// readable in the store, queryable after cleanup.
func TestSweepPreservesCrashSceneBeforeReclaim(t *testing.T) {
	runtime := t.TempDir()
	adir := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := sceneClaimFixture(t, runtime)
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600, journalPublisher: stageOriginalPublisher(adir)}

	var notes []string
	sweepRuntime(c, time.Now().Add(time.Hour), func(n string) { notes = append(notes, n) })
	preserved := false
	for _, n := range notes {
		if strings.Contains(n, "preserved api failure scene") {
			preserved = true
		}
	}
	if !preserved {
		t.Fatalf("the crash scene must be preserved and reported: %v", notes)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a claim with unarchived recovery events keeps the workspace: %v", err)
	}
	// The same sweep's journal handoff settles the preserved record: the
	// scene now lives in the recorded store.
	entries, err := os.ReadDir(filepath.Join(dir, p.JournalRoot))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue // the coverage marker is not a record
		}
		spool := filepath.Join(dir, p.JournalRoot, e.Name())
		if _, serr := os.Stat(filepath.Join(spool, p.JournalArchivedName)); serr != nil {
			t.Fatalf("the preserved scene must have been handed off: %v", serr)
		}
	}

	// The drain delivers the spooled recovery events; with every event
	// delivered and every journal archived, the next sweep reclaims.
	pendings, _ := filepath.Glob(filepath.Join(dir, "pending-*"))
	for _, pf := range pendings {
		if err := os.RemoveAll(pf); err != nil {
			t.Fatal(err)
		}
	}
	notes = nil
	sweepRuntime(c, time.Now().Add(2*time.Hour), func(n string) { notes = append(notes, n) })
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		ents, _ := os.ReadDir(dir)
		names := []string{}
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("claim kept: notes=%v entries=%v", notes, names)
	}
	// The scene survives the workspace cleanup: the recoverable diff is the
	// store's single copy, queryable without the claim.
	// The store holds the scene's originals; at least one carries the
	// recoverable diff content, queryable without the claim.
	segs, gerr := filepath.Glob(filepath.Join(adir, p.OriginalsRoot, "*", p.OriginalSegmentFile(0)))
	if gerr != nil {
		t.Fatal(gerr)
	}
	zr, _ := zstd.NewReader(nil)
	found := false
	for _, sg := range segs {
		b, rerr := os.ReadFile(sg)
		if rerr != nil {
			t.Fatal(rerr)
		}
		manifestPath := filepath.Join(filepath.Dir(sg), p.OriginalManifestName)
		mb, rerr := os.ReadFile(manifestPath)
		if rerr != nil {
			t.Fatal(rerr)
		}
		var man p.OriginalManifest
		if json.Unmarshal(mb, &man) != nil {
			t.Fatal("unreadable original manifest")
		}
		if man.Compression == p.OriginalCompressionZstd {
			b, rerr = zr.DecodeAll(b, nil)
			if rerr != nil {
				t.Fatal(rerr)
			}
		}
		if strings.Contains(string(b), "crashed mid-edit") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("the scene's recoverable diff must exist in the store: %v", segs)
	}
}

// A sweep attributes the crash scenes it preserves to the identity the
// claim's retained records prove — the member's pending profile event —
// and never attributes the Lead's integration scratch to a member.
func TestSweepCrashSceneAttributionFromRetainedRecords(t *testing.T) {
	runtime := t.TempDir()
	dir := sceneClaimFixture(t, runtime)
	// The retained pending profile event the run wrote before it crashed.
	profile, err := json.Marshal(p.Event{
		Agent: "api", Role: "worker", Kind: "profile", Session: "sess-9", Delegation: 3,
		Member: &p.MemberInstance{Specialist: "go-eng", Name: "Go Engineer", Version: "v7"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pending-00000000000000000001.json"), profile, 0o600); err != nil {
		t.Fatal(err)
	}
	// The Lead's integration scratch: a tool workdir, not a member.
	if err := os.MkdirAll(filepath.Join(dir, "wt", "integrate-a1f"), 0o700); err != nil {
		t.Fatal(err)
	}

	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}
	var notes []string
	sweepRuntime(c, time.Now().Add(time.Hour), func(n string) { notes = append(notes, n) })
	preserved, skipped := false, false
	for _, n := range notes {
		if strings.Contains(n, "preserved api failure scene") {
			preserved = true
		}
		if strings.Contains(n, "integrate-a1f is not a member worktree") {
			skipped = true
		}
	}
	if !preserved || !skipped {
		t.Fatalf("the member scene must be preserved and the tool workdir skipped: %v", notes)
	}
	// The handoff now runs even with pending events present: the scene
	// spool is ended and its record — summary event and originals — sits
	// in the claim's pending upload queue, so the identity is read there.
	var summary *p.JournalSummary
	entries, rerr := os.ReadDir(dir)
	if rerr == nil {
		for _, e := range entries {
			if !pendingEntry(e.Name()) || strings.HasSuffix(e.Name(), ".artifact") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			var ev p.Event
			if json.Unmarshal(b, &ev) != nil || ev.Kind != p.JournalKind {
				continue
			}
			var js p.JournalSummary
			if json.Unmarshal([]byte(ev.Text), &js) == nil && js.Member == "api" {
				summary = &js
			}
		}
	}
	if summary == nil {
		t.Fatalf("no scene summary for api in the upload queue after the sweep: %v", notes)
	}
	meta := *summary
	if meta.Role != "worker" || meta.Delegation != 3 || meta.Member != "api" {
		t.Fatalf("the scene must carry the retained identity: %+v", meta)
	}
}

// A scene capture that cannot prove itself complete must stop the
// reclaim: the same sweep keeps the raw workspace bytes and its
// diagnostic, a repeated sweep retries the capture instead of accepting
// any incomplete marker as complete, and once the capture succeeds the
// normal reclaim path frees the workspace as before.
func TestSweepKeepsClaimWhileSceneCaptureIncomplete(t *testing.T) {
	runtime := t.TempDir()
	dir := sceneClaimFixture(t, runtime)
	wip := filepath.Join(dir, "wt", "api-1", "wip.txt")
	// The journal root is not writable, so no scene record and no
	// coverage marker can land: the capture cannot prove itself.
	jr := filepath.Join(dir, p.JournalRoot)
	if err := os.MkdirAll(jr, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(jr, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(jr, 0o700) })
	c := Config{Runtime: runtime, SweepAfterSeconds: 3600}

	var notes []string
	sweepRuntime(c, time.Now().Add(time.Hour), func(n string) { notes = append(notes, n) })
	kept := func(when string) {
		t.Helper()
		b, err := os.ReadFile(wip)
		if err != nil || string(b) != "crashed mid-edit\n" {
			t.Fatalf("%s: the raw workspace bytes must survive an incomplete capture: %v", when, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "spool.lock")); err != nil {
			t.Fatalf("%s: the claim directory must survive an incomplete capture: %v", when, err)
		}
	}
	kept("first sweep")
	failed := false
	for _, n := range notes {
		if strings.Contains(n, "scene preservation") && strings.Contains(n, "incomplete") {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("the incomplete capture must be named as the reclaim's failure: %v", notes)
	}
	// A repeated sweep must retry the capture, not accept an incomplete
	// marker as proof of coverage.
	sweepRuntime(c, time.Now().Add(2*time.Hour), func(string) {})
	kept("repeated sweep")

	// Recovery: the capture succeeds, the journal handoff settles the
	// scene, and the normal reclaim path then frees the workspace.
	if err := os.Chmod(jr, 0o755); err != nil {
		t.Fatal(err)
	}
	sweepRuntime(c, time.Now().Add(3*time.Hour), func(string) {})
	pendings, _ := filepath.Glob(filepath.Join(dir, "pending-*"))
	for _, pf := range pendings {
		if err := os.RemoveAll(pf); err != nil {
			t.Fatal(err)
		}
	}
	sweepRuntime(c, time.Now().Add(4*time.Hour), func(string) {})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("after a complete capture the reclaim must proceed as before: %v", err)
	}
}
