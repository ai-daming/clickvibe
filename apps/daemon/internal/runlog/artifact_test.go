package runlog

import (
	"os"
	"path/filepath"
	"strings"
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
	if _, _, err := ReadArtifactRange(root, task, ref, ref.Size+1, DefaultArtifactReadLength); err == nil {
		t.Fatal("offset past the retained content must fail")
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
	if err := os.WriteFile(first, []byte("original evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref, err := RetainArtifact(root, task, "w-abc", 7, "report.txt", openArtifactSource(t, first))
	if err != nil {
		t.Fatal(err)
	}
	// Same name and size is an idempotent retry of the same slot.
	if again, err := RetainArtifact(root, task, "w-abc", 7, "report.txt", openArtifactSource(t, first)); err != nil || again != ref {
		t.Fatalf("idempotent retry: %+v (%v)", again, err)
	}
	if err := os.WriteFile(second, []byte("tampered and longer replacement\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RetainArtifact(root, task, "w-abc", 7, "report.txt", openArtifactSource(t, second)); err == nil ||
		!strings.Contains(err.Error(), "already retained") || !strings.Contains(err.Error(), ref.String()) {
		t.Fatalf("conflicting publication must refuse and name the existing entry: %v", err)
	}
	stored, err := os.ReadFile(filepath.Join(root, "ai-daming__clickvibe", "issue-425", "artifacts", "w-abc", "7", "report.txt"))
	if err != nil || string(stored) != "original evidence\n" {
		t.Fatalf("completed reference was overwritten: %q (%v)", stored, err)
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
	// Missing: the entry is gone (old post-close behavior, now explicit).
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusMissing {
		t.Fatalf("removed entry: %+v", resolved)
	}
	if _, _, err := ReadArtifactRange(root, task, ref, 0, 16); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("range read of a missing entry: %v", err)
	}
	// Replaced: same name, different size must not validate against the
	// recorded reference.
	if err := os.WriteFile(managed, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusInvalid ||
		!strings.Contains(resolved.Cause, "size") {
		t.Fatalf("replaced entry: %+v", resolved)
	}
	// Symlinked or non-regular entries are refused outright.
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, managed); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusInvalid {
		t.Fatalf("symlinked entry: %+v", resolved)
	}
	// Unreadable entries are invalid, never proof.
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managed, []byte("evidence\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if resolved := ResolveArtifact(root, task, ref); resolved.Status != ArtifactStatusInvalid {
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
	if resolved := ResolveArtifact("", task, ref); resolved.Status != ArtifactStatusMissing {
		t.Fatalf("empty log root: %+v", resolved)
	}
	source := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(source, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RetainArtifact("", task, "w-abc", 1, "x.txt", openArtifactSource(t, source)); err == nil {
		t.Fatal("retention without a log root must fail")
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
