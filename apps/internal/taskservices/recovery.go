package taskservices

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const recoveryGrace = 2 * time.Minute

type ownership struct {
	Host     string
	DaemonID string
}

type lease struct {
	name  string
	path  string
	file  *os.File
	owner ownership
}

var groupName = regexp.MustCompile(`^cvsvc-[0-9a-f]{32}$`)
var resourceID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func newLease(dir, host, id string) (*lease, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("service state directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	name := "cvsvc-" + hex.EncodeToString(random[:])
	full := filepath.Join(dir, name)
	file, err := os.OpenFile(full, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	record := &lease{name: name, path: full, file: file, owner: ownership{Host: host, DaemonID: id}}
	if err := lock(file); err == nil {
		err = json.NewEncoder(file).Encode(record.owner)
		if err == nil {
			err = file.Sync()
		}
		if err == nil {
			return record, nil
		}
	}
	_ = os.Remove(full)
	_ = file.Close()
	return nil, errors.New("could not persist and lock service ownership")
}

func (r *Run) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	defer r.record.file.Close()
	if err := r.engine.cleanup(ctx, r.record.name); err != nil {
		return err
	}
	if !r.uncertain {
		if err := os.Remove(r.record.path); err != nil {
			return errors.New("task services cleanup: unable to clear recovered ownership record")
		}
	}
	return nil
}

func (d docker) cleanup(ctx context.Context, group string) error {
	filter := "--filter=label=" + groupLabel + "=" + group
	var failures error
	for _, kind := range []string{"container", "network", "volume"} {
		list := []string{kind, "ls", "--quiet", filter}
		if kind != "volume" {
			list = append(list, "--no-trunc")
		}
		if kind == "container" {
			list = append(list, "--all")
		}
		out, err := d.call(ctx, operationTimeout, "cleanup", "unable to enumerate "+kind+" resources", nil, list...)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		ids := strings.Fields(out)
		if len(ids) == 0 {
			continue
		}
		valid := true
		for _, id := range ids {
			if kind == "volume" {
				valid = valid && strings.HasPrefix(id, group+"-")
			} else {
				valid = valid && resourceID.MatchString(id)
			}
		}
		if !valid {
			failures = errors.Join(failures, errors.New("task services cleanup: unexpected resource identifier"))
			continue
		}
		remove := []string{kind, "rm"}
		if kind == "container" {
			remove = append(remove, "--force", "--volumes")
		}
		_, err = d.call(ctx, operationTimeout, "cleanup", "unable to remove "+kind+" resources", nil, append(remove, ids...)...)
		failures = errors.Join(failures, err)
	}
	return failures
}

// Sweep reconciles orphaned groups. A live check holds an OS lock even when
// the supervising Runner restarts. A crash drops the lock; the pinned
// endpoint and daemon identity keep recovery on the original engine.
func Sweep(ctx context.Context, stateDir string) error {
	return sweep(ctx, stateDir, time.Now())
}

func sweep(ctx context.Context, stateDir string, now time.Time) error {
	entries, err := os.ReadDir(stateDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("task services recovery: unable to read ownership records")
	}
	var failures error
	for _, entry := range entries {
		if ctx.Err() != nil {
			return errors.Join(failures, stageError(ctx, "recovery", "sweep interrupted"))
		}
		if !groupName.MatchString(entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < recoveryGrace {
			continue
		}
		failures = errors.Join(failures, recoverLease(ctx, filepath.Join(stateDir, entry.Name()), info, now))
	}
	return failures
}

func recoverLease(ctx context.Context, full string, info os.FileInfo, now time.Time) error {
	file, err := os.OpenFile(full, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errors.New("task services recovery: unable to open ownership record")
	}
	defer file.Close()
	if err := lock(file); err != nil {
		if errors.Is(err, errHeld) {
			return nil
		}
		return errors.New("task services recovery: unable to verify ownership lock")
	}
	current, err := os.Lstat(full)
	if err != nil || !os.SameFile(current, info) || now.Sub(current.ModTime()) < recoveryGrace {
		return nil
	}
	var owner ownership
	if err := json.NewDecoder(file).Decode(&owner); err != nil || !validHost(owner.Host) || owner.DaemonID == "" {
		return errors.New("task services recovery: invalid ownership record")
	}
	bin, err := exec.LookPath("docker")
	if err != nil || !filepath.IsAbs(bin) {
		return errors.New("task services recovery: Docker CLI unavailable")
	}
	engine := docker{bin: bin, host: owner.Host}
	id, err := engine.daemonID(ctx)
	if err != nil {
		return err
	}
	if id != owner.DaemonID {
		return errors.New("task services recovery: original Docker daemon unavailable")
	}
	if err := engine.cleanup(ctx, filepath.Base(full)); err != nil {
		return err
	}
	if err := os.Remove(full); err != nil {
		return errors.New("task services recovery: unable to clear recovered ownership record")
	}
	return nil
}
