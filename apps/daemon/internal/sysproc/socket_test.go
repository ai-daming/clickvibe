//go:build linux || darwin

package sysproc

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// shortRoot keeps the normal (non-fallback) socket path branch reachable
// whatever TMPDIR is: agents run with managed task temp dirs long enough
// that a socket under them needs the fallback, and on darwin the default
// temp dir is already long. /tmp is the short root the product fallback
// itself uses.
func shortRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "cvsock")
	if err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return root
}

// fallbackRoot is the shared per-UID fallback socket root. Overlapping
// test binaries may host live worker sockets under sibling buckets of
// this root, so tests must never remove the root itself.
func fallbackRoot() string {
	return filepath.Join("/tmp", fmt.Sprintf("clickvibe-%d", os.Getuid()))
}

// fallbackSocketPath resolves the fallback socket path for a unique
// runtimeDir made from t.TempDir and immediately registers bucket-only
// cleanup: it verifies the path's parent-of-bucket is exactly the
// shared per-UID fallback root, then takes ownership of that single
// bucket, reporting any cleanup error. The shared root and every
// sibling bucket (potentially serving a live socket for another
// concurrently running test binary) are left untouched.
func fallbackSocketPath(t *testing.T, runtimeDir string) string {
	t.Helper()
	path, err := SocketPath(runtimeDir, "shims", "task-789")
	if err != nil {
		t.Fatalf("SocketPath fallback: %v", err)
	}
	root := fallbackRoot()
	if got := filepath.Dir(filepath.Dir(path)); got != root {
		t.Fatalf("fallback bucket parent = %s, want exactly %s", got, root)
	}
	bucket := filepath.Dir(path)
	t.Cleanup(func() {
		if err := os.RemoveAll(bucket); err != nil {
			t.Errorf("remove owned fallback bucket %s: %v", bucket, err)
		}
	})
	return path
}

func TestSocketPathShortAndDeterministic(t *testing.T) {
	root := shortRoot(t)
	first, err := SocketPath(root, "shims", "task-123")
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}
	if len(first) > socketPathLimit {
		t.Fatalf("path %q exceeds limit %d", first, socketPathLimit)
	}
	if !strings.HasSuffix(first, filepath.Join("shims", socketName("task-123"))) {
		t.Fatalf("path %q lacks namespace dir and hashed file name", first)
	}
	// Same inputs, same path.
	again, err := SocketPath(root, "shims", "task-123")
	if err != nil || again != first {
		t.Fatalf("SocketPath not deterministic: %q vs %q (%v)", first, again, err)
	}
	// Different ids land on different files.
	other, err := SocketPath(root, "shims", "task-456")
	if err != nil || other == first {
		t.Fatalf("different id must not reuse path: %q vs %q (%v)", first, other, err)
	}
	// Same id in another namespace lands elsewhere.
	otherNS, err := SocketPath(root, "w", "task-123")
	if err != nil || otherNS == first {
		t.Fatalf("different namespace must not reuse path: %q vs %q (%v)", first, otherNS, err)
	}
	// Namespace dir is a private 0700 directory owned by this user.
	nsDir := filepath.Dir(first)
	info, err := os.Lstat(nsDir)
	if err != nil {
		t.Fatalf("lstat ns dir: %v", err)
	}
	if !info.Mode().IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("ns dir mode = %v, want dir 0700", info.Mode())
	}
}

func TestSocketPathTooLongFallsBack(t *testing.T) {
	root := fallbackRoot()
	// A distinct temp runtimeDir owned by this parent fixture yields the
	// sibling bucket; bind a live socket there like an overlapping test
	// binary's worker control socket would. Its cleanup stays with the
	// parent so it outlives the child subtest below.
	sibling := fallbackSocketPath(t, filepath.Join(t.TempDir(), strings.Repeat("e", 120)))
	listener, err := ListenUnix(sibling)
	if err != nil {
		t.Fatalf("listen live sibling socket: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	var first string
	t.Run("first path lives in an owned fallback bucket", func(t *testing.T) {
		long := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
		first = fallbackSocketPath(t, long)
		if len(first) > socketPathLimit {
			t.Fatalf("fallback path %q exceeds limit %d", first, socketPathLimit)
		}
		// Deterministic short fallback for the same absolute runtime dir.
		again, err := SocketPath(long, "shims", "task-789")
		if err != nil || again != first {
			t.Fatalf("fallback not deterministic: %q vs %q (%v)", first, again, err)
		}
		// A different runtime dir must not collide.
		if sibling == first {
			t.Fatal("different runtime dir must not reuse fallback path")
		}
		// Both the bucket and the shared root stay private to this user.
		for _, dir := range []string{filepath.Dir(first), filepath.Dir(filepath.Dir(first))} {
			info, err := os.Lstat(dir)
			if err != nil {
				t.Fatalf("lstat %s: %v", dir, err)
			}
			if !info.Mode().IsDir() || info.Mode().Perm() != 0700 {
				t.Fatalf("%s mode = %v, want dir 0700", dir, info.Mode())
			}
		}
	})

	// The child's cleanup has run: its own bucket is gone while the
	// shared root and the live sibling socket survive untouched.
	firstBucket := filepath.Dir(first)
	if _, err := os.Lstat(firstBucket); !os.IsNotExist(err) {
		t.Fatalf("first bucket still present after child cleanup: %v", err)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		t.Fatalf("shared fallback root must survive the child cleanup: %v", err)
	}
	conn, err := net.Dial("unix", sibling)
	if err != nil {
		t.Fatalf("live sibling socket no longer dialable after child cleanup: %v", err)
	}
	_ = conn.Close()
}

func TestSocketPathRejectsUnsafeDirectories(t *testing.T) {
	root := shortRoot(t)
	// Namespace entry that is a symlink.
	symlinkTarget := shortRoot(t)
	link := filepath.Join(root, "shims")
	if err := os.Symlink(symlinkTarget, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := SocketPath(root, "shims", "x"); err == nil {
		t.Fatal("SocketPath must reject a symlinked namespace directory")
	}
	_ = os.Remove(link)
	// Namespace entry that is a plain file.
	if err := os.WriteFile(link, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := SocketPath(root, "shims", "x"); err == nil {
		t.Fatal("SocketPath must reject a file as namespace directory")
	}
	_ = os.Remove(link)
	// World-readable namespace directory.
	if err := os.MkdirAll(link, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(link, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := SocketPath(root, "shims", "x"); err == nil {
		t.Fatal("SocketPath must reject a group/other-accessible namespace directory")
	}
	// Invalid namespace values.
	for _, ns := range []string{"", ".", "..", "a/b"} {
		if _, err := SocketPath(root, ns, "x"); err == nil {
			t.Fatalf("SocketPath must reject namespace %q", ns)
		}
	}
}

// The listener tests bind inside the runtime directory itself, the branch a
// short managed TMPDIR takes. A long TMPDIR would move every one of them
// onto the fallback root, where they still pass while the branch stops
// being covered, so the runtime root is short whatever TMPDIR is.
func TestListenUnixPrivateSocket(t *testing.T) {
	root := shortRoot(t)
	path, err := SocketPath(root, "shims", "sock-1")
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}
	if !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		t.Fatalf("socket %q left its runtime root for the fallback", path)
	}
	listener, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer listener.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("node is not a socket: %v", info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("socket mode = %v, want 0600", perm)
	}
	// A client can connect and the listener accepts.
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	conn, err := listener.AcceptUnix()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	_ = conn.Close()
}

func TestListenUnixRefusesActiveSocket(t *testing.T) {
	path, err := SocketPath(shortRoot(t), "shims", "sock-2")
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}
	listener, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer listener.Close()
	if _, err := ListenUnix(path); !errors.Is(err, ErrSocketActive) {
		t.Fatalf("second ListenUnix = %v, want ErrSocketActive", err)
	}
	// The active listener was not unlinked or disturbed.
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial after refused listen: %v", err)
	}
	_ = client.Close()
}

func TestListenUnixReclaimsStaleSocket(t *testing.T) {
	path, err := SocketPath(shortRoot(t), "shims", "sock-3")
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}
	first, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	// Keep the node on disk: like a crashed predecessor would.
	first.SetUnlinkOnClose(false)
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("stale node missing: %v", err)
	}
	second, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("rebind stale socket: %v", err)
	}
	defer second.Close()
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial rebound socket: %v", err)
	}
	_ = client.Close()
}

func TestListenUnixRefusesNonSocketNode(t *testing.T) {
	path, err := SocketPath(shortRoot(t), "shims", "sock-4")
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := ListenUnix(path); err == nil {
		t.Fatal("ListenUnix must refuse a regular file at the socket path")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("node must stay untouched: %v", err)
	}
}

func TestListenUnixEmptyPath(t *testing.T) {
	if _, err := ListenUnix(""); err == nil {
		t.Fatal("ListenUnix(\"\") must fail")
	}
}

func TestListenUnixRejectsOverlengthPath(t *testing.T) {
	if _, err := ListenUnix(filepath.Join(t.TempDir(), strings.Repeat("a", 150))); err == nil {
		t.Fatal("ListenUnix must reject an overlong socket path")
	}
}
