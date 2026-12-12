package runlog

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func artifactTask() store.Task {
	return store.Task{ID: "t-fixture", Repo: "ai-daming/clickvibe", IssueNumber: 425}
}

func openArtifactSource(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

func TestArtifactRefRoundTripAndLegacyCompat(t *testing.T) {
	ref := ArtifactRef{TaskID: "t-fixture", WorkerID: "w-abc", TurnID: 42, Size: 1073741824,
		PubID: "0123456789abcdef0123456789abcdef", Name: "trace-1.log"}
	text := ref.String()
	if len(text) > MaxArtifactReferenceBytes {
		t.Fatalf("reference %d bytes exceeds the ledger text limit", len(text))
	}
	parsed, ok := ParseArtifactRef(text)
	if !ok || parsed != ref {
		t.Fatalf("round trip: %q -> %+v (%t)", text, parsed, ok)
	}
	// Legacy artifact_index strings and near-misses stay unmanaged.
	for _, bad := range []string{
		"", "build-42.log", "cv-artifact:v0:t-fixture:w-abc:42:1:0123456789abcdef0123456789abcdef:n",
		"cv-artifact:v1:t-fixture:abc:42:1:0123456789abcdef0123456789abcdef:n",                       // worker not w-*
		"cv-artifact:v1:..:w-abc:42:1:0123456789abcdef0123456789abcdef:n",                            // traversal segment
		"cv-artifact:v1:t-fixture:w-abc:0:1:0123456789abcdef0123456789abcdef:n",                      // zero turn
		"cv-artifact:v1:t-fixture:w-abc:-3:1:0123456789abcdef0123456789abcdef:n",                     // negative turn
		"cv-artifact:v1:t-fixture:w-abc:42:-1:0123456789abcdef0123456789abcdef:n",                    // negative size
		"cv-artifact:v1:t-fixture:w-abc:42:1:XYZ3456789abcdef0123456789abcdef:n",                     // pub id not hex
		"cv-artifact:v1:t-fixture:w-abc:42:1:0123456789abcdef0123456789abcdef.n",                     // pub id too short
		"cv-artifact:v1:t-fixture:w-abc:42:1:0123456789abcdef0123456789abcdef:../n",                  // traversal name
		"cv-artifact:v1:t-fixture:w-abc:42:1:0123456789abcdef0123456789abcdef:.hid",                  // hidden name
		"cv-artifact:v1:t-fixture:w-abc:42:1:0123456789abcdef0123456789abcdef:a/b",                   // separator name
		"cv-artifact:v1:t-fixture:w-abc:42:999999999999999999999:0123456789abcdef0123456789abcdef:n", // size overflow
		ArtifactRefPrefix + strings.Repeat("n", MaxArtifactReferenceBytes),                           // length limit
	} {
		if _, ok := ParseArtifactRef(bad); ok {
			t.Fatalf("malformed reference accepted: %q", bad)
		}
	}
}

func TestRetainArtifactPublishesAndReadsBoundedRanges(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	source := filepath.Join(t.TempDir(), "trace.log")
	content := strings.Repeat("0123456789abcdef\n", 4096) // 64 KiB + 1 line
	if err := os.WriteFile(source, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := RetainArtifact(root, task, "w-abc", 42, "trace.log", openArtifactSource(t, source))
	if err != nil {
		t.Fatal(err)
	}
	if ref.Size != int64(len(content)) || ref.TaskID != task.ID || ref.WorkerID != "w-abc" || ref.TurnID != 42 {
		t.Fatalf("retained reference: %+v", ref)
	}
	managed := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "42", "trace.log")
	stored, err := os.ReadFile(managed)
	if err != nil || string(stored) != content {
		t.Fatalf("managed copy mismatch: %d bytes (%v)", len(stored), err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusOK || resolved.Size != ref.Size {
		t.Fatalf("resolution: %+v", resolved)
	}
	data, more, err := ReadArtifactRange(root, task, ref, 0, MaxArtifactReadLength)
	if err != nil || string(data) != content[:MaxArtifactReadLength] || !more {
		t.Fatalf("first range: %d bytes more=%t (%v)", len(data), more, err)
	}
	data, more, err = ReadArtifactRange(root, task, ref, int64(len(content)), DefaultArtifactReadLength)
	if err != nil || len(data) != 0 || more {
		t.Fatalf("end offset: %d bytes more=%t (%v)", len(data), more, err)
	}
	// Reads clamp to the recorded size and to the bounded per-request length.
	if _, _, err := ReadArtifactRange(root, task, ref, ref.Size+1, DefaultArtifactReadLength); err == nil ||
		!strings.Contains(err.Error(), ref.String()) || !strings.Contains(err.Error(), "past the retained size") ||
		!errors.Is(err, ErrArtifactOffsetInvalid) {
		t.Fatalf("offset past the retained content must fail naming the reference: %v", err)
	}
	if _, _, err := ReadArtifactRange(root, task, ref, -1, DefaultArtifactReadLength); err == nil ||
		!errors.Is(err, ErrArtifactOffsetInvalid) {
		t.Fatalf("negative offset must fail with the offset sentinel: %v", err)
	}
	data, more, err = ReadArtifactRange(root, task, ref, 0, 1<<20)
	if err != nil || len(data) != MaxArtifactReadLength || !more {
		t.Fatalf("oversized request must clamp to %d bytes: %d (%v)", MaxArtifactReadLength, len(data), err)
	}
	t.Logf("reference length: %d bytes", len(ref.String()))
}

func TestRetainArtifactImmutablePublication(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	dir := t.TempDir()
	first := filepath.Join(dir, "a")
	second := filepath.Join(dir, "b")
	equalLength := filepath.Join(dir, "c")
	firstPass := filepath.Join(dir, "d")
	if err := os.WriteFile(first, []byte("original evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := RetainArtifact(root, task, "w-abc", 7, "report.txt", openArtifactSource(t, first))
	if err != nil {
		t.Fatal(err)
	}
	// Same name and size is an idempotent retry of the same slot: equal
	// size never stands for equal content, so the decision compares bytes.
	if again, err := RetainArtifact(root, task, "w-abc", 7, "report.txt", openArtifactSource(t, first)); err != nil || again != ref {
		t.Fatalf("idempotent retry: %+v (%v)", again, err)
	}
	if err := os.WriteFile(second, []byte("tampered and longer replacement\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RetainArtifact(root, task, "w-abc", 7, "report.txt", openArtifactSource(t, second)); err == nil ||
		!errors.Is(err, ErrArtifactNameRetained) || !strings.Contains(err.Error(), ref.String()) {
		t.Fatalf("conflicting publication must refuse and name the existing entry: %v", err)
	}
	// F3: a different content of exactly the retained length is an
	// independent publish, not a retry of the same publication — it must
	// conflict instead of reporting success with the old reference.
	if err := os.WriteFile(firstPass, []byte("case PASS"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(equalLength, []byte("case FAIL"), 0o600); err != nil {
		t.Fatal(err)
	}
	root2 := filepath.Join(t.TempDir(), "logs2")
	firstRef, err := RetainArtifact(root2, task, "w-abc", 7, "report.txt", openArtifactSource(t, firstPass))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RetainArtifact(root2, task, "w-abc", 7, "report.txt", openArtifactSource(t, equalLength)); err == nil ||
		!errors.Is(err, ErrArtifactNameRetained) {
		t.Fatalf("equal-length different content must conflict: %v", err)
	} else if !strings.Contains(err.Error(), "different content") ||
		!strings.Contains(err.Error(), "already holds this name") ||
		!strings.Contains(err.Error(), firstRef.String()) {
		t.Fatalf("conflict must name the collision and the existing entry: %v", err)
	}
	stored, err := os.ReadFile(filepath.Join(root2, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "7", "report.txt"))
	if err != nil || string(stored) != "case PASS" {
		t.Fatalf("completed reference was overwritten: %q (%v)", stored, err)
	}
	// The original content still reconciles idempotently after the refused
	// independent publish (durable same-publication recovery), and the
	// refused content stays refused.
	if again, err := RetainArtifact(root2, task, "w-abc", 7, "report.txt", openArtifactSource(t, firstPass)); err != nil || again != firstRef {
		t.Fatalf("idempotent retry after conflict: %+v (%v)", again, err)
	}
	if _, err := RetainArtifact(root2, task, "w-abc", 7, "report.txt", openArtifactSource(t, equalLength)); !errors.Is(err, ErrArtifactNameRetained) {
		t.Fatalf("conflicting content must stay refused: %v", err)
	}
	stored, err = os.ReadFile(filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "7", "report.txt"))
	if err != nil || string(stored) != "original evidence\n" {
		t.Fatalf("completed reference was overwritten: %q (%v)", stored, err)
	}
}

// TestRetainArtifactConcurrentPublication pins the concurrent-publication
// invariant behind the F3 fix: publishers racing on one name resolve their
// collisions by actual content, the winning entry is never overwritten,
// identical-content publishers reconcile to one reference, and every other
// publisher is refused with a conflict that names the completed entry.
func TestRetainArtifactConcurrentPublication(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	dir := t.TempDir()
	sources := map[string]string{
		"winner": "winner evidence 000\n", "twin-a": "twin-x evidence 000\n",
		"twin-b": "twin-x evidence 000\n", "loser": "loser evidence 0000\n",
	}
	open := func(name string) *os.File {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(sources[name]), 0o600); err != nil {
			t.Fatal(err)
		}
		return openArtifactSource(t, path)
	}
	type outcome struct {
		label string
		ref   ArtifactRef
		err   error
	}
	barrier := make(chan struct{})
	results := make(chan outcome, len(sources))
	var wg sync.WaitGroup
	for label := range sources {
		wg.Add(1)
		go func(label string, src *os.File) {
			defer wg.Done()
			<-barrier
			ref, err := RetainArtifact(root, task, "w-race", 3, "shared.bin", src)
			results <- outcome{label: label, ref: ref, err: err}
		}(label, open(label))
	}
	close(barrier)
	wg.Wait()
	close(results)
	// Whoever completed the link wins; the stored bytes say whose content
	// won and therefore which publishers must reconcile idempotently.
	managed := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-race", "3", "shared.bin")
	stored, err := os.ReadFile(managed)
	if err != nil {
		t.Fatal(err)
	}
	winningContent := string(stored)
	var completed ArtifactRef
	conflicts, reconciled := 0, 0
	for o := range results {
		if sources[o.label] == winningContent {
			if o.err != nil {
				t.Fatalf("identical publisher %s: %v", o.label, o.err)
			}
			if completed.Size != 0 && completed != o.ref {
				t.Fatalf("identical publishers diverge: %+v vs %+v", completed, o.ref)
			}
			completed = o.ref
			reconciled++
			continue
		}
		if o.err == nil || !errors.Is(o.err, ErrArtifactNameRetained) ||
			!strings.Contains(o.err.Error(), "different content") {
			t.Fatalf("publisher %s must conflict: %+v (%v)", o.label, o.ref, o.err)
		}
		conflicts++
	}
	if completed.Size != int64(len(winningContent)) || reconciled+conflicts != len(sources) ||
		reconciled != 1 && reconciled != 2 {
		t.Fatalf("race outcomes: completed=%+v reconciled=%d conflicts=%d", completed, reconciled, conflicts)
	}
	if resolved := ResolveArtifact(root, task, completed); resolved.Status != ArtifactStatusOK {
		t.Fatalf("completed entry must resolve: %+v", resolved)
	}
	// Identical content reconciles idempotently after the race; different
	// content stays refused without touching the completed entry.
	againPath := filepath.Join(dir, "again-source")
	if err := os.WriteFile(againPath, []byte(winningContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if again, err := RetainArtifact(root, task, "w-race", 3, "shared.bin", openArtifactSource(t, againPath)); err != nil || again != completed {
		t.Fatalf("post-race idempotent retry: %+v (%v)", again, err)
	}
	if _, err := RetainArtifact(root, task, "w-race", 3, "shared.bin", open("post-race-loser")); !errors.Is(err, ErrArtifactNameRetained) {
		t.Fatalf("post-race conflicting content: %v", err)
	}
	stored, err = os.ReadFile(managed)
	if err != nil || string(stored) != winningContent {
		t.Fatalf("conflicting retry overwrote the completed entry: %q (%v)", stored, err)
	}
}

func TestRetainArtifactSparseGBScale(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	const size = 1 << 30 // 1 GiB logical size
	source := filepath.Join(t.TempDir(), "sparse.bin")
	file, err := os.OpenFile(source, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	head := "sparse-head\n"
	if _, err := file.WriteAt([]byte(head), 0); err != nil {
		t.Fatal(err)
	}
	tail := "sparse-tail\n"
	if _, err := file.WriteAt([]byte(tail), size-int64(len(tail))); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(source)
	if err != nil || before.Size() != size {
		t.Fatalf("sparse fixture size: %d (%v)", before.Size(), err)
	}
	ref, err := RetainArtifact(root, task, "w-abc", 9, "sparse.bin", openArtifactSource(t, source))
	if err != nil {
		t.Fatal(err)
	}
	if ref.Size != size {
		t.Fatalf("retained size: %d", ref.Size)
	}
	managed := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "9", "sparse.bin")
	blocks := allocatedBlocks(t, managed)
	t.Logf("sparse 1 GiB fixture: source blocks=%d managed blocks=%d (1 GiB dense would be %d)",
		allocatedBlocks(t, source), blocks, size/512)
	data, more, err := ReadArtifactRange(root, task, ref, size-int64(len(tail)), MaxArtifactReadLength)
	if err != nil || string(data) != tail || more {
		t.Fatalf("tail range: %q more=%t (%v)", data, more, err)
	}
	data, _, err = ReadArtifactRange(root, task, ref, 0, int64(len(head)))
	if err != nil || string(data) != head {
		t.Fatalf("head range: %q (%v)", data, err)
	}
	// Resolve is metadata-only: a GB-scale entry resolves without reading.
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusOK {
		t.Fatalf("sparse resolution: %+v", resolved)
	}
	// The collision comparison also works at GB scale: an identical
	// re-retain reconciles idempotently without a dense rewrite.
	if again, err := RetainArtifact(root, task, "w-abc", 9, "sparse.bin", openArtifactSource(t, source)); err != nil || again != ref {
		t.Fatalf("GB-scale idempotent retry: %+v (%v)", again, err)
	}
}

// allocatedBlocks reports the on-disk block count of path, or -1 when the
// platform does not expose it through Stat.
func allocatedBlocks(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	blocks := int64(-1)
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		blocks = sys.Blocks
	}
	return blocks
}

// TestRetainArtifactCloneFallbackKeepsExactContent pins the failure path of
// the whole-file clone fast path: a refused clone attempt is a publication
// detail, never a retention failure — the streaming copy publishes the
// exact bytes (dense and hole-spanning alike), no failed attempt leaves a
// temp file behind, and the published entry reads back through the bounded
// range read.
func TestRetainArtifactCloneFallbackKeepsExactContent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	previous := cloneArtifactFn
	cloneArtifactFn = func(*os.Root, string, *os.File, int64) error {
		return fmt.Errorf("%w: clone refused by the test", errArtifactCloneUnavailable)
	}
	t.Cleanup(func() { cloneArtifactFn = previous })

	dir := t.TempDir()
	dense := filepath.Join(dir, "dense.txt")
	if err := os.WriteFile(dense, []byte("original evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sparse := filepath.Join(dir, "sparse.bin")
	file, err := os.OpenFile(sparse, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	head, tail := "sparse-head\n", "sparse-tail\n"
	if _, err := file.WriteAt([]byte(head), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte(tail), 4096); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	ref, err := RetainArtifact(root, task, "w-abc", 5, "dense.txt", openArtifactSource(t, dense))
	if err != nil {
		t.Fatal(err)
	}
	sparseRef, err := RetainArtifact(root, task, "w-abc", 5, "sparse.bin", openArtifactSource(t, sparse))
	if err != nil {
		t.Fatal(err)
	}
	turn := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "5")
	stored, err := os.ReadFile(filepath.Join(turn, "dense.txt"))
	if err != nil || string(stored) != "original evidence\n" {
		t.Fatalf("dense fallback copy mismatch: %q (%v)", stored, err)
	}
	stored, err = os.ReadFile(filepath.Join(turn, "sparse.bin"))
	want := make([]byte, 4096+int64(len(tail)))
	copy(want, head)
	copy(want[4096:], tail)
	if err != nil || !bytes.Equal(stored, want) {
		t.Fatalf("hole-spanning fallback copy mismatch: %d bytes (%v)", len(stored), err)
	}
	// A refused fast path leaves no temp behind: the turn slot holds only
	// the two published entries.
	entries, err := os.ReadDir(turn)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("failed clone attempt left entries behind: %+v", entries)
	}
	data, more, err := ReadArtifactRange(root, task, sparseRef, int64(len(head)), 8)
	if err != nil || !bytes.Equal(data, make([]byte, 8)) || !more {
		t.Fatalf("hole range read: %q more=%t (%v)", data, more, err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusOK {
		t.Fatalf("dense fallback entry: %+v", resolved)
	}
}

// TestRetainArtifactCopiesTheOpenedFileNotItsPath pins the identity of a
// retention: the evidence is the file that was opened, not whatever later
// lives at its path. The path is replaced by another file of the same size
// after the open, and the published entry still holds the opened bytes on
// every copy path, streaming and whole-file clone alike.
func TestRetainArtifactCopiesTheOpenedFileNotItsPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	path := filepath.Join(t.TempDir(), "evidence.log")
	if err := os.WriteFile(path, []byte("opened-evidence!"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := openArtifactSource(t, path)
	// Another inode with as many bytes: a size check cannot tell them apart.
	replacement := filepath.Join(filepath.Dir(path), "replacement.log")
	if err := os.WriteFile(replacement, []byte("swapped-evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}

	ref, err := RetainArtifact(root, task, "w-abc", 6, "evidence.log", src)
	if err != nil {
		t.Fatal(err)
	}
	if data, _, err := ReadArtifactRange(root, task, ref, 0, ref.Size); err != nil || string(data) != "opened-evidence!" {
		t.Fatalf("retained %q, want the opened file's bytes (%v)", data, err)
	}
}

// TestRetainArtifactSourceThatShrankIsNotPublished pins the size check of a
// retention: a source that loses bytes after its size was recorded is not
// the validated evidence. No copy path publishes it, padded or otherwise,
// and no temp file is left behind. The loss is injected at the clone seam,
// which runs after the recording and before any copy.
func TestRetainArtifactSourceThatShrankIsNotPublished(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	path := filepath.Join(t.TempDir(), "evidence.log")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := openArtifactSource(t, path)
	previous := cloneArtifactFn
	cloneArtifactFn = func(scope *os.Root, tmpRel string, file *os.File, size int64) error {
		if err := os.Truncate(path, 4); err != nil {
			t.Fatal(err)
		}
		return cloneArtifact(scope, tmpRel, file, size)
	}
	t.Cleanup(func() { cloneArtifactFn = previous })

	if _, err := RetainArtifact(root, task, "w-abc", 7, "evidence.log", src); err == nil {
		t.Fatal("a source that lost bytes under the retention was retained")
	} else if !strings.HasPrefix(err.Error(), "runlog: retain artifact content: ") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("the refused copy did not surface as a phase-named single line: %q", err.Error())
	}
	turn := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "7")
	if entries, err := os.ReadDir(turn); err != nil || len(entries) != 0 {
		t.Fatalf("a refused retention left entries behind: %+v (%v)", entries, err)
	}
}

func TestResolveArtifactMissingReplacedUnreadable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	source := filepath.Join(t.TempDir(), "evidence.txt")
	if err := os.WriteFile(source, []byte("evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := RetainArtifact(root, task, "w-abc", 3, "evidence.txt", openArtifactSource(t, source))
	if err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "3", "evidence.txt")
	// Missing: the entry is gone (old post-close behavior, now explicit);
	// the cause names the resolution phase and stays a bounded single line
	// distinguishable from every other I/O failure.
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	resolved := ResolveArtifact(root, task, ref)
	if resolved.Status != ArtifactStatusMissing ||
		!strings.Contains(resolved.Cause, "resolution") || !strings.Contains(resolved.Cause, "missing") ||
		strings.ContainsAny(resolved.Cause, "\n\r") {
		t.Fatalf("removed entry: %+v", resolved)
	}
	if _, _, err := ReadArtifactRange(root, task, ref, 0, 16); err == nil ||
		!strings.Contains(err.Error(), "missing") || !strings.Contains(err.Error(), ref.String()) ||
		!errors.Is(err, ErrArtifactEntryMissing) {
		t.Fatalf("range read of a missing entry: %v", err)
	}
	// Replaced: same name, different size must not validate against the
	// recorded reference; the read error carries the entry detail and the
	// permanent-unusable sentinel, clearly distinct from missing.
	if err := os.WriteFile(managed, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusInvalid ||
		!strings.Contains(resolved.Cause, "size") {
		t.Fatalf("replaced entry: %+v", resolved)
	}
	if _, _, err := ReadArtifactRange(root, task, ref, 0, 16); err == nil ||
		!strings.Contains(err.Error(), "size") || !strings.Contains(err.Error(), ref.String()) ||
		!errors.Is(err, ErrArtifactEntryUnusable) || errors.Is(err, ErrArtifactEntryMissing) {
		t.Fatalf("range read of a replaced entry: %v", err)
	}
	// Symlinked or non-regular entries are refused outright.
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, managed); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusInvalid ||
		!strings.Contains(resolved.Cause, "regular file") {
		t.Fatalf("symlinked entry: %+v", resolved)
	}
	// Unreadable entries are invalid, never proof, with the concrete errno
	// cause that distinguishes them from a missing entry.
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managed, []byte("evidence\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusInvalid ||
		!strings.Contains(resolved.Cause, "permission denied") || strings.ContainsAny(resolved.Cause, "\n\r") {
		t.Fatalf("unreadable entry: %+v", resolved)
	}
	if err := os.Chmod(managed, 0o600); err != nil {
		t.Fatal(err)
	}
	// A non-managed or foreign reference resolves under its own task only.
	other := task
	other.IssueNumber = 999
	if resolved := ResolveArtifact(root, other, ref); resolved.Status != ArtifactStatusMissing {
		t.Fatalf("foreign task scope: %+v", resolved)
	}
}

func TestArtifactLogRootUnavailableFailsClosed(t *testing.T) {
	task := artifactTask()
	ref := ArtifactRef{TaskID: task.ID, WorkerID: "w-abc", TurnID: 1, Size: 4,
		PubID: artifactPubID(task.ID, "w-abc", 1, 4), Name: "x.txt"}
	if resolved := ResolveArtifact("", task, ref); resolved.Status != ArtifactStatusMissing ||
		!strings.Contains(resolved.Cause, "log root") {
		t.Fatalf("empty log root: %+v", resolved)
	}
	if _, _, err := ReadArtifactRange("", task, ref, 0, 4); err == nil ||
		!strings.Contains(err.Error(), ref.String()) {
		t.Fatalf("range read without a log root must name the reference: %v", err)
	}
	source := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RetainArtifact("", task, "w-abc", 1, "x.txt", openArtifactSource(t, source)); err == nil {
		t.Fatal("retention without a log root must fail")
	}
}

// TestArtifactLogRootOpenFailureStaysDistinguishable pins review finding F6:
// a log root that cannot be opened — an on-disk regular file standing in for
// any persistent open failure without permission assumptions, or a root that
// is not configured at all — keeps evidence missing but stays distinguishable
// from an ordinary missing entry. The metadata resolution and the bounded
// range read carry the concrete, path-free errno cause with the exact
// reference, and the exact-run listing classifies the same root failure, so
// no consumer is sent to list or retry against the same unavailable root.
func TestArtifactLogRootOpenFailureStaysDistinguishable(t *testing.T) {
	task := artifactTask()
	root := filepath.Join(t.TempDir(), "logs")
	source := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(source, []byte("evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := RetainArtifact(root, task, "w-abc", 7, "x.txt", openArtifactSource(t, source))
	if err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(t.TempDir(), "log-root-file")
	if err := os.WriteFile(blocked, []byte("regular file"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, root, cause string }{
		{"root is a regular file", blocked, "cannot open the log root: not a directory"},
		{"root is not configured", "", "log root is not configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := ResolveArtifact(tc.root, task, ref)
			if resolved.Status != ArtifactStatusMissing || !resolved.RootUnavailable ||
				!strings.Contains(resolved.Cause, tc.cause) || strings.ContainsAny(resolved.Cause, "\n\r") {
				t.Fatalf("root-unavailable resolution flattened: %+v", resolved)
			}
			if tc.root != "" && strings.Contains(resolved.Cause, tc.root) {
				t.Fatalf("resolution leaked the log root path: %+v", resolved)
			}
			_, _, readErr := ReadArtifactRange(tc.root, task, ref, 0, 4)
			if readErr == nil || !strings.Contains(readErr.Error(), ref.String()) ||
				!strings.Contains(readErr.Error(), tc.cause) || strings.ContainsAny(readErr.Error(), "\n\r") ||
				strings.Contains(readErr.Error(), "entry is missing") {
				t.Fatalf("root-unavailable range read lost the concrete cause: %v", readErr)
			}
			if !errors.Is(readErr, ErrArtifactRootUnavailable) || errors.Is(readErr, ErrArtifactEntryMissing) {
				t.Fatalf("root-unavailable range read misclassified: %v", readErr)
			}
			if tc.root != "" && strings.Contains(readErr.Error(), tc.root) {
				t.Fatalf("range read leaked the log root path: %v", readErr)
			}
			_, _, listErr := ListArtifacts(tc.root, task, "w-abc", 7, 0, MaxArtifactListEntries)
			if listErr == nil || !strings.Contains(listErr.Error(), tc.cause) ||
				!errors.Is(listErr, ErrArtifactRootUnavailable) ||
				strings.ContainsAny(listErr.Error(), "\n\r") {
				t.Fatalf("listing must carry the same root cause: %v", listErr)
			}
			if tc.root != "" && strings.Contains(listErr.Error(), tc.root) {
				t.Fatalf("listing leaked the log root path: %v", listErr)
			}
		})
	}
	// The neighboring ordinary missing entry keeps its own class: with an
	// intact root, the absent entry is a plain missing resolution whose
	// listing is a valid empty page, not a root failure.
	if err := os.Remove(filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "7", "x.txt")); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusMissing || resolved.RootUnavailable ||
		!strings.Contains(resolved.Cause, "entry is missing") || strings.Contains(resolved.Cause, "log root") {
		t.Fatalf("ordinary missing entry misclassified: %+v", resolved)
	}
	_, _, readErr := ReadArtifactRange(root, task, ref, 0, 4)
	if readErr == nil || !strings.Contains(readErr.Error(), "entry is missing") ||
		strings.Contains(readErr.Error(), "log root") ||
		!errors.Is(readErr, ErrArtifactEntryMissing) || errors.Is(readErr, ErrArtifactRootUnavailable) {
		t.Fatalf("ordinary missing entry range read: %v", readErr)
	}
	refs, more, listErr := ListArtifacts(root, task, "w-abc", 7, 0, MaxArtifactListEntries)
	if listErr != nil || more || len(refs) != 0 {
		t.Fatalf("listing an emptied turn must stay an empty page: %+v more=%t (%v)", refs, more, listErr)
	}
}

func TestRetainArtifactRejectsUnsafeIdentity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	source := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", ".hidden", "../escape", "a/b", "with:colon", strings.Repeat("n", maxArtifactName+1)} {
		if _, err := RetainArtifact(root, task, "w-abc", 1, name, openArtifactSource(t, source)); err == nil {
			t.Fatalf("unsafe artifact name accepted: %q", name)
		}
	}
	for _, worker := range []string{"", "..", "abc", "w-"} {
		if _, err := RetainArtifact(root, task, worker, 1, "x.txt", openArtifactSource(t, source)); err == nil {
			t.Fatalf("unsafe worker identity accepted: %q", worker)
		}
	}
	if _, err := RetainArtifact(root, task, "w-abc", 0, "x.txt", openArtifactSource(t, source)); err == nil {
		t.Fatal("zero turn identity accepted")
	}
	broken := store.Task{ID: task.ID, Repo: "bad repo", IssueNumber: -1}
	if _, err := RetainArtifact(root, broken, "w-abc", 1, "x.txt", openArtifactSource(t, source)); err == nil {
		t.Fatal("invalid task identity accepted")
	}
}

// TestListArtifactsPagesExactRuns pins the discovery primitive of the
// completion/failure handoff: a bounded, sorted, metadata-only page of one
// worker turn's retained artifacts, with an exact offset continuation, that
// skips unpublishable entries and never touches other turns or tasks.
func TestListArtifactsPagesExactRuns(t *testing.T) {
	root := filepath.Join(t.TempDir(), "logs")
	task := artifactTask()
	dir := t.TempDir()
	for _, name := range []string{"c-report.txt", "a-log.txt", "b-trace.bin"} {
		source := filepath.Join(dir, name)
		if err := os.WriteFile(source, []byte("content of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := RetainArtifact(root, task, "w-abc", 42, name, openArtifactSource(t, source)); err != nil {
			t.Fatal(err)
		}
	}
	// Unpublishable entries are skipped: an in-flight retention temp, a
	// directory and a symlink never appear as references.
	turn := filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "42")
	if err := os.WriteFile(filepath.Join(turn, ".retain-temp.tmp"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(turn, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(turn, "leak")); err != nil {
		t.Fatal(err)
	}

	refs, more, err := ListArtifacts(root, task, "w-abc", 42, 0, MaxArtifactListEntries)
	if err != nil || more {
		t.Fatalf("full page: more=%t (%v)", more, err)
	}
	if len(refs) != 3 {
		t.Fatalf("page skipped publishable entries: %+v (%v)", refs, err)
	}
	for i, want := range []string{"a-log.txt", "b-trace.bin", "c-report.txt"} {
		if refs[i].Name != want || refs[i].Size != int64(len("content of "+want)) ||
			refs[i].TurnID != 42 || refs[i].WorkerID != "w-abc" {
			t.Fatalf("entry %d: %+v", i, refs[i])
		}
		if resolved := ResolveArtifact(root, task, refs[i]); resolved.Status != ArtifactStatusOK {
			t.Fatalf("listed entry does not resolve: %+v (%+v)", refs[i], resolved)
		}
	}

	// Paging is deterministic: a bounded first page with a continuation
	// marker, and the exact offset resumes the sorted order.
	refs, more, err = ListArtifacts(root, task, "w-abc", 42, 0, 2)
	if err != nil || !more || len(refs) != 2 || refs[0].Name != "a-log.txt" || refs[1].Name != "b-trace.bin" {
		t.Fatalf("first bounded page: %+v more=%t (%v)", refs, more, err)
	}
	refs, more, err = ListArtifacts(root, task, "w-abc", 42, 2, 2)
	if err != nil || more || len(refs) != 1 || refs[0].Name != "c-report.txt" {
		t.Fatalf("continuation page: %+v more=%t (%v)", refs, more, err)
	}
	refs, more, err = ListArtifacts(root, task, "w-abc", 42, 3, 2)
	if err != nil || more || len(refs) != 0 {
		t.Fatalf("exhausted page: %+v more=%t (%v)", refs, more, err)
	}

	// A turn without retained artifacts is an empty page, not an error.
	refs, more, err = ListArtifacts(root, task, "w-abc", 43, 0, MaxArtifactListEntries)
	if err != nil || more || len(refs) != 0 {
		t.Fatalf("empty turn: %+v more=%t (%v)", refs, more, err)
	}

	// Unbounded or negatively offset pages are refused.
	if _, _, err := ListArtifacts(root, task, "w-abc", 42, -1, 4); err == nil {
		t.Fatal("negative offset accepted")
	}
	if _, _, err := ListArtifacts(root, task, "w-abc", 42, 0, 0); err == nil {
		t.Fatal("zero page size accepted")
	}
	// Identity outside this turn's managed slot is refused before any read.
	for _, worker := range []string{"", "abc", "w-"} {
		if _, _, err := ListArtifacts(root, task, worker, 42, 0, 4); err == nil {
			t.Fatalf("unsafe worker identity accepted: %q", worker)
		}
	}
	if _, _, err := ListArtifacts(root, task, "w-abc", 0, 0, 4); err == nil {
		t.Fatal("zero turn accepted")
	}

	// Cross-task isolation: the same (worker, turn) pair under another
	// task's issue directory is never visible through this task's scope.
	other := task
	other.IssueNumber = 999
	refs, more, err = ListArtifacts(root, other, "w-abc", 42, 0, MaxArtifactListEntries)
	if err != nil || more || len(refs) != 0 {
		t.Fatalf("cross-task listing leaked entries: %+v more=%t (%v)", refs, more, err)
	}
}

// TestCopyArtifactContentRefusesASourcePastTheRecordedSize pins the check
// the dense pass shares with the extent pass: a source that grew past the
// recorded size while it was copied fails the copy on every platform instead
// of publishing a prefix that no longer describes the file.
func TestCopyArtifactContentRefusesASourcePastTheRecordedSize(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if err := os.WriteFile(source, []byte("0123456789ABCDEF"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst, err := os.Create(filepath.Join(dir, "prefix"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := copyArtifactContent(dst, openArtifactSource(t, source), 8); err == nil ||
		!strings.Contains(err.Error(), "artifact source changed during retention") {
		t.Fatalf("a source past the recorded size was copied: %v", err)
	}

	whole, err := os.Create(filepath.Join(dir, "whole"))
	if err != nil {
		t.Fatal(err)
	}
	defer whole.Close()
	if err := copyArtifactContent(whole, openArtifactSource(t, source), 16); err != nil {
		t.Fatalf("an unchanged source of the recorded size was refused: %v", err)
	}
	if got, err := os.ReadFile(whole.Name()); err != nil || string(got) != "0123456789ABCDEF" {
		t.Fatalf("copied content = %q (%v)", got, err)
	}
}

// TestFinalizeArtifactCopyReportsBoundedCauses pins the two failure paths
// that would otherwise carry a raw PathError: a destination that cannot be
// inspected and one that cannot be sized to the recorded size both surface
// as a phase-named, bounded single line.
func TestFinalizeArtifactCopyReportsBoundedCauses(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if err := os.WriteFile(source, []byte("0123456789ABCDEF"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := openArtifactSource(t, source)
	gone, err := os.Create(filepath.Join(dir, "gone"))
	if err != nil {
		t.Fatal(err)
	}
	_ = gone.Close()
	if err := finalizeArtifactCopy(gone, src, 16); err == nil ||
		!strings.HasPrefix(err.Error(), "runlog: stat artifact copy: ") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("an uninspectable destination did not surface as a bounded cause: %q", err.Error())
	}

	shortPath := filepath.Join(dir, "short")
	if err := os.WriteFile(shortPath, []byte("0123"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Opened read-only: four bytes short, and it cannot be extended.
	short, err := os.Open(shortPath)
	if err != nil {
		t.Fatal(err)
	}
	defer short.Close()
	if err := finalizeArtifactCopy(short, src, 16); err == nil ||
		!strings.HasPrefix(err.Error(), "runlog: size artifact copy: ") || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("an unsizable destination did not surface as a bounded cause: %q", err.Error())
	}
}
