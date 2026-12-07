//go:build linux || darwin

package shim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func retiredHandshakeTestMeta(t *testing.T) Meta {
	t.Helper()
	return Meta{
		ProtocolVersion: 1,
		ShimID:          "shim-retire-1",
		TaskID:          "task-1",
		RunID:           "run-1",
		ActorID:         "actor-1",
		Role:            "reviewer",
		Kind:            "duplex",
		Dir:             t.TempDir(),
		SocketPath:      filepath.Join(t.TempDir(), "sock"),
	}
}

// seedExitJSON writes a real synthetic exit record with a nonzero
// FinishedAt, the prerequisite for marking or trusting a retired
// marker.
func seedExitJSON(t *testing.T, dir string, finishedAt time.Time) {
	t.Helper()
	info := Exit{FinishedAt: finishedAt}
	if err := writeJSONAtomic(exitJSONPath(dir), &info); err != nil {
		t.Fatalf("seed exit.json: %v", err)
	}
}

func TestMarkRetiredHandshakeAbsentExitRejected(t *testing.T) {
	meta := retiredHandshakeTestMeta(t)
	if err := MarkRetiredHandshake(meta); err == nil {
		t.Fatal("absent exit record must block mark")
	}
	if IsRetiredHandshake(meta) {
		t.Fatal("absent exit record must never report retired")
	}
	if _, err := os.Stat(retiredHandshakePath(meta)); !os.IsNotExist(err) {
		t.Fatalf("mark without exit wrote a marker: %v", err)
	}
}

func TestMarkRetiredHandshakeUnfinishedExitRejected(t *testing.T) {
	meta := retiredHandshakeTestMeta(t)
	seedExitJSON(t, meta.Dir, time.Time{})
	if err := MarkRetiredHandshake(meta); err == nil {
		t.Fatal("zero FinishedAt must block mark")
	}
	if IsRetiredHandshake(meta) {
		t.Fatal("zero FinishedAt must never report retired")
	}
}

func TestMarkRetiredHandshakeAnchoredRejected(t *testing.T) {
	meta := retiredHandshakeTestMeta(t)
	seedExitJSON(t, meta.Dir, time.Now())
	meta.TurnAnchors = []Anchor{{ID: "turn-1", Seq: 1, Offset: 0}}
	if err := MarkRetiredHandshake(meta); err == nil {
		t.Fatal("anchored meta must be rejected")
	} else if !strings.Contains(err.Error(), "turn anchors") {
		t.Fatalf("anchored rejection error = %v, want turn-anchor mention", err)
	}
	if IsRetiredHandshake(meta) {
		t.Fatal("anchored meta must never report retired")
	}
	if _, err := os.Stat(retiredHandshakePath(meta)); !os.IsNotExist(err) {
		t.Fatalf("anchored meta wrote a marker: %v", err)
	}
}

func TestMarkRetiredHandshakeDurableIdempotent(t *testing.T) {
	meta := retiredHandshakeTestMeta(t)
	seedExitJSON(t, meta.Dir, time.Now())
	if err := MarkRetiredHandshake(meta); err != nil {
		t.Fatalf("mark: %v", err)
	}
	path := retiredHandshakePath(meta)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("marker after mark: mode=%v err=%v", info, err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("marker perms = %o, want 600", got)
	}
	// No staging file left behind.
	entries, err := os.ReadDir(meta.Dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if e.Name() != retiredHandshakeName && e.Name() != "exit.json" {
			t.Fatalf("staging file %q left behind", e.Name())
		}
	}
	if !IsRetiredHandshake(meta) {
		t.Fatal("marker must report retired after mark")
	}
	// Idempotent: marking again succeeds and leaves identical bytes.
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if err := MarkRetiredHandshake(meta); err != nil {
		t.Fatalf("re-mark (idempotent): %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read marker after re-mark: %v", err)
	}
	if string(before) != string(after) {
		t.Fatal("idempotent re-mark changed marker bytes")
	}
	// Versioned content, shim identity only, no turn anchors.
	if !strings.Contains(string(after), `"version":1`) {
		t.Fatalf("marker lacks version field: %s", after)
	}
	if !strings.Contains(string(after), `"shim_id":"shim-retire-1"`) {
		t.Fatalf("marker lacks shim id: %s", after)
	}
	if strings.Contains(string(after), "turn_anchors") {
		t.Fatalf("marker must not carry turn anchors: %s", after)
	}
	// Removing exit.json must invalidate even an existing valid marker:
	// re-mark must fail and IsRetiredHandshake must be false.
	if err := os.Remove(exitJSONPath(meta.Dir)); err != nil {
		t.Fatalf("remove exit.json: %v", err)
	}
	if err := MarkRetiredHandshake(meta); err == nil {
		t.Fatal("mark without exit.json must fail despite valid marker")
	}
	if IsRetiredHandshake(meta) {
		t.Fatal("valid marker without exit.json must not report retired")
	}
}

func TestMarkRetiredHandshakeMaliciousMarkerNeverReplaced(t *testing.T) {
	meta := retiredHandshakeTestMeta(t)
	seedExitJSON(t, meta.Dir, time.Now())
	foreign := []byte(`{"version":99,"shim_id":"other","injected":true}`)
	if err := os.WriteFile(retiredHandshakePath(meta), foreign, 0600); err != nil {
		t.Fatalf("seed malicious marker: %v", err)
	}
	if err := MarkRetiredHandshake(meta); err == nil {
		t.Fatal("malicious marker must block mark")
	}
	got, err := os.ReadFile(retiredHandshakePath(meta))
	if err != nil {
		t.Fatalf("read after rejected mark: %v", err)
	}
	if string(got) != string(foreign) {
		t.Fatal("rejected mark replaced malicious marker bytes")
	}
	if IsRetiredHandshake(meta) {
		t.Fatal("malicious marker must not report retired")
	}
}

func TestMarkRetiredHandshakeNonRegularRejected(t *testing.T) {
	meta := retiredHandshakeTestMeta(t)
	seedExitJSON(t, meta.Dir, time.Now())
	symlink := retiredHandshakePath(meta)
	if err := os.Symlink(filepath.Join(meta.Dir, "elsewhere"), symlink); err != nil {
		t.Fatalf("seed symlink marker: %v", err)
	}
	if err := MarkRetiredHandshake(meta); err == nil {
		t.Fatal("nonregular marker must block mark")
	}
	if IsRetiredHandshake(meta) {
		t.Fatal("nonregular marker must not report retired")
	}
	if fi, err := os.Lstat(symlink); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("rejected mark disturbed nonregular marker: %v %v", fi, err)
	}
}
