package server

// #636 segmented body store: permanently kept originals. Bodies at or
// above segBodyMin move into Zstandard-compressed, checksummed segments
// under the issue archive directory; queries reattach them so the
// result is byte-identical with the online phase; a corrupt or missing
// segment is a loud error that conservatively stops the sweep; a
// re-delivered issue opens a new cycle whose bodies join the store while
// the old records stay queryable, and legacy gzip archives without
// segments still read. Originals streamed past the single-event transfer
// limit use the originals/<digest> artifact store (protocol original
// manifest, pending handshake, /api/logs/artifact reassembly) — the
// production streaming path, tested by the team, protocol and original
// server tests; this store keeps only the pack-time big bodies.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// segTestBody returns text of the given size plus its sha256.
func segTestBody(t *testing.T, n int) (string, string) {
	t.Helper()
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + i%26)
	}
	sum := sha256.Sum256(b)
	return string(b), hex.EncodeToString(sum[:])
}

// A big body packs into a verified segment: the query result is
// byte-identical with the online phase, the header records the range,
// original and compressed byte counts and the digest, and the online
// source is reclaimed only after the record verified.
func TestSegmentPackRoundTrip(t *testing.T) {
	oldMax := segMaxOriginal
	segMaxOriginal = 1 << 20 // roll bound the test can exercise
	defer func() { segMaxOriginal = oldMax }()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	big1, _ := segTestBody(t, int(segBodyMin)+4096)
	big2, _ := segTestBody(t, int(segBodyMin)+8192)
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "b1", Agent: "w", Role: "worker", Kind: "model_out", To: "1/1", Text: big1, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "b2", Agent: "w", Role: "worker", Kind: "model_out", To: "2/2", Text: big2, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	logEvent(t, s, j.Claim, "e1", "done", "small stays inline", seed.head)

	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 0 {
		t.Fatalf("pack incomplete: %d online files left", n)
	}
	pack := filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)
	a, have, err := loadArchive(pack)
	if err != nil || !have {
		t.Fatalf("archive: %v", err)
	}
	if len(a.Segments) != 2 {
		t.Fatalf("segments in header: %d, want 2 (roll bound forced a split)", len(a.Segments))
	}
	for _, seg := range a.Segments {
		if seg.Scope != segScopeIssue || seg.SHA256 == "" || seg.Original == 0 || seg.Compressed == 0 || seg.Compressed >= seg.Original {
			t.Fatalf("segment metadata incomplete: %+v", seg)
		}
		if len(seg.IDs) != 1 {
			t.Fatalf("segment range: %v", seg.IDs)
		}
		if _, err := os.Stat(filepath.Join(s.segDir("demo", "opaque"), seg.File)); err != nil {
			t.Fatalf("segment file missing: %v", err)
		}
	}
	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range logs {
		got[e.Kind+"/"+e.To] = e.Text
	}
	if got["model_out/1/1"] != big1 || got["model_out/2/2"] != big2 {
		t.Fatalf("reattached bodies not byte-identical: lens %d %d", len(got["model_out/1/1"]), len(got["model_out/2/2"]))
	}
	if got["done/"] != "small stays inline" {
		t.Fatalf("inline body lost: %q", got["done/"])
	}
	// Permanent retention: a further 180 days delete nothing.
	s.now = func() time.Time { return base.Add(211 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	logs, err = s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range logs {
		if e.Kind == "model_out" && e.To == "1/1" && e.Text != big1 {
			t.Fatalf("day 211 lost the original: %d bytes", len(e.Text))
		}
	}
	// A replay of the authored event still dedupes after the body moved.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "b1", Agent: "w", Role: "worker", Kind: "model_out", To: "1/1", Text: big1, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatalf("segmented replay not a dedupe: %v", err)
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "b1", Agent: "w", Role: "worker", Kind: "model_out", To: "1/1", Text: big1 + "x", Session: p.RunSession(j.Claim)}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("segmented same-ID conflict not reported: %v", err)
	}
}

// A corrupt or missing segment is a loud error: the query fails naming
// the damage, the sweep keeps every source, and the status reads
// corrupt — never silent truncation or a fabricated empty body.
func TestSegmentCorruptFailsLoud(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	big, _ := segTestBody(t, int(segBodyMin)+1024)
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "b1", Agent: "w", Role: "worker", Kind: "model_out", To: "1/1", Text: big, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	segs, err := filepath.Glob(filepath.Join(s.segDir("demo", "opaque"), "seg-*.json.zst"))
	if err != nil || len(segs) != 1 {
		t.Fatalf("segments on disk: %v %d", err, len(segs))
	}
	raw, err := os.ReadFile(segs[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(segs[0], raw[:len(raw)-8], 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile)); err == nil {
		t.Fatal("truncated segment not refused")
	}
	if _, err := s.Logs(t.Context(), "demo", "opaque"); err == nil || !strings.Contains(err.Error(), "损坏") {
		t.Fatalf("corrupt segment query not a loud error: %v", err)
	}
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "corrupt" {
		t.Fatalf("corrupt segment status: %+v", st)
	}
	// The sweep conservatively keeps any new source. The increment is
	// written directly: a Log replay against a corrupt archive correctly
	// refuses to answer.
	late := p.Event{ID: hash(j.Claim, "e2"), Agent: "w", Role: "worker", Kind: "done", Text: "late result", Commits: []string{seed.head}, Project: "demo", Issue: "opaque", Time: s.now().UTC().Format(time.RFC3339Nano)}
	writeOnline(t, s, "demo", "opaque", late)
	s.sweepIssueArchives(context.Background())
	if n := onlineEventCount(t, s, "demo", "opaque"); n != 1 {
		t.Fatalf("corrupt segment sweep deleted a source: %d", n)
	}
	// A missing segment file fails the same way.
	os.Remove(segs[0])
	if _, err := s.Logs(t.Context(), "demo", "opaque"); err == nil {
		t.Fatal("missing segment not refused")
	}
}

// A re-delivered issue opens a new cycle: the new cycle's bodies join
// the segment store, the old records stay byte-identical queryable, and
// a legacy archive written without segments reads beside a new one.
func TestSegmentReopenAndLegacyMix(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	logEvent(t, s, j.Claim, "e1", "done", "first cycle", seed.head)
	base := s.now()
	s.now = func() time.Time { return base.Add(31 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	a, _, err := loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || len(a.Segments) != 0 {
		t.Fatalf("legacy-shaped archive gained segments: %d %v", len(a.Segments), err)
	}

	// A new cycle with a segment-sized body joins the same record.
	s.markIssueEnd("demo", "opaque", base.Add(40*24*time.Hour))
	big, _ := segTestBody(t, int(segBodyMin)+2048)
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "b2", Agent: "w", Role: "worker", Kind: "model_out", To: "1/1", Text: big, Session: p.RunSession(j.Claim)}); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return base.Add(71 * 24 * time.Hour) }
	s.sweepIssueArchives(context.Background())
	a, _, err = loadArchive(filepath.Join(s.iaDir("demo", "opaque"), issueArchiveFile))
	if err != nil || len(a.Segments) != 1 {
		t.Fatalf("new cycle segment: %d %v", len(a.Segments), err)
	}
	logs, err := s.Logs(t.Context(), "demo", "opaque")
	if err != nil {
		t.Fatal(err)
	}
	seenOld, seenNew := false, false
	for _, e := range logs {
		if e.Kind == "done" && e.Text == "first cycle" {
			seenOld = true
		}
		if e.Kind == "model_out" && e.Text == big {
			seenNew = true
		}
	}
	if !seenOld || !seenNew {
		t.Fatalf("mixed read lost a record: old=%v new=%v", seenOld, seenNew)
	}
}
