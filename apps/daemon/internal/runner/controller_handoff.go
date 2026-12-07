package runner

import (
	"context"
	"fmt"
	"sync"
)

// actorHandoffRegistry tracks the task controllers that own live detached
// sessions so a hot restart can quiesce them before re-attaching in the
// next daemon. Registration is rejected once a quiesce started: a controller
// created afterwards would own processes the restarting daemon never waits
// for.
type actorHandoffRegistry struct {
	mu        sync.Mutex
	quiescing bool
	members   map[*TaskController]*handoffMember
}

type handoffMember struct {
	signal chan struct{} // closed when the quiesce starts
	ack    chan struct{} // closed when the controller settled (or left)
}

func (r *actorHandoffRegistry) join(c *TaskController) (<-chan struct{}, chan struct{}, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.quiescing {
		return nil, nil, false
	}
	if r.members == nil {
		r.members = make(map[*TaskController]*handoffMember)
	}
	if m, ok := r.members[c]; ok {
		return m.signal, m.ack, true
	}
	m := &handoffMember{signal: make(chan struct{}), ack: make(chan struct{})}
	r.members[c] = m
	return m.signal, m.ack, true
}

// leave deregisters a controller. If the controller never acknowledged the
// quiesce (for example it exited through a hot-detach cancellation), the
// ack is closed so a waiting quiesce never blocks on it.
func (r *actorHandoffRegistry) leave(c *TaskController, acked bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.members[c]
	if !ok {
		return
	}
	delete(r.members, c)
	if !acked {
		close(m.ack)
	}
}

// quiesce signals every registered controller and waits, bounded by ctx,
// until each one settled its outbound operations and DB receipts. Waiting
// again while a quiesce is already in progress is idempotent: the signals
// are only closed on the first call and every waiter observes the same acks.
func (r *actorHandoffRegistry) quiesce(ctx context.Context) error {
	r.mu.Lock()
	if !r.quiescing {
		r.quiescing = true
		for _, m := range r.members {
			close(m.signal)
		}
	}
	acks := make([](<-chan struct{}), 0, len(r.members))
	for _, m := range r.members {
		acks = append(acks, m.ack)
	}
	r.mu.Unlock()
	for _, ack := range acks {
		select {
		case <-ack:
		case <-ctx.Done():
			return fmt.Errorf("actor hand-off quiesce incomplete: %w", ctx.Err())
		}
	}
	return nil
}

// joinHandoff registers this controller with the detached-session hand-off
// registry. It is idempotent and safe to call before Run (the Lead engine
// calls it before TaskEnvironment); direct Run joins on its own. It reports
// false when a quiesce already started and the controller was rejected.
func (c *TaskController) joinHandoff(ctx context.Context) bool {
	if c.config.Detached == nil {
		return true
	}
	if c.handoffAck != nil {
		return true
	}
	signal, ack, ok := c.config.Detached.actors.join(c)
	if !ok {
		return false
	}
	c.handoffSignal, c.handoffAck = signal, ack
	return true
}

// leaveHandoff deregisters the controller at the end of its Run.
func (c *TaskController) leaveHandoff() {
	if c.handoffAck == nil {
		return
	}
	acked := c.handoffAckClosed
	c.config.Detached.actors.leave(c, acked)
	c.handoffSignal, c.handoffAck = nil, nil
}

// handoffRequested reports whether a quiesce was requested for this
// controller. The Lead engine can consult it around TaskEnvironment so the
// task IPC endpoint is not rebuilt while the daemon is handing off.
func (c *TaskController) handoffRequested() bool {
	if c.quiescing {
		return true
	}
	// The signal may have closed before the controller's Run loop started:
	// a nonblocking receive adopts the quiesce here too.
	select {
	case <-c.handoffSignal:
		c.startHandoff()
		return true
	default:
		return false
	}
}

// startHandoff marks the controller as quiescing. Idempotent; called from
// the Run event loop when the registry closes the signal.
func (c *TaskController) startHandoff() {
	if c.quiescing {
		return
	}
	c.quiescing = true
	// Consume the (closed) signal so neither the Run loop nor the blocking
	// select keeps re-reading it in a busy loop.
	c.handoffSignal = nil
	for _, rt := range c.actors {
		if rt.operation != nil && rt.operation.cancelAdmission != nil {
			rt.operation.cancelAdmission()
		}
	}
	c.ackHandoffIfSettled()
}

// ackHandoffIfSettled closes the hand-off ack once no actor has an
// outstanding outbound launch/steer/abort operation or pending stop control.
// Running turns are intentionally not awaited: their shim processes are
// adopted by the next daemon.
func (c *TaskController) ackHandoffIfSettled() {
	if !c.quiescing || c.handoffAck == nil || c.handoffAckClosed {
		return
	}
	for _, rt := range c.actors {
		if rt.operation != nil || rt.stop != nil {
			return
		}
	}
	c.handoffAckClosed = true
	close(c.handoffAck)
}

// handoffSettled reports whether the controller already acknowledged its
// hand-off quiesce: no actor has an outstanding outbound launch/steer/abort
// operation or pending stop control, so outbound delivery is fully settled.
func (c *TaskController) handoffSettled() bool {
	return c.handoffAckClosed
}

// QuiesceActors pauses every registered task controller at its dispatch
// boundary and waits, bounded by ctx, only for the settlement of their
// outbound launch/steer/abort operations and markDelivered receipts — never
// for full Worker or Lead turns. New controller registrations are rejected
// once the quiesce started. On return the live shim processes are stable to
// re-attach after the restart; a cancelled ctx leaves the waiting to the
// hot-detach path (ErrHotDetach).
func (e *Engine) QuiesceActors(ctx context.Context) error {
	if e.Detached == nil {
		return nil
	}
	return e.Detached.actors.quiesce(ctx)
}
