package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The Missing copy of a pending evidence item carries the actual archive
// check failure — bounded, redacted to a single line and keeping the
// identifying digest and anchor — while the recorded approval's Note and
// Key stay byte-for-byte unchanged. Covers a journal summary whose original
// is missing and one whose original segment is damaged.
func TestRecoveryMissingNoteCarriesActualGap(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"summary original missing", "summary original corrupted"} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			i := f.issues[0]
			const staticNote = "approval-time static note"
			j, r := ready(t, s)
			rec := recordApproval(t, s, j, r, fullBasis(j, []p.EvidenceItem{
				{Kind: p.EvidenceKindReview, Note: staticNote},
			}))
			r.Review = rec
			r.Evidence = "candidate, changed files and check results"

			before, err := readDecision(ctx, pr, i.ID)
			if err != nil {
				t.Fatal(err)
			}
			roundsBefore, err := json.Marshal(before.Rounds)
			if err != nil {
				t.Fatal(err)
			}
			orig := before.Rounds[len(before.Rounds)-1].Basis.Pending[0]

			outDigest := digest64(t, "review-model-out")
			originalDir := filepath.Join(s.artifactDir(pr.Name, i.ID), p.OriginalsRoot, outDigest)
			switch name {
			case "summary original missing":
				if err := os.RemoveAll(originalDir); err != nil {
					t.Fatal(err)
				}
			case "summary original corrupted":
				if err := os.Truncate(filepath.Join(originalDir, p.OriginalSegmentFile(0)), 3); err != nil {
					t.Fatal(err)
				}
			}
			s.now = func() time.Time { return time.Now().Add(time.Hour) }
			next, err := s.Claim(ctx)
			if err != nil || next.Claim == "" {
				t.Fatal("reclaim", err)
			}
			if next.Recovery == nil || len(next.Recovery.Missing) != 1 {
				t.Fatalf("missing evidence not offered: %+v", next.Recovery)
			}
			if err := next.Recovery.Valid(); err != nil {
				t.Fatalf("recovery block invalid: %v", err)
			}
			missing := next.Recovery.Missing[0]
			if missing.Key() != orig.Key() {
				t.Fatalf("missing copy changed the evidence key: got %q want %q", missing.Key(), orig.Key())
			}
			if missing.Event != orig.Event || missing.Kind != orig.Kind || missing.Digest != orig.Digest {
				t.Fatalf("missing copy changed identifying fields: got %+v want %+v", missing, orig)
			}
			if missing.Note == staticNote || !strings.Contains(missing.Note, shortDigest(outDigest)) ||
				!strings.Contains(missing.Note, shortDigest(orig.Event)) {
				t.Fatalf("missing note lost the actual gap or identifiers: %q", missing.Note)
			}
			switch name {
			case "summary original missing":
				if !strings.Contains(missing.Note, "not archived") {
					t.Fatalf("missing note does not state the original is not archived: %q", missing.Note)
				}
			case "summary original corrupted":
				if !strings.Contains(missing.Note, "segment 0") || !strings.Contains(missing.Note, "stored bytes") {
					t.Fatalf("missing note does not state the damaged segment: %q", missing.Note)
				}
			}
			if strings.ContainsAny(missing.Note, "\n\r\x00") || len([]rune(missing.Note)) > 400 {
				t.Fatalf("missing note is not a bounded single line: %q", missing.Note)
			}

			after, err := readDecision(ctx, pr, i.ID)
			if err != nil {
				t.Fatal(err)
			}
			roundsAfter, err := json.Marshal(after.Rounds)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(roundsBefore, roundsAfter) {
				t.Fatalf("recorded approval changed:\nbefore %s\nafter  %s", roundsBefore, roundsAfter)
			}
			if got := after.Rounds[len(after.Rounds)-1].Basis.Pending[0]; got.Note != staticNote || got.Key() != orig.Key() {
				t.Fatalf("recorded pending entry changed: %+v", got)
			}
		})
	}
}
