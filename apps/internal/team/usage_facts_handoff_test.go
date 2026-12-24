package team

// Regression for the #755 boundary: a launch's usage.json is bound to that
// launch's identity, so two launches with the same (even empty) fact set
// never archive identical bytes under different event IDs. The strict
// sink models the content-addressed store's one-copy promise: a second
// upload of an already stored digest fails, exactly as the E2E archive
// server rejects it — production Server idempotence must not be needed to
// hide duplicate original handoffs. Recovery regenerates the interrupted
// launch's usage.json under the dead launch's identity, not the recovering
// run's, and a repeated recovery round adds nothing.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type strictOriginalSink struct {
	*memSink
	mu      sync.Mutex
	digests map[string]string // digest -> event ID
}

func (s *strictOriginalSink) ArchiveArtifact(ctx context.Context, ev protocol.Event, src io.Reader, known string) (string, error) {
	if ev.Kind != protocol.OriginalKind {
		return s.memSink.ArchiveArtifact(ctx, ev, src, known)
	}
	body, err := io.ReadAll(src)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	s.mu.Lock()
	if prev, ok := s.digests[digest]; ok {
		s.mu.Unlock()
		return "", fmt.Errorf("original digest %s already archived by %s", digest, prev)
	}
	s.digests[digest] = ev.ID
	s.mu.Unlock()
	return s.memSink.ArchiveArtifact(ctx, ev, bytes.NewReader(body), known)
}

func usageTestState(t *testing.T, tag string) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "2026", "rollout-"+tag+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// No token_usage_record: the launch made no provable request, so its
	// usage facts are empty and only the launch identity can keep two
	// records' bytes distinct.
	body := `{"timestamp":"2026-12-22T00:00:00Z","type":"session_meta","payload":{"session_id":"s-` + tag + `","model_provider":"openai"}}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func summaryUsageDigest(t *testing.T, sink *memSink, want protocol.JournalSummary) string {
	t.Helper()
	sink.mu.Lock()
	events := append([]protocol.Event(nil), sink.events...)
	sink.mu.Unlock()
	for _, e := range events {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil {
			continue
		}
		if js.Session == want.Session && js.Member == want.Member &&
			js.Delegation == want.Delegation && js.Launch == want.Launch &&
			js.Attempt == want.Attempt && js.Instance == want.Instance &&
			js.Outcome == want.Outcome {
			for _, en := range js.Files {
				if en.Rel == protocol.JournalUsageName {
					return en.Digest
				}
			}
		}
	}
	t.Fatalf("no journal summary with usage.json for %+v", want)
	return ""
}

func TestUsageFactsLaunchIdentityAcrossHandoffAndRecovery(t *testing.T) {
	t.Parallel()
	tm, base, dir := journalTeam(t)
	sink := &strictOriginalSink{memSink: base, digests: map[string]string{}}
	tm.sink = sink
	j := &durableJournal{t: tm, inst: "run-a"}

	record := func(id LaunchIdent, state, input, final string) {
		t.Helper()
		if err := j.SpoolNative(id, []string{"codex"}, state, nil); err != nil {
			t.Fatalf("native spool %+v: %v", id, err)
		}
		now := time.Now()
		j.Record(LaunchRecord{
			Ident: id, Role: "worker", CLI: "codex", Model: "openai/test",
			Input: input, FinalText: final, Outcome: LaunchOK,
			StartedAt: now, EndedAt: now,
		})
	}

	id1 := LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 1, Attempt: 1, Inst: "run-a"}
	id2 := LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 2, Attempt: 1, Inst: "run-a"}
	record(id1, usageTestState(t, "a"), "prompt one", "final one")
	record(id2, usageTestState(t, "b"), "prompt two", "final two")

	u1 := summaryUsageDigest(t, base, protocol.JournalSummary{
		Session: "sess", Member: "api", Delegation: 1, Launch: 1, Attempt: 1, Instance: "run-a", Outcome: LaunchOK,
	})
	u2 := summaryUsageDigest(t, base, protocol.JournalSummary{
		Session: "sess", Member: "api", Delegation: 1, Launch: 2, Attempt: 1, Instance: "run-a", Outcome: LaunchOK,
	})
	if u1 == "" || u2 == "" || u1 == u2 {
		t.Fatalf("identical empty facts across launches must not share a usage digest: launch1=%s launch2=%s", u1, u2)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, protocol.JournalRoot)); err == nil && len(entries) != 0 {
		t.Fatalf("both confirmed launches must end archived without a duplicate-digest refusal: %v", entries)
	}
	// The archived body still carries the launch's own identity and its
	// truthful empty facts/counts.
	for _, tc := range []struct {
		digest string
		launch int
	}{{u1, 1}, {u2, 2}} {
		body, _ := readPublishedOriginal(t, base.artifactRoot, tc.digest)
		var ju protocol.JournalUsage
		if err := json.Unmarshal(body, &ju); err != nil {
			t.Fatalf("decode usage.json: %v", err)
		}
		if ju.Launch == nil || ju.Launch.Launch != tc.launch || ju.Launch.Instance != "run-a" ||
			ju.Launch.Session != "sess" || ju.Launch.Member != "api" || ju.Launch.Delegation != 1 || ju.Launch.Attempt != 1 {
			t.Fatalf("usage.json launch identity = %+v, want launch %d", ju.Launch, tc.launch)
		}
		if len(ju.Facts) != 0 || ju.Counts.Requests != 0 {
			t.Fatalf("empty fact set must stay truthful: facts=%v counts=%+v", ju.Facts, ju.Counts)
		}
	}

	// A killed launch's spool is salvaged later by a different run
	// instance. Its regenerated usage.json must carry the dead launch's
	// identity, and must not collide with the earlier launches' empty
	// usage records in the same store.
	deadID := LaunchIdent{Session: "sess", Member: "api", Deleg: 1, Launch: 1, Attempt: 1, Inst: "run-dead"}
	deadState := usageTestState(t, "dead")
	jDead := &durableJournal{t: tm, inst: "run-dead"}
	if err := jDead.SpoolBegin(deadID); err != nil {
		t.Fatal(err)
	}
	if err := jDead.SpoolSource(deadID, []string{"codex"}, deadState); err != nil {
		t.Fatal(err)
	}
	before := len(base.kinds())
	newDurableJournal(tm)
	uDead := summaryUsageDigest(t, base, protocol.JournalSummary{
		Session: "sess", Member: "api", Delegation: 1, Launch: 1, Attempt: 1, Instance: "run-dead", Outcome: LaunchInterrupted,
	})
	if uDead == "" || uDead == u1 || uDead == u2 {
		t.Fatalf("recovered usage digest must be distinct and bound to the dead launch: dead=%s u1=%s u2=%s", uDead, u1, u2)
	}
	body, _ := readPublishedOriginal(t, base.artifactRoot, uDead)
	var ju protocol.JournalUsage
	if err := json.Unmarshal(body, &ju); err != nil {
		t.Fatalf("decode recovered usage.json: %v", err)
	}
	if ju.Launch == nil || ju.Launch.Instance != "run-dead" || ju.Launch.Launch != 1 || ju.Launch.Member != "api" {
		t.Fatalf("recovered usage.json must carry the interrupted launch's identity: %+v", ju.Launch)
	}
	if len(ju.Facts) != 0 || ju.Counts.Requests != 0 {
		t.Fatalf("recovered empty fact set must stay truthful: facts=%v counts=%+v", ju.Facts, ju.Counts)
	}
	if _, err := os.Stat(filepath.Join(dir, protocol.JournalRoot, dirName(deadID))); !os.IsNotExist(err) {
		t.Fatalf("salvaged spool must be removed after confirmed handoff: %v", err)
	}

	// A repeated recovery on the finished claim re-logs nothing.
	after := len(base.kinds())
	newDurableJournal(tm)
	if got := len(base.kinds()); got != after {
		t.Fatalf("repeated recovery added %d events (before recovery: %d, after first: %d, after second: %d)", got-after, before, after, got)
	}
}
