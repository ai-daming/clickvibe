package github

import (
	"fmt"
	"strings"
	"testing"
)

const (
	// auditFixtureTask is inside every grammar boundary of the canonical
	// audit marker: the parity pin below exercises the exact shapes the
	// audit package's MarkerLine renderer produces for all three event
	// kinds (see the grammar ownership note in audit_markers.go).
	auditFixtureTask  = "t-454"
	auditFixtureActor = "daemon-actor"
)

// auditReviewMarker is the canonical review-milestone marker line every
// lookup fixture matches on.
var auditReviewMarker = auditMarkerLine("review", "review/run=7")

// auditMarkerLine renders one canonical audit marker line of the given kind.
func auditMarkerLine(kind, key string) string {
	return fmt.Sprintf("<!-- clickvibe:audit task=%s kind=%s key=%s -->", auditFixtureTask, kind, key)
}

// assertAuditMarkerNeverLeaked keeps lookup diagnostics free of the marker
// text and its grammar fragments.
func assertAuditMarkerNeverLeaked(t *testing.T, message string) {
	t.Helper()
	for _, fragment := range []string{auditReviewMarker, auditFixtureTask, "clickvibe:audit", "review/run=7"} {
		if strings.Contains(message, fragment) {
			t.Fatalf("failure diagnostic exposed audit marker material %q: %q", fragment, message)
		}
	}
}

func TestCanonicalAuditMarkerAcceptsEveryRenderedShape(t *testing.T) {
	longTask := strings.Repeat("a", 64)
	for _, marker := range []string{
		auditMarkerLine("review", "review/run=7"),
		auditMarkerLine("review", "review/run=1"),
		auditMarkerLine("review", "review/run=987654321"),
		auditMarkerLine("reconcile", "reconcile/rev=3"),
		auditMarkerLine("merged", "merge/pr=17:head="+reviewTestHead),
		auditMarkerLine("merged", "merge/pr=17:head=unknown"),
		auditMarkerLine("merged", "merge/pr=1:head="+strings.Repeat("0", 40)),
		fmt.Sprintf("<!-- clickvibe:audit task=%s kind=review key=review/run=7 -->", longTask),
		"  " + auditMarkerLine("review", "review/run=7") + "\t",
	} {
		if canonical, ok := canonicalAuditMarker(marker); !ok || canonical != strings.TrimSpace(marker) {
			t.Fatalf("canonicalAuditMarker(%q) = %q, %v; want accepted", marker, canonical, ok)
		}
	}
}

func TestCanonicalAuditMarkerRejectsNonCanonicalShapes(t *testing.T) {
	for _, tc := range []struct {
		name, marker string
	}{
		{"empty", ""},
		{"bare key without wrapper", "review/run=7"},
		{"comment prefix without space", "<!--clickvibe:audit task=t kind=review key=review/run=7 -->"},
		{"wrong prefix word", "<!-- clickvibe:auditx task=t kind=review key=review/run=7 -->"},
		{"missing space before arrow", "<!-- clickvibe:audit task=t kind=review key=review/run=7-->"},
		{"extra space before arrow", "<!-- clickvibe:audit task=t kind=review key=review/run=7  -->"},
		{"trailing text after arrow", auditMarkerLine("review", "review/run=7") + " text"},
		{"leading text", "text " + auditMarkerLine("review", "review/run=7")},
		{"zero run", auditMarkerLine("review", "review/run=0")},
		{"leading zero run", auditMarkerLine("review", "review/run=07")},
		{"negative run", auditMarkerLine("review", "review/run=-7")},
		{"unknown kind", auditMarkerLine("unknown", "review/run=7")},
		{"kind with suffix", auditMarkerLine("reviews", "review/run=7")},
		{"wrong key prefix for kind", auditMarkerLine("review", "reconcile/rev=7")},
		{"merge key on review kind", auditMarkerLine("review", "merge/pr=17:head="+reviewTestHead)},
		{"review key on merged kind", auditMarkerLine("merged", "review/run=7")},
		{"uppercase commit head", auditMarkerLine("merged", "merge/pr=17:head="+strings.ToUpper(reviewTestHead))},
		{"short commit head", auditMarkerLine("merged", "merge/pr=17:head="+reviewTestHead[:39])},
		{"pr zero", auditMarkerLine("merged", "merge/pr=0:head="+reviewTestHead)},
		{"empty task", "<!-- clickvibe:audit task= kind=review key=review/run=7 -->"},
		{"task over 64 runes", "<!-- clickvibe:audit task=" + strings.Repeat("a", 65) + " kind=review key=review/run=7 -->"},
		{"task with invalid rune", "<!-- clickvibe:audit task=t! kind=review key=review/run=7 -->"},
		{"marker split across lines", auditMarkerLine("review", "review/run=7")[:20] + "\n" + auditMarkerLine("review", "review/run=7")[20:]},
		{"control rune inside task", "<!-- clickvibe:audit task=t\t454 kind=review key=review/run=7 -->"},
		{"non-utf8 rune inside key", "<!-- clickvibe:audit task=t kind=review key=review/run=7\xff -->"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if canonical, ok := canonicalAuditMarker(tc.marker); ok {
				t.Fatalf("canonicalAuditMarker(%q) = %q, want rejected", tc.marker, canonical)
			}
		})
	}
}

func TestBodyHasAuditMarkerLineMatchesOnlyStandaloneLines(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"publisher trailing line", "milestone prose\n\n" + auditReviewMarker + "\n", true},
		{"marker only", auditReviewMarker, true},
		{"marker then trailing newline", auditReviewMarker + "\n", true},
		{"standalone middle line", "intro\n" + auditReviewMarker + "\noutro", true},
		{"whitespace-padded line", "intro\n  " + auditReviewMarker + "  \noutro", true},
		{"embedded in a longer line", "text " + auditReviewMarker + " more", false},
		{"prefix glued", "text" + auditReviewMarker, false},
		{"suffix glued", auditReviewMarker + "text", false},
		{"missing space before arrow", strings.Replace(auditReviewMarker, " -->", "-->", 1), false},
		{"different task", "<!-- clickvibe:audit task=other kind=review key=review/run=7 -->", false},
		{"different run", auditMarkerLine("review", "review/run=8"), false},
		{"marker in the middle of a line", auditReviewMarker[:10] + "x" + auditReviewMarker[10:], false},
		{"empty body", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := bodyHasAuditMarkerLine(tc.body, auditReviewMarker); got != tc.want {
				t.Fatalf("bodyHasAuditMarkerLine = %v, want %v", got, tc.want)
			}
		})
	}
}
