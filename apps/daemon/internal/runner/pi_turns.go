package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

// PiTurns is shared by all pure Pi RPC sessions constructed by one daemon.
type PiTurns struct {
	mu      sync.Mutex
	limit   int
	active  int
	paused  bool
	changed chan struct{}

	// fbMu guards the lazily created daemon-wide rate-limit cooldown shared
	// by every opted-in Pi Worker, including detached Pi processes.
	fbMu     sync.Mutex
	cooldown *PiCooldown
}

func NewPiTurns(limit int) *PiTurns {
	return &PiTurns{limit: limit, changed: make(chan struct{})}
}

// piCooldown returns the daemon-wide Pi rate-limit cooldown shared by all
// sessions. The first caller fixes the persistence location; daemons pass
// their state directory, tests may pass "" for memory-only sharing.
func (p *PiTurns) piCooldown(stateDir string) *PiCooldown {
	p.fbMu.Lock()
	defer p.fbMu.Unlock()
	if p.cooldown == nil {
		p.cooldown = newPiCooldown(piCooldownPath(stateDir))
	}
	return p.cooldown
}

// SetLimit resizes the shared cap in place; config validation guarantees a
// positive limit. Raising it wakes queued turns. Lowering it never cancels
// active turns: new turns wait until releases bring the active count
// strictly below the new limit.
func (p *PiTurns) SetLimit(limit int) {
	p.mu.Lock()
	increased := limit > p.limit
	p.limit = limit
	if increased {
		p.wake()
	}
	p.mu.Unlock()
}

// PauseAdmission lets startup account for all living turns before any
// resumed controller can send new work.
func (p *PiTurns) PauseAdmission() func() {
	p.mu.Lock()
	p.paused = true
	p.mu.Unlock()
	return sync.OnceFunc(func() {
		p.mu.Lock()
		p.paused = false
		p.wake()
		p.mu.Unlock()
	})
}

// adopt accounts for work already running in a shim. After a cap reduction,
// new turns wait for enough of the adopted turns to finish.
func (p *PiTurns) adopt() func() {
	p.mu.Lock()
	p.active++
	p.mu.Unlock()
	return p.release
}

func (p *PiTurns) release() {
	p.mu.Lock()
	p.active--
	p.wake()
	p.mu.Unlock()
}

func (p *PiTurns) wake() {
	close(p.changed)
	p.changed = make(chan struct{})
}

var errPiAdmission = errors.New("waiting for daemon Pi turn slot")

type piAdmissionKey struct{}
type piAdmittedAtKey struct{}

// piQueuedKey carries an optional hook to record when a Worker must wait.
type piQueuedKey struct{}

func (d *stdioDriver) piTurns() *PiTurns {
	if d.config.Role.Backend != "pi" {
		return nil
	}
	return d.cli.PiTurns
}

func (d *stdioDriver) acquirePiTurn(ctx context.Context) (func(), error) {
	p := d.piTurns()
	if p == nil {
		return nil, issueWorkerPrompt(ctx)
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	admission, _ := ctx.Value(piAdmissionKey{}).(context.Context)
	if admission != nil {
		stop := context.AfterFunc(admission, cancel)
		defer stop()
	}
	canceled := func() error {
		// The cancellation callback may not have run when a slot opens.
		if admission != nil && admission.Err() != nil {
			return fmt.Errorf("%w: %w", errPiAdmission, admission.Err())
		}
		if err := waitCtx.Err(); err != nil {
			return fmt.Errorf("%w: %w", errPiAdmission, err)
		}
		return nil
	}
	d.mu.Lock()
	d.cancelAdmission = cancel
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.cancelAdmission = nil
		d.mu.Unlock()
	}()
	var announced bool
	for {
		p.mu.Lock()
		if err := canceled(); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if !p.paused && p.active < p.limit {
			p.active++
			admittedAt := time.Now()
			p.mu.Unlock()
			select {
			case <-d.stop:
				p.release()
				return nil, errSessionClosed
			case <-d.done:
				p.release()
				return nil, errSessionClosed
			default:
			}
			if err := canceled(); err != nil {
				p.release()
				return nil, err
			}
			// Keep cancellation armed through the synchronous mailbox issue.
			// A successful issue owns this slot and permits the RPC to proceed
			// under its separate request context.
			issueCtx := context.WithValue(waitCtx, piAdmittedAtKey{}, admittedAt)
			if err := issueWorkerPrompt(issueCtx); err != nil {
				p.release()
				if cancelErr := canceled(); cancelErr != nil {
					return nil, cancelErr
				}
				return nil, err
			}
			return p.release, nil
		}
		changed := p.changed
		p.mu.Unlock()
		if !announced {
			queuedAt := time.Now()
			if onQueued, _ := ctx.Value(piQueuedKey{}).(func(context.Context, time.Time) error); onQueued != nil {
				if err := onQueued(waitCtx, queuedAt); err != nil {
					if cancelErr := canceled(); cancelErr != nil {
						return nil, cancelErr
					}
					return nil, err
				}
			}
			d.emitLocal(SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{
				TS: queuedAt, Type: "waiting", Action: errPiAdmission.Error(),
			}})
			announced = true
		}
		select {
		case <-d.stop:
			return nil, errSessionClosed
		case <-d.done:
			return nil, errSessionClosed
		case <-waitCtx.Done():
			return nil, canceled()
		case <-changed:
		}
	}
}

// Caller holds d.mu.
func (d *stdioDriver) releasePiTurn() {
	if d.turn != nil && d.turn.releasePi != nil {
		d.turn.releasePi()
		d.turn.releasePi = nil
	}
}
