//go:build windows

package intake

// Windows spool guard: a sharing violation on a native session original
// (another process holds the file without share flags) must be treated as a
// retryable condition, not as a missing original: the drain keeps the file
// and the record intact, sends nothing, and succeeds with identical bytes
// once the handle is released.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"golang.org/x/sys/windows"
)

func lockSharingZero(t *testing.T, path string) windows.Handle {
	t.Helper()
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(path),
		windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("share-zero lock %s: %v", path, err)
	}
	return h
}

func TestSpoolSharingViolationRetries(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-sharing", User: "u", Project: "demo"}
	for _, tc := range []struct {
		name     string
		rel      string
		salvaged bool
	}{
		{"waiting salvage", "cli-fake/sessions/s.jsonl", false},
		{"already salvaged", "files/native/sessions/s.jsonl", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
			cfg := Config{Server: srvURL, DataDir: t.TempDir()}
			spool := newCallSpool(cfg)
			key := "msg-sharing:call:01:discussion"
			dir := spoolDirFor(spool.root, scope, key)
			native := []byte(`{"type":"session","id":"pi-sharing"}` + "\n" +
				`{"type":"message","id":"a1","message":{"role":"assistant","model":"glm","content":[],"usage":{"input":6,"output":2},"stopReason":"stop"}}` + "\n")
			sum := sha256.Sum256(native)
			entry := protocol.JournalEntry{Rel: "native/sessions/s.jsonl", Digest: hex.EncodeToString(sum[:]), Size: int64(len(native))}
			target := filepath.Join(dir, filepath.FromSlash(tc.rel))
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, native, 0o600); err != nil {
				t.Fatal(err)
			}
			outcome := "running"
			var natives []protocol.JournalEntry
			if tc.salvaged {
				outcome = "ok"
				natives = append(natives, entry)
			}
			env := spoolEnvelope{
				ArchiveToken: "archive-token-1",
				Record: protocol.IntakeRecord{
					Scope: scope, Key: key, Kind: protocol.IntakeKindCall, Seq: 5,
					Time: "2026-12-23T00:00:00Z",
					Call: &protocol.IntakeCall{Kind: "discussion", CLI: "pi", Input: "共享冲突前的原始输入", Outcome: outcome, Native: natives},
				},
			}
			if err := persistSpoolEnvelope(dir, env); err != nil {
				t.Fatal(err)
			}
			h := lockSharingZero(t, target)
			defer func() {
				if h != 0 {
					windows.CloseHandle(h)
				}
			}()

			// With the original locked, the drain must archive nothing and
			// keep both the file and the record, without fabricating a
			// missing marker for a sharing violation.
			if done := DrainPending(context.Background(), cfg, "intake-token"); done != 0 {
				t.Fatalf("drained = %d, want 0 while original is locked", done)
			}
			if _, err := os.Stat(target); err != nil {
				t.Fatalf("locked original disturbed: %v", err)
			}
			blocked, err := readSpoolEnvelope(dir)
			if err != nil {
				t.Fatalf("spool record lost during sharing violation: %v", err)
			}
			if blocked.Record.Missing != "" {
				t.Fatalf("fabricated missing marker on sharing violation: %q", blocked.Record.Missing)
			}
			if blocked.Record.Call == nil || blocked.Record.Call.Outcome != outcome {
				t.Fatalf("spool record changed during sharing violation: %+v", blocked.Record)
			}
			if rows, atts, creates := fake.snapshot(); len(rows) != 0 || creates != 0 || len(atts) != 0 {
				t.Fatalf("shared-locked spool archived: records=%d creates=%d", len(rows), creates)
			}

			if err := windows.CloseHandle(h); err != nil {
				t.Fatalf("release lock: %v", err)
			}
			h = 0
			if done := DrainPending(context.Background(), cfg, "intake-token"); done != 1 {
				t.Fatalf("drained = %d, want 1 after release", done)
			}
			rows, atts, creates := fake.snapshot()
			if len(rows) != 1 || creates != 0 {
				t.Fatalf("after retry records=%d creates=%d, want 1/0", len(rows), creates)
			}
			rec := rows[0]
			if len(rec.Call.Native) != 1 || rec.Call.Native[0].Rel != entry.Rel {
				t.Fatalf("retry native entries = %+v", rec.Call.Native)
			}
			if !bytes.Equal(atts[rec.Call.Native[0].Digest], native) {
				t.Fatalf("archived native bytes differ from the original")
			}
			if tc.salvaged {
				// The call was already salvaged: the handoff must archive the
				// same bytes with an ok outcome and no gaps at all.
				if rec.Call.Outcome != "ok" || rec.Missing != "" {
					t.Fatalf("salvaged retry record = %+v / missing=%q", rec.Call, rec.Missing)
				}
			} else {
				// A genuinely interrupted call honestly reports its uncaptured
				// raw output as the only gap, but never a fabricated missing
				// original or a copy failure.
				if rec.Call.Outcome != "interrupted" {
					t.Fatalf("interrupted retry outcome = %+v", rec.Call)
				}
				if !strings.Contains(rec.Missing, "raw output") {
					t.Fatalf("interrupted missing = %q", rec.Missing)
				}
				for _, bad := range []string{"original missing", "copy native"} {
					if strings.Contains(rec.Missing, bad) {
						t.Fatalf("interrupted missing contains %q: %q", bad, rec.Missing)
					}
				}
			}
			if ents, err := os.ReadDir(spool.entriesDir()); err == nil && len(ents) != 0 {
				t.Fatalf("spool residue after confirmed handoff: %v", ents)
			}
		})
	}
}
