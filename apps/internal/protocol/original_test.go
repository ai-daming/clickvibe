package protocol

import "testing"

func TestOriginalManifestValid(t *testing.T) {
	ok := OriginalManifest{
		Version: 1, Digest: digest64("ab"), Size: 5,
		Segments: []OriginalSegment{{Index: 0, Offset: 0, Size: 5, Digest: digest64("cd")}},
	}
	if err := ok.Valid(); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	bad := []OriginalManifest{
		{Version: 2},
		{Version: 1, Digest: "SHORT", Size: 0},
		{Version: 1, Digest: digest64("ab"), Size: 5, Segments: []OriginalSegment{{Index: 1, Offset: 0, Size: 5, Digest: digest64("cd")}}},
		{Version: 1, Digest: digest64("ab"), Size: 5, Segments: []OriginalSegment{{Index: 0, Offset: 1, Size: 5, Digest: digest64("cd")}}},
		{Version: 1, Digest: digest64("ab"), Size: 5, Segments: []OriginalSegment{{Index: 0, Offset: 0, Size: 4, Digest: digest64("cd")}}},
	}
	for i, m := range bad {
		if err := m.Valid(); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
}

func TestOriginalRelDigest(t *testing.T) {
	d := digest64("ef")
	if got, ok := OriginalRelDigest("originals/" + d); !ok || got != d {
		t.Fatalf("roundtrip: %q %v", got, ok)
	}
	for _, p := range []string{"originals", "originals/short", "other/" + d, "originals/../" + d, ""} {
		if _, ok := OriginalRelDigest(p); ok {
			t.Fatalf("accepted %q", p)
		}
	}
	if OriginalRel(d) != "originals/"+d {
		t.Fatal("rel mismatch")
	}
	if OriginalSegmentFile(7) != "seg-000007" {
		t.Fatal("segment file name mismatch")
	}
}

func digest64(seed string) string {
	h := ""
	for len(h) < 64 {
		h += seed
	}
	return h[:64]
}
