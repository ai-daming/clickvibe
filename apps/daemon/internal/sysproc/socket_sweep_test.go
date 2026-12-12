//go:build linux || darwin

package sysproc

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// deadSocketNode leaves a socket node nobody serves, the way a process
// that died without closing its listener does.
func deadSocketNode(t *testing.T, path string) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		t.Fatalf("bind dead socket node: %v", err)
	}
}

// plantBucket builds one fallback bucket below root, named after runtimeDir
// the way SocketPath names it. An empty runtimeDir leaves the bucket
// unrecorded. The bucket and every node in it are aged by idle, and the
// time the sweep should see is returned, so the idle time holds exactly
// however long the test takes.
func plantBucket(t *testing.T, root, runtimeDir string, deadSockets int, idle time.Duration) (string, time.Time) {
	t.Helper()
	name := shortHash("planted/"+t.Name(), 16)
	if runtimeDir != "" {
		name = shortHash(runtimeDir, 16)
	}
	bucket := filepath.Join(root, name)
	// A machine on which no owner ever fell back has no root yet.
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatalf("create root: %v", err)
	}
	if err := os.Mkdir(bucket, 0700); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bucket) })
	if runtimeDir != "" {
		if err := os.WriteFile(filepath.Join(bucket, socketBucketOrigin), []byte(runtimeDir), 0600); err != nil {
			t.Fatalf("record runtime dir: %v", err)
		}
	}
	for i := range deadSockets {
		deadSocketNode(t, filepath.Join(bucket, socketName("dead-"+strconv.Itoa(i))))
	}
	return bucket, ageBucket(t, bucket, idle)
}

// ownerRuntimeDir returns the runtime directory of an owner that is at
// work: one that exists. A sweep that runs alongside the test leaves the
// bucket of such a directory alone, as it does for every real owner.
// Without the directory the bucket counts as abandoned a second after
// SocketPath handed it out, and a sweep of another process would take it
// from under a test that was set aside in between.
func ownerRuntimeDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), strings.Repeat("o", 120))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatalf("create the owner's runtime directory: %v", err)
	}
	return dir
}

// ageBucket sets the time of a bucket and of every node in it to idle
// before now, and returns that now: after a bind, which leaves what it
// bound and the bucket looking fresh.
func ageBucket(t *testing.T, bucket string, idle time.Duration) time.Time {
	t.Helper()
	now := time.Now()
	when := now.Add(-idle)
	entries, err := os.ReadDir(bucket)
	if err != nil {
		t.Fatalf("age bucket: %v", err)
	}
	for _, entry := range entries {
		path := filepath.Join(bucket, entry.Name())
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatalf("age %s: %v", path, err)
		}
	}
	if err := os.Chtimes(bucket, when, when); err != nil {
		t.Fatalf("age bucket: %v", err)
	}
	return now
}

func bucketExists(t *testing.T, bucket string) bool {
	t.Helper()
	_, err := os.Lstat(bucket)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatalf("inspect %s: %v", bucket, err)
	}
	return true
}

func TestSweepRemovesRecordedBucketWhoseRuntimeDirIsGone(t *testing.T) {
	root := shortRoot(t)
	gone := filepath.Join(t.TempDir(), "removed", "runtime")
	bucket, now := plantBucket(t, root, gone, 2, recordedBucketIdle)

	removed, err := sweepSocketBuckets(root, now)
	if err != nil || removed != 1 {
		t.Fatalf("sweep removed %d, err %v; want 1, nil", removed, err)
	}
	if bucketExists(t, bucket) {
		t.Fatal("bucket of a runtime directory that is gone survived")
	}
}

func TestSweepKeepsBucketWhoseRuntimeDirExists(t *testing.T) {
	root := shortRoot(t)
	present := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(present, 0700); err != nil {
		t.Fatal(err)
	}
	bucket, now := plantBucket(t, root, present, 1, unrecordedBucketIdle)

	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
		t.Fatalf("sweep removed %d, err %v; want the bucket of a live runtime directory kept", removed, err)
	}
	entries, err := os.ReadDir(bucket)
	if err != nil || len(entries) != 2 {
		t.Fatalf("kept bucket entries = %v, %v; want its record and its socket", entries, err)
	}
}

func TestSweepKeepsBucketHandedOutAMomentAgo(t *testing.T) {
	root := shortRoot(t)
	gone := filepath.Join(t.TempDir(), "runtime")
	_, now := plantBucket(t, root, gone, 0, recordedBucketIdle-time.Millisecond)

	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
		t.Fatalf("sweep removed %d, err %v; want a bucket within the idle time kept", removed, err)
	}
	if removed, err := sweepSocketBuckets(root, now.Add(2*time.Millisecond)); err != nil || removed != 1 {
		t.Fatalf("sweep removed %d, err %v; want 1 once the idle time passed", removed, err)
	}
}

func TestSweepKeepsBucketThatStillServes(t *testing.T) {
	root := shortRoot(t)
	gone := filepath.Join(t.TempDir(), "runtime")
	bucket, now := plantBucket(t, root, gone, 1, unrecordedBucketIdle)
	path := filepath.Join(bucket, socketName("served"))
	listener, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("listen in the bucket: %v", err)
	}
	defer listener.Close()
	// Binding renewed the bucket's time; only its live socket keeps it now.
	now = ageBucket(t, bucket, unrecordedBucketIdle)

	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
		t.Fatalf("sweep removed %d, err %v; want a bucket with a live socket kept", removed, err)
	}
	if conn, err := net.Dial("unix", path); err != nil {
		t.Fatalf("served socket no longer dialable: %v", err)
	} else {
		_ = conn.Close()
	}
}

func TestSweepLeavesWhatItDoesNotUnderstandAlone(t *testing.T) {
	root := shortRoot(t)
	gone := filepath.Join(t.TempDir(), "runtime")
	bucket, now := plantBucket(t, root, gone, 1, unrecordedBucketIdle)
	stranger := filepath.Join(bucket, "brief.md")
	if err := os.WriteFile(stranger, []byte("not ours"), 0600); err != nil {
		t.Fatal(err)
	}
	aged := now.Add(-unrecordedBucketIdle)
	if err := os.Chtimes(bucket, aged, aged); err != nil {
		t.Fatal(err)
	}

	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
		t.Fatalf("sweep removed %d, err %v; want a bucket holding a file it does not know kept", removed, err)
	}
	if data, err := os.ReadFile(stranger); err != nil || string(data) != "not ours" {
		t.Fatalf("unknown file: %q, %v", data, err)
	}
	// Nothing else in such a bucket is taken either.
	if entries, err := os.ReadDir(bucket); err != nil || len(entries) != 3 {
		t.Fatalf("kept bucket entries = %v, %v; want its record, its socket and the file it does not know", entries, err)
	}
}

func TestSweepUnrecordedBucketWaitsADay(t *testing.T) {
	root := shortRoot(t)
	for _, tc := range []struct {
		name        string
		deadSockets int
	}{
		{"empty", 0},
		{"dead sockets only", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, now := plantBucket(t, root, "", tc.deadSockets, unrecordedBucketIdle-time.Hour)
			if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
				t.Fatalf("sweep removed %d, err %v; want an unrecorded bucket under a day old kept", removed, err)
			}
			if removed, err := sweepSocketBuckets(root, now.Add(2*time.Hour)); err != nil || removed != 1 {
				t.Fatalf("sweep removed %d, err %v; want 1 once a day passed", removed, err)
			}
		})
	}
	t.Run("live socket", func(t *testing.T) {
		bucket, now := plantBucket(t, root, "", 0, unrecordedBucketIdle)
		listener, err := ListenUnix(filepath.Join(bucket, socketName("served")))
		if err != nil {
			t.Fatalf("listen in the bucket: %v", err)
		}
		defer listener.Close()
		// Binding renewed the bucket's time; only its live socket keeps it now.
		now = ageBucket(t, bucket, unrecordedBucketIdle)
		if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
			t.Fatalf("sweep removed %d, err %v; want an unrecorded bucket with a live socket kept", removed, err)
		}
	})
}

func TestSweepIgnoresWhatIsNotABucket(t *testing.T) {
	root := shortRoot(t)
	file := filepath.Join(root, "0123456789abcdef")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, "not-a-bucket")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(victim, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, shortHash("link", 16))
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	// A directory of a bucket's length that is not a bucket's name.
	other := filepath.Join(root, "0123456789abcdeg")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	deadSocketNode(t, filepath.Join(other, socketName("dead")))

	removed, err := sweepSocketBuckets(root, time.Now().Add(48*time.Hour))
	if err != nil || removed != 0 {
		t.Fatalf("sweep removed %d, err %v; want nothing that is not a bucket touched", removed, err)
	}
	for _, path := range []string{file, folder, link, victim, other} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s did not survive the sweep: %v", path, err)
		}
	}
	// Handed the name of a file directly, a sweep leaves it alone too.
	if removed, err := removeAbandonedBucket(file, time.Now()); err != nil || removed {
		t.Fatalf("removeAbandonedBucket on a file = %v, %v; want it left alone", removed, err)
	}
}

// TestSweepUnfinishedRecordWaitsADay covers a record an owner did not
// finish, empty because its process died writing it: the bucket counts as
// one that records nothing, and the record leaves with it.
func TestSweepUnfinishedRecordWaitsADay(t *testing.T) {
	root := shortRoot(t)
	bucket, now := plantBucket(t, root, filepath.Join(t.TempDir(), "runtime"), 1, recordedBucketIdle)
	if err := os.Truncate(filepath.Join(bucket, socketBucketOrigin), 0); err != nil {
		t.Fatal(err)
	}
	// Truncating left the bucket looking fresh; the record is what is tested.
	now = ageBucket(t, bucket, unrecordedBucketIdle-time.Hour)
	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
		t.Fatalf("sweep removed %d, err %v; want a bucket with an unfinished record under a day old kept", removed, err)
	}
	now = ageBucket(t, bucket, unrecordedBucketIdle)
	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 1 {
		t.Fatalf("sweep removed %d, err %v; want 1 once a day passed", removed, err)
	}
	if bucketExists(t, bucket) {
		t.Fatal("bucket with an unfinished record survived a day of silence")
	}
}

// TestSweepKeepsABucketWhoseRecordItCannotUse covers three records that do
// not give the sweep a runtime directory to judge: one that is a
// directory itself, one that is a link to somewhere else, and one naming
// a directory the sweep may not look into. All keep their bucket.
func TestSweepKeepsABucketWhoseRecordItCannotUse(t *testing.T) {
	t.Run("the record is a link", func(t *testing.T) {
		root := shortRoot(t)
		elsewhere := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.WriteFile(elsewhere, []byte(filepath.Join(t.TempDir(), "gone")), 0600); err != nil {
			t.Fatal(err)
		}
		bucket, now := plantBucket(t, root, "", 0, unrecordedBucketIdle)
		record := filepath.Join(bucket, socketBucketOrigin)
		if err := os.Symlink(elsewhere, record); err != nil {
			t.Fatal(err)
		}
		// Linking left the bucket looking fresh; the record is what is tested.
		now = ageBucket(t, bucket, unrecordedBucketIdle)

		if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
			t.Fatalf("sweep removed %d, err %v; want a bucket whose record is a link kept", removed, err)
		}
		if info, err := os.Lstat(record); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("record: %v, %v; want the link left as it was", info, err)
		}
		if _, err := os.Stat(elsewhere); err != nil {
			t.Fatalf("what the record links to: %v; want it untouched", err)
		}
	})
	t.Run("the record is a directory", func(t *testing.T) {
		root := shortRoot(t)
		bucket, now := plantBucket(t, root, "", 1, unrecordedBucketIdle)
		if err := os.Mkdir(filepath.Join(bucket, socketBucketOrigin), 0700); err != nil {
			t.Fatal(err)
		}
		now = ageBucket(t, bucket, unrecordedBucketIdle)

		if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
			t.Fatalf("sweep removed %d, err %v; want a bucket whose record is a directory kept", removed, err)
		}
	})
	t.Run("the record names a directory the sweep may not look into", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("directory permissions do not restrict root")
		}
		root := shortRoot(t)
		sealed := filepath.Join(t.TempDir(), "sealed")
		runtimeDir := filepath.Join(sealed, "runtime")
		if err := os.MkdirAll(runtimeDir, 0700); err != nil {
			t.Fatal(err)
		}
		plantBucket(t, root, runtimeDir, 1, recordedBucketIdle)
		if err := os.Chmod(sealed, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sealed, 0700) })

		if removed, err := sweepSocketBuckets(root, time.Now()); err != nil || removed != 0 {
			t.Fatalf("sweep removed %d, err %v; want a bucket whose runtime directory cannot be judged kept", removed, err)
		}
	})
}

// TestSweepRemovesOnlyWhatItsListingSaw pins the removal against an owner
// that comes back after the sockets were probed dead: the bucket goes
// only while it holds nothing the sweep did not see and its runtime
// directory is still absent, and a bucket that stays is left exactly as
// it was found. A socket goes only while the node under its name is at
// least as old as the sweep needs it to be and the socket does not serve
// when asked again.
func TestSweepRemovesOnlyWhatItsListingSaw(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, bucket, socket, runtimeDir string)
		young  bool // the listing holds one more socket, bound a moment ago
		// gone tells whether the bucket is left afterwards, and reported
		// whether the call says it removed it.
		gone     bool
		reported bool
		// extra is how many entries the change adds to a bucket that
		// stays.
		extra int
	}{
		{name: "nothing came back", gone: true, reported: true},
		// Someone is at work in the bucket again: nothing in it is touched,
		// the dead socket the sweep meant to remove included.
		{name: "another socket appeared", extra: 1, change: func(t *testing.T, bucket, _, _ string) {
			deadSocketNode(t, filepath.Join(bucket, socketName("newcomer")))
		}},
		// The node under the name is younger than the sweep. On Linux it
		// has the number, and often the time, of the node that was removed,
		// so only its age tells.
		{name: "the socket was bound again", change: func(t *testing.T, _, socket, _ string) {
			if err := os.Remove(socket); err != nil {
				t.Fatal(err)
			}
			deadSocketNode(t, socket)
		}},
		{name: "a socket of the listing is too young to be sure of", young: true},
		// It serves again, and its node was made to look old enough: what a
		// clock set back during the sweep would leave behind. Only asking
		// the socket tells.
		{name: "the socket serves again and its node looks old enough", change: func(t *testing.T, bucket, socket, _ string) {
			if err := os.Remove(socket); err != nil {
				t.Fatal(err)
			}
			listener, err := ListenUnix(socket)
			if err != nil {
				t.Fatalf("listen again in the bucket: %v", err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			// Its node is made to look as old as the one the listing saw.
			old := time.Now().Add(-2 * socketNodeAge)
			if err := os.Chtimes(socket, old, old); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the runtime directory came back", change: func(t *testing.T, _, _, runtimeDir string) {
			if err := os.MkdirAll(runtimeDir, 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the socket was taken away", gone: true, reported: true, change: func(t *testing.T, _, socket, _ string) {
			if err := os.Remove(socket); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the bucket is gone", gone: true, change: func(t *testing.T, bucket, _, _ string) {
			if err := os.RemoveAll(bucket); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := shortRoot(t)
			runtimeDir := filepath.Join(t.TempDir(), "runtime")
			bucket, now := plantBucket(t, root, runtimeDir, 1, recordedBucketIdle)
			socket := filepath.Join(bucket, socketName("dead-0"))
			listing := bucketListing{
				bucket: bucket, names: []string{socketBucketOrigin, filepath.Base(socket)},
				sockets: []string{filepath.Base(socket)},
				record:  runtimeDir,
			}
			if tc.young {
				name := socketName("young")
				deadSocketNode(t, filepath.Join(bucket, name))
				listing.names = append(listing.names, name)
				listing.sockets = append(listing.sockets, name)
			}
			if tc.change != nil {
				tc.change(t, bucket, socket, runtimeDir)
			}

			reported, err := removeListedBucket(listing, now)
			if err != nil || reported != tc.reported || bucketExists(t, bucket) != !tc.gone {
				t.Fatalf("removeListedBucket = %v, %v, bucket kept %v; want reported %v and bucket gone %v",
					reported, err, bucketExists(t, bucket), tc.reported, tc.gone)
			}
			if tc.gone {
				return
			}
			entries, err := os.ReadDir(bucket)
			if err != nil || len(entries) != len(listing.names)+tc.extra {
				t.Fatalf("kept bucket holds %d entries (%v); want the %d of its listing and %d more, untouched",
					len(entries), err, len(listing.names), tc.extra)
			}
			for _, name := range listing.names {
				if _, err := os.Lstat(filepath.Join(bucket, name)); err != nil {
					t.Fatalf("%s of a kept bucket: %v; want it untouched", name, err)
				}
			}
		})
	}
}

// TestSweepReportsWhatItMayNotRemove covers the removal failing behind the
// sweep's back, and a socket whose state cannot be asked: the failure
// names what stayed and the OS cause, and nothing is reported as removed.
// A bucket that could not be emptied stays, and keeps naming the runtime
// directory it served.
func TestSweepReportsWhatItMayNotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not restrict root")
	}
	for _, tc := range []struct {
		name string
		lost string
		dead int // dead sockets the bucket holds
		seal func(t *testing.T, root, bucket string)
	}{
		{"the bucket lost its write bit", "remove stale socket", 1, func(t *testing.T, _, bucket string) {
			if err := os.Chmod(bucket, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(bucket, 0700) })
		}},
		{"the bucket lost its write bit and holds only its record", "remove record of socket bucket", 0, func(t *testing.T, _, bucket string) {
			if err := os.Chmod(bucket, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(bucket, 0700) })
		}},
		{"the root lost its write bit", "remove socket bucket", 1, func(t *testing.T, root, _ string) {
			if err := os.Chmod(root, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(root, 0700) })
		}},
		{"the socket cannot be asked", "probe socket in bucket", 1, func(t *testing.T, _, bucket string) {
			if err := os.Chmod(filepath.Join(bucket, socketName("dead-0")), 0000); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := shortRoot(t)
			runtimeDir := filepath.Join(t.TempDir(), "runtime")
			bucket, now := plantBucket(t, root, runtimeDir, tc.dead, recordedBucketIdle)
			tc.seal(t, root, bucket)

			removed, err := sweepSocketBuckets(root, now)
			if removed != 0 || err == nil {
				t.Fatalf("sweep removed %d, err %v; want a failure and nothing removed", removed, err)
			}
			if !strings.Contains(err.Error(), tc.lost) || !strings.HasSuffix(err.Error(), ": permission denied") {
				t.Fatalf("failure %q; want it to name %q and the cause", err, tc.lost)
			}
			data, err := os.ReadFile(filepath.Join(bucket, socketBucketOrigin))
			if err != nil || string(data) != runtimeDir {
				t.Fatalf("record of a bucket that stayed = %q, %v; want %q", data, err, runtimeDir)
			}
		})
	}
}

func TestSweepWithoutRootDoesNothing(t *testing.T) {
	missing := filepath.Join(shortRoot(t), "absent")
	if removed, err := sweepSocketBuckets(missing, time.Now()); err != nil || removed != 0 {
		t.Fatalf("sweep of a missing root removed %d, err %v; want 0, nil", removed, err)
	}
	if bucketExists(t, missing) {
		t.Fatal("sweep created the root")
	}
}

// TestSweepKeepsABucketWhoseSocketIsTooYoungToJudge covers a bucket that
// has been silent long enough but holds a socket bound a moment ago: an
// owner may still be bringing it up, so the bucket stays until the node is
// old enough to be judged, and goes once it is.
func TestSweepKeepsABucketWhoseSocketIsTooYoungToJudge(t *testing.T) {
	root := shortRoot(t)
	bucket, now := plantBucket(t, root, filepath.Join(t.TempDir(), "runtime"), 0, recordedBucketIdle)
	young := filepath.Join(bucket, socketName("young"))
	deadSocketNode(t, young)
	// The bind renewed the bucket's time; only the node's age is at stake.
	if err := os.Chtimes(bucket, now.Add(-recordedBucketIdle), now.Add(-recordedBucketIdle)); err != nil {
		t.Fatal(err)
	}
	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 0 {
		t.Fatalf("sweep removed %d, err %v; want a bucket with a socket bound a moment ago kept", removed, err)
	}
	now = ageBucket(t, bucket, recordedBucketIdle)
	if removed, err := sweepSocketBuckets(root, now); err != nil || removed != 1 {
		t.Fatalf("sweep removed %d, err %v; want 1 once the node is old enough", removed, err)
	}
}

// TestSweepCarriesOnPastBucketsItCannotRead covers buckets the sweep
// cannot look into: the others are still swept, and the failure is one
// line that counts the buckets it could not examine and keeps the first
// cause.
func TestSweepCarriesOnPastBucketsItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not restrict root")
	}
	root := shortRoot(t)
	for _, name := range []string{"sealed-a", "sealed-b"} {
		bucket, _ := plantBucket(t, root, filepath.Join(t.TempDir(), name), 1, recordedBucketIdle)
		if err := os.Chmod(bucket, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(bucket, 0700) })
	}
	abandoned, now := plantBucket(t, root, filepath.Join(t.TempDir(), "runtime"), 1, recordedBucketIdle)

	removed, err := sweepSocketBuckets(root, now)
	if removed != 1 || bucketExists(t, abandoned) {
		t.Fatalf("sweep removed %d, abandoned bucket kept %v, err %v; want the readable bucket swept", removed, bucketExists(t, abandoned), err)
	}
	if err == nil {
		t.Fatal("sweep of two sealed buckets reported no failure")
	}
	prefix := fmt.Sprintf("sysproc: 2 of 3 socket buckets in %s could not be swept, the first: sysproc: read socket bucket ", root)
	if !strings.HasPrefix(err.Error(), prefix) || !strings.HasSuffix(err.Error(), ": permission denied") {
		t.Fatalf("failure %q; want it to start with %q and end with the cause", err, prefix)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("failure is more than one line: %q", err)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("failure %q; want it to wrap the OS cause", err)
	}
}

// absentPath returns an absolute path of exactly n bytes that names
// nothing: short components below a directory that does not exist.
func absentPath(n int) string {
	var b strings.Builder
	b.WriteString("/absent")
	for b.Len()+201 < n {
		b.WriteString(strings.Repeat("r", 200))
		b.WriteByte('/')
	}
	b.WriteString(strings.Repeat("r", n-b.Len()))
	return b.String()
}

// TestSweepKeepsABucketWhoseRecordItWillNotRead bounds what the sweep
// reads of a record: a bucket whose record is larger than the limit is
// left alone, one at the limit is judged by what it records.
// TestReadRecordStopsAtTheLimit pins the bound to the file as it is read:
// a record at the limit is read whole, and a longer one is recognised at
// the first byte over it.
func TestReadRecordStopsAtTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int
		over   bool
	}{
		{"at the limit", socketBucketRecordLimit, false},
		{"one over the limit", socketBucketRecordLimit + 1, true},
		{"far over the limit", 64 * socketBucketRecordLimit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), socketBucketOrigin)
			if err := os.WriteFile(path, bytes.Repeat([]byte("r"), tc.length), 0600); err != nil {
				t.Fatal(err)
			}
			data, over, err := readRecord(path)
			if err != nil || over != tc.over || (!over && len(data) != tc.length) {
				t.Fatalf("readRecord of %d bytes = %d bytes, over %v, err %v; want over %v", tc.length, len(data), over, err, tc.over)
			}
		})
	}
	if data, over, err := readRecord(filepath.Join(t.TempDir(), "absent")); err != nil || over || len(data) != 0 {
		t.Fatalf("readRecord of a record that is gone = %d bytes, over %v, err %v; want none", len(data), over, err)
	}
}

// endless serves a record that never ends, and fails the test when more
// than the limit and the one byte over it are asked of it.
type endless struct {
	t    *testing.T
	left int
}

func (e *endless) Read(p []byte) (int, error) {
	if len(p) > e.left {
		e.t.Errorf("asked for %d bytes with %d left; want the reading to stop one byte over the limit", len(p), e.left)
		return 0, io.EOF
	}
	n := min(len(p), e.left)
	for i := range n {
		p[i] = 'r'
	}
	e.left -= n
	return n, nil
}

// TestReadRecordStopsReadingAtTheLimit pins the bound to how much is read:
// a record that never ends is asked for at most one byte over the limit.
func TestReadRecordStopsReadingAtTheLimit(t *testing.T) {
	_, over, err := readRecordFrom(&endless{t: t, left: socketBucketRecordLimit + 1})
	if err != nil || !over {
		t.Fatalf("readRecordFrom of an endless record = over %v, err %v; want it recognised as over the limit", over, err)
	}
}

// TestSweepReportsARecordItCannotRead covers a record the sweep may not
// open: the bucket stays, and the failure names it and the OS cause.
func TestSweepReportsARecordItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not restrict root")
	}
	root := shortRoot(t)
	bucket, now := plantBucket(t, root, filepath.Join(t.TempDir(), "runtime"), 1, recordedBucketIdle)
	if err := os.Chmod(filepath.Join(bucket, socketBucketOrigin), 0000); err != nil {
		t.Fatal(err)
	}

	removed, err := sweepSocketBuckets(root, now)
	if removed != 0 || err == nil || !strings.Contains(err.Error(), "read record of socket bucket "+bucket) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("sweep removed %d, err %v; want the record that cannot be read reported with the cause and its bucket kept", removed, err)
	}
	if !bucketExists(t, bucket) {
		t.Fatal("bucket whose record cannot be read was removed")
	}
}

func TestSweepKeepsABucketWhoseRecordItWillNotRead(t *testing.T) {
	root := shortRoot(t)
	over, _ := plantBucket(t, root, absentPath(socketBucketRecordLimit+1), 1, recordedBucketIdle)
	at, now := plantBucket(t, root, absentPath(socketBucketRecordLimit), 1, recordedBucketIdle)

	removed, err := sweepSocketBuckets(root, now)
	if err != nil || removed != 1 {
		t.Fatalf("sweep removed %d, err %v; want only the bucket whose record fits", removed, err)
	}
	if !bucketExists(t, over) {
		t.Fatal("bucket with a record over the limit was removed")
	}
	if bucketExists(t, at) {
		t.Fatal("bucket whose record fits and names nothing existing was kept")
	}
}

func TestSweepRefusesARootItMayNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not restrict root")
	}
	root := shortRoot(t)
	if err := os.Chmod(root, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0700) })

	_, err := sweepSocketBuckets(root, time.Now())
	if err == nil || !strings.Contains(err.Error(), root) {
		t.Fatalf("sweep of an unreadable root: %v; want a failure naming %s", err, root)
	}
}

func TestSweepRefusesARootThatIsNotADirectory(t *testing.T) {
	link := filepath.Join(shortRoot(t), "clickvibe-link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if _, err := sweepSocketBuckets(link, time.Now()); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("sweep through a symlinked root: %v; want a refusal", err)
	}
}

// TestSocketPathRecordsItsBucketAndSweepsOnCreation covers the wiring on
// the real fallback root: a bucket names the runtime directory it serves,
// and creating one takes an abandoned bucket away.
func TestSocketPathRecordsItsBucketAndSweepsOnCreation(t *testing.T) {
	abandoned, _ := plantBucket(t, fallbackRoot(), filepath.Join(t.TempDir(), "gone"), 0, recordedBucketIdle+time.Second)
	runtimeDir := ownerRuntimeDir(t)
	path := fallbackSocketPath(t, runtimeDir)

	data, err := os.ReadFile(filepath.Join(filepath.Dir(path), socketBucketOrigin))
	if err != nil {
		t.Fatalf("read the record of a new bucket: %v", err)
	}
	if want, _ := filepath.Abs(runtimeDir); string(data) != want {
		t.Fatalf("bucket records %q, want %q", data, want)
	}
	if bucketExists(t, abandoned) {
		t.Fatal("abandoned bucket survived the sweep that follows a new bucket")
	}
}

// TestSocketPathFailsWhenTheRecordCannotBeWritten covers a bucket whose
// record is occupied by something else: SocketPath fails with one line
// naming the bucket and the OS cause, and removes nothing.
func TestSocketPathFailsWhenTheRecordCannotBeWritten(t *testing.T) {
	runtimeDir := ownerRuntimeDir(t)
	bucket := filepath.Join(fallbackRoot(), shortHash(runtimeDir, 16))
	stranger := filepath.Join(bucket, socketBucketOrigin)
	if err := os.MkdirAll(stranger, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bucket) })

	path, err := SocketPath(runtimeDir, "s", "shim-1")
	if err == nil || path != "" {
		t.Fatalf("SocketPath with an unusable record = %q, %v; want no path and a failure", path, err)
	}
	if !strings.Contains(err.Error(), bucket) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("failure %q; want one line naming %s", err, bucket)
	}
	if !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("failure %q; want the OS cause", err)
	}
	if info, err := os.Lstat(stranger); err != nil || !info.IsDir() {
		t.Fatalf("what occupies the record: %v, %v; want left alone", info, err)
	}
}

// TestRecordSocketBucketRecreatesAVanishedBucket covers a sweep removing an
// unrecorded bucket under the owner that is writing its record: the bucket
// is created again and ends up recorded.
func TestRecordSocketBucketRecreatesAVanishedBucket(t *testing.T) {
	bucket := filepath.Join(shortRoot(t), shortHash(t.Name(), 16))
	runtimeDir := filepath.Join(t.TempDir(), "runtime")

	if err := recordSocketBucket(bucket, runtimeDir); err != nil {
		t.Fatalf("record into a vanished bucket: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(bucket, socketBucketOrigin))
	if err != nil || string(data) != runtimeDir {
		t.Fatalf("record = %q, %v; want %q", data, err, runtimeDir)
	}
	info, err := os.Lstat(bucket)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("recreated bucket: %v, %v; want a directory 0700", info, err)
	}
}

// TestListenUnixRecreatesARemovedBucket pins the bind against a sweep that
// lands between SocketPath and ListenUnix.
func TestListenUnixRecreatesARemovedBucket(t *testing.T) {
	path := fallbackSocketPath(t, ownerRuntimeDir(t))
	// What a sweep leaves behind: the record and the bucket are gone.
	bucket := filepath.Dir(path)
	if err := os.Remove(filepath.Join(bucket, socketBucketOrigin)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bucket); err != nil {
		t.Fatal(err)
	}

	listener, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("bind into a removed bucket: %v", err)
	}
	defer listener.Close()
	info, err := os.Lstat(filepath.Dir(path))
	if err != nil || !info.Mode().IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("recreated bucket: %v, %v; want a directory 0700", info, err)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("socket bound into the recreated bucket is not dialable: %v", err)
	}
	_ = conn.Close()
}

// TestListenUnixKeepsAFailingBindFailing covers a path whose directory is
// missing, outside a fallback bucket: the bind fails as it always did, and
// nothing is created for it. A name inside the fallback root that is not
// a bucket's is such a path too, and so is a bucket's name outside the
// root.
func TestListenUnixKeepsAFailingBindFailing(t *testing.T) {
	// A name in the shared root that is not a bucket's, this run's own:
	// a leftover of an earlier run must not stand in for the missing
	// directory.
	inRoot := filepath.Join(fallbackRoot(), "not-a-bucket-"+strconv.Itoa(os.Getpid()), socketName("x"))
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(inRoot)) })
	for _, tc := range []struct {
		name string
		path string
	}{
		{"a bucket's name outside the root", filepath.Join(shortRoot(t), "0123456789abcdef", socketName("x"))},
		{"in the root, not in a bucket", inRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ListenUnix(tc.path)
			if !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("bind into a missing directory: %v; want the OS cause", err)
			}
			if bucketExists(t, filepath.Dir(tc.path)) {
				t.Fatal("a failed bind created its directory")
			}
		})
	}
}

// TestListenUnixRefusesABucketThatBecameALink covers the name of a removed
// bucket taken by a link to nowhere before the bind: the bucket is not
// recreated through it, and the target of the link is not created.
func TestListenUnixRefusesABucketThatBecameALink(t *testing.T) {
	path := fallbackSocketPath(t, ownerRuntimeDir(t))
	bucket := filepath.Dir(path)
	victim := filepath.Join(t.TempDir(), "elsewhere")
	// What a sweep leaves behind: the record and the bucket are gone, and
	// a link has taken the name of the bucket.
	if err := os.Remove(filepath.Join(bucket, socketBucketOrigin)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(bucket); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, bucket); err != nil {
		t.Fatal(err)
	}

	_, err := ListenUnix(path)
	if err == nil || !strings.Contains(err.Error(), "recreate socket bucket of "+path) || !strings.Contains(err.Error(), bucket) {
		t.Fatalf("bind through a dangling link: %v; want a refusal naming the bucket", err)
	}
	if bucketExists(t, victim) {
		t.Fatal("target of the link was created")
	}
	if info, err := os.Lstat(bucket); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("name of the bucket: %v, %v; want the link left as it was", info, err)
	}
}

// TestRecordSocketBucketReportsARootItCannotCreateIn covers the bucket
// having vanished below a root that is closed: the failure names where it
// could not be created and the OS cause.
func TestRecordSocketBucketReportsARootItCannotCreateIn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not restrict root")
	}
	root := shortRoot(t)
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0700) })
	bucket := filepath.Join(root, shortHash("vanished", 16))

	err := recordSocketBucket(bucket, filepath.Join(t.TempDir(), "runtime"))
	if err == nil || !strings.Contains(err.Error(), root) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("record into a vanished bucket below a closed root: %v; want %s and the cause", err, root)
	}
}

// TestSocketPathRecordsABucketWhoseRecordWentStale covers a bucket whose
// record names something else than the runtime directory that asks for
// it: the record is written again, and the bucket is kept as that
// directory's.
func TestSocketPathRecordsABucketWhoseRecordWentStale(t *testing.T) {
	runtimeDir := ownerRuntimeDir(t)
	bucket := filepath.Join(fallbackRoot(), shortHash(runtimeDir, 16))
	if err := os.Mkdir(bucket, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bucket) })
	if err := os.WriteFile(filepath.Join(bucket, socketBucketOrigin), []byte(filepath.Join(t.TempDir(), "elsewhere")), 0600); err != nil {
		t.Fatal(err)
	}

	if _, err := SocketPath(runtimeDir, "s", "shim-1"); err != nil {
		t.Fatalf("SocketPath with a stale record: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(bucket, socketBucketOrigin))
	if err != nil || string(data) != runtimeDir {
		t.Fatalf("record = %q, %v; want %q", data, err, runtimeDir)
	}
}
