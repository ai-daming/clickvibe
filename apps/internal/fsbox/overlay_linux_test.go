//go:build linux

package fsbox

import (
	"os"
	"path/filepath"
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

// TestArgvHomeOverlayBelowTaskTmp is the regression shape of the managed
// project HOME (#1217): the overlay destination sits strictly inside the
// standard task-private /tmp, and its parent is the attempt's verified
// writable scratch. The destination must pass validation and mount after
// the standard /tmp tmpfs and the writable scratch bind.
func TestArgvHomeOverlayBelowTaskTmp(t *testing.T) {
	worktree, lower, upper, work := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	scratch, err := os.MkdirTemp("/tmp", "cv-home-overlay-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(scratch) })
	box := filepath.Join(scratch, "home")
	if err := os.Mkdir(box, 0o700); err != nil {
		t.Fatal(err)
	}
	overlay := Overlay{Lower: lower, Upper: upper, Work: work, Box: box}
	argv, err := Argv([]string{"sh"}, Spec{Dir: worktree, Overlay: &overlay, Writable: []string{scratch}})
	if err != nil {
		t.Fatalf("HOME overlay strictly inside the task-private /tmp was rejected: %v", err)
	}
	tmpfs, bind, mount := -1, slices.Index(argv, "--bind"), slices.Index(argv, "--overlay-src")
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "--tmpfs" && argv[i+1] == "/tmp" {
			tmpfs = i
			break
		}
	}
	if tmpfs < 0 || bind <= tmpfs || mount <= bind {
		t.Fatalf("overlay mount order: /tmp tmpfs at %d, writable bind at %d, overlay at %d: %q", tmpfs, bind, mount, argv)
	}
}

// TestValidateOverlayDestinationMountOverlaps pins the destination checks
// that stay in force around the task-private /tmp carve-out: /tmp itself is
// rejected, and a caller-granted tmpfs rejects the overlay in both
// directions — a destination below the extra tmpfs and an extra tmpfs below
// the destination.
func TestValidateOverlayDestinationMountOverlaps(t *testing.T) {
	o := Overlay{Lower: t.TempDir(), Upper: t.TempDir(), Work: t.TempDir()}
	cases := []struct {
		name  string
		box   string
		tmpfs string
		want  string
	}{
		{name: "destination is /tmp", box: "/tmp", want: "invalid destination"},
		{name: "destination below caller tmpfs", box: "/tmp/cv-scratch/home", tmpfs: "/tmp/cv-scratch", want: "destination overlaps a sandbox mount"},
		{name: "caller tmpfs below destination", box: "/tmp/cv-home", tmpfs: "/tmp/cv-home/cache", want: "destination overlaps a sandbox mount"},
	}
	for _, tc := range cases {
		l := layout{tmpfs: []string{"/tmp"}}
		if tc.tmpfs != "" {
			l.tmpfs = append(l.tmpfs, tc.tmpfs)
		}
		o.Box = tc.box
		if err := validateOverlay(o, l); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: overlay destination %q: got %v, want %q", tc.name, tc.box, err, tc.want)
		}
	}
}
