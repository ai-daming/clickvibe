package runlog

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestWorkerEvidenceFoldsEscapedLinesAndBoundsUnicode pins the summarized
// evidence contract the exact-run handoff relies on: escaped line breaks are
// folded to one line, oversized unicode messages are truncated on rune
// boundaries, and ordinary output stays filtered out of the bounded page.
func TestWorkerEvidenceFoldsEscapedLinesAndBoundsUnicode(t *testing.T) {
	root := t.TempDir()
	const secret = "ghp_fixtureSecretToken123456789"
	run := writeRun(t, root,
		`{"type":"error","detail":"backend broke\nBearer `+secret+` mid line"}`+"\n",
		`{"type":"stderr","detail":"长"}`+"\n",
		`{"type":"stderr","detail":"`+strings.Repeat("結果", 600)+`"}`+"\n",
	)
	page, err := WorkerEvidence(t.Context(), root, run, 10, []string{"error", "stderr"})
	if err != nil {
		t.Fatal(err)
	}
	if !containsAllLines(page.Lines, "backend broke Bearer", "mid line") {
		t.Fatalf("error evidence lost its folded cause: %+v", page.Lines)
	}
	for _, line := range page.Lines {
		if strings.ContainsAny(line, "\n\r") {
			t.Fatalf("summarized evidence kept a line separator: %q", line)
		}
		if !utf8.ValidString(line) {
			t.Fatal("summarized evidence split a UTF-8 sequence")
		}
	}
	joined := strings.Join(page.Lines, "\n") + page.Notice
	if len(joined) > WorkerOutputBytes {
		t.Fatalf("evidence page exceeded the %d-byte budget with %d bytes", WorkerOutputBytes, len(joined))
	}
	// Raw mode hands the worker's own log back verbatim, including secrets and
	// original bytes, so the summarized fold never destroys the only copy.
	raw, notice, err := WorkerRawChunk(root, run, 0)
	if err != nil || notice != "" {
		t.Fatalf("raw chunk = %q (%q, %v)", raw, notice, err)
	}
	if !strings.Contains(raw, secret) || !strings.Contains(raw, strings.Repeat("結果", 600)) {
		t.Fatalf("raw chunk lost verbatim source bytes")
	}
	if _, err := WorkerEvidence(t.Context(), root, run, 10, []string{"unknown"}); err == nil {
		t.Fatal("unknown evidence type was accepted")
	}
}

func containsAllLines(lines []string, wants ...string) bool {
	joined := strings.Join(lines, "\n")
	for _, want := range wants {
		if !strings.Contains(joined, want) {
			return false
		}
	}
	return true
}
