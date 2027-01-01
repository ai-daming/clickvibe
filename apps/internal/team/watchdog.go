package team

// The member watchdog. A model session that goes silent — a hung CLI, a
// deadlocked child — must be found and terminated with its whole process
// group without the Lead waiting out the full round timeout, and without
// ever killing a member that is still working: an in-flight tool call is
// progress, so a long build or test run inside a tool is never interrupted.
// The termination rides the session context's Cancel (Setpgid plus kill of
// the whole group), and the failure surfaces to the Lead like any other
// member failure: the team keeps running, other members' delivered results
// are untouched.

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// watchdogTick is how often the watchdog rechecks a session's progress;
// the firing bound itself is the configured no-progress threshold.
const watchdogTick = 2 * time.Second

// progressTracker is the activity signal one member session feeds the
// watchdog. Every tool call counts twice — when it starts and when it
// lands — and while one is in flight the member is working, so the
// watchdog never fires on it.
type progressTracker struct {
	mu       sync.Mutex
	last     time.Time
	inflight int
	pgid     int
	activity []activeTool
}

type activeTool struct {
	id, label string
}

func newProgressTracker() *progressTracker {
	return &progressTracker{last: time.Now()}
}

func (p *progressTracker) begin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight++
	p.last = time.Now()
}

func (p *progressTracker) end() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight--
	p.last = time.Now()
}

func (p *progressTracker) touch() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = time.Now()
}

// setActiveTool records only display labels, in start order. The ID pairs
// concurrent reports so finishing one tool leaves any others visible.
func (p *progressTracker) setActiveTool(id, label string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.activity = slices.DeleteFunc(p.activity, func(a activeTool) bool { return a.id == id })
	if label != "" {
		p.activity = append(p.activity, activeTool{id, label})
	}
}

func (p *progressTracker) activeTool() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := len(p.activity); n > 0 {
		return p.activity[n-1].label
	}
	return ""
}

func (p *progressTracker) setPGID(pgid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pgid = pgid
}

func (p *progressTracker) currentPGID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pgid
}

// idle reports how long no event has arrived and whether a tool call is
// currently in flight. Keep both samples as local time.Now values so Sub
// uses the monotonic clock, which stops during suspend on macOS and Linux.
func (p *progressTracker) idle(now time.Time) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return now.Sub(p.last), p.inflight > 0
}

// watchRound supervises one member model session. It returns a stop
// function that always cancels the session context and reports the
// watchdog's cause, empty when the session ended on its own (or on the
// round's hard timeout, which the context itself enforces).
func (t *team) watchRound(cctx context.Context, cancel context.CancelFunc, prog *progressTracker) func() string {
	return t.watchRoundWithProbe(cctx, cancel, prog, sampleProcessTree)
}

func (t *team) watchRoundWithProbe(cctx context.Context, cancel context.CancelFunc, prog *progressTracker, probe func(int) (map[int]time.Duration, error)) func() string {
	if t.guard.noProgress <= 0 || prog == nil {
		return func() string { cancel(); return "" }
	}
	tickInterval := watchdogTick
	if half := t.guard.noProgress / 2; half < tickInterval {
		tickInterval = half
		if tickInterval < 250*time.Millisecond {
			tickInterval = 250 * time.Millisecond
		}
	}
	done := make(chan struct{})
	var cause string
	go func() {
		defer close(done)
		tick := time.NewTicker(tickInterval)
		defer tick.Stop()
		activity := processTreeActivity{probe: probe}
		for {
			select {
			case <-cctx.Done():
				return
			case <-tick.C:
				if pgid := prog.currentPGID(); pgid > 0 && activity.check(pgid) {
					prog.touch()
				}
				idle, busy := prog.idle(time.Now())
				if busy || idle < t.guard.noProgress {
					continue
				}
				// A tree still showing nonzero CPU growth is not verifiably
				// hung: under CPU contention genuine work can advance slower
				// than minCPUProgressDelta per tick, so hold the kill until a
				// full no-progress window passes with zero observed growth. A
				// hung tree (zero deltas, no new children) is still terminated
				// at noProgress measured from its last evidence of progress.
				if grew := activity.lastTreeGrowth(); !grew.IsZero() && time.Since(grew) < t.guard.noProgress {
					continue
				}
				cause = fmt.Sprintf("watchdog: no progress for %s (no tool call or activity); terminated the member process group", idle.Round(time.Second))
				cancel()
				return
			}
		}
	}()
	return func() string {
		cancel()
		<-done
		return cause
	}
}

// sessMu guards the append-only session record file in the claim
// directory; the file feeds the Runner's crash sweep, so it is best-effort
// recovery data and never blocks a session. A group that cannot be read or
// recorded is reported as a bounded, redacted note — a group that was never
// recorded cannot be reaped after a crash, so the fact must stay queryable
// instead of disappearing silently — while the session and the rest of the
// run continue. Appending (never rewriting) keeps every recorded group: a
// read or parse failure cannot overwrite old records, and no live process
// group is ever dropped by a truncation.
func (t *team) recordSession(pid int) {
	started, err := protocol.ProcessStart(pid)
	if err != nil {
		t.reportRecordFailure(fmt.Sprintf("record session group %d: %v", pid, err))
		return
	}
	line := strings.TrimRight(protocol.FormatSessionRecord(pid, started), "\n")
	t.sessMu.Lock()
	defer t.sessMu.Unlock()
	if err := protocol.MigrateSessionLog(t.dir); err != nil {
		t.reportRecordFailure(fmt.Sprintf("record session group %d: %v", pid, err))
		return
	}
	f, err := os.OpenFile(filepath.Join(t.dir, protocol.SessionsFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.reportRecordFailure(fmt.Sprintf("record session group %d: %v", pid, err))
		return
	}
	defer f.Close()
	if _, err := io.WriteString(f, line+"\n"); err != nil {
		t.reportRecordFailure(fmt.Sprintf("record session group %d: %v", pid, err))
	}
}

// reportRecordFailure logs one bounded, redacted system note. The claim
// directory's raw path never reaches the log — it carries the claim name,
// the credential the Runner authenticates with — so every occurrence is
// replaced by a bounded placeholder first. The write rides its own bounded
// context, so a slow or failing sink never blocks a spawning session; a
// failed write lands in t.logErr like every other lost log line and never
// takes the session down.
func (t *team) reportRecordFailure(text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = t.logf(ctx, "team", "system", "note", "", oneLine(protocol.Diagnostic(strings.ReplaceAll(text, t.dir, "[claim]"))))
}
