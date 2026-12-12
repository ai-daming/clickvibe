//go:build linux || darwin

package sysproc

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// socketBucketOrigin names the file in which a fallback bucket records the
// absolute runtime directory it serves.
const socketBucketOrigin = "runtime-dir"

// socketBucketRecordLimit is the length of the longest record this code
// may have written. A runtime directory is about 200 bytes long in
// production. readRecord reads no further than one byte more, and a
// bucket whose record has more is kept.
const socketBucketRecordLimit = 512

// recordedBucketIdle is how long a bucket whose recorded runtime directory
// is gone must have gone unchanged before a sweep removes it. It only
// keeps a bucket that SocketPath handed out a moment ago out of a sweep
// that runs alongside its creation: a runtime directory that never
// existed, as a fixture may pass, would otherwise lose its bucket before
// the first bind. ListenUnix recreates a removed bucket anyway.
const recordedBucketIdle = time.Second

// unrecordedBucketIdle is the same for a bucket without a record. Buckets
// made before the record existed only gain one when an owner returns, and
// an older binary binds them without recreating the directory, so they
// get a day.
const unrecordedBucketIdle = 24 * time.Hour

// socketNodeAge is how old a socket node must be before a sweep may remove
// it. It is what tells a node the listing saw from one an owner bound
// again under its name: that one is younger than the sweep, while on
// Linux it takes the number of the node that was removed, and may take
// its time too, so neither the node nor its time tells the two apart. A
// second is longer than the grain of a file's time wherever this runs:
// the kernel's clock moves in milliseconds at most, so a node bound after
// the sweep started never looks old enough, unless the clock is set back
// while the sweep runs. The answer a socket gives right before it is
// removed covers that.
const socketNodeAge = time.Second

// SweepSocketBuckets removes the fallback socket buckets that no runtime
// directory needs any more, and returns how many it removed. A bucket is
// abandoned when nothing holds it and it has gone unchanged for long
// enough: a second once its recorded runtime directory is gone, a day
// when it records nothing. Nothing is removed while a live socket or an
// unknown entry is in the bucket, so a bucket whose owner lost its
// runtime directory but still serves stays. The next SocketPath call for
// the same runtime directory recreates a removed bucket, which is why a
// sweep needs no coordination with one. Every bucket is looked at: one
// that cannot be examined does not stop the sweep, and the failures are
// reported as one error that counts them and carries the first cause.
// A sweep owns nothing, unlike a ListenUnix caller: two sweep at once and
// an owner returns when it likes, so everything a sweep removes is
// checked against what it saw.
func SweepSocketBuckets() (int, error) {
	return sweepSocketBuckets(socketBucketRoot(), time.Now())
}

// socketBucketRoot is the per-user directory the fallback buckets of
// every process of this user share.
func socketBucketRoot() string {
	return filepath.Join("/tmp", fmt.Sprintf("clickvibe-%d", os.Getuid()))
}

func sweepSocketBuckets(root string, now time.Time) (int, error) {
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("sysproc: inspect socket bucket root %s: %w", root, err)
	}
	if !info.Mode().IsDir() {
		return 0, fmt.Errorf("sysproc: socket bucket root %s is not a directory", root)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Getuid()) {
		return 0, fmt.Errorf("sysproc: socket bucket root %s is not owned by the current user", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0, fmt.Errorf("sysproc: read socket bucket root %s: %w", root, err)
	}
	removed, buckets, failed := 0, 0, 0
	var first error
	for _, entry := range entries {
		if !entry.IsDir() || !isBucketName(entry.Name()) {
			continue
		}
		buckets++
		gone, err := removeAbandonedBucket(filepath.Join(root, entry.Name()), now)
		if err != nil {
			// One bucket that cannot be examined keeps neither the others
			// from being swept nor the report to one line: how many failed,
			// and the cause of the first.
			failed++
			if first == nil {
				first = err
			}
			continue
		}
		if gone {
			removed++
		}
	}
	if failed > 0 {
		return removed, fmt.Errorf("sysproc: %d of %d socket buckets in %s could not be swept, the first: %w", failed, buckets, root, first)
	}
	return removed, nil
}

// isBucketName reports whether name has the form SocketPath gives a
// fallback bucket.
func isBucketName(name string) bool {
	if len(name) != 16 {
		return false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// removeAbandonedBucket removes one fallback bucket when nothing needs it,
// and reports whether it did. Nothing is removed while a live socket or
// an unknown entry is in the bucket, and the bucket goes only while it
// holds nothing that was not seen (see removeListedBucket).
func removeAbandonedBucket(bucket string, now time.Time) (bool, error) {
	info, err := os.Lstat(bucket)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sysproc: inspect socket bucket %s: %w", bucket, err)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(os.Getuid()) {
		return false, nil
	}
	if !info.Mode().IsDir() {
		// A file that took the name of a bucket is no bucket.
		return false, nil
	}
	entries, err := os.ReadDir(bucket)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sysproc: read socket bucket %s: %w", bucket, err)
	}
	record := ""
	var sockets []string
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		entryInfo, err := entry.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, fmt.Errorf("sysproc: inspect %s: %w", filepath.Join(bucket, entry.Name()), err)
		}
		names = append(names, entry.Name())
		switch {
		case entry.Name() == socketBucketOrigin && entryInfo.Mode().IsRegular():
			data, over, err := readRecord(filepath.Join(bucket, entry.Name()))
			if err != nil {
				return false, fmt.Errorf("sysproc: read record of socket bucket %s: %w", bucket, err)
			}
			if over {
				return false, nil
			}
			// A record that is empty, or gone by the time it is read,
			// tells nothing about the runtime directory and leaves with
			// the bucket all the same: keeping it would keep the bucket
			// for good.
			record = string(data)
		case entryInfo.Mode()&os.ModeSocket != 0:
			sockets = append(sockets, entry.Name())
		default:
			return false, nil
		}
	}
	// The idle time is the cheap test and goes first: a socket is asked
	// only in a bucket that has gone quiet, and asking connects to whoever
	// serves it.
	idle := now.Sub(info.ModTime())
	if record == "" {
		if idle < unrecordedBucketIdle {
			return false, nil
		}
	} else if idle < recordedBucketIdle {
		return false, nil
	}
	return removeListedBucket(bucketListing{
		bucket: bucket, names: names, sockets: sockets, record: record,
	}, now)
}

// bucketListing is what a sweep saw in one abandoned bucket and means to
// remove.
type bucketListing struct {
	bucket string
	// names is every entry the bucket held when it was listed, and
	// sockets the names of the socket nodes among them.
	names   []string
	sockets []string
	// record is the runtime directory the bucket recorded, empty when it
	// recorded none. Its record leaves with it either way.
	record string
}

// readRecord reads the record of a bucket: up to socketBucketRecordLimit
// bytes, and reports whether there was more. A record that is gone by the
// time it is read counts as none.
func readRecord(path string) (data []byte, over bool, err error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	return readRecordFrom(file)
}

// readRecordFrom reads a record up to its limit and reports whether the
// file has more: such a file is not a record this code wrote. It reads no
// further than one byte over the limit, so the bound holds for the file
// as it is read, not as it was listed.
func readRecordFrom(file io.Reader) (data []byte, over bool, err error) {
	data, err = io.ReadAll(io.LimitReader(file, socketBucketRecordLimit+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > socketBucketRecordLimit {
		return nil, true, nil
	}
	return data, false, nil
}

// removeListedBucket removes the sockets of a listing that serve nothing,
// then the record of the bucket and the bucket itself, and reports
// whether it did.
//
// The listing is a moment old: an owner may have come back since.
// Nothing is therefore taken from a bucket that holds an entry the
// listing did not see, because a new entry means someone is at work in
// it, nor from one whose runtime directory is back. The sockets are
// judged before the first one is removed, so a bucket with a socket that
// cannot be judged keeps everything it holds: a socket goes only while
// the node under its name is at least as old as socketNodeAge, counted
// from the start of the sweep. A node bound again is younger than the
// sweep, whatever its number and time, and its owner keeps the bucket.
// Each socket is then asked, right before it is removed: one that serves
// stops the removal, whatever a clock set back may have made its node
// look like.
//
// A sweep that is set aside between asking a socket and removing it can
// still remove a node an owner bound again in between: the removal is by
// name. The same holds for the bucket, between the look for new entries
// and its removal: the last removal is refused only while the bucket holds
// something, and the owner creates the bucket again at its next bind. Both
// only ever come about for a bucket whose runtime directory is gone, which
// in the product means that its owner is gone too; what remains are
// fixtures that pass a directory which never existed, and buckets of
// binaries that write no record.
//
// A bucket that cannot be removed keeps naming the runtime directory it
// served, so that the next sweep judges it by that and not after a day.
func removeListedBucket(listing bucketListing, now time.Time) (bool, error) {
	bucket := listing.bucket
	if listing.record != "" && runtimeDirPresent(listing.record) {
		return false, nil
	}
	if held, err := listing.holdsANewEntry(); err != nil || held {
		return false, err
	}
	stale := make([]string, 0, len(listing.sockets))
	for _, name := range listing.sockets {
		path := filepath.Join(bucket, name)
		node, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("sysproc: inspect %s: %w", path, err)
		}
		if now.Sub(node.ModTime()) < socketNodeAge {
			return false, nil
		}
		stale = append(stale, path)
	}
	for _, path := range stale {
		// Asked right before the removal.
		live, err := probeSocketLive(path)
		if err != nil {
			return false, fmt.Errorf("sysproc: probe socket in bucket %s: %w", bucket, err)
		}
		if live {
			return false, nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("sysproc: remove stale socket %s: %w", path, err)
		}
	}
	if err := os.Remove(filepath.Join(bucket, socketBucketOrigin)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("sysproc: remove record of socket bucket %s: %w", bucket, err)
	}
	err := os.Remove(bucket)
	if errors.Is(err, fs.ErrNotExist) {
		// Another sweeper got there first.
		return false, nil
	}
	if err != nil {
		// The bucket is in use again, or could not be removed. Either way
		// it stays, and so does what it records.
		if listing.record != "" {
			_ = recordSocketBucket(bucket, listing.record)
		}
	}
	if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sysproc: remove socket bucket %s: %w", bucket, err)
	}
	return true, nil
}

// holdsANewEntry reports whether the bucket holds an entry its listing
// did not see.
func (l bucketListing) holdsANewEntry() (bool, error) {
	entries, err := os.ReadDir(l.bucket)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("sysproc: read socket bucket %s: %w", l.bucket, err)
	}
	for _, entry := range entries {
		if !slices.Contains(l.names, entry.Name()) {
			return true, nil
		}
	}
	return false, nil
}

// runtimeDirPresent reports whether a recorded runtime directory exists,
// and counts every outcome but a definite absence as present.
func runtimeDirPresent(dir string) bool {
	_, err := os.Stat(dir)
	return !errors.Is(err, fs.ErrNotExist)
}
