package runlog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestWorkerEvidenceBudgetAndRawContinuation(t *testing.T) {
	root := t.TempDir()
	var records []string
	for range 50 {
		records = append(records, fmt.Sprintf("{\"type\":\"stderr\",\"detail\":%q}\n", strings.Repeat("长", 250)))
	}
	run := writeRun(t, root, records...)
	page, err := WorkerEvidence(t.Context(), root, run, len(records), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Lines) == 0 || len(page.Lines) >= len(records) || page.Notice == "" ||
		len(strings.Join(page.Lines, "\n"))+len(page.Notice)+2 > WorkerOutputBytes {
		t.Fatalf("unexpected bounded evidence: %d entries, notice %q", len(page.Lines), page.Notice)
	}

	var reconstructed strings.Builder
	for offset := int64(0); ; {
		chunk, notice, err := WorkerRawChunk(root, run, offset)
		if err != nil || len(chunk) == 0 || !utf8.ValidString(chunk) || len(chunk)+len(notice)+2 > WorkerOutputBytes {
			t.Fatalf("raw chunk at %d: %d bytes, notice %q, error %v", offset, len(chunk), notice, err)
		}
		reconstructed.WriteString(chunk)
		if notice == "" {
			break
		}
		offset += int64(len(chunk))
		if !strings.Contains(notice, fmt.Sprint(offset)) {
			t.Fatalf("incorrect continuation: %q at %d", notice, offset)
		}
	}
	if reconstructed.String() != strings.Join(records, "") {
		t.Fatal("raw paging lost NDJSON bytes")
	}
}

func writeRun(t *testing.T, root string, lines ...string) store.Run {
	t.Helper()
	dir := filepath.Join(root, "ai-daming__clickvibe", "issue-42")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "run-7-worker.ndjson")
	if err := os.WriteFile(log, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return store.Run{ID: 7, TaskID: "t-1", Role: "worker", Status: "succeeded", LogPath: log}
}

func TestPagination(t *testing.T) {
	root := t.TempDir()
	run := writeRun(t, root,
		`{"ts":"2024-01-01T00:00:00Z","type":"stdout"}`+"\n",
		`{"ts":"2024-01-01T00:00:01Z","type":"stderr"}`+"\n",
		`{"ts":"2024-01-01T00:00:02Z","type":"progress"}`+"\n",
	)
	p1, err := Read(root, run, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(p1.Entries) != 2 || !p1.HasMore || p1.NextOffset != 2 {
		t.Fatalf("page1 = %+v", p1)
	}
	p2, err := Read(root, run, 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(p2.Entries) != 1 || p2.HasMore || p2.NextOffset != 3 {
		t.Fatalf("page2 = %+v", p2)
	}
	beyond, _ := Read(root, run, 99, 10)
	if len(beyond.Entries) != 0 || beyond.HasMore {
		t.Fatalf("beyond = %+v", beyond)
	}
	// Limit clamped to bounds.
	if _, err := Read(root, run, 0, 0); err != nil {
		t.Fatal("offset/limit normalization should not error")
	}
}

func TestTail(t *testing.T) {
	root := t.TempDir()
	run := writeRun(t, root, "{}\n", "{}\n", "{}\n")
	p, err := Tail(root, run, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 2 || p.HasMore || p.NextOffset != 3 {
		t.Fatalf("tail = %+v", p)
	}
	all, err := Tail(root, run, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Entries) != 3 {
		t.Fatalf("tail all = %d", len(all.Entries))
	}
}

func TestPartialLastLineWhileActive(t *testing.T) {
	root := t.TempDir()
	run := writeRun(t, root,
		`{"type":"stdout"}`+"\n",
		`{"type":"std`, // mid-write
	)
	run.Status = "running"
	p, err := Read(root, run, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 1 || p.HasMore {
		t.Fatalf("active partial = %+v", p)
	}
	// Same file once finished keeps only complete valid lines.
	run.Status = "failed"
	p, err = Read(root, run, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Entries) != 1 {
		t.Fatalf("finished partial = %d", len(p.Entries))
	}
}

func TestPathTraversalPrevention(t *testing.T) {
	root := t.TempDir()
	evil := store.Run{LogPath: filepath.Join(root, "../../etc/passwd")}
	if _, err := Read(root, evil, 0, 1); err == nil {
		t.Fatal("expected escape rejection")
	}
	// Symlink escape.
	outside := filepath.Join(t.TempDir(), "secret.ndjson")
	os.WriteFile(outside, []byte("{}\n"), 0o600)
	link := filepath.Join(root, "link.ndjson")
	os.Symlink(outside, link)
	if _, err := Read(root, store.Run{LogPath: link}, 0, 1); err == nil {
		t.Fatal("expected symlink escape rejection")
	}
}

func TestMissingLogLegacy(t *testing.T) {
	root := t.TempDir()
	legacy := store.Run{LogPath: filepath.Join(root, "none.ndjson")}
	if _, err := Read(root, legacy, 0, 1); err != ErrNoLog {
		t.Fatalf("err = %v", err)
	}
	if _, err := Read(root, store.Run{}, 0, 1); err != ErrNoLog {
		t.Fatalf("empty path err = %v", err)
	}
	if _, err := Prompt(root, store.Run{}); err != ErrNoLog {
		t.Fatalf("prompt err = %v", err)
	}
}

func TestPrompt(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "original prompt text")
	if err != nil {
		t.Fatal(err)
	}
	run := w.Run
	data, err := Prompt(root, run)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "original prompt text" {
		t.Fatalf("prompt = %q", data)
	}
	info, err := os.Stat(run.PromptPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("prompt perm = %v", info.Mode().Perm())
	}
	fin := run
	fin.Status = "succeeded"
	_ = w.Finish(ctx, fin)
}
