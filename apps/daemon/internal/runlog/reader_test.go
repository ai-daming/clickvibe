package runlog

import (
	"context"
	"errors"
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

// TestWorkerReadersClassifyRootFailures pins the issue #425 root-read
// classification at the shared confined open: a failure to open the log
// root — including ENOENT — is a root failure with a bounded, path-free,
// concrete cause and never an ordinary missing log, while a missing entry
// under an accessible root (or an absent persisted reference) stays
// ErrNoLog. Both Worker readers pass the classification through so the
// failure rendering can offer root recovery.
func TestWorkerReadersClassifyRootFailures(t *testing.T) {
	root := t.TempDir()
	run := writeRun(t, root, `{"type":"stderr","detail":"rooted evidence"}`+"\n")
	// Prompt reads PromptPath, so give the run a real persisted prompt
	// under the same root to exercise the root-open classification there.
	prompt := filepath.Join(filepath.Dir(run.LogPath), "run-7-prompt.md")
	if err := os.WriteFile(prompt, []byte("fixture prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	run.PromptPath = prompt
	if _, err := WorkerEvidence(t.Context(), root, run, 5, nil); err != nil {
		t.Fatal(err)
	}

	t.Run("missing entry under accessible root stays ordinary", func(t *testing.T) {
		removed := run.LogPath
		if err := os.Remove(removed); err != nil {
			t.Fatal(err)
		}
		if _, err := openWithin(root, removed); !errors.Is(err, ErrNoLog) || errors.Is(err, ErrLogRootUnavailable) {
			t.Fatalf("missing entry err = %v", err)
		}
		if _, _, err := WorkerRawChunk(root, run, 0); !errors.Is(err, ErrNoLog) || errors.Is(err, ErrLogRootUnavailable) {
			t.Fatalf("raw missing entry err = %v", err)
		}
		if _, err := WorkerEvidence(t.Context(), root, run, 5, nil); !errors.Is(err, ErrNoLog) {
			t.Fatalf("summary missing entry err = %v", err)
		}
		if _, err := Prompt(root, store.Run{}); err != ErrNoLog {
			t.Fatalf("absent reference err = %v", err)
		}
		// Later subtests read this run again: recreate the removed entry.
		writeRun(t, root, `{"type":"stderr","detail":"rooted evidence"}`+"\n")
	})

	for _, tc := range []struct {
		name      string
		breakRoot func(t *testing.T, root string) func(t *testing.T)
		cause     string
	}{
		{name: "root moved away", cause: "no such file or directory",
			breakRoot: func(t *testing.T, root string) func(t *testing.T) {
				if err := os.Rename(root, root+".saved"); err != nil {
					t.Fatal(err)
				}
				return func(t *testing.T) {
					// Idempotent: the test restores once explicitly and the
					// cleanup repeats the call.
					if err := os.Rename(root+".saved", root); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
				}
			}},
		{name: "root replaced by regular file", cause: "not a directory",
			breakRoot: func(t *testing.T, root string) func(t *testing.T) {
				if err := os.Rename(root, root+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(root, []byte("regular file"), 0o600); err != nil {
					t.Fatal(err)
				}
				return func(t *testing.T) {
					// Only remove root while it is still the replacement
					// regular file; after a prior restore it is the saved
					// directory again (idempotent cleanup).
					if info, err := os.Lstat(root); err == nil && info.Mode().IsRegular() {
						if err := os.Remove(root); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Rename(root+".saved", root); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := tc.breakRoot(t, root)
			t.Cleanup(func() { restore(t) })

			_, err := openWithin(root, run.LogPath)
			if !errors.Is(err, ErrLogRootUnavailable) || errors.Is(err, ErrNoLog) {
				t.Fatalf("root failure err = %v", err)
			}
			if !strings.Contains(err.Error(), tc.cause) {
				t.Fatalf("root failure lost the concrete cause %q: %v", tc.cause, err)
			}
			if strings.Contains(err.Error(), root) || strings.ContainsAny(err.Error(), "\n\r") {
				t.Fatalf("root cause is not path-free and single-line: %v", err)
			}
			// Both Worker readers surface the classification with zero
			// evidence so the failure rendering can offer root recovery.
			page, err := WorkerEvidence(t.Context(), root, run, 5, nil)
			if !errors.Is(err, ErrLogRootUnavailable) || len(page.Lines) != 0 || page.Notice != "" {
				t.Fatalf("summary root failure = %+v (%v)", page, err)
			}
			chunk, notice, err := WorkerRawChunk(root, run, 0)
			if !errors.Is(err, ErrLogRootUnavailable) || chunk != "" || notice != "" {
				t.Fatalf("raw root failure = %q/%q (%v)", chunk, notice, err)
			}
			// Generic readers preserve their prior caller contract exactly:
			// an absent root reads as ErrNoLog (HTTP 404, runner reconcile),
			// while every other root-open failure keeps its concrete cause
			// for mapError. The fault table names which class broke.
			genericWantNoLog := tc.cause == "no such file or directory"
			for _, generic := range []struct {
				name string
				read func() error
			}{
				{"Read", func() error { _, err := Read(root, run, 0, 1); return err }},
				{"Tail", func() error { _, err := Tail(root, run, 1); return err }},
				{"Prompt", func() error { _, err := Prompt(root, run); return err }},
			} {
				gerr := generic.read()
				if genericWantNoLog {
					if gerr != ErrNoLog {
						t.Fatalf("generic %s err = %v, want ErrNoLog", generic.name, gerr)
					}
					continue
				}
				if !errors.Is(gerr, ErrLogRootUnavailable) || errors.Is(gerr, ErrNoLog) ||
					!strings.Contains(gerr.Error(), tc.cause) || strings.Contains(gerr.Error(), root) {
					t.Fatalf("generic %s kept neither the prior concrete-error path nor a bounded cause: %v", generic.name, gerr)
				}
			}

			// Restoration makes the same run readable again in both modes.
			restore(t)
			page, err = WorkerEvidence(t.Context(), root, run, 5, nil)
			if err != nil || !containsAllLines(page.Lines, "rooted evidence") {
				t.Fatalf("summary read after restoration = %+v (%v)", page.Lines, err)
			}
			chunk, _, err = WorkerRawChunk(root, run, 0)
			if err != nil || !strings.Contains(chunk, "rooted evidence") {
				t.Fatalf("raw read after restoration = %q (%v)", chunk, err)
			}
		})
	}

	t.Run("unconfigured root", func(t *testing.T) {
		_, err := openWithin("", run.LogPath)
		if !errors.Is(err, ErrLogRootUnavailable) || !strings.Contains(err.Error(), "log root is not configured") {
			t.Fatalf("unconfigured root err = %v", err)
		}
		// The generic readers previously read an unconfigured root as an
		// ordinary missing log; that caller contract stays.
		if _, err := Read("", run, 0, 1); err != ErrNoLog {
			t.Fatalf("generic Read on unconfigured root err = %v", err)
		}
		if _, err := Tail("", run, 1); err != ErrNoLog {
			t.Fatalf("generic Tail on unconfigured root err = %v", err)
		}
		if _, err := Prompt("", run); err != ErrNoLog {
			t.Fatalf("generic Prompt on unconfigured root err = %v", err)
		}
		// The Worker readers keep the root classification for recovery.
		if _, _, err := WorkerRawChunk("", run, 0); !errors.Is(err, ErrLogRootUnavailable) || errors.Is(err, ErrNoLog) {
			t.Fatalf("raw unconfigured root err = %v", err)
		}
	})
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
