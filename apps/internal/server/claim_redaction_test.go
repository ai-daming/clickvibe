package server

import "testing"

// TestRedactClaimKeysBoundaries covers the claim key redaction boundary
// (issue #1128): a standalone 48-hex claim key is fully redacted — including
// several adjacent keys separated by a delimiter — while longer hex runs
// such as a 64-hex SHA-256 digest stay intact.
func TestRedactClaimKeysBoundaries(t *testing.T) {
	const key48 = "0123456789abcdef0123456789abcdef0123456789abcdef"
	const sha256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"no hex", "平台等待失败", "平台等待失败"},
		{"short hex stays", "claim=deadbeef", "claim=deadbeef"},
		{"standalone key redacted", key48, "[redacted]"},
		{"embedded key redacted", "lease " + key48 + " expired", "lease [redacted] expired"},
		{"sha256 stays intact", sha256, sha256},
		{"sha256 with prefix stays", "digest=" + sha256, "digest=" + sha256},
		{"65-hex stays", sha256 + "a", sha256 + "a"},
		{"two adjacent keys both redacted", key48 + ":" + key48, "[redacted]:[redacted]"},
		{"two adjacent keys underscore delimiter", key48 + "_" + key48, "[redacted]_[redacted]"},
		{"three adjacent keys", key48 + "," + key48 + "," + key48, "[redacted],[redacted],[redacted]"},
		{"mixed key and sha256", key48 + " " + sha256, "[redacted] " + sha256},
		{"key inside sha256 untouched", key48 + sha256[len(key48):], sha256},
		{"49-hex stays", key48 + "0", key48 + "0"},
		{"47-hex stays", key48[:47], key48[:47]},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactClaimKeys(tc.in); got != tc.want {
				t.Fatalf("redactClaimKeys(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestContainsClaimKeyBoundaries mirrors the redaction boundary for the
// guard paths that refuse claim-key-shaped values instead of echoing them.
func TestContainsClaimKeyBoundaries(t *testing.T) {
	key := "0123456789abcdef0123456789abcdef0123456789abcdef"
	sha256 := key + "0123456789abcdef"

	tests := []struct {
		in   string
		want bool
	}{
		{"", false},
		{"deadbeef", false},
		{key, true},
		{"claim=" + key, true},
		{key + ":" + key, true},
		{sha256, false},
		{"digest=" + sha256, false},
		{key + "0", false},
		{key[:47], false},
	}
	for _, tc := range tests {
		if got := containsClaimKey(tc.in); got != tc.want {
			t.Fatalf("containsClaimKey(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
