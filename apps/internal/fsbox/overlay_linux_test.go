//go:build linux

package fsbox

import (
	"slices"
	"strings"
	"testing"
)

func TestArgvHomeOverlay(t *testing.T) {
	worktree := t.TempDir()
	overlay := Overlay{Lower: t.TempDir(), Upper: t.TempDir(), Work: t.TempDir(), Box: "/home/member"}
	argv, err := Argv([]string{"sh"}, Spec{Dir: worktree, Overlay: &overlay})
	if err != nil {
		t.Fatal(err)
	}
	mount := slices.Index(argv, "--overlay-src")
	remount := slices.Index(argv, "--remount-ro")
	if mount < 0 || mount+6 > remount || !slices.Equal(argv[mount:mount+6], []string{"--overlay-src", overlay.Lower, "--overlay", overlay.Upper, overlay.Work, overlay.Box}) {
		t.Fatalf("overlay is missing or out of mount order: %q", argv)
	}
	for _, source := range []string{overlay.Lower, overlay.Upper, overlay.Work} {
		_, err := Argv([]string{"sh"}, Spec{Dir: worktree, Overlay: &overlay, Writable: []string{source}})
		if err == nil || !strings.Contains(err.Error(), "source overlaps a bind grant") {
			t.Errorf("overlay source was independently granted: %v", err)
		}
	}
}
