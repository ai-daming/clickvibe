package team

// The tick execution snapshot. The Node's lease-tick loop samples the
// registered sampler every 12s, so the observation rides the existing
// renewal: no channel, no extra request, no new failure surface. Sampling
// is read-only and copies plain fields under the shared lock — no I/O, no
// encoding — so team work is never delayed behind a renewal. A sample can
// only name what the shared vocabulary allows — fixed tool labels via
// protocol.SafeActivity, command heads via protocol.CommandActivity — and
// member ids whose shape carries no credential; raw arguments, model input
// and output, and credentials never leave the team through a snapshot.

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// snapshotRegistrar is the optional Sink extension the Node client offers.
// Team.Run registers its sampler when the run starts and withdraws it when
// the run exits, so a tick renewed by a finished run never samples again.
type snapshotRegistrar interface {
	SetTeamSnapshot(fn func() *protocol.TeamSnapshot)
}

// snapshotSyncer is the optional Sink extension that pushes one synchronous
// lease renewal carrying an explicit snapshot, outside the tick cadence.
type snapshotSyncer interface {
	SyncSnapshot(ctx context.Context, get func() *protocol.TeamSnapshot) error
}

// syncBinding renews the lease with a blocking sample of the current roster
// before any member session starts — at Lead registration, before a worker
// roster's sessions and before a reviewer roster's sessions. The Server
// folds the registered member identities into the claim's board binding, so
// every member's board reads are bound from its very first action and a
// forged identity is never archived. A sink without the extension (tests,
// other hosts) keeps the plain behavior; a failed push fails the run like
// any failed claim renewal, because without it the identity contract above
// cannot hold.
func (t *team) syncBinding(ctx context.Context) error {
	sync, ok := any(t.sink).(snapshotSyncer)
	if !ok {
		return nil
	}
	if err := sync.SyncSnapshot(ctx, t.sampleBinding); err != nil {
		return fmt.Errorf("bind member identities: %w", err)
	}
	return nil
}

// claimKeyShape matches the 48-hex execution claim key, the strongest
// credential a member id could carry: the claim itself must never leave
// the node through a snapshot.
var claimKeyShape = regexp.MustCompile(`[0-9a-fA-F]{48}`)

// safeMemberID reports whether a member id may leave the team in a
// snapshot. The built-ins always pass. Every other id passed
// protocol.ValidID, but that charset still admits a claim key, a GitHub
// token or the value of a configured CV_ secret, so a credential-shaped id
// is omitted whole — never recorded, never redacted in place.
func safeMemberID(id string) bool {
	switch id {
	case "lead", "review":
		return true
	}
	return !claimKeyShape.MatchString(id) &&
		protocol.Diagnostic(id) == id &&
		redactSecrets(id) == id
}

// setActivity records the member's latest in-flight tool for the tick
// snapshot. The value must already be snapshot-safe: a recognized tool
// label or a protocol.CommandActivity summary, never raw arguments,
// output or an unrecognized name.
func (s *toolSession) setActivity(a string) {
	s.team.mu.Lock()
	s.me.activity = a
	s.team.mu.Unlock()
}

// sampleSnapshot reads one consistent observation of the run, or nil when
// the team lock is busy — the tick keeps its plain renewal and team work is
// never delayed. Member ids are filtered by safeMemberID before they leave;
// the activity is set only through the recognized-vocabulary helpers by the
// session itself. WatchdogSeconds is the configured bound, each member's
// IdleSeconds its own live observation, never negative.
func (t *team) sampleSnapshot() *protocol.TeamSnapshot {
	now := time.Now()
	// The run clock is always reported, with or without a limit: an
	// unlimited run (limit 0) still shows its elapsed active time and must
	// never be misread as a zero-second bound.
	used := t.budget.used(now)
	_, paused := t.budget.remaining(now, t.guard.maxRun)
	if !t.mu.TryLock() {
		return nil
	}
	defer t.mu.Unlock()
	return t.sampleLocked(now, used, paused)
}

// sampleBinding waits for the team lock and always returns a sample: the
// synchronous binding push happens at quiescent registration points where
// a busy lock must produce a roster, not a plain renewal.
func (t *team) sampleBinding() *protocol.TeamSnapshot {
	now := time.Now()
	used := t.budget.used(now)
	_, paused := t.budget.remaining(now, t.guard.maxRun)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sampleLocked(now, used, paused)
}

// sampleLocked reads one consistent roster observation under a held team
// lock; both samplers share it.
func (t *team) sampleLocked(now time.Time, used time.Duration, paused bool) *protocol.TeamSnapshot {
	snap := &protocol.TeamSnapshot{
		UsedSeconds:     int(used / time.Second),
		LimitSeconds:    int(t.guard.maxRun / time.Second),
		Paused:          paused,
		WatchdogSeconds: int(t.guard.noProgress / time.Second),
		RotateBytes:     t.guard.rotateBytes,
		Members:         []protocol.MemberSnapshot{},
		// The run association (#832): the same identities the launch journal
		// already scopes every fact with. The instance stays empty when this
		// run has no journal to derive it from; the Server sanitizes both by
		// omission, never by rewriting.
		Session: t.session,
	}
	if dj, ok := t.launch.(interface{ journalInstance() string }); ok {
		snap.Instance = dj.journalInstance()
	}
	ids := make([]string, 0, len(t.members))
	for id := range t.members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !safeMemberID(id) {
			continue
		}
		m := t.members[id]
		ms := protocol.MemberSnapshot{
			ID:           id,
			Role:         m.role,
			State:        memberState(m, t.busy[id]),
			Activity:     m.activity,
			ContextBytes: m.contextBytes,
			Rotations:    m.histGen,
			// The public logical identity (#1197): the frozen specialist
			// definition ID is the only identity the Team can prove for this
			// member instance. A plain role member has none — its roster ID is
			// a per-run label, never read back as an identity.
			Identity: specialistIdentity(m),
			// Current-model facts (#832): only what this member's in-flight
			// launch explicitly names. endLaunchObservation clears them the
			// moment the CLI exits — ahead of archive, log and journal — so a
			// finished round, a fallback switch or a stopped member never
			// leaves a residual model behind, and a CLI default or an older
			// report is never shown as current.
			Model:    m.curModel,
			Provider: m.curProvider,
		}
		if ms.State == "working" {
			ms.State = "running"
		}
		// A Lead turn runs outside busy: the live round itself proves running.
		if ms.State == "idle" && !m.sessStart.IsZero() {
			ms.State = "running"
		}
		if !m.sessStart.IsZero() {
			ms.ElapsedSeconds = int(now.Sub(m.sessStart) / time.Second)
		}
		// Idle is the member's own watchdog observation; a tracker ticked
		// after the sample's now means zero idle, never negative. ToolActive
		// keeps the watchdog's semantics: a tool in flight is progress and
		// the watchdog exempts it.
		if m.prog != nil && ms.State == "running" {
			idle, tool := m.prog.idle(now)
			if idle < 0 {
				idle = 0
			}
			ms.IdleSeconds = int(idle / time.Second)
			ms.ToolActive = tool
		}
		snap.Members = append(snap.Members, ms)
	}
	return snap
}
