//go:build windows

package team

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// makeJunction creates a mount-point reparse point at link pointing to
// target via mklink /J. Directory junctions need no administrator privilege
// and no developer mode, unlike real symlinks; link must not exist.
func makeJunction(t *testing.T, link, target string) {
	t.Helper()
	cmd := exec.Command("cmd", "/d", "/c", "mklink", "/J", link, target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s: %v: %s", link, target, err, out)
	}
}

func TestOpenReadNoFollowRegularFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "regular.txt")
	want := "payload bytes"
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openReadNoFollow(path)
	if err != nil {
		t.Fatalf("open regular file: %v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !st.Mode().IsRegular() {
		t.Fatalf("opened %s is not a regular file", path)
	}
	got := make([]byte, len(want))
	if _, err := f.Read(got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != want {
		t.Fatalf("read %q, want %q", got, want)
	}
}

func TestOpenReadNoFollowMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.txt")
	f, err := openReadNoFollow(path)
	if err == nil {
		f.Close()
		t.Fatalf("open %s succeeded, want failure", path)
	}
	if f != nil {
		t.Fatalf("open %s returned a file alongside an error", path)
	}
}

func TestOpenReadNoFollowNulPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad\x00name.txt")
	f, err := openReadNoFollow(path)
	if err == nil {
		f.Close()
		t.Fatalf("open path with NUL %q succeeded, want failure", path)
	}
	if f != nil {
		t.Fatalf("open path with NUL %q returned a file alongside an error", path)
	}
}

func TestOpenReadNoFollowRejectsReparsePoint(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link.d")
	target := filepath.Join(dir, "target.d")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	want := "junction payload"
	payload := filepath.Join(target, "payload.txt")
	if err := os.WriteFile(payload, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	makeJunction(t, link, target)

	assertTarget := func() {
		t.Helper()
		// Sanity check without traversing the junction: verify it really points
		// at the target and read the payload from the target itself.
		dest, err := os.Readlink(link)
		if err != nil {
			t.Fatalf("readlink junction: %v", err)
		}
		if !strings.EqualFold(filepath.Clean(dest), filepath.Clean(target)) {
			t.Fatalf("junction points to %q, want %q", dest, target)
		}
		got, err := os.ReadFile(payload)
		if err != nil {
			t.Fatalf("read payload in target: %v", err)
		}
		if string(got) != want {
			t.Fatalf("payload through junction is %q, want %q", got, want)
		}
	}

	assertTarget()

	f, err := openReadNoFollow(link)
	if err == nil {
		f.Close()
		t.Fatalf("open reparse point %s succeeded, want rejection", link)
	}
	if f != nil {
		t.Fatalf("open reparse point %s returned a file alongside an error", link)
	}
	if !strings.Contains(err.Error(), "reparse point") {
		t.Fatalf("error %v does not mention the reparse point rejection", err)
	}
	assertTarget()
}
