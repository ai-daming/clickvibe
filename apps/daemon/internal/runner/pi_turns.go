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
}

func NewPiTurns(limit int) *PiTurns {
	return &PiTurns{limit: limit, changed: make(chan struct{})}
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

func (d *stdioDriver) piTurns() *PiTurns {
	if d.config.Role.Backend != "pi" {
		return nil
	}
	return d.cli.PiTurns
}

func (d *stdioDriver) acquirePiTurn(ctx context.Context) (func(), error) {
	p := d.piTurns()
	if p == nil {
		return nil, nil
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	admission, _ := ctx.Value(piAdmissionKey{}).(context.Context)
	if admission != nil {
		stop := context.AfterFunc(admission, cancel)
		defer stop()
		if admission.Err() != nil {
			cancel()
		}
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
		// Check cancellation even when a slot and cancellation arrived together.
		if err := waitCtx.Err(); err != nil {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w: %w", errPiAdmission, err)
		}
		if admission != nil && admission.Err() != nil {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w: %w", errPiAdmission, admission.Err())
		}
		if !p.paused && p.active < p.limit {
			p.active++
			p.mu.Unlock()
			select {
			case <-d.stop:
				p.release()
				return nil, errSessionClosed
			case <-d.done:
				p.release()
				return nil, errSessionClosed
			default:
				return p.release, nil
			}
		}
		changed := p.changed
		p.mu.Unlock()
		if !announced {
			d.emitLocal(SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{
				TS: time.Now(), Type: "waiting", Action: errPiAdmission.Error(),
			}})
			announced = true
		}
		select {
		case <-d.stop:
			return nil, errSessionClosed
		case <-d.done:
			return nil, errSessionClosed
		case <-waitCtx.Done():
			return nil, fmt.Errorf("%w: %w", errPiAdmission, waitCtx.Err())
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
