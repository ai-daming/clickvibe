package runner

import (
	"strings"
	"testing"
)

func TestIssueReviewDigest(t *testing.T) {
	acBody := "## Summary\n\nFix the thing.\n\n## Acceptance Criteria\n\n- [ ] One\n- [ ] Two\n"
	ticked := "## Summary\n\nFix the thing.\n\n## Acceptance Criteria\n\n- [x] One\n- [X] Two\n"
	noAC := "## Requirements\n\n- [x] strict\n"
	spaceTicked := "## Summary\n\nFix the thing.\n\n## Acceptance Criteria\n\n- [ ] One\n- [ ] Two\n\n"

	cases := []struct {
		name  string
		a, b  string
		equal bool
	}{
		{"identical bodies", acBody, acBody, true},
		{"checkbox status tick under AC heading", acBody, ticked, true},
		{"edge whitespace only", acBody, spaceTicked, true},
		{"CRLF canonicalization", acBody, strings.ReplaceAll(acBody, "\n", "\r\n"), true},
		{"checkbox outside AC heading is not normalized", noAC, "## Requirements\n\n- [ ] strict\n", false},
		{"AC heading text change", acBody, strings.Replace(acBody, "Acceptance Criteria", "Goals", 1), false},
		{"content change under AC heading", acBody, strings.Replace(acBody, "One", "Won", 1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			da, db := issueReviewDigest(tc.a), issueReviewDigest(tc.b)
			if tc.equal && da != db {
				t.Fatalf("digest(%q) = %s != digest(%q) = %s", tc.a, da, tc.b, db)
			}
			if !tc.equal && da == db {
				t.Fatalf("digest(%q) unexpectedly equals digest(%q)", tc.a, tc.b)
			}
		})
	}
	// Bodies without a recognizable AC heading hash the exact canonical body.
	if issueReviewDigest(noAC) != issueReviewDigest(strings.ReplaceAll(noAC, "\n", "\r\n")) {
		t.Fatal("CRLF canonicalization must still apply without an AC heading")
	}
}
