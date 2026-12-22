package node

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
	"io/fs"
)

type Config struct {
	Server      string `json:"server"`
	Runtime     string `json:"runtime"`
	Capacity    int    `json:"capacity"`
	PollSeconds int    `json:"poll_seconds"`
	// SweepAfterSeconds is the grace bound before a claim directory whose
	// spool lock is free is reclaimed; zero keeps the safe default and a
	// negative value is rejected at load.
	SweepAfterSeconds int `json:"sweep_after_seconds,omitempty"`
	// GoBuildCache is the absolute path of this installation's managed Go
	// build cache; empty keeps the install default under ~/.local/clickvibe/.
	// GoCacheMaxMB and GoCacheRetainDays bound the cache's capacity target
	// (default 10 GB) and retention (default 14 days); negatives are
	// rejected at load.
	GoBuildCache      string   `json:"go_build_cache,omitempty"`
	GoCacheMaxMB      int      `json:"go_build_cache_max_mb,omitempty"`
	GoCacheRetainDays int      `json:"go_build_cache_retain_days,omitempty"`
	Models            p.Models `json:"models"`

	// walkOverride, startOverride and journalEventSink are test hooks for
	// the storage collector's I/O and session-failure paths and for the
	// sweep's journal-recovery delivery, so the failures are exercised
	// under root too without permission bits or a real server. All three
	// are nil in production.
	walkOverride     func(string, fs.WalkDirFunc) error
	startOverride    func(int) (string, error)
	journalEventSink func(dir string, ev p.Event) error
}
type RunTeam func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error)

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

// lockTask takes a team slot lock for a real claim. Flocking alone is not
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
func (c *Config) Validate() error {
	u, e := url.Parse(c.Server)
	if e != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid server URL")
	}
	if !filepath.IsAbs(c.Runtime) {
		return errors.New("runtime must be absolute")
	}
	if c.Capacity < 1 {
		c.Capacity = 1
	}
	if c.PollSeconds < 1 {
		c.PollSeconds = 5
	}
	if err := c.Models.ValidateSpecialists(); err != nil {
		return err
	}
	if err := c.Models.ValidateGuardrails(); err != nil {
		return err
	}
	if err := c.Models.ValidateFallbacks(); err != nil {
		return err
	}
	if c.SweepAfterSeconds < 0 {
		return errors.New("sweep_after_seconds must not be negative")
	}
	if c.GoCacheMaxMB < 0 {
		return errors.New("go_build_cache_max_mb must not be negative")
	}
	if c.GoCacheRetainDays < 0 {
		return errors.New("go_build_cache_retain_days must not be negative")
	}
	if c.GoBuildCache != "" {
		if p2 := filepath.Clean(c.GoBuildCache); !filepath.IsAbs(p2) {
			return errors.New("go_build_cache must be an absolute path")
		}
	}
	// A role needs a runnable command: its own configured one, or the model
	// of the specialist bound to it. Both resolve through Models.Command.
	for _, role := range []string{"lead", "worker", "reviewer"} {
		if len(c.Models.Command(role)) == 0 {
			return fmt.Errorf("configure a %s command or bind a specialist that carries its own model", role)
		}
	}
	return os.MkdirAll(c.Runtime, 0700)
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

// The hidden subprocess is part of the same executable. It keeps the
// current team's mailboxes, model pipes, checkout and log spool alive.
// The main process may be replaced independently at any time.
func Serve(ctx context.Context, c Config, token, configPath string, once bool, run RunTeam) error {
	if err := c.Validate(); err != nil {
		return err
	}
	// The cache path is applied per run in Execute, never to the whole
	// process environment.
	guard, err := Lock(filepath.Join(c.Runtime, "runner.lock"))
	if err != nil {
		return fmt.Errorf("runner already running: %w", err)
	}
	defer guard.Close()
	// The main process logs to the process default — the loggers here are
	// explicit locals, so nothing in this package ever touches the global
	// handler; the team process alone swaps its client's logger for the
	// claim's team.log, before any goroutine shares that client.
	logger := slog.Default()
	client := NewClient(c.Server, token, "", c.Runtime)
	// Every exit path stops the reporter with the runner itself.
	beatCtx, stopBeats := context.WithCancel(ctx)
	defer stopBeats()
	var active atomic.Int64
	facts := newStorageFacts() // the sweep's failure facts, reported on their own route
	beating := false
	var retry time.Time
	var sweeping atomic.Bool // a stuck reclamation never overlaps itself
	nextSweep := time.Time{} // the first loop pass sweeps a restart's leftovers
	for ctx.Err() == nil {
		if time.Now().After(nextSweep) {
			nextSweep = time.Now().Add(time.Minute)
			// The sweep runs beside the claim loop, never in front of it: a
			// reclamation that waits on a stuck git or a hard-to-kill stray
			// must not delay the next claim. One sweep at a time; the next
			// tick re-reads whatever is left.
			if sweeping.CompareAndSwap(false, true) {
				go func() {
					defer sweeping.Store(false)
					// The sweep reports one structured round outcome: one
					// failed round per failing sweep, whatever it held, the
					// last redacted failure line, and the bytes its reclaims
					// actually measured. The cache trim's outcome joins the
					// same round: its failures, and its exact reclaims (the
					// trim never removes a hard-linked entry, so its byte
					// counts are complete). A clean combined round clears
					// the consecutive count.
					failed, lastFail, sRec := sweepRuntimeFacts(c, time.Now(), func(msg string) {
						logger.Info("sweep", "detail", msg)
					}, os.RemoveAll)
					tRec, trimFailed, trimFailMsg := trimGoBuildCacheFacts(c, time.Now(), func(msg string) {
						logger.Info("gocache", "detail", msg)
					})
					rec := roundReclaim{Happened: sRec.Happened || tRec.Happened}
					switch {
					case sRec.Happened && tRec.Happened:
						rec.Known = sRec.Known && tRec.Known
						rec.Bytes = sRec.Bytes + tRec.Bytes
					case sRec.Happened:
						rec.Known, rec.Bytes = sRec.Known, sRec.Bytes
					case tRec.Happened:
						rec.Known, rec.Bytes = tRec.Known, tRec.Bytes
					}
					if trimFailed && trimFailMsg != "" {
						lastFail = trimFailMsg
					}
					facts.endRound(failed || trimFailed, lastFail, rec)
					// The cache trim runs beside the claim loop like the
					// claim sweep, under the lease and never blocking a
					// claim; an active team's shared lease skips it.
					// (Its outcome is folded into the round above.)
				}()
			}
		}
		if time.Now().After(retry) {
			drain, stop := context.WithTimeout(ctx, 5*time.Second)
			if err := client.drain(drain); err != nil {
				var failure *serverFailure
				if errors.As(err, &failure) {
					err = failure
				}
				logger.Warn("archive recovery", "err", err)
			}
			stop()
			retry = time.Now().Add(time.Minute)
		}
		n, e := activeCount(c.Runtime)
		if e != nil {
			return e
		}
		active.Store(int64(n))
		if !once && !beating {
			// The first beat follows this first successful count, so it
			// reports the true occupancy; later beats just read the atomic.
			beating = true
			go storageLoop(beatCtx, client, c, facts, logger)
			go reportLoop(beatCtx, client, p.RunnerSnapshot{
				ID:        RunnerID(c.Runtime),
				Capacity:  c.Capacity,
				Version:   runnerVersion(),
				StartedAt: time.Now().UTC(),
			}, &active)
		}
		if n < c.Capacity {
			job, err := client.claim(ctx)
			if err != nil {
				if once {
					return err
				}
				logger.Warn("claim failed", "err", err)
			} else if job.Claim != "" {
				lock, err := lockTask(teamPath(c, job))
				if errors.Is(err, syscall.EWOULDBLOCK) && !once {
					// A revoked team may still be finishing its final turn.
					// Its slot remains counted. Leave the unused claim to
					// expire while other issues continue to be served.
					logger.Info("waiting for prior team to exit", "project", job.Project.Name, "issue", job.Issue.ID, "session", p.RunSession(job.Claim))
					select {
					case <-ctx.Done():
						return nil
					case <-time.After(time.Duration(c.PollSeconds) * time.Second):
					}
					continue
				}
				if err != nil {
					return fmt.Errorf("team already active: %w", err)
				}
				// A real claim re-arms the idle clock of its team lock; the
				// descriptor holds the slot, so the sweep keeps it alive
				// anyway, and the refresh only keeps the timestamp honest.
				// A failed refresh is reported, never silent and never fatal:
				// the verified flock keeps guarding the team.
				if err := touchTeamLock(teamPath(c, job), lock); err != nil {
					logger.Warn("team lock refresh failed", "err", sweepNote(teamPath(c, job), "[team-lock]", "%v", err))
				}
				if once {
					defer lock.Close()
					return Execute(ctx, c, token, job, run)
				}
				e = start(logger, configPath, job, lock)
				lock.Close()
				if e != nil {
					return e
				}
				logger.Info("team launched", "project", job.Project.Name, "issue", job.Issue.ID, "session", p.RunSession(job.Claim))
				continue
			} else if once {
				return nil
			}
		} else if once {
			return errors.New("no free team slot")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(c.PollSeconds) * time.Second):
		}
	}
	return nil
}
func start(logger *slog.Logger, configPath string, j p.Job, lock *os.File) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	b, e := json.Marshal(j)
	if e != nil {
		return e
	}
	cmd := exec.Command(exe, "team", "-config", configPath)
	cmd.Stdin = strings.NewReader(string(b))
	cmd.ExtraFiles = []*os.File{lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// No parent-side log handle at all: the child records its own bounded,
	// redacted team.log under its spool lock, raw child stdout is discarded
	// so private chat and model output never reach disk unfiltered, and a
	// hot upgrade never depends on opening a file here.
	if e = cmd.Start(); e != nil {
		return e
	}
	go func() {
		if e := cmd.Wait(); e != nil {
			logger.Warn("team exit", "project", j.Project.Name, "issue", j.Issue.ID, "session", p.RunSession(j.Claim), "err", e)
		}
	}()
	return nil
}
func Child(ctx context.Context, c Config, token string, stdin io.Reader, run RunTeam) error {
	if e := c.Validate(); e != nil {
		return e
	}
	lock := os.NewFile(3, "team")
	if lock == nil {
		return errors.New("missing owner descriptor")
	}
	defer lock.Close()
	syscall.CloseOnExec(3)
	var job p.Job
	if err := json.NewDecoder(stdin).Decode(&job); err != nil {
		return err
	}
	info, e := lock.Stat()
	if e != nil {
		return e
	}
	actual, e := os.Stat(teamPath(c, job))
	if e != nil || !os.SameFile(info, actual) {
		return errors.New("team owner descriptor mismatch")
	}
	return Execute(ctx, c, token, job, run)
}
func Execute(ctx context.Context, c Config, token string, j p.Job, run RunTeam) (err error) {
	if j.Claim == "" || filepath.Base(j.Claim) != j.Claim || strings.HasPrefix(j.Claim, ".") {
		return errors.New("bad claim")
	}
	dir := filepath.Join(c.Runtime, j.Claim)
	if e := os.Mkdir(dir, 0700); e != nil {
		return e
	}
	spool, e := Lock(filepath.Join(dir, "spool.lock"))
	if e != nil {
		return e
	}
	defer spool.Close()
	// The team's own record, held for as long as this process holds the
	// spool lock: safe lifecycle and failure facts only — never raw chat,
	// prompts or model output — redacted and bounded by the obs boundary.
	// An unavailable log degrades to silence inside openTeamLog.
	tlog, closeTeamLog := openTeamLog(dir, token, j.Claim)
	defer closeTeamLog.Close()
	session := p.RunSession(j.Claim)
	tlog = tlog.With("project", j.Project.Name, "issue", j.Issue.ID, "session", session)
	if recordErr := recordClaimArtifactDir(dir, j.ArtifactDir); recordErr != nil {
		tlog.Warn("artifact dir record failed", "err", sweepNote(dir, claimLabel(j.Claim), "%v", recordErr))
	}
	tlog.Info("team started")
	var result p.Result
	started := time.Now()
	defer func() {
		if err != nil {
			// The run's error is untrusted — it may carry private chat,
			// model prompts or an HTTP body — so the record keeps only the
			// fixed operation category and the allowed context classes;
			// the redacted cause stays in the result summary alone.
			tlog.Warn("team finished", "status", "failed", "duration_ms", time.Since(started).Milliseconds(), "err", teamFailureClass(err))
			return
		}
		tlog.Info("team finished", "status", result.Status, "duration_ms", time.Since(started).Milliseconds())
	}()
	client := NewClient(c.Server, token, j.Claim, dir)
	// The only logger swap, made before the client reaches the heartbeat
	// goroutine or the run.
	client.bgLog = tlog
	if e := client.tick(ctx); e != nil {
		return e
	}
	// This extra lock protects the local branch even if a new runtime root
	// is used or an expired team has not yet observed a revoked lease.
	lockDir := filepath.Join(j.Project.Path, ".git")
	if fi, e := os.Stat(lockDir); e != nil || !fi.IsDir() {
		lockDir = c.Runtime
	}
	owner, e := Lock(filepath.Join(lockDir, filepath.Base(teamPath(c, j))+".lock"))
	if e != nil {
		return fmt.Errorf("live work on the same issue: %w", e)
	}
	defer owner.Close()
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	// The managed build cache travels with the run context, so Serve never
	// mutates the process environment and every flow of this installation
	// resolves the same cache as the runner's trim.
	work = withCacheContext(work, c)
	go func() {
		last := time.Now()
		ticker := time.NewTicker(12 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-ticker.C:
				tickAttempt, tickCancel := context.WithDeadline(work, last.Add(heartbeatGrace))
				e := client.tick(tickAttempt)
				tickCancel()
				if e != nil {
					if errors.Is(e, ErrRevoked) || time.Since(last) > heartbeatGrace {
						cancel()
						return
					}
					// A canceled run is ending anyway; its shutdown noise
					// stays out of the record.
					if work.Err() == nil {
						tlog.Warn("claim heartbeat", "err", e)
					}
				} else {
					last = time.Now()
				}
			}
		}
	}()
	if e := client.Log(work, p.Event{ID: "node.start", Role: "runner", Kind: "start", Agent: "runner", Session: session, Text: j.Project.Name + "/" + j.Issue.ID}); e != nil {
		return e
	}
	result, err = run(work, j, c.Models, dir, client)
	if work.Err() != nil {
		return work.Err()
	}
	if err != nil {
		result.Status = "failed"
		result.Summary = "execution: " + cleanFailure(err.Error(), token)
	}
	data, e := json.Marshal(result)
	if e != nil {
		return e
	}
	if e = client.Log(work, p.Event{ID: "node.finish", Role: "runner", Agent: "runner", Kind: "decision", Session: session, Text: string(data)}); e != nil {
		return e
	}
	// flush handles reconnects. Pending events remain on disk for the next drain.
	if e = client.flush(work); e != nil {
		if errors.Is(e, ErrRevoked) {
			return e
		}
		return fmt.Errorf("archive pending: %w", e)
	}
	if e = client.post(work, "result", result, nil); e != nil {
		return fmt.Errorf("check project after result submission: %w", e)
	}
	if err != nil {
		return runFailure{err}
	}
	if result.Status == "failed" {
		return errors.New("team reported failure; check execution log")
	}
	return nil
}
