package node

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func Lock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if e := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}

// taskLockAttempts bounds how often a task lock claim re-opens the path
// after losing the unlink race to a concurrent reclaimer.
const taskLockAttempts = 3

// lockOpener abstracts the file opening behind lockTask and activeCount,
// so tests can replay deterministic race and failure windows without
// relying on real permission bits (which root ignores).
type lockOpener = func(string, int, os.FileMode) (*os.File, error)

func lockTask(path string) (*os.File, error) {
	return claimLock(path, os.OpenFile)
}

// claimLock takes a slot lock for a real claim. Flocking alone is not
// enough: a claim whose open landed before a sweeper's unlink can still
// flock the now-detached inode successfully and share the slot with the
// next claim's fresh file. So after every successful flock the descriptor
// must still be the file at the path — verified against Lstat, so a
// symlinked name is never accepted either — and a lost race is retried a
// bounded number of times before it fails the claim visibly. Held locks
// surface as EWOULDBLOCK like before; a replacement never passes silently.
// O_NOFOLLOW pairs with O_CREATE: a dangling symlink must fail the claim
// instead of materializing a file behind the link.
func claimLock(path string, open lockOpener) (*os.File, error) {
	var last error
	for i := 0; i < taskLockAttempts; i++ {
		f, err := open(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}
		e := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if e != nil {
			f.Close()
			return nil, e // EWOULDBLOCK: a live team holds the slot
		}
		held, err := f.Stat()
		if err == nil {
			var cur os.FileInfo
			cur, err = os.Lstat(path)
			if err == nil && os.SameFile(held, cur) {
				return f, nil
			}
		}
		// The file was unlinked or replaced between open and flock: this
		// descriptor guards a detached inode and must never back a team.
		f.Close()
		last = errors.New("team lock changed while locking")
	}
	return nil, last
}

// touchTeamLock refreshes the activity time of a team lock the runner
// just acquired for a real claim, so the idle-clock of the 30-day
// reclamation restarts with this claim. Probing activity in activeCount
// never calls it. lockTask has already confirmed under the flock that the
// descriptor is the file at the path, and the refresh is applied through
// the descriptor itself — Futimes never follows a symlink out of the
// runtime root. The error is reported, never silent: the flock still
// guards the team, so only the timestamp may go stale.
func touchTeamLock(path string, lock *os.File) error {
	held, err := lock.Stat()
	if err != nil {
		return err
	}
	cur, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(held, cur) {
		return errors.New("team lock no longer at its path")
	}
	tv := syscall.NsecToTimeval(time.Now().UnixNano())
	return syscall.Futimes(int(lock.Fd()), []syscall.Timeval{tv, tv})
}

// Each active team owns a lock inherited across exec. A new runner counts
// the live processes before claiming more work. An empty lock file is inert.
// countActive opens existing lock files only — never O_CREATE: a lock the
// sweeper unlinked between listing and opening must not be resurrected as
// an inert file here, and O_NOFOLLOW keeps a symlinked name from standing
// in for a lock. A lock that cannot be opened at all is neither held by
// this runner nor readable as zero activity: an unknown is reported as an
// error, so capacity is never silently overstated.
func activeCount(dir string) (int, error) {
	return countActive(dir, os.OpenFile)
}

func countActive(dir string, open lockOpener) (int, error) {
	entries, e := os.ReadDir(dir)
	if e != nil {
		return 0, e
	}
	count := 0
	for _, f := range entries {
		if !strings.HasSuffix(f.Name(), ".team") {
			continue
		}
		l, e := open(filepath.Join(dir, f.Name()), os.O_RDWR|syscall.O_NOFOLLOW, 0)
		if e != nil {
			if errors.Is(e, os.ErrNotExist) {
				continue
			}
			return 0, e
		}
		e = syscall.Flock(int(l.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		l.Close()
		if e == nil {
			continue // free: nobody holds the slot
		}
		if !errors.Is(e, syscall.EWOULDBLOCK) {
			return 0, e
		}
		count++
	}
	return count, nil
}

func teamPath(c Config, j p.Job) string {
	id := sha256.Sum256([]byte(j.Project.Name + "\x00" + j.Issue.ID))
	return filepath.Join(c.Runtime, fmt.Sprintf("%x.team", id))
}

func queuePath(c Config) string { return filepath.Join(c.Runtime, "queue.lock") }

// The queue has one permanent lock per runtime, outside the .team names
// counted for capacity and reclaimed by the sweep. The project-side owner
// lock in Execute always uses teamPath, including for queue jobs.
func slotPath(c Config, j p.Job) string {
	if j.Queue != nil {
		return queuePath(c)
	}
	return teamPath(c, j)
}

// Reserve the queue slot before requesting a lease. The descriptor stays
// locked through handoff to fd 3, even if the polling process is replaced.
func (c *Client) claimSlot(ctx context.Context, cfg Config, active int) (p.Job, *os.File, error) {
	queue, err := lockTask(queuePath(cfg))
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		return p.Job{}, nil, fmt.Errorf("queue lock: %w", err)
	}
	op := p.ClaimAny
	switch {
	case queue == nil && active >= cfg.Capacity:
		return p.Job{}, nil, nil
	case queue == nil:
		op = p.ClaimWork
	case active >= cfg.Capacity:
		op = p.ClaimQueue
	}
	job, err := c.claim(ctx, op)
	if queue != nil {
		if err == nil && job.Claim != "" && job.Queue != nil {
			return job, queue, nil
		}
		queue.Close()
	}
	if err != nil || job.Claim == "" {
		return p.Job{}, nil, err
	}
	if job.Queue != nil || active >= cfg.Capacity {
		return p.Job{}, nil, fmt.Errorf("%s returned a job without a free slot; unstarted lease %s will expire", op, p.RunSession(job.Claim))
	}
	path := teamPath(cfg, job)
	lock, err := lockTask(path)
	if err != nil {
		// A revoked team may still be finishing its final turn.
		return p.Job{}, nil, fmt.Errorf("team lock for session %s: %w", p.RunSession(job.Claim), err)
	}
	if err := touchTeamLock(path, lock); err != nil {
		c.bgLog.Warn("team lock refresh failed", "err", sweepNote(path, "[team-lock]", "%v", err))
	}
	return job, lock, nil
}
