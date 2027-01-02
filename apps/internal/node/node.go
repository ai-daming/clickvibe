package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/taskservices"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

type Config struct {
	Name          string `json:"name,omitempty"`
	Server        string `json:"server"`
	Runtime       string `json:"runtime"`
	Capacity      int    `json:"capacity"`
	MemoryPoolMiB int    `json:"memory_pool_mib,omitempty"`
	PollSeconds   int    `json:"poll_seconds"`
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

	// ToolchainPaths declares local custom development-tool directories for
	// the capability probe (#1079), e.g. a private JDK under
	// ~/tools/jdk-21/bin: the probe reports which supported development
	// tools (never an AI CLI identity) and versions resolve there. CLIPaths
	// declares local custom AI CLI binaries or directories, e.g. a codex
	// under ~/.local/bin: a known claude/codex/pi binary there resolves
	// into that CLI's own probe and takes precedence over PATH. Each entry
	// is an absolute path or a home-anchored ~/ path, resolved locally by
	// ResolveDeclaredPath (probe_paths.go); an invalid or unresolvable
	// declaration is reported as unavailable/path-invalid at its index and
	// never blocks startup or heartbeats. The zero-based order within each
	// slice is the correlation key the probe reports back
	// (PathObservation.Kind + Index), so reordering the declared list
	// changes report correlation. The paths themselves stay local: they are
	// never sent to the Server and never appear in any report.
	ToolchainPaths []string `json:"toolchain_paths,omitempty"`
	CLIPaths       []string `json:"cli_paths,omitempty"`

	// These test hooks exercise
	// the storage collector's I/O and session-failure paths and for the
	// sweep's journal-recovery delivery, so the failures are exercised
	// without relying on permission bits or a real server. They
	// are nil in production.
	walkOverride     func(string, fs.WalkDirFunc) error
	startOverride    func(int) (string, error)
	removeOverride   func(string) error
	journalPublisher p.ArtifactPublisher
	diagnostics      *Client
}
type RunTeam func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error)

// ServerURLProblem reports why raw is not a usable Server address for a
// runner configuration, or "" when it is. The rule is exactly the URL rule
// of Config.Validate, extracted here so a reader of an existing
// configuration file can apply the same check side-effect free: no field is
// defaulted, nothing is written, and a value the rule refuses (no http(s)
// scheme, no host, or one carrying credentials, a query or a fragment) is
// never printed back — callers show only a safe scheme://host form for
// values that pass.
func ServerURLProblem(raw string) string {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
		return "invalid server URL"
	}
	return ""
}

func (c *Config) removeFunc() func(string) error {
	if c.removeOverride != nil {
		return c.removeOverride
	}
	return removeClaimTree
}

func (c *Config) Validate() error {
	if strings.TrimSpace(c.Name) == "" {
		c.Name, _ = os.Hostname()
	}
	c.Name = p.RunnerName(c.Name)
	if problem := ServerURLProblem(c.Server); problem != "" {
		return errors.New(problem)
	}
	if !filepath.IsAbs(c.Runtime) {
		return errors.New("runtime must be absolute")
	}
	if c.MemoryPoolMiB < 0 || uint64(c.MemoryPoolMiB) >= 1<<44 {
		return errors.New("invalid memory_pool_mib")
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

// The hidden subprocess is part of the same executable. It keeps the
// current team's mailboxes, model pipes, checkout and log spool alive.
// The main process may be replaced independently at any time.
func Serve(ctx context.Context, c Config, token, configPath string, once bool, run RunTeam) (retErr error) {
	if err := c.Validate(); err != nil {
		return err
	}
	// The cache path is applied per run in Execute, never to the whole
	// process environment.
	guard, err := lockTask(filepath.Join(c.Runtime, "runner.lock"))
	if err != nil {
		return fmt.Errorf("runner already running: %w", err)
	}
	defer guard.Close()
	if err := c.prepareTeamPool(ctx); err != nil {
		return err
	}
	// The main process logs to the process default — the loggers here are
	// explicit locals, so nothing in this package ever touches the global
	// handler; the team process alone swaps its client's logger for the
	// claim's team.log, before any goroutine shares that client.
	logger := slog.Default()
	client := NewClient(c.Server, token, "", c.Runtime)
	client.setRunner(c)
	// #1198 wave 2: publish the effective development-tool directories once
	// at startup, before the heartbeat loop installs anything: a restarted
	// Runner rewrites the Teams' live source from its own local declarations
	// even when no downlink ever arrives. Teams gate by revision, so this
	// cannot roll back a newer revision they already applied.
	client.publishToolchainDirs()
	faults := &runnerFaults{client: client, last: make(map[string]string)}
	c.diagnostics = client
	client.reportFault = faults.note
	defer func() {
		faults.note("runner exit", retErr)
		attempt, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		faults.drain(attempt)
	}()
	// Every exit path stops the reporter with the runner itself, and
	// waits out the goroutines Serve started beside the claim loop: a
	// sweep or drain still running at return must not write into the
	// runtime root afterwards — its fault record would land in a
	// directory the caller may already be reclaiming.
	var background sync.WaitGroup
	beatCtx, stopBeats := context.WithCancel(ctx)
	defer background.Wait()
	defer stopBeats()
	// #1193: the independent credential-identification reporter runs beside
	// the claim loop in the main process (the one holding the server
	// token). It is read-only and never blocks claiming or heartbeats; its
	// lifecycle is the beat context, like every other Serve goroutine.
	background.Add(1)
	go func() {
		defer background.Done()
		RunCredentialReport(beatCtx, c, client)
	}()
	var active atomic.Int64
	facts := newStorageFacts() // the sweep's failure facts, reported on their own route
	beating := false
	var retry time.Time
	var draining atomic.Bool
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
				background.Add(1)
				go func() {
					defer background.Done()
					defer sweeping.Store(false)
					recoveryCtx, cancelRecovery := context.WithTimeout(beatCtx, 20*time.Second)
					if err := taskservices.Sweep(recoveryCtx, serviceStateDir(c.Runtime)); err != nil {
						logger.Warn("task services recovery", "err", p.Diagnostic(err.Error()))
					}
					cancelRecovery()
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
					}, c.removeFunc())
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
					var fault error
					if failed || trimFailed {
						fault = errors.New(lastFail)
					}
					faults.note("sweep", fault)
					// The cache trim runs beside the claim loop like the
					// claim sweep, under the lease and never blocking a
					// claim; an active team's shared lease skips it.
					// (Its outcome is folded into the round above.)
				}()
			}
		}
		if time.Now().After(retry) && draining.CompareAndSwap(false, true) {
			retry = time.Now().Add(time.Minute)
			runDrain := func() {
				defer draining.Store(false)
				drain, cancel := context.WithTimeout(beatCtx, 2*time.Minute)
				defer cancel()
				faults.drain(drain)
				err := client.drain(drain)
				faults.note("drain", err)
				if err != nil && beatCtx.Err() == nil {
					logger.Warn("archive recovery", "err", client.localFailure(err))
				}
			}
			if once {
				runDrain()
			} else {
				background.Add(1)
				go func() {
					defer background.Done()
					runDrain()
				}()
			}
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
			// #1079: the AI CLI / custom path probe rides its own slow loop
			// beside the claim loop; the heartbeat only reads its latest
			// completed result, so a probe pass never delays a claim or a
			// beat.
			go cliProbeLoop(beatCtx, client, c)
			background.Add(1)
			go func() {
				defer background.Done()
				serviceCapabilityLoop(beatCtx, client)
			}()
			go reportLoop(beatCtx, client, p.RunnerSnapshot{
				ID:        client.runnerID,
				Name:      client.runnerName,
				Capacity:  c.Capacity,
				Version:   runnerVersion(),
				StartedAt: time.Now().UTC(),
			}, &active)
			// The platform-verify poll rides the same stop signal as the
			// other background loops: an idle Runner with a free slot offers
			// its real platform for matching verification requests (#828).
			go platformVerifyLoop(beatCtx, c, client, logger, &active)
		}
		job, lock, err := client.claimSlot(ctx, c, n)
		faults.note("claim", err)
		if err != nil {
			if once {
				return err
			}
			logger.Warn("claim failed", "err", err)
		} else if job.Claim != "" {
			// #1198 wave 1: freeze the effective development-tool directories at
			// dispatch time, so the Team reads the latest pushed revision when it
			// starts, never a snapshot captured before this claim. One decoration
			// point serves both the resident child handoff (the job is marshaled
			// below) and the -once in-process run.
			job.ToolchainDirs = client.toolchainDirs(c)
			if once {
				defer lock.Close()
				e := execute(ctx, c, token, job, run, enterTeamScopeFn(c, ctx))
				if e == nil {
					// The one-shot run ended normally and released its
					// spool lock: reclaim this claim at once, skipping
					// only the sweep's startup grace bound. An
					// unconfirmed archive keeps the directory for the
					// drain and the periodic sweep, unchanged.
					reclaimOwnClaim(c, job.Claim)
				}
				return e
			}
			err = start(ctx, logger, configPath, job, lock, c, func(err error) { faults.note("team process", err) })
			lock.Close()
			if err != nil {
				return err
			}
			logger.Info("team launched", "project", job.Project.Name, "issue", job.Issue.ID, "session", p.RunSession(job.Claim))
			continue
		} else if once {
			if n >= c.Capacity {
				return errors.New("no free team slot")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(c.PollSeconds) * time.Second):
		}
	}
	return nil
}

func startTeamWithInput(cmd *exec.Cmd, lock *os.File, payload []byte, timeout time.Duration) error {
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("team input pipe: %w", err)
	}
	// cmd.Stdin as an io.Reader is copied asynchronously after Start
	// returns; a Runner replacement may truncate the write, so only the
	// write completion is awaited here, not Team exit. Serve cancellation
	// does not affect this handoff.
	cmd.Stdin = r
	if err := startTeamProcess(cmd, lock); err != nil {
		_ = r.Close()
		_ = w.Close()
		return err
	}
	_ = r.Close()
	done := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		_ = w.Close()
		close(done)
	})
	_, err = w.Write(payload)
	timedOut := !timer.Stop()
	if timedOut {
		<-done
	} else {
		_ = w.Close()
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if timedOut {
			return fmt.Errorf("team input write timed out after %s", timeout)
		}
		return fmt.Errorf("team input write: %w", err)
	}
	return nil
}

func start(ctx context.Context, logger *slog.Logger, configPath string, j p.Job, lock *os.File, c Config, report func(error)) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	b, e := json.Marshal(j)
	if e != nil {
		return e
	}
	cmd := exec.Command(exe, "team", "-config", configPath)
	// No parent-side log handle at all: the child records its own bounded,
	// redacted team.log under its spool lock, raw child stdout is discarded
	// so private chat and model output never reach disk unfiltered, and a
	// hot upgrade never depends on opening a file here.
	if e = startTeamWithInput(cmd, lock, b, 30*time.Second); e != nil {
		return e
	}
	go func() {
		if e := cmd.Wait(); e != nil {
			report(fmt.Errorf("session %s: %w", p.RunSession(j.Claim), e))
			logger.Warn("team exit", "project", j.Project.Name, "issue", j.Issue.ID, "session", p.RunSession(j.Claim), "err", e)
			return // an abnormal exit keeps the claim for the periodic sweep
		}
		if ctx.Err() != nil {
			// The parent stopped serving before the exit was observed —
			// a hot upgrade replaces the whole process — so the exit
			// notification is treated as lost and the periodic sweep's
			// original recovery applies unchanged.
			return
		}
		logger.Info("team exit", "project", j.Project.Name, "issue", j.Issue.ID, "session", p.RunSession(j.Claim), "err", nil)
		// The team ended normally and released its spool lock: reclaim
		// this claim at once, skipping only the sweep's startup grace
		// bound. An unconfirmed archive keeps the directory for the drain
		// and the periodic sweep, unchanged.
		reclaimOwnClaim(c, j.Claim)
	}()
	return nil
}
func Child(ctx context.Context, c Config, token string, stdin io.Reader, run RunTeam) error {
	if e := c.Validate(); e != nil {
		return e
	}
	lock, err := inheritedTeamLock()
	if err != nil {
		return err
	}
	defer lock.Close()
	var job p.Job
	if err := json.NewDecoder(stdin).Decode(&job); err != nil {
		return err
	}
	info, e := lock.Stat()
	if e != nil {
		return e
	}
	actual, e := os.Lstat(slotPath(c, job))
	if e != nil || !os.SameFile(info, actual) {
		return errors.New("team owner descriptor mismatch")
	}
	return execute(ctx, c, token, job, run, enterTeamScopeFn(c, ctx))
}

// Execute runs an embedded job. Only the dedicated team and -once processes
// may change cgroup membership, which affects the entire calling process.
func Execute(ctx context.Context, c Config, token string, j p.Job, run RunTeam) error {
	return execute(ctx, c, token, j, run, nil)
}

func execute(ctx context.Context, c Config, token string, j p.Job, run RunTeam, scopeErr error) (err error) {
	if j.Claim == "" || filepath.Base(j.Claim) != j.Claim || strings.HasPrefix(j.Claim, ".") {
		return errors.New("bad claim")
	}
	dir := filepath.Join(c.Runtime, j.Claim)
	// The Runner's own tmpdir probe runs before the claim directory is
	// created (#1024): an unwritable real runtime root is a proved tmpdir
	// gap that still travels the authenticated result transport below,
	// instead of a bare os.Mkdir failure the Server never hears about.
	var preGap *prestartGap
	if err := probeTmpDir(c.Runtime); err != nil {
		preGap = &prestartGap{stage: p.EnvStageTmpDir, err: errors.New(redact(c.Runtime, err))}
	}
	if preGap == nil {
		if e := os.Mkdir(dir, 0700); e != nil {
			return e
		}
		spool, e := lockTask(filepath.Join(dir, "spool.lock"))
		if e != nil {
			return e
		}
		defer spool.Close()
	} else if e := clientlessEnvWait(ctx, c, token, j, preGap); e != nil {
		return e
	} else {
		return nil
	}
	// The team's own record, held for as long as this process holds the
	// spool lock: safe lifecycle and failure facts only — never raw chat,
	// prompts or model output — redacted and bounded by the obs boundary.
	// An unavailable log degrades to silence inside openTeamLog.
	tlog, closeTeamLog := openTeamLog(dir, token, j.Claim)
	defer closeTeamLog.Close()
	session := p.RunSession(j.Claim)
	tlog = tlog.With("project", j.Project.Name, "issue", j.Issue.ID, "session", session)
	tlog.Info("team started")
	var result p.Result
	started := time.Now()
	client := NewClient(c.Server, token, j.Claim, dir)
	client.setRunner(c)
	client.initProgress(j)
	// The only logger swap, made before the client reaches the heartbeat
	// goroutine or the run.
	client.bgLog = tlog
	defer func() {
		defer func() {
			attempt, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = client.sendTeamDiagnostic(attempt)
		}()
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
	if e := client.tick(ctx); e != nil {
		return e
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	// The managed build cache travels with the run context, so Serve never
	// mutates the process environment and every flow of this installation
	// resolves the same cache as the runner's trim.
	work = withCacheContext(work, c)
	if len(j.Project.Services) != 0 {
		work = team.WithServiceState(work, serviceStateDir(c.Runtime))
	}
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
	go client.retryPendingLogs(work)
	if e := client.Log(work, p.Event{ID: "node.start", Role: "runner", Kind: "start", Agent: "runner", Session: session, Text: j.Project.Name + "/" + j.Issue.ID}); e != nil {
		return e
	}
	if scopeErr != nil && c.MemoryPoolMiB == 0 {
		// A missing user manager must not break previously working Linux runners.
		tlog.Warn("CPU scheduling unavailable", "err", scopeErr)
	} else {
		err = scopeErr
	}
	// The Runner's own pre-start preparation (#1024): a proved refusal —
	// the git binary, a role CLI through the shared typed preparation
	// entry, the isolation tool or the claim temp directory — pauses the
	// claim as a task-scoped environment wait before the Team starts;
	// every ordinary error keeps the paths below unchanged.
	gap := func() *prestartGap {
		cache, closeCache := verifyToolCache(gocache.FromContext(work), dir, dir)
		defer closeCache()
		return prestartEnvGap(work, dir, c, cache)
	}()
	if gap == nil && err == nil && (j.Base != "" || j.Head != "") {
		err = client.prepareGit(work, c.Runtime, j)
		if err == nil {
			j.LocalRepo = client.git.repo
		} else if gerr := probeGit(); gerr != nil {
			// 复测：只有 git 本体无法启动才是可核实的环境缺项；网络、
			// 磁盘等普通 Git 错误保持原失败路径。
			gap = &prestartGap{stage: p.EnvStageGit, tool: "git", err: errors.New(redact(c.Runtime, gerr))}
			err = nil
		}
	}
	// #1194: the selection sidecar names the credential actually in effect
	// with the #1193 derived ID, so the run needs the operations-channel
	// credential-ID key. One bounded bootstrap fetch at claim start — never
	// on the model hot path; a failure is not a claim failure, the selection
	// then records its credential unknown (key-missing) and nothing is
	// invented from a name.
	var runOpts []team.RunOption
	bootCtx, bootCancel := context.WithTimeout(work, 15*time.Second)
	boot, bootErr := client.CredentialBootstrap(bootCtx)
	bootCancel()
	if bootErr == nil && len(boot.Key) >= 32 {
		runOpts = append(runOpts, team.WithCredentialKey(boot.Key))
	}
	// #1194: the same answer also negotiates the selection transport — the
	// private original ingress kind this Server accepts. A failed bootstrap
	// keeps the current capability unchanged (fail-safe on transient).
	if bootErr == nil {
		client.noteSelectionPeer(boot.SelectionArchiveVersion)
	}
	// #1194: the selection record names the device it ran on with the
	// Runner's own opaque node identity — the same authenticated claim
	// identity the Runner presents to the Server. Nothing is guessed from a
	// host name.
	if id := client.CurrentRunnerID(); id != "" {
		runOpts = append(runOpts, team.WithDevice(id))
	}
	if gap != nil {
		result = envGapResult(j, gap)
	} else if err == nil {
		result, err = run(work, j, c.Models, dir, client, runOpts...)
	}
	if work.Err() != nil {
		return work.Err()
	}
	if err != nil {
		result.Status = "failed"
		result.Summary = executionFailureSummary(err, c.Runtime, c.Server, j.Claim, token)
		// Carry a typed project read outage across the Runner boundary.
		// Never infer retryability from a model or test transcript.
		var failure *serverFailure
		if errors.As(err, &failure) && failure.Transient() {
			result = p.Result{Status: "wait", Summary: result.Summary, Wait: &p.WaitFailure{Stage: p.WaitStageProjectStateRead, Reason: result.Summary}}
			err = nil
		}
	}
	if e := client.archiveResult(work, session, result); e != nil {
		return e
	}
	var e error
	switch {
	case result.Status == "ready":
		e = client.submitGit(work, j, result)
	case result.EnvMissing != nil:
		// The task-scoped environment wait shares the bounded delivery: an
		// unknown outcome is reconciled by fact, never replayed — a live
		// heartbeat cannot prove the write was never executed, so the scene
		// stays with the bounded diagnostic and the gap re-proves itself on
		// the issue's next claim.
		e = postEnvGapResult(work, client, result)
	default:
		e = client.post(work, "result", result, nil)
	}
	if e != nil {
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

func (c *Client) archiveResult(ctx context.Context, session string, r p.Result) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := c.Log(ctx, p.Event{ID: "node.finish", Role: "runner", Agent: "runner", Kind: "decision", Session: session, Text: string(data)}); err != nil {
		return err
	}
	// flush handles reconnects. Pending events remain on disk for the next drain.
	if err = c.flush(ctx); err != nil && !errors.Is(err, ErrRevoked) {
		return fmt.Errorf("archive pending: %w", err)
	}
	return err
}
