package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

var ErrStale = errors.New("execution no longer owns issue")

const ttl = 90 * time.Second

type lease struct {
	QuestionID string `json:",omitempty"`
	Job        p.Job
	Until      time.Time
	Started    bool // The Lead has a worktree and can receive comments.
	// snapshot is the lease's current optional tick observation: memory
	// only (unexported fields are never persisted), replaced wholesale
	// by the next tick, gone when the lease expires or is released.
	snapshot *p.TeamSnapshot
	observed time.Time // receipt time of that snapshot, never refreshed by an empty tick
}
type projectLock struct {
	sync.Mutex
	enrolledAt time.Time
}

type Server struct {
	root     string
	projects map[string]p.Project // read-only after New
	hosts    map[string]p.Host
	board    bool
	now      func() time.Time
	// locks serializes each project's decisions and deliveries. A slow
	// write of one project never blocks another project's claims,
	// heartbeats or deliveries.
	locks    map[string]*projectLock
	cursorMu sync.Mutex
	cursor   int
	laneTurn bool // the last handed-out job was a queue verification
	waitsMu  sync.Mutex
	waits    map[string]string // most recent admission failure, display only
	leases   sync.Mutex
	active   map[string]*lease
	archive  sync.Mutex
	// #639 rebuildable SQLite log projection; archive -> index lock order.
	indexMu           sync.Mutex
	logSegmentDecodes atomic.Int64
	notifyMu          sync.Mutex
	notify            []notifySink
	finishMu          sync.Mutex
	finishPending     map[string]bool
	runnersMu         sync.Mutex
	runners           map[string]runnerRecord // observation only, never consulted by scheduling

	// Storage & reclaim observation (#597): memory view plus a bounded
	// persisted trend. Ingest writes; the GET path never does.
	storageMu           sync.Mutex
	storageReports      map[string]p.StorageReport
	storageTrend        []trendPoint
	storageTrendLoaded  bool
	storageTrendCorrupt bool
	// Test seams, always nil in production. copyTrendPostWrite runs
	// after the atomic rewrite and before the read-back verification so
	// a test can corrupt the just-written history and exercise a real
	// post-write verification failure; copyTrendStagedPayload runs after
	// the staged replacement is written and before its pre-commit
	// verification, so a test can corrupt the staged copy in place;
	// copyTrendCompletionFault runs before the completed execution
	// record is saved; copyCleanupRecordFault makes the next execution
	// record is saved; copyCleanupRecordFault makes the next execution
	// record write fail once, so a test can exercise a history that
	// cannot be persisted; copyTrendRestoreFault fails a recovery from
	// the persisted original so a test can exercise a recovery that
	// must be retried without losing the restore copy.
	copyTrendPostWrite       func(s *Server)
	copyTrendStagedPayload   func(path string)
	copyTrendCompletionFault func()
	copyCleanupRecordFault   func() error
	copyTrendRestoreFault    func() error
	serverStorage            *serverStorageScope
	storageInstallDir        string
	localRunner              *localRunnerScope
	localRunnerLoaded        bool
	storageCollectInterval   time.Duration
	storageCollectFirstWait  time.Duration
	subsMu                   sync.Mutex
	subs                     map[[2]string][]*eventStream // live SSE stream subscribers, display only

	// 接手侧的获准证据解析后端（#556）：connector 的持久材料存储经
	// SetEvidenceSource 接入，Server 不自己读材料。
	evidenceSrc EvidenceSource

	progressSinks   []func(string, string, p.ProgressSummary, bool)
	pendingProgress map[[2]string]*progressWake

	// #644 segment tiering: destination, explicit release enablement and
	// the last operation record. tierMu guards the catalog, destination
	// and operation fields together — tiering is an operator-driven,
	// low-frequency path, never on the claim or delivery hot path.
	tierMu          sync.Mutex
	tierDest        string
	tierRelease     bool
	tierLastOp      string
	tierLastOpBytes int64
	tierLastOpAt    time.Time
	// tempMu guards the throttled interrupted-write reclamation.
	tempMu   sync.Mutex
	lastTemp time.Time
}

func New(root string, projects []p.Project, hosts map[string]p.Host, board bool) (*Server, error) {
	s := &Server{waits: map[string]string{}, root: root, hosts: hosts, projects: map[string]p.Project{}, board: board, now: time.Now, active: map[string]*lease{}, locks: map[string]*projectLock{}, runners: map[string]runnerRecord{}, subs: map[[2]string][]*eventStream{}}
	// #644: register for the on-demand segment retrieval hook so readers
	// can fetch an offloaded copy by original identity.
	tierServers.Store(filepath.Clean(root), s)
	s.initStorageState()
	for _, pr := range projects {
		if _, ok := s.projects[pr.Name]; ok || pr.Name == "" || hosts[pr.Name] == nil || pr.Base == "" || !filepath.IsAbs(pr.Path) {
			return nil, errors.New("invalid or duplicate project")
		}
		s.projects[pr.Name] = pr
		s.locks[pr.Name] = &projectLock{}
	}
	if len(projects) == 0 {
		return nil, errors.New("no projects")
	}
	for _, dir := range []string{"leases", "events", "requests", "origins", "tmp", "ends", "issuearchive", artifactCleanupDir} {
		if e := os.MkdirAll(filepath.Join(root, dir), 0700); e != nil {
			return nil, e
		}
	}
	// Reconcile any write-ahead copy-cleanup batch interrupted by a
	// previous process against the real trend file before serving.
	if e := s.reconcileCopyCleanup(); e != nil {
		fmt.Fprintln(os.Stderr, "copy cleanup:", Safe(e))
	}
	// Residue from an interrupted write of a previous process predates
	// this one, so it cannot belong to a live writer here.
	s.lastTemp = time.Now()
	s.reclaimTemp(s.lastTemp)
	files, e := os.ReadDir(filepath.Join(root, "leases"))
	if e != nil {
		return nil, e
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(root, "leases", f.Name())
		pre, e := f.Info()
		if e != nil {
			return nil, e
		}
		var l lease
		data, e := os.ReadFile(path)
		if e != nil {
			return nil, e
		}
		if e = json.Unmarshal(data, &l); e != nil {
			return nil, e
		}
		now := s.now()
		pr, ok := s.projects[l.Job.Project.Name]
		if ok && policy(pr) == policy(l.Job.Project) && now.Before(l.Until) {
			s.active[l.Job.Claim] = &l
			continue
		}
		reapExpiredLease(filepath.Join(root, "leases"), f.Name(), pre, &l, now, os.Remove)
	}
	// Reconcile any cleanup batch interrupted by a previous process
	// against the real disk state before accepting new work.
	if err := s.reconcileArtifactCleanup(); err != nil {
		fmt.Fprintln(os.Stderr, "artifact cleanup:", Safe(err))
	}
	return s, nil
}

// reapExpiredLease removes the persisted lease of a run that provably
// expired before this process started (matching claim, project, issue,
// past Until). Anything less certain is left in place; a failed removal
// is reported with its cause and retried by the next start.
func reapExpiredLease(dir, name string, pre fs.FileInfo, l *lease, now time.Time, remove func(string) error) {
	if l.Until.IsZero() || now.Before(l.Until) {
		return
	}
	claim := strings.TrimSuffix(name, ".json")
	if l.Job.Project.Name == "" || l.Job.Issue.ID == "" || l.Job.Claim != claim || len(claim) != 48 || !claimKeyPattern.MatchString(claim) {
		return
	}
	if di, e := os.Lstat(dir); e != nil || !di.Mode().IsDir() {
		return
	}
	if !pre.Mode().IsRegular() {
		return
	}
	path := filepath.Join(dir, name)
	cur, e := os.Lstat(path)
	if e != nil || !os.SameFile(pre, cur) {
		return
	}
	if e := remove(path); e != nil {
		slog.Warn("expired lease removal failed", "err", reapCause(e))
	}
}

// reapCause reduces a removal failure to its short, safe reason: the
// errno of a PathError, or a fixed text that carries nothing about the
// file, its path, or the claim.
func reapCause(e error) string {
	var errno syscall.Errno
	if errors.As(e, &errno) {
		return errno.Error()
	}
	return "removal failed for an undisclosed reason"
}

// atomicWrite persists v through the shared tempwrite mechanism: a fresh
// marked temp directory under the server's own tmp root, fsync before the
// committing rename, and a marker whose flock a restart can use to tell a
// crash residue from a live writer.
func (s *Server) atomicWrite(path string, v any) error {
	s.sweepTemp()
	return tempwrite.Save(path, filepath.Join(s.root, "tmp"), 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(v)
	})
}
func token() string { var b [24]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func (s *Server) Projects() []string {
	names := make([]string, 0, len(s.projects))
	for name := range s.projects {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// pl returns the project's serialization lock. An unknown name — only
// reachable through a stale console request — falls back to a lock nobody
// else holds, so it can never deadlock a valid flow.
func (s *Server) pl(name string) *projectLock {
	if lk, ok := s.locks[name]; ok {
		return lk
	}
	return &projectLock{}
}
func (s *Server) persist(l *lease) error {
	return s.atomicWrite(filepath.Join(s.root, "leases", l.Job.Claim+".json"), l)
}
func (s *Server) owner(name, id string) string {
	key, _, _ := s.ownership(name, id)
	return key
}

func (s *Server) wait(name, id string) string {
	s.waitsMu.Lock()
	defer s.waitsMu.Unlock()
	return s.waits[hash(name, id)]
}

func (s *Server) setWait(name, id, text string) {
	s.waitsMu.Lock()
	s.waits[hash(name, id)] = text
	s.waitsMu.Unlock()
}

func (s *Server) clearWait(name, id string) {
	s.waitsMu.Lock()
	delete(s.waits, hash(name, id))
	s.waitsMu.Unlock()
}

// activeLease returns a copy of the lease currently holding the issue, if
// any, without ownership()'s side effects: this is a read for display, so
// an expired lease is simply absent — never cleaned up, announced or
// removed here, and no business state changes.
func (s *Server) activeLease(name, id string) (lease, bool) {
	s.leases.Lock()
	defer s.leases.Unlock()
	for _, l := range s.active {
		if s.now().Before(l.Until) && l.Job.Project.Name == name && l.Job.Issue.ID == id {
			return *l, true
		}
	}
	return lease{}, false
}
func (s *Server) ownership(name, id string) (string, bool, string) {
	key, l := s.ownedLease(name, id)
	return key, l.Started, l.QuestionID
}

func (s *Server) ownedLease(name, id string) (string, lease) {
	s.leases.Lock()
	defer s.leases.Unlock()
	for k, l := range s.active {
		if !s.now().Before(l.Until) {
			if l.Started {
				it := p.Item{Project: l.Job.Project.Name, Issue: l.Job.Issue}
				s.progressChanged(it.Project, it.Issue, false)
				s.announce(k, "finish", it, "#"+it.Issue.ID+" 本次执行中断，Team 的领取权已过期，尚未确认交付。")
			}
			delete(s.active, k)
			_ = os.Remove(filepath.Join(s.root, "leases", k+".json"))
			continue
		}
		if l.Job.Project.Name == name && l.Job.Issue.ID == id {
			return k, *l
		}
	}
	return "", lease{}
}
func (s *Server) current(key string, renew bool) (p.Job, error) {
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil || !s.now().Before(l.Until) {
		return p.Job{}, ErrStale
	}
	if renew {
		n := *l
		n.Until = s.now().Add(ttl)
		if err := s.persist(&n); err != nil {
			return p.Job{}, err
		}
		*l = n
	}
	return l.Job, nil
}

// locked resolves the claim's job and holds its project's serialization
// lock with the lease re-checked under that lock: a lease revoked or
// expired while this goroutine waited for a busy project lock fails with
// ErrStale instead of reading or writing with a dead claim. The lock order
// is project lock, then leases — never the reverse. The returned unlock
// releases the project lock and callers defer it on every path. Heartbeat
// keeps renewing outside the project lock, and Finish keeps its own
// renewing re-check, because delivery extends the lease it confirms.
func (s *Server) locked(key string) (p.Job, func(), error) {
	j, err := s.current(key, false)
	if err != nil {
		return p.Job{}, nil, err
	}
	unlock := s.pl(j.Project.Name)
	unlock.Lock()
	if _, err := s.current(key, false); err != nil {
		unlock.Unlock()
		return p.Job{}, nil, err
	}
	return j, unlock.Unlock, nil
}

// Caller holds mu. Announce the result only once the project decision
// has been saved and the claim has actually been released.
func (s *Server) release(key string, issue p.Issue, d *decision) error {
	if key == "" {
		return nil
	}
	s.leases.Lock()
	l := s.active[key]
	if l == nil {
		s.leases.Unlock()
		return nil
	}
	// The real terminal time is written only by afterMerge, once the
	// merge, the closure and the decision save have all verified. The
	// release never rewrites it — the issue parameter here is the
	// claim-time copy and a later stamp would shift the archival clock —
	// it only withdraws the mark when this release is not terminal.
	project := l.Job.Project.Name
	if !(d.Hold == "closed" && d.Delivery != nil &&
		d.Delivery.Pending == "" && d.Wait == nil && d.Proposal == nil) {
		s.clearIssueEnd(project, issue.ID)
	}
	if e := os.Remove(filepath.Join(s.root, "leases", key+".json")); e != nil && !os.IsNotExist(e) {
		s.leases.Unlock()
		return e
	}
	delete(s.active, key)
	s.leases.Unlock()
	it := s.item(l.Job.Project.Name, issue, *d)
	s.progressChanged(it.Project, issue, false)
	// The finish prefix names a genuinely ended run: a release that hands
	// the issue back while an automatic wait (CI checks, backoff, queue)
	// keeps driving it reads as the wait it is, never as an end.
	text := it.Reply()
	if it.Status != "blocked" {
		text = "本次执行结束。" + text
	}
	s.announce(key, "finish", it, text)
	return nil
}

// Item reads just the bound issue, including a closed one absent from List.
func (s *Server) Item(ctx context.Context, name, id string) (p.Item, error) {
	if s.hosts[name] == nil {
		return p.Item{}, errors.New("unknown project or issue")
	}
	unlock := s.pl(name)
	unlock.Lock()
	defer unlock.Unlock()
	return s.readItem(ctx, name, id)
}

func (s *Server) readItem(ctx context.Context, name, id string) (p.Item, error) {
	h := s.hosts[name]
	if h == nil || id == "" {
		return p.Item{}, errors.New("unknown project or issue")
	}
	issue, err := h.Get(ctx, id)
	if err != nil {
		return p.Item{}, err
	}
	d, err := readDecision(ctx, s.projects[name], id)
	if err != nil {
		return p.Item{}, err
	}
	return s.item(name, issue, d), nil
}
func (s *Server) item(n string, i p.Issue, d decision) p.Item {
	if d.revision == "" && historical(i, s.pl(n).enrolledAt) {
		d.Hold = "paused"
		d.Detail = "接入前已存在的工单，确认交办后可恢复执行。"
	}
	_, l := s.ownedLease(n, i.ID)
	return s.displayItem(n, i, d, l)
}

// displayItem is also used by read-only progress observers. The caller
// selects one lease snapshot for status, question and activity together.
func (s *Server) displayItem(n string, i p.Issue, d decision, l lease) p.Item {
	x := p.Item{Project: n, Issue: i, Status: d.Hold, Detail: d.Detail, BlockedBy: s.itemBlockedBy(n, i), Proposal: itemProposal(&d)}
	if d.Delivery != nil {
		x.PR = d.Delivery.PR
		x.TargetBranch = s.projects[n].Base
	} else if d.Hold == "queue" && d.Lane != nil {
		// A queued candidate keeps its exact identity in the lane slot: the
		// readback carries the parked PR — the slot's recorded head when the
		// delivery record was folded into the slot, otherwise the standing
		// PR truth — so channel and console confirmations can still bind the
		// result to the candidate the human approved. The exposure stays
		// scoped to the queue hold: any other hold or inactive phase carrying
		// a residual lane slot reads exactly as before, never suddenly
		// presenting a PR as queued or mergeable.
		lane := d.Lane
		pr := lane.PriorPR
		if lane.Head != "" {
			pr.Head, pr.Branch, pr.Base = lane.Head, lane.Branch, lane.Base
		}
		pr.Merged, pr.Closed = false, false
		x.PR = pr
		x.TargetBranch = s.projects[n].Base
	}
	switch {
	case i.Closed:
		x.Status = "closed"
	case l.Started:
		x.Status = "running"
		x.QuestionID = l.QuestionID
		if l.QuestionID != "" {
			x.Detail = "" // Only Discussion loads the original question from the Issue.
		}
	case l.Job.Claim != "":
		x.Status = "starting"
	case autoWaiting(&d):
		// A persisted auto-wait — running, or already due but not yet
		// re-scheduled — reads as an automatic wait with its absolute next
		// retry. The approval, question or queue marker the wait
		// interrupted stays beneath it: an automatic wait never presents a
		// human to-do, not even for the moment between due and re-drive.
		x.Status = "blocked"
		x.WaitKind = d.Wait.Kind
		next := d.Wait.Next
		x.WaitNext = &next
		x.Detail = waitLine(d.Wait)
	case d.Hold != "":
	case s.wait(n, i.ID) != "":
		x.Status = "blocked"
		x.Detail = s.wait(n, i.ID)
	case !admits(s.projects[n], i):
		x.Status = "blocked"
	default:
		x.Status = "available"
	}
	// A mechanical queue verification holds a lease without a Lead.
	view := x
	if l.Job.Queue != nil && !i.Closed {
		view.Status = "queue"
	}
	// A tick renews a claim even before Team confirms its start. Such a
	// sample remains visible for inspection but cannot announce activity.
	if view.Status != "running" {
		l.snapshot = nil
	}
	// A stalled list card always carries one redacted reason line: a hold
	// state recorded without an explicit detail derives one from the
	// authoritative admission and hold facts, never from raw errors, and a
	// recorded detail — old holds, comment answers, delivery summaries — is
	// re-passed through the same boundary redaction so a multiline or
	// credential-bearing legacy detail cannot leak onto the list card.
	if view.Status != "queue" && stalledStatus(view.Status) {
		if x.Detail == "" {
			x.Detail = stallDetail(s.projects[n], i, view.Status)
		} else {
			x.Detail = p.Diagnostic(x.Detail)
		}
	}
	summary := progress(view, l.snapshot, l.observed, d.Rounds)
	x.Progress = &summary
	return x
}
func (s *Server) Items(ctx context.Context, name string) ([]p.Item, error) {
	if name != "" && s.hosts[name] == nil {
		return nil, errors.New("unknown project")
	}
	items := []p.Item{}
	for _, n := range s.Projects() {
		if name != "" && name != n {
			continue
		}
		unlock := s.pl(n)
		unlock.Lock()
		issues, e := s.hosts[n].List(ctx)
		if e != nil {
			unlock.Unlock()
			return nil, e
		}
		records, e := scanDecisions(ctx, s.projects[n], "list issues")
		if e != nil {
			unlock.Unlock()
			return nil, e
		}
		for _, i := range issues {
			items = append(items, s.item(n, i, records[decisionRef(i.ID)]))
		}
		unlock.Unlock()
	}
	return items, nil
}
func (s *Server) Create(ctx context.Context, name, title, body, id string) (p.Issue, error) {
	unlock := s.pl(name)
	unlock.Lock()
	defer unlock.Unlock()
	h := s.hosts[name]
	if h == nil || strings.TrimSpace(title) == "" || id == "" {
		return p.Issue{}, errors.New("project, title and request ID required")
	}
	path := filepath.Join(s.root, "requests", hash(name, id))
	var prev struct {
		Digest string
		Issue  p.Issue
	}
	if data, e := os.ReadFile(path); e == nil {
		if e = json.Unmarshal(data, &prev); e != nil {
			return p.Issue{}, e
		}
		if prev.Digest != hash(title, body) {
			return p.Issue{}, errors.New("request ID was used for different issue")
		}
		if prev.Issue.ID != "" {
			return prev.Issue, nil
		}
	} else if !os.IsNotExist(e) {
		return p.Issue{}, e
	}
	issue, e := h.Create(ctx, title, body, hash(name, id))
	if e != nil {
		return p.Issue{}, e
	}
	prev.Digest = hash(title, body)
	prev.Issue = issue
	return issue, s.atomicWrite(path, prev)
}

// Claim hands out at most one job per call. Lane steps come first — a
// parked head's mechanical re-verification dispatches before any team
// round — and the queue polling shares the claim cursor: the sweep starts
// where the last handed-out job left off and a dispatched lane step
// advances the turn, so a project whose lane continuously holds work
// cannot starve another project's lane or team round. After an ordinary
// team round that priority stands; after a served queue job, the very
// next pass instead walks the projects from the cursor once, checking
// each project's queue before its own ordinary round — a queue that
// re-parks while it runs must not re-preempt the ordinary work of the
// projects it only outranks until its next turn. Every project is
// scheduled under its own lock with a try: a project busy in a delivery
// or another claim never blocks the others' scheduling.
func (s *Server) Claim(ctx context.Context) (job p.Job, err error) {
	// Cancellation can race the disk write, including a queue dispatch.
	defer func() {
		if cause := ctx.Err(); cause != nil {
			err = errors.Join(err, cause, s.discardClaim(job))
			job = p.Job{}
		}
	}()
	names := s.Projects()
	var failures error
	s.cursorMu.Lock()
	start, laneTurn := s.cursor, s.laneTurn
	s.cursorMu.Unlock()
	hand := func(idx int, lane bool) {
		s.cursorMu.Lock()
		s.cursor = (idx + 1) % len(names)
		s.laneTurn = lane
		s.cursorMu.Unlock()
	}
	// A queue job was just served: the busy lane may not re-preempt, so
	// the pass visits each project once, queue first, ordinary round next.
	if laneTurn {
		for offset := range names {
			if ctx.Err() != nil {
				return p.Job{}, ctx.Err()
			}
			idx := (start + offset) % len(names)
			n := names[idx]
			lk := s.pl(n)
			if !lk.TryLock() {
				continue // the busy project is simply skipped this round
			}
			j, e := s.queueTurn(ctx, s.projects[n])
			if j.Claim == "" {
				var e2 error
				j, e2 = s.claimProject(ctx, s.projects[n])
				e = errors.Join(e, e2)
			}
			lk.Unlock()
			if j.Claim != "" {
				// An admitted job reaches its Runner even when unrelated
				// records failed recovery this round — the lease exists, so
				// dropping the job would only strand it.
				hand(idx, j.Queue != nil)
				return j, nil
			}
			if e != nil {
				failures = errors.Join(failures, e)
			}
		}
		return p.Job{}, failures
	}
	for offset := range names {
		if ctx.Err() != nil {
			return p.Job{}, ctx.Err()
		}
		idx := (start + offset) % len(names)
		n := names[idx]
		lk := s.pl(n)
		if !lk.TryLock() {
			continue // the busy project is simply skipped this round
		}
		j, e := s.queueTurn(ctx, s.projects[n])
		lk.Unlock()
		if j.Claim != "" {
			// A dispatched lane step reaches its Runner: errors of earlier
			// projects' lanes never swallow an admitted lease.
			hand(idx, true)
			return j, nil
		}
		if e != nil {
			failures = errors.Join(failures, e)
		}
	}
	for offset := range names {
		if ctx.Err() != nil {
			return p.Job{}, ctx.Err()
		}
		idx := (start + offset) % len(names)
		n := names[idx]
		lk := s.pl(n)
		if !lk.TryLock() {
			continue // the busy project is simply skipped this round
		}
		j, e := s.claimProject(ctx, s.projects[n])
		lk.Unlock()
		if j.Claim != "" {
			// An admitted job reaches its Runner even when unrelated records
			// failed recovery this round — the lease exists, so dropping the
			// job would only strand it in an empty occupation until the TTL
			// expires.
			hand(idx, false)
			return j, nil
		}
		if e != nil {
			failures = errors.Join(failures, e)
		}
	}
	return p.Job{}, failures
}

// resolvePending resolves one pending delivery and emits the approval
// receipt it completed. Caller holds the project lock.
func (s *Server) resolvePending(ctx context.Context, pr p.Project, i p.Issue, d *decision, failures *error) {
	if d.Hold == "paused" || d.Hold == "cancelled" || preMergeHold(d) {
		// A human-held record never auto-recovers — not even a pending
		// merge, review or close receipt. The resume drives the same
		// reconciliation under the human's decision. A pre-merge breakpoint
		// (#688) holds the same way: its spent-wait check below must never
		// pause the record over a residual wait, and the due pass must
		// never re-drive land past the human.
		return
	}
	if waiting(d, s.now()) {
		// The persisted backoff holds: the remote is not read again until
		// the wait is due, and the receipt emission waits with it.
		return
	}
	if waitSpent(d, s.now()) {
		// The window is spent: the pass pauses before the due step could
		// read or write past it.
		if err := s.pauseWait(ctx, pr, i, d, d.Wait); err != nil {
			*failures = errors.Join(*failures, err)
		}
		return
	}
	// A terminal decision with an unannounced completion notice replays
	// the notice here, before any recovery: the crash window between the
	// terminal save and the emission left the identifier armed, and the
	// restart or duplicate pass announces the same id once more — the
	// receivers dedupe it, never the human.
	if d.Hold == "closed" && d.Delivery != nil && d.Delivery.Pending == "" && d.FinishNotice != "" {
		if err := s.finishNotice(ctx, pr, i, d); err != nil {
			*failures = errors.Join(*failures, err)
		}
		return
	}
	defer s.progressOnSave(pr.Name, i, d, d.revision)
	receipt := d.Delivery.ApprovalMessage
	if err := s.recover(ctx, pr, i, d); err != nil {
		*failures = errors.Join(*failures, err)
	} else if receipt != "" && (d.Delivery == nil || d.Delivery.Pending == "") && d.Hold != "approval" {
		// Reuse the normal delivery check. No separate card polling loop.
		i.Closed = d.Hold == "closed"
		it := s.item(pr.Name, i, *d)
		s.emit(it, p.Comment{Role: "server", ID: receipt, Text: it.Reply(), At: s.now().UTC()})
		if d.FinishNotice != "" {
			// The receipt update edits the approval card; the completion
			// notice beside it gives the Web session — which never sees the
			// receipt — the same terminal fact, and the Feishu topic its
			// explicit completion line.
			if err := s.finishNotice(ctx, pr, i, d); err != nil {
				*failures = errors.Join(*failures, err)
			}
		}
	}
}

// admit creates the lease, the archive origin routing and the active
// entry for one handed-out job. The caller holds the project lock.
func (s *Server) admit(name string, j p.Job, id string) error {
	// A fresh claim reactivates the issue: withdraw any archival end mark
	// so the protected window stays closed behind the active work.
	s.clearIssueEnd(name, id)
	l := &lease{Job: j, Until: s.now().Add(ttl)}
	s.leases.Lock()
	defer s.leases.Unlock()
	// Archive routing outlives a lease. No historical record can
	// restore permission to act on the issue.
	err := s.atomicWrite(filepath.Join(s.root, "origins", hash(j.Claim)), origin{Project: name, Issue: id, Profiles: j.Project.WorkerProfiles})
	if err == nil {
		err = s.persist(l)
	}
	if err == nil {
		s.active[j.Claim] = l
	}
	return err
}

// The server owns the remote. A team can only refresh its own target.
func (s *Server) base(ctx context.Context, key string) (string, error) {
	j, unlock, err := s.locked(key)
	if err != nil {
		return "", err
	}
	defer unlock()
	return s.projectBase(ctx, j.Project)
}

// issue reads the issue as the platform holds it right now, so a Team can
// detect an edit that arrived after its claim. Same lock discipline as base.
func (s *Server) issue(ctx context.Context, key string) (p.Issue, error) {
	j, unlock, err := s.locked(key)
	if err != nil {
		return p.Issue{}, err
	}
	defer unlock()
	return s.hosts[j.Project.Name].Get(ctx, j.Issue.ID)
}

// Read the configured branch through its host. Caller holds the project lock.
func (s *Server) projectBase(ctx context.Context, pr p.Project) (string, error) {
	tip, err := s.hosts[pr.Name].Base(ctx)
	if err != nil {
		return "", err
	}
	if err := verifyObject(ctx, pr.Path, tip); err != nil {
		return "", err
	}
	return tip, nil
}

func (s *Server) prepare(ctx context.Context, pr p.Project, i p.Issue, d decision) (p.Job, error) {
	h := s.hosts[pr.Name]
	base, e := s.projectBase(ctx, pr)
	if e != nil {
		return p.Job{}, e
	}
	b := d.Branch
	if b == "" {
		b = branch(i.ID)
	}
	old, e := h.Lookup(ctx, i.ID, b)
	if e != nil {
		return p.Job{}, e
	}
	if (old.Merged || old.Closed) && d.Partial == "" {
		d.Hold = "needs_input"
		d.Detail = "Prior PR is closed. Verify external delivery before continuing."
		return p.Job{}, d.save(ctx, pr, i.ID)
	}
	head, e := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", "refs/heads/"+b)
	if e != nil {
		return p.Job{}, e
	}
	if head == "" {
		head = old.Head
	}
	if head != "" {
		if e := verifyObject(ctx, pr.Path, head); e != nil {
			return p.Job{}, e
		}
	}
	comments, e := teamComments(ctx, h, i.ID, d)
	if e != nil {
		return p.Job{}, e
	}
	// Hand over the recorded plan together with the digest it was recorded
	// against: the taking-over Team keeps it applicable on a match and shows
	// it as superseded context on a mismatch. The previous round's facts
	// travel with it, and so does the issue's full review history, so the
	// new Lead and Reviewer can judge what a change invalidated, what
	// previous reviewers found, and what is still unresolved.
	return p.Job{ArtifactDir: s.artifactDir(pr.Name, i.ID), PriorPR: old, Claim: token(), Project: pr, Issue: i, Digest: digest(i), Branch: b, Base: base, Head: head, Spec: d.Spec, SpecDigest: d.SpecDigest, Handoff: d.Handoff, Rounds: d.Rounds, Feedback: p.Transcript(comments), Board: s.board}, nil
}
func (s *Server) Act(ctx context.Context, a p.Action) error {
	pr, ok := s.projects[a.Project]
	if !ok {
		return errors.New("unknown project")
	}
	unlock := s.pl(a.Project)
	unlock.Lock()
	defer unlock.Unlock()
	i, e := s.hosts[pr.Name].Get(ctx, a.Issue)
	if e != nil {
		return e
	}
	// A closed issue takes no more execution actions. Body decisions stay
	// reachable: adopt is refused honestly inside the decision, and reject
	// cleans up a leftover proposal without any external write.
	if i.Closed && a.Action != "adopt_body" && a.Action != "reject_body" {
		return s.refuse(a, "issue already closed")
	}
	d, e := readDecision(ctx, pr, i.ID)
	if e != nil {
		return e
	}
	defer s.progressOnSave(pr.Name, i, &d, d.revision)
	if _, paged := s.hosts[pr.Name].(p.IssuePager); paged && historical(i, unlock.enrolledAt) {
		d.Prior = &priorIssue{ID: i.ID, CreatedAt: i.CreatedAt}
	}
	if a.ExpectedStatus != "" && a.ExpectedStatus != s.item(pr.Name, i, d).Status {
		return s.refuseEffect(a, "工单状态已变化，请核对最新状态", "当前状态 "+s.item(pr.Name, i, d).Status)
	}
	if a.ExpectedStatus == "approval" && a.Action == "reply" && (d.Delivery == nil || a.Head == "" || d.Delivery.PR.Head != a.Head) {
		cur := ""
		if d.Delivery != nil {
			cur = d.Delivery.PR.Head
		}
		return s.refuseEffect(a, "候选已变化，请核对最新版本", candidateEffect(cur))
	}
	if d.Hold == "cancelled" && a.Action != "cancel" {
		return s.refuseEffect(a, "work on this issue was cancelled", "hold=cancelled")
	}
	if a.Action == "resume" && preMergeHold(&d) {
		// A pre-merge failure left a resumable breakpoint (#688): the human's
		// resume reconciles the remote read-only and continues the merge —
		// never a fresh Team over the unchanged candidate. land re-judges
		// every gate: a changed issue, policy, baseline, a real conflict or
		// an externally merged PR still follows the existing rules.
		if err := s.auditAction(a, "accepted", "", "恢复合入断点：核对远端状态后直接续接合入，不再重拉整轮 Team"); err != nil {
			return err
		}
		d.Hold = "approval"
		return s.recover(ctx, pr, i, &d)
	}
	if d.Delivery != nil && d.Delivery.Pending != "" && d.Delivery.Pending != "checks" && d.Delivery.Pending != "gate" {
		if a.Action != "resume" {
			if preMergeHold(&d) {
				// No merge write was ever issued at this breakpoint (#688):
				// the generic unverified-write wording would misstate the
				// fact. The human pause asks for the resume that continues
				// the merge.
				return s.refuseEffect(a, "合入前检查已暂停，请先点击「恢复」继续合入", "pending="+d.Delivery.Pending)
			}
			return s.refuseEffect(a, "上一次交付写入结果未核实，请先恢复以核对实际结果", "pending="+d.Delivery.Pending)
		}
		if d.Hold == "paused" {
			// The human resume acts on its own decision: the spent wait
			// budget and the pause marker go before the reconciliation
			// re-drives — persisted first, so a fresh failure arms a fresh
			// chain instead of resuming an already spent one.
			d.Hold = ""
			d.Wait = nil
			if err := d.save(ctx, pr, i.ID); err != nil {
				return err
			}
		}
		if err := s.auditAction(a, "accepted", "", "恢复并核对未核实的交付写入"); err != nil {
			return err
		}
		return s.recover(ctx, pr, i, &d)
	}
	switch a.Action {
	case "adopt_body", "reject_body":
		if d.Proposal == nil {
			return s.refuseEffect(a, "没有待确认的正文修改提案", "当前没有待确认提案")
		}
		// Bind the decision to the exact proposal inside the server lock: a
		// proposal replaced on the same body version carries a new token, so
		// an entry bound to an older proposal can never act on the replacement.
		if a.Digest == "" || a.Digest != d.Proposal.ID {
			return s.refuseEffect(a, "提案已更新或已处理，请刷新后以最新提案为准", "当前提案 "+d.Proposal.ID)
		}
		// The body decision records its own outcome inside decideBody so a
		// stale/expired proposal is a rejected audit record and an actual
		// body write records its instruction before the external write.
		return s.decideBody(ctx, pr, i, &d, a)
	case "approve":
		if d.Hold != "approval" || d.Delivery == nil || a.Head == "" || a.Head != d.Delivery.PR.Head {
			cur, hold := "", d.Hold
			if d.Delivery != nil {
				cur = d.Delivery.PR.Head
			}
			effect := candidateEffect(cur)
			if hold != "" && hold != "approval" {
				effect += "; 当前 hold=" + hold
			}
			return s.refuseEffect(a, "approval requires the currently reviewed head", effect)
		}
		if d.Wait != nil {
			// The candidate sits inside an automatic backoff: an approve here
			// would re-drive the delivery outside the schedule and hammer the
			// remote the wait is backing off from. The due pass continues on
			// its own; the approval becomes meaningful once the wait is over.
			return s.refuseEffect(a, "自动等待进行中，请等待自动重试完成后再审批合并",
				"等待 "+d.Wait.Kind+"，下一次核对 "+d.Wait.Next.UTC().Format(time.RFC3339))
		}
		if e := s.auditAction(a, "accepted", "", "已批准候选 "+a.Head); e != nil {
			return e
		}
		d.Delivery.Authorized = true
		d.Delivery.ApprovalMessage = a.RequestID
		// The human's own explicit gate decision: the approver just acted
		// on the thread they read, so land runs without re-judging the
		// comments for it.
		if err := s.land(ctx, pr, i, &d, false); err != nil {
			return err
		}
		// Entering the merge queue after a human approval is the approved
		// outcome, not a failure: parkDelivery recorded the exact candidate
		// in the lane slot (its own PR record survives for FIFO waiting) and
		// saved the queue position successfully. Only a state that is neither
		// queued nor delivering is an unconfirmed stop.
		if d.Hold == "queue" && d.Lane != nil {
			return nil
		}
		if d.Delivery == nil {
			return errors.New(d.Detail)
		}
		return nil
	case "pause", "cancel":
		if d.Delivery != nil {
			// A human pause keeps the pre-approval CI gate marker so its
			// resume still re-enters the gate instead of jumping straight
			// to approval; a cancel is terminal and may clear everything.
			if d.Delivery.Pending != "gate" || a.Action == "cancel" {
				d.Delivery.Pending = ""
			}
			d.Delivery.Authorized = false
			d.Delivery.ApprovalMessage = ""
		}
		d.Hold = "paused"
		if a.Action == "cancel" {
			d.Hold = "cancelled"
		}
		d.Detail = a.Text
		d.resetQueueFailures()
		d.CIFixes = 0
		d.Wait = nil
		laneClear(&d)
	case "resume", "reply", "partial":
		if a.Action != "resume" && strings.TrimSpace(a.Text) == "" {
			return s.refuse(a, "human decision requires text")
		}
		if d.Hold == "approval" && a.Action == "resume" {
			cur := ""
			if d.Delivery != nil {
				cur = d.Delivery.PR.Head
			}
			return s.refuseEffect(a, "approve the current candidate or provide feedback", candidateEffect(cur))
		}
		// Before the decision's own comment joins the thread, a paused
		// pre-approval CI gate judges the transcript as the human left it
		// against what the round had actually read: feedback that arrived
		// while paused invalidates the candidate here — its original digest
		// stands untouched — instead of being absorbed by the decision.
		gateStale := false
		if a.Action == "resume" && d.Hold == "paused" && d.Delivery != nil && d.Delivery.Pending == "gate" && d.Delivery.FeedbackDigest != "" {
			cs, cErr := teamComments(ctx, s.hosts[pr.Name], i.ID, d)
			if cErr != nil {
				return s.auditFailure(a, cErr, "读取评论核对候选反馈基线失败；未变更交付状态")
			}
			gateStale = p.FeedbackDigest(humanFeedback(cs)) != d.Delivery.FeedbackDigest
		}
		if a.Text != "" {
			if err := s.postComment(ctx, pr.Name, i.ID, p.Comment{Role: "user", Text: a.Text, RequestID: a.RequestID}); err != nil {
				return s.auditFailure(a, err, "评论写入结果未确认；先核对评论实际状态，勿重复写入")
			}
		}
		if d.Delivery != nil && !gateStale {
			// The human's own decision re-certifies the round's read state:
			// the delivery compares later feedback against what the human
			// just acted on, never against a transcript their decision
			// superseded. For a resumed gate the resume itself joins the
			// baseline the gate's freshness check re-verifies.
			cs, cErr := teamComments(ctx, s.hosts[pr.Name], i.ID, d)
			if cErr != nil {
				return s.auditFailure(a, cErr, "读取评论核对阅读状态失败；未变更交付状态")
			}
			d.Delivery.FeedbackDigest = p.FeedbackDigest(humanFeedback(cs))
		}
		if a.Action == "reply" && d.Hold == "" {
			// An explicit human reply ends any model-service wait at once:
			// the count still bounds the chain, so a fast reply loop cannot
			// outrun the recovery window.
			if d.Wait != nil {
				d.Wait = nil
				if err := d.save(ctx, pr, i.ID); err != nil {
					return err
				}
			}
			return s.auditAction(a, "accepted", "", "补充要求已记录；答复已投递")
		}
		if !gateStale && a.Action == "resume" && d.Hold == "paused" && d.Delivery != nil && !d.Delivery.PR.Merged && d.Delivery.Policy == policy(pr) &&
			d.Delivery.Review.Digest == digest(i) {
			// Only the exact version its review judged resumes into approval;
			// a changed issue falls through and the round is withdrawn below
			// with its facts kept for the next claim. The spent wait budget
			// the pause kept for its diagnostics goes with the pause: the
			// resumed delivery acts on the human's decision, not on an old
			// schedule, and the next failure arms a fresh chain.
			d.resetQueueFailures()
			d.Wait = nil
			if d.Delivery.Pending == "gate" {
				// A pause of the pre-approval CI gate resumes through the gate
				// itself, never straight into approval: the recovery re-reads
				// the CI verdict and re-verifies the candidate's freshness
				// before any approval hold opens.
				d.Hold = ""
				d.Detail = d.Delivery.Summary
				if err := d.save(ctx, pr, i.ID); err != nil {
					return err
				}
				if err := s.auditAction(a, "accepted", "", "恢复并重新核对托管 CI 门禁与候选新鲜度"); err != nil {
					return err
				}
				return s.recover(ctx, pr, i, &d)
			}
			d.Hold = "approval"
			d.Detail = d.Delivery.Summary
			break
		}
		if d.Delivery != nil && d.Delivery.PR.Merged && d.Partial != "" {
			d.Branch = branch(i.ID + "-" + d.Delivery.PR.Head)
			d.Partial = ""
		}
		if a.Action == "partial" {
			d.Partial = a.Text
		}
		// The round is withdrawn: keep its verifiable facts for the next
		// claim before the delivery record goes away. A lane position goes
		// with it, and the human decision clears the queue failures and the
		// CI-fix count.
		reason := "人工在对话中提出了新的要求，上一轮交付已退回。"
		if gateStale {
			reason = commentArrived
		}
		keepRound(&d, reason)
		d.Hold = ""
		d.Detail = ""
		d.Delivery = nil
		d.resetQueueFailures()
		d.CIFixes = 0
		d.Wait = nil
		laneClear(&d)
	default:
		return fmt.Errorf("unknown action %q", a.Action)
	}
	if e := s.auditAction(a, "accepted", "", manualDecisionEffect(a, &d)); e != nil {
		return e
	}
	if err := d.save(ctx, pr, i.ID); err != nil {
		return err
	}
	return s.release(s.owner(pr.Name, i.ID), i, &d)
}
