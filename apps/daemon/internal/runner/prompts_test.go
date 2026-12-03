package runner

import (
	"strings"
	"testing"
)

func TestSafeAttentionReportPreservesFullContentAndStripsControlChars(t *testing.T) {
	tail := "FINAL_ACTIONABLE_REASON"
	long := "  " + strings.Repeat("证据", 1500) + "\x00\x07\n\t" + tail + "  " // > 3000 runes

	got := safeAttentionReport(long)
	if strings.ContainsAny(got, "\x00\x07") {
		t.Fatalf("control chars were not stripped: %q", got)
	}
	if !strings.HasSuffix(got, "\n\t"+tail) {
		t.Fatalf("long attention report was truncated or malformed; tail=%q", got[len(got)-40:])
	}
}
