//go:build linux || darwin

package sysproc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ErrSocketActive reports that a Unix socket path is served by a live
// listener. ListenUnix never unlinks such a socket.
var ErrSocketActive = errors.New("unix socket already has an active listener")

// SocketPath returns the deterministic socket path for id under
// <runtimeDir>/<namespace>/ as a short stable SHA-256 derived file name
// ("<12 hex>.sock"), so no task or session id can push the path past
// the kernel's sun_path limit. The namespace directory is created with
// mode 0700 and validated: it must be a real directory (no symlink),
// owned by the current user, and closed against group and other access.
//
// If the resulting path would not fit the platform limit (103 bytes
// excluding the terminator on Darwin, 107 on Linux), a deterministic
// owner-only fallback below /tmp is used instead:
// /tmp/clickvibe-<uid>/<sha256(abs runtimeDir)[:16]>/<sha256(ns+id)[:12]>.sock.
// Both fallback directories are created and validated with the same
// ownership, type, and permission rules, so a symlinked or cross-user
// pre-existing directory is rejected instead of written into. The bucket
// records the runtime directory it serves, and creating one sweeps the
// buckets whose runtime directory is gone (see SweepSocketBuckets).
//
// The same inputs always yield the same path, on every process start,
// which is what allows a restarted daemon to re-attach to sockets
// created by its predecessor.
func SocketPath(runtimeDir, namespace, id string) (string, error) {
	if runtimeDir == "" {
		return "", errors.New("sysproc: runtime directory is required")
	}
	if namespace == "" || namespace == "." || namespace == ".." || namespace != filepath.Base(namespace) || filepath.IsAbs(namespace) {
		return "", fmt.Errorf("sysproc: invalid socket namespace %q", namespace)
	}
	if id == "" {
		return "", errors.New("sysproc: socket id is required")
	}
	absRoot, err := filepath.Abs(runtimeDir)
	if err != nil {
		return "", fmt.Errorf("sysproc: resolve runtime dir %q: %w", runtimeDir, err)
	}
	nsDir := filepath.Join(absRoot, namespace)
	candidate := filepath.Join(nsDir, socketName(id))
	if len(candidate) <= socketPathLimit {
		if err := ensurePrivateDir(nsDir); err != nil {
			return "", err
		}
		return candidate, nil
	}
	fallbackDir := filepath.Join(socketBucketRoot(), shortHash(absRoot, 16))
	if err := ensurePrivateDir(socketBucketRoot()); err != nil {
		return "", err
	}
	created, err := ensureSocketBucket(fallbackDir, absRoot)
	if err != nil {
		return "", err
	}
	path := filepath.Join(fallbackDir, socketName(namespace+"/"+id))
	if len(path) > socketPathLimit {
		return "", fmt.Errorf("sysproc: fallback socket path %q exceeds %d bytes", path, socketPathLimit)
	}
	if created {
		// A new bucket is the one moment a short-lived owner is known to be
		// starting, so the buckets earlier owners left behind go away here.
		// The sweep takes nothing from a bucket whose runtime directory exists.
		// An owner creates a bucket once, and a sweep reads and probes a
		// few dozen milliseconds' worth even among thousands, so the launch
		// that creates it pays that once. A failure is the daemon's to
		// report: it sweeps hourly.
		_, _ = SweepSocketBuckets()
	}
	return path, nil
}

// isFallbackSocket reports whether path lies in a bucket directly below
// the fallback root of the current user.
func isFallbackSocket(path string) bool {
	bucket := filepath.Dir(path)
	return filepath.Dir(bucket) == socketBucketRoot() && isBucketName(filepath.Base(bucket))
}

// ensureSocketBucket validates a fallback bucket and makes sure it names
// the runtime directory it serves, and reports whether it created the
// bucket.
func ensureSocketBucket(dir, runtimeDir string) (bool, error) {
	_, statErr := os.Lstat(dir)
	if err := ensurePrivateDir(dir); err != nil {
		return false, err
	}
	return errors.Is(statErr, fs.ErrNotExist), recordSocketBucket(dir, runtimeDir)
}

// recordSocketBucket stores the runtime directory a bucket serves. A sweep
// removes only what its own listing held, so the record is what keeps a
// bucket alive once its runtime directory has an owner again.
func recordSocketBucket(dir, runtimeDir string) error {
	record := filepath.Join(dir, socketBucketOrigin)
	if data, err := os.ReadFile(record); err == nil && string(data) == runtimeDir {
		return nil
	}
	err := os.WriteFile(record, []byte(runtimeDir), 0600)
	if errors.Is(err, fs.ErrNotExist) {
		// A sweep removed the bucket between its validation and this
		// write. It is created again, and the write tried once more.
		if err := ensurePrivateDir(dir); err != nil {
			return err
		}
		err = os.WriteFile(record, []byte(runtimeDir), 0600)
	}
	if err != nil {
		return fmt.Errorf("sysproc: record runtime dir of %s: %w", dir, err)
	}
	return nil
}

// ListenUnix binds path as a Unix domain socket with mode 0600.
//
// Concurrency contract: callers must serialize ListenUnix calls for
// the same path (the daemon holds the state-database flock and each
// shim owns its own socket path, so production callers are already
// single-owner). Within that contract, an existing node is probed once
// with a bounded, read-only dial: an active listener fails the call
// with an error wrapping ErrSocketActive and the node stays untouched,
// while a verified dead node owned by the current user is removed so a
// restarted daemon can rebind its previous address. Any other existing
// node (non-socket, foreign owner) fails the call without removal, and
// bind or chmod failures always wrap the OS cause. A fallback bucket
// that a sweep removed between SocketPath and this call is created again,
// by the rules every bucket meets, and the bind tried once more.
func ListenUnix(path string) (*net.UnixListener, error) {
	if path == "" {
		return nil, errors.New("sysproc: unix socket path is required")
	}
	if len(path) > socketPathLimit {
		return nil, fmt.Errorf("sysproc: unix socket path exceeds %d bytes: %s", socketPathLimit, path)
	}
	info, err := os.Lstat(path)
	if err == nil {
		if err := validateSocketNode(info); err != nil {
			return nil, fmt.Errorf("sysproc: unix socket %s: %w", path, err)
		}
		live, probeErr := probeSocketLive(path)
		if probeErr != nil {
			return nil, fmt.Errorf("sysproc: probe unix socket %s: %w", path, probeErr)
		}
		if live {
			return nil, fmt.Errorf("sysproc: unix socket %s: %w", path, ErrSocketActive)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("sysproc: remove stale unix socket %s: %w", path, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("sysproc: inspect unix socket %s: %w", path, err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if errors.Is(err, syscall.ENOENT) && isFallbackSocket(path) {
		// The bucket of the path is gone: a sweep removed it between
		// SocketPath handing the path out and this bind. The bucket is
		// deterministic, so it is created again, by the rules every bucket
		// meets, and bound once more. It carries no record until the next
		// SocketPath for the same runtime directory.
		if mkdirErr := ensurePrivateDir(filepath.Dir(path)); mkdirErr != nil {
			return nil, fmt.Errorf("sysproc: recreate socket bucket of %s: %w", path, mkdirErr)
		}
		listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	}
	if err != nil {
		return nil, fmt.Errorf("sysproc: bind unix socket %s: %w", path, err)
	}
	// The kernel creates the node with mode & ^umask; enforce private
	// access regardless of the daemon's umask.
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("sysproc: restrict unix socket %s: %w", path, err)
	}
	return listener, nil
}

// probeSocketLive makes one bounded idempotent read-only connection
// attempt: success means a live listener; ECONNREFUSED or a vanished
// node mean a stale socket; anything else is reported so callers fail
// closed instead of unlinking an unknown state.
func probeSocketLive(path string) (bool, error) {
	conn, err := net.DialTimeout("unix", path, 250*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return true, nil
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) {
		return false, nil
	}
	return false, err
}

func validateSocketNode(info fs.FileInfo) error {
	if info.Mode()&os.ModeSocket == 0 {
		return errors.New("path exists and is not a socket node")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return errors.New("socket node is not owned by the current user")
	}
	return nil
}

// ensurePrivateDir creates dir with 0700 when missing and rejects any
// pre-existing entry that is a symlink, not a directory, owned by
// another user, or readable/writable by group or other.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("sysproc: create %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("sysproc: inspect %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("sysproc: %s is a symlink", dir)
	}
	if !info.Mode().IsDir() {
		return fmt.Errorf("sysproc: %s is not a directory", dir)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("sysproc: %s is accessible to group or other", dir)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("sysproc: %s is not owned by the current user", dir)
	}
	return nil
}

// socketName maps an arbitrary id to a short stable file name.
func socketName(id string) string {
	return shortHash(id, 12) + ".sock"
}

func shortHash(value string, n int) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:n]
}
