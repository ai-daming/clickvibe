package server

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// #765: project, issue and request write locks share one locking contract.
//
// The legacy project lock stays the broad, exclusive barrier: every writer
// that has not migrated yet still takes it, and maintenance/enrollment keep
// their TryLock/ exclusive behavior. Migrated writers take a keyed lock
// (project+issue or project+request) and hold the project gate in shared
// mode, so:
//   - two migrated writers on different keys in one project may proceed
//     independently, except entry points that also take the project merge
//     guard to keep the shared merge lane and target branch serialized,
//   - the same key always refers to one mutex, including while waiters are
//     queued,
//   - every legacy project-lock holder still excludes every migrated
//     writer, and a migrated writer excludes legacy TryLock callers,
//   - every wait accepts a context and removes its waiter on cancel.
//
// Idle keyed locks are dropped from the table once their holder and every
// waiter have left, without ever splitting a key across two mutex objects.

type projectLock struct {
	gate           projectGate
	merge          keyLock
	enrollmentTime atomic.Pointer[time.Time]
	// verifiedTime (#974) is the list-only display boundary: a verified
	// legacy time backfilled into a legacy "true" marker, or the operational
	// enrollment time for genuinely enrolled projects. It never feeds claim
	// skipping, Prior tracking or paused synthesis.
	verifiedTime atomic.Pointer[time.Time]
	// trialID caches the fresh-import single-trial record (#1028): nil is
	// not loaded yet, "" is no recorded trial.
	trialID atomic.Pointer[string]
}

// projectGate is a FIFO, context-cancellable reader/writer gate. The
// legacy projectLock.Lock/TryLock/Unlock are exclusive acquisitions;
// migrated keyed writers acquire it shared.
type projectGate struct {
	mu      sync.Mutex
	readers int
	writer  bool
	waiters []*gateWaiter
}

type gateWaiter struct {
	shared  bool
	granted bool
	ready   chan struct{}
}

func (g *projectGate) acquire(ctx context.Context, shared bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	if shared {
		if !g.writer && len(g.waiters) == 0 {
			g.readers++
			g.mu.Unlock()
			if err := ctx.Err(); err != nil {
				g.releaseShared()
				return err
			}
			return nil
		}
	} else if !g.writer && g.readers == 0 && len(g.waiters) == 0 {
		g.writer = true
		g.mu.Unlock()
		if err := ctx.Err(); err != nil {
			g.releaseExclusive()
			return err
		}
		return nil
	}
	w := &gateWaiter{shared: shared, ready: make(chan struct{})}
	g.waiters = append(g.waiters, w)
	g.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			// The grant and cancellation raced: hand the lock straight to
			// the next waiter instead of returning a canceled acquisition.
			if shared {
				g.releaseShared()
			} else {
				g.releaseExclusive()
			}
			return err
		}
		return nil
	case <-ctx.Done():
		g.mu.Lock()
		if w.granted {
			g.mu.Unlock()
			if shared {
				g.releaseShared()
			} else {
				g.releaseExclusive()
			}
			return ctx.Err()
		}
		removeGateWaiter(&g.waiters, w)
		g.mu.Unlock()
		return ctx.Err()
	}
}

func removeGateWaiter(queue *[]*gateWaiter, target *gateWaiter) {
	for i, w := range *queue {
		if w != target {
			continue
		}
		copy((*queue)[i:], (*queue)[i+1:])
		*queue = (*queue)[:len(*queue)-1]
		return
	}
}

func (g *projectGate) wakeLocked() {
	for len(g.waiters) > 0 {
		w := g.waiters[0]
		if w.shared {
			if g.writer {
				return
			}
			g.waiters = g.waiters[1:]
			g.readers++
			w.granted = true
			close(w.ready)
			continue
		}
		if g.writer || g.readers > 0 {
			return
		}
		g.waiters = g.waiters[1:]
		g.writer = true
		w.granted = true
		close(w.ready)
		return
	}
}

func (g *projectGate) releaseShared() {
	g.mu.Lock()
	if g.readers == 0 {
		g.mu.Unlock()
		panic("server: unlock of unreleased shared project lock")
	}
	g.readers--
	g.wakeLocked()
	g.mu.Unlock()
}

func (g *projectGate) releaseExclusive() {
	g.mu.Lock()
	if !g.writer {
		g.mu.Unlock()
		panic("server: unlock of unreleased project lock")
	}
	g.writer = false
	g.wakeLocked()
	g.mu.Unlock()
}

// Lock keeps the legacy exclusive project-lock API. It waits without a
// context because existing internal callers have none; migrated entry
// points use lockProject or the keyed helpers below.
func (l *projectLock) Lock() {
	_ = l.gate.acquire(context.Background(), false)
}

func (l *projectLock) Unlock() {
	l.gate.releaseExclusive()
}

func (l *projectLock) TryLock() bool {
	l.gate.mu.Lock()
	defer l.gate.mu.Unlock()
	if l.gate.writer || l.gate.readers > 0 || len(l.gate.waiters) > 0 {
		return false
	}
	l.gate.writer = true
	return true
}

func (l *projectLock) lockExclusive(ctx context.Context) error {
	return l.gate.acquire(ctx, false)
}

func (l *projectLock) lockShared(ctx context.Context) error {
	return l.gate.acquire(ctx, true)
}

// tryLockShared takes the gate shared only when no exclusive holder or
// waiter exists; queued readers or writers keep their FIFO priority.
func (l *projectLock) tryLockShared() bool {
	l.gate.mu.Lock()
	defer l.gate.mu.Unlock()
	if l.gate.writer || len(l.gate.waiters) > 0 {
		return false
	}
	l.gate.readers++
	return true
}

// tryLockMerge is the nonblocking form of lockMerge with the same fairness.
func (l *projectLock) tryLockMerge() bool {
	return l.merge.tryAcquire()
}

func (l *projectLock) unlockShared() {
	l.gate.releaseShared()
}

// lockMerge serializes operations that mutate the project-wide delivery and
// merge-lane state after several issue locks became independent. The legacy
// project lock already excludes every shared holder; this second guard only
// orders migrated issue writers among themselves.
func (l *projectLock) lockMerge(ctx context.Context) error {
	return l.merge.acquire(ctx)
}

func (l *projectLock) unlockMerge() {
	l.merge.release()
}

// keyLock is a FIFO, context-cancellable mutex shared by keyed issue and
// request locks (and the project merge guard).
type keyLock struct {
	mu      sync.Mutex
	held    bool
	waiters []*keyWaiter
}

type keyWaiter struct {
	granted bool
	ready   chan struct{}
}

func (l *keyLock) acquire(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	if !l.held {
		l.held = true
		l.mu.Unlock()
		if err := ctx.Err(); err != nil {
			l.release()
			return err
		}
		return nil
	}
	w := &keyWaiter{ready: make(chan struct{})}
	l.waiters = append(l.waiters, w)
	l.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			l.release()
			return err
		}
		return nil
	case <-ctx.Done():
		l.mu.Lock()
		if w.granted {
			l.mu.Unlock()
			l.release()
			return ctx.Err()
		}
		removeKeyWaiter(&l.waiters, w)
		l.mu.Unlock()
		return ctx.Err()
	}
}

// tryAcquire takes the keyed mutex only when it is free and no waiter is
// queued: a nonblocking acquisition never barges ahead of a FIFO waiter.
func (l *keyLock) tryAcquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held || len(l.waiters) > 0 {
		return false
	}
	l.held = true
	return true
}

func removeKeyWaiter(queue *[]*keyWaiter, target *keyWaiter) {
	for i, w := range *queue {
		if w != target {
			continue
		}
		copy((*queue)[i:], (*queue)[i+1:])
		*queue = (*queue)[:len(*queue)-1]
		return
	}
}

func (l *keyLock) release() {
	l.mu.Lock()
	if len(l.waiters) > 0 {
		w := l.waiters[0]
		l.waiters = l.waiters[1:]
		w.granted = true
		close(w.ready)
		l.mu.Unlock()
		return
	}
	if !l.held {
		l.mu.Unlock()
		panic("server: unlock of unreleased keyed lock")
	}
	l.held = false
	l.mu.Unlock()
}

type lockKind uint8

const (
	lockKindIssue lockKind = iota + 1
	lockKindRequest
	// lockKindDeskProject serializes the cross-series create-identity
	// admission inside DeskSubmit across every series of one project
	// (#955: check-then-save atomicity; see desk_955.go).
	lockKindDeskProject
	// lockKindDeskSeries and lockKindDeskItem are the #955 Desk revision
	// fence keys (#955 wave 1: declarations only, see desk_955.go).
	lockKindDeskSeries
	lockKindDeskItem
)

type lockKey struct {
	project string
	kind    lockKind
	id      string
}

type keyedLocks struct {
	mu      sync.Mutex
	entries map[lockKey]*keyEntry
}

type keyEntry struct {
	lock keyLock
	refs int // holder plus queued waiters; guards reclamation from mu
}

// acquire returns a release function. A key entry is reclaimed only after
// its last holder/waiter has left, while mu still protects the map, so a
// new holder can never race an old one on two different mutex objects.
func (k *keyedLocks) acquire(ctx context.Context, key lockKey) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.mu.Lock()
	if k.entries == nil {
		k.entries = map[lockKey]*keyEntry{}
	}
	e := k.entries[key]
	if e == nil {
		e = &keyEntry{}
		k.entries[key] = e
	}
	e.refs++
	k.mu.Unlock()

	if err := e.lock.acquire(ctx); err != nil {
		k.mu.Lock()
		e.refs--
		if e.refs == 0 && k.entries[key] == e {
			delete(k.entries, key)
		}
		k.mu.Unlock()
		return nil, err
	}
	return func() {
		e.lock.release()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 && k.entries[key] == e {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}, nil
}

// tryAcquire is the nonblocking form of acquire. It fails without pinning
// the key when the mutex is busy or the context is already canceled.
func (k *keyedLocks) tryAcquire(ctx context.Context, key lockKey) (func(), bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	k.mu.Lock()
	if k.entries == nil {
		k.entries = map[lockKey]*keyEntry{}
	}
	e := k.entries[key]
	if e == nil {
		e = &keyEntry{}
		k.entries[key] = e
	}
	e.refs++
	k.mu.Unlock()

	if !e.lock.tryAcquire() {
		k.mu.Lock()
		e.refs--
		if e.refs == 0 && k.entries[key] == e {
			delete(k.entries, key)
		}
		k.mu.Unlock()
		return nil, false
	}
	return func() {
		e.lock.release()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 && k.entries[key] == e {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}, true
}

func (k *keyedLocks) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.entries)
}

// refs reports how many holders and waiters currently pin one key. Tests
// use it to observe that a second caller is parked on the same mutex
// object before the holder releases.
func (k *keyedLocks) refs(key lockKey) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	if e := k.entries[key]; e != nil {
		return e.refs
	}
	return 0
}

// lockProject acquires the project's exclusive legacy-compatible lock with
// context cancellation. Migrated issue/request writers use the shared form
// below; old writers keep calling s.pl(project) directly.
func (s *Server) lockProject(ctx context.Context, project string) (func(), error) {
	l := s.pl(project)
	if err := l.lockExclusive(ctx); err != nil {
		return nil, err
	}
	return l.Unlock, nil
}

func (s *Server) lockKey(ctx context.Context, key lockKey, merge bool) (func(), error) {
	l := s.pl(key.project)
	unlockKey, err := s.keyLocks.acquire(ctx, key)
	if err != nil {
		return nil, err
	}
	if err := l.lockShared(ctx); err != nil {
		unlockKey()
		return nil, err
	}
	if merge {
		if err := l.lockMerge(ctx); err != nil {
			l.unlockShared()
			unlockKey()
			return nil, err
		}
	}
	return func() {
		if merge {
			l.unlockMerge()
		}
		l.unlockShared()
		unlockKey()
	}, nil
}

// tryLockKey is the nonblocking form of lockKey with the same acquisition
// order (key, shared gate, merge guard). Any failed step releases the
// earlier ones, so a false return leaves no partial state behind.
func (s *Server) tryLockKey(ctx context.Context, key lockKey, merge bool) (func(), bool) {
	unlockKey, ok := s.keyLocks.tryAcquire(ctx, key)
	if !ok {
		return nil, false
	}
	l := s.pl(key.project)
	if !l.tryLockShared() {
		unlockKey()
		return nil, false
	}
	if merge && !l.tryLockMerge() {
		l.unlockShared()
		unlockKey()
		return nil, false
	}
	return func() {
		if merge {
			l.unlockMerge()
		}
		l.unlockShared()
		unlockKey()
	}, true
}

// lockIssue coordinates writes for one issue within its project. Different
// projects and different issues in the same project use distinct keyed locks
// while sharing the project's compatibility gate.
func (s *Server) lockIssue(ctx context.Context, project, issue string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindIssue, id: issue}, false)
}

// lockRequest coordinates creation requests before an issue ID exists.
// Requests have their own key namespace: request "1" and issue "1" never
// alias, and two request IDs in one project proceed independently.
func (s *Server) lockRequest(ctx context.Context, project, request string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindRequest, id: request}, false)
}

// lockIssueMerge adds the project-wide delivery/merge guard to an issue
// lock. No delivery entry point holds it across a whole delivery anymore
// (#769): Finish carries only lockIssue, and the merge guard is taken by
// the lane-touching primitives themselves (parkCandidate, parkDelivery,
// land — withMergeGuard). The form stays for tests of the guard's own
// contract.
func (s *Server) lockIssueMerge(ctx context.Context, project, issue string) (func(), error) {
	return s.lockKey(ctx, lockKey{project: project, kind: lockKindIssue, id: issue}, true)
}

// tryLockIssue is the nonblocking, context-aware form of lockIssue: it
// succeeds only when the issue key, the project's shared gate and (for the
// merge variant) the merge guard are all immediately free, and it never
// overtakes an already queued waiter on any of them. A canceled context
// never acquires. The returned unlock releases everything in reverse order.
func (s *Server) tryLockIssue(ctx context.Context, project, issue string) (func(), bool) {
	return s.tryLockKey(ctx, lockKey{project: project, kind: lockKindIssue, id: issue}, false)
}

// tryLockIssueMerge is the nonblocking form of lockIssueMerge.
func (s *Server) tryLockIssueMerge(ctx context.Context, project, issue string) (func(), bool) {
	return s.tryLockKey(ctx, lockKey{project: project, kind: lockKindIssue, id: issue}, true)
}
