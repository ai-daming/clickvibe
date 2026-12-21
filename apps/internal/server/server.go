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
type projectLock struct{ sync.Mutex }

type Server struct {
	root     string
	projects map[string]p.Project // read-only after New
	hosts    map[string]p.Host
	board    bool
	now      func() time.Time
	// locks serializes each project's decisions and deliveries. A slow
	// write of one project never blocks another project's claims,
	// heartbeats or deliveries.
	locks     map[string]*projectLock
	cursorMu  sync.Mutex
	cursor    int
	laneTurn  bool // the last handed-out job was a queue verification
	waitsMu   sync.Mutex
	waits     map[string]string // most recent admission failure, display only
	leases    sync.Mutex
	active    map[string]*lease
	archive   sync.Mutex
	notifyMu  sync.Mutex
	notify    []func(p.Item, p.Comment)
	runnersMu sync.Mutex
	runners   map[string]runnerRecord // observation only, never consulted by scheduling

	// Storage & reclaim observation (#597): memory view plus a bounded
	// persisted trend. Ingest writes; the GET path never does.
	storageMu               sync.Mutex
	storageReports          map[string]p.StorageReport
	storageTrend            []trendPoint
	storageTrendLoaded      bool
	storageTrendCorrupt     bool
	serverStorage           *serverStorageScope
	storageInstallDir       string
	localRunner             *localRunnerScope
	localRunnerLoaded       bool
	storageCollectInterval  time.Duration
	storageCollectFirstWait time.Duration
	subsMu                  sync.Mutex
	subs                    map[[2]string][]*eventStream // live SSE stream subscribers, display only

	// 接手侧的获准证据解析后端（#556）：connector 的持久材料存储经
	// SetEvidenceSource 接入，Server 不自己读材料。
	evidenceSrc EvidenceSource

	progressSinks   []func(string, string, p.ProgressSummary, bool)
	pendingProgress map[[2]string]*progressWake

	// tempMu guards the throttled interrupted-write reclamation.
	tempMu   sync.Mutex
	lastTemp time.Time
}

func New(root string, projects []p.Project, hosts map[string]p.Host, board bool) (*Server, error) {
	s := &Server{waits: map[string]string{}, root: root, hosts: hosts, projects: map[string]p.Project{}, board: board, now: time.Now, active: map[string]*lease{}, locks: map[string]*projectLock{}, runners: map[string]runnerRecord{}, subs: map[[2]string][]*eventStream{}}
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
	for _, dir := range []string{"leases", "events", "requests", "origins", "tmp", "ends", "issuearchive"} {
		if e := os.MkdirAll(filepath.Join(root, dir), 0700); e != nil {
			return nil, e
		}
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
	s.announce(key, "finish", it, "本次执行结束。"+it.Reply())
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
	_, l := s.ownedLease(n, i.ID)
	return s.displayItem(n, i, d, l)
}

// displayItem is also used by read-only progress observers. The caller
// selects one lease snapshot for status, question and activity together.
func (s *Server) displayItem(n string, i p.Issue, d decision, l lease) p.Item {
	x := p.Item{Project: n, Issue: i, Status: d.Hold, Detail: d.Detail, Proposal: itemProposal(&d)}
	if d.Delivery != nil {
		x.PR = d.Delivery.PR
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
		for _, i := range issues {
			d, e := readDecision(ctx, s.projects[n], i.ID)
			if e != nil {
				unlock.Unlock()
				return nil, e
			}
			items = append(items, s.item(n, i, d))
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
func (s *Server) Claim(ctx context.Context) (p.Job, error) {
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

// claimProject resolves the project's pending deliveries and prepares one
// normal team round. The persisted lane head resolves first — through its
// decision record and one Get, whether or not the host's issue list serves
// it — so a capped, filtered or stale list can never strand it behind a
// claimable round. The issue this resolution just handled neither recovers
// nor re-claims again in the same pass: a check failure or an issue edit
// returned its round to the Lead, and the next claim hands it out fresh.
// Caller holds the project lock.
func (s *Server) claimProject(ctx context.Context, pr p.Project) (p.Job, error) {
	var failures error
	h := s.hosts[pr.Name]
	issues, listErr := h.List(ctx)
	// A lost list never hides the lane or the receipts: the head and the
	// decision records reconcile below regardless, and only the serving of
	// fresh claims waits for the list. The failure still surfaces as this
	// claim round's own error.
	// The queue head goes first, exactly once per pass.
	resolved := map[string]bool{}
	lane, err := s.laneScan(ctx, pr)
	if err != nil {
		return p.Job{}, errors.Join(failures, err)
	}
	if len(lane) > 0 && lane[0].d.Delivery != nil {
		head := lane[0].d
		if head.Hold != "paused" && head.Hold != "cancelled" {
			// The head's Get waits behind the same gates as every other
			// pass: a running backoff reads nothing, a window spent past
			// its due moment stops the line, and a paused record is never
			// auto-recovered. A transient read failure of the due head arms
			// the same persisted backoff instead of surfacing.
			switch {
			case waiting(&head, s.now()):
			case waitSpent(&head, s.now()):
				if werr := s.pauseWait(ctx, pr, p.Issue{ID: lane[0].id}, &head, head.Wait); werr != nil {
					failures = errors.Join(failures, werr)
				}
			default:
				fresh, err := h.Get(ctx, lane[0].id)
				if err != nil {
					if werr := s.laneTransient(ctx, pr, lane[0].id, &head, err); werr != nil {
						failures = errors.Join(failures, werr)
					}
				} else {
					resolved[lane[0].id] = true
					s.resolvePending(ctx, pr, fresh, &head, &failures)
				}
			}
		}
	}
	var job p.Job
	var jobErr error
	stopped := listErr != nil
	for _, i := range issues {
		if stopped {
			break
		}
		if resolved[i.ID] {
			continue
		}
		resolved[i.ID] = true
		if !admits(pr, i) || s.owner(pr.Name, i.ID) != "" {
			// A closed or unadmitted issue never claims — but a delivery
			// whose close receipt is still unconfirmed must keep
			// reconciling by reading: the decision record decides, and the
			// pass never writes a second close.
			d, e := readDecision(ctx, pr, i.ID)
			if e != nil {
				// A record nobody can read may hide a receipt or a position:
				// the pass fails closed — no claims, no served job.
				failures = errors.Join(failures, e)
				stopped = true
				job = p.Job{}
				continue
			}
			if d.Hold != "" && d.Delivery != nil && (d.Delivery.Pending != "" || d.Hold == "approval" || d.Wait != nil) {
				s.resolvePending(ctx, pr, i, &d, &failures)
			}
			continue
		}
		d, e := readDecision(ctx, pr, i.ID)
		if e != nil {
			failures = errors.Join(failures, e)
			stopped = true
			job = p.Job{}
			continue
		}
		if d.Hold != "" || (d.Delivery != nil && d.Delivery.Pending != "") {
			// A record with an unresolved write receipt reconciles first,
			// whatever its hold marker: a resumed record whose pause the
			// human lifted carries no hold while its receipt is still
			// unknown, and it must never re-claim as a fresh team round.
			if d.Delivery != nil && (d.Delivery.Pending != "" || d.Hold == "approval" || d.Wait != nil) {
				s.resolvePending(ctx, pr, i, &d, &failures)
			}
			continue
		}
		if waiting(&d, s.now()) {
			// The persisted auto-wait holds: the issue is not claimable
			// until its next retry is due. Other issues of this project and
			// every other project continue.
			continue
		}
		if waitSpent(&d, s.now()) {
			// The due wait whose recovery window is spent stops the line
			// before the pass re-drives it: the pause, never a write past
			// the window.
			if werr := s.pauseWait(ctx, pr, i, &d, d.Wait); werr != nil {
				failures = errors.Join(failures, werr)
			}
			continue
		}
		s.clearWait(pr.Name, i.ID)
		fresh, e := h.Get(ctx, i.ID)
		if e != nil {
			if p.IsTransient(e) {
				if aerr := s.armWait(ctx, pr, i, &d, "claim", Safe(e), proofUnknown); aerr != nil {
					return p.Job{}, errors.Join(failures, aerr)
				}
				continue
			}
			failures = errors.Join(failures, e)
			continue
		}
		if err := s.eligible(ctx, pr, fresh); err != nil {
			if p.IsTransient(err) {
				// The claim phase's eligibility probe waits out the same
				// persisted backoff: the pass skips the issue until it is
				// due instead of probing it on every claim.
				if aerr := s.armWait(ctx, pr, i, &d, "claim", Safe(err), proofUnknown); aerr != nil {
					return p.Job{}, errors.Join(failures, aerr)
				}
				continue
			}
			s.setWait(pr.Name, i.ID, Safe(err))
			if d.Wait != nil {
				// A permanent refusal shows as what it is: the stale wait
				// goes, and its line never masks the real cause.
				d.Wait = nil
				if aerr := d.save(ctx, pr, i.ID); aerr != nil {
					return p.Job{}, errors.Join(failures, aerr)
				}
			}
			if !errors.Is(err, errBlocked) {
				failures = errors.Join(failures, err)
			}
			continue
		}
		j, e := s.prepare(ctx, pr, fresh, d)
		if e != nil {
			if p.IsTransient(e) {
				// A transient failure of the claim-phase reads (the PR lookup,
				// the target fetch) arms the issue's persisted backoff: the
				// next pass skips it until the wait is due.
				if aerr := s.armWait(ctx, pr, i, &d, "claim", Safe(e), proofUnknown); aerr != nil {
					return p.Job{}, errors.Join(failures, aerr)
				}
				continue
			}
			failures = errors.Join(failures, e)
			continue
		}
		if j.Claim == "" {
			continue
		}
		if err := s.admit(pr.Name, j, i.ID); err != nil {
			jobErr = err
			break
		}
		job = j
		break
	}
	// The decision records reconcile their write receipts in every pass —
	// including one that hands out a job and one whose host list failed —
	// so a receipt whose issue has left the list is never starved by other
	// issues' claims. The scan never touches a record this pass already
	// resolved, and the scan runs before the job returns so a served lease
	// never skips it.
	receipts, err := receiptEntries(ctx, pr)
	if err != nil {
		failures = errors.Join(failures, listErr, jobErr, err)
		if job.Claim != "" {
			// The lease exists, so dropping the job would only strand it:
			// an admitted job reaches its Runner even when unrelated records
			// failed this round.
			return job, failures
		}
		return p.Job{}, failures
	}
	for _, r := range receipts {
		if resolved[r.id] {
			continue
		}
		resolved[r.id] = true
		if waiting(&r.d, s.now()) {
			continue
		}
		if waitSpent(&r.d, s.now()) {
			if werr := s.pauseWait(ctx, pr, p.Issue{ID: r.id}, &r.d, r.d.Wait); werr != nil {
				failures = errors.Join(failures, werr)
			}
			continue
		}
		fresh, gerr := h.Get(ctx, r.id)
		if gerr != nil {
			if p.IsTransient(gerr) {
				if werr := s.armWait(ctx, pr, p.Issue{ID: r.id}, &r.d, waitKind(r.d.Delivery.Pending), Safe(gerr), proofUnknown); werr != nil {
					failures = errors.Join(failures, werr)
				}
				continue
			}
			failures = errors.Join(failures, gerr)
			continue
		}
		s.resolvePending(ctx, pr, fresh, &r.d, &failures)
	}
	return job, errors.Join(failures, listErr, jobErr)
}

// resolvePending resolves one pending delivery and emits the approval
// receipt it completed. Caller holds the project lock.
func (s *Server) resolvePending(ctx context.Context, pr p.Project, i p.Issue, d *decision, failures *error) {
	if d.Hold == "paused" || d.Hold == "cancelled" {
		// A human-held record never auto-recovers — not even a pending
		// merge, review or close receipt. The resume drives the same
		// reconciliation under the human's decision.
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
	defer s.progressOnSave(pr.Name, i, d, d.revision)
	receipt := d.Delivery.ApprovalMessage
	if err := s.recover(ctx, pr, i, d); err != nil {
		*failures = errors.Join(*failures, err)
	} else if receipt != "" && (d.Delivery == nil || d.Delivery.Pending == "") && d.Hold != "approval" {
		// Reuse the normal delivery check. No separate card polling loop.
		i.Closed = d.Hold == "closed"
		it := s.item(pr.Name, i, *d)
		s.emit(it, p.Comment{Role: "server", ID: receipt, Text: it.Reply(), At: s.now().UTC()})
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
		return errors.New("issue already closed")
	}
	d, e := readDecision(ctx, pr, i.ID)
	if e != nil {
		return e
	}
	defer s.progressOnSave(pr.Name, i, &d, d.revision)
	if a.ExpectedStatus != "" && a.ExpectedStatus != s.item(pr.Name, i, d).Status {
		return errors.New("工单状态已变化，请核对最新状态")
	}
	if a.ExpectedStatus == "approval" && a.Action == "reply" && (d.Delivery == nil || a.Head == "" || d.Delivery.PR.Head != a.Head) {
		return errors.New("候选已变化，请核对最新版本")
	}
	if d.Hold == "cancelled" && a.Action != "cancel" {
		return errors.New("work on this issue was cancelled")
	}
	if d.Delivery != nil && d.Delivery.Pending != "" && d.Delivery.Pending != "checks" {
		if a.Action != "resume" {
			return errors.New("上一次交付写入结果未核实，请先恢复以核对实际结果")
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
		return s.recover(ctx, pr, i, &d)
	}
	switch a.Action {
	case "adopt_body", "reject_body":
		if d.Proposal == nil {
			return errors.New("没有待确认的正文修改提案")
		}
		// Bind the decision to the exact proposal inside the server lock: a
		// proposal replaced on the same body version carries a new token, so
		// an entry bound to an older proposal can never act on the replacement.
		if a.Digest == "" || a.Digest != d.Proposal.ID {
			return errors.New("提案已更新或已处理，请刷新后以最新提案为准")
		}
		if e := s.audit(a); e != nil {
			return e
		}
		return s.decideBody(ctx, pr, i, &d, a)
	case "approve":
		if d.Hold != "approval" || d.Delivery == nil || a.Head == "" || a.Head != d.Delivery.PR.Head {
			return errors.New("approval requires the currently reviewed head")
		}
		if d.Wait != nil {
			// The candidate sits inside an automatic backoff: an approve here
			// would re-drive the delivery outside the schedule and hammer the
			// remote the wait is backing off from. The due pass continues on
			// its own; the approval becomes meaningful once the wait is over.
			return errors.New("自动等待进行中，请等待自动重试完成后再审批合并")
		}
		if e := s.audit(a); e != nil {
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
		if d.Delivery == nil {
			return errors.New(d.Detail)
		}
		return nil
	case "pause", "cancel":
		if d.Delivery != nil {
			d.Delivery.Pending = ""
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
			return errors.New("human decision requires text")
		}
		if d.Hold == "approval" && a.Action == "resume" {
			return errors.New("approve the current candidate or provide feedback")
		}
		if a.Text != "" {
			if err := s.postComment(ctx, pr.Name, i.ID, p.Comment{Role: "user", Text: a.Text, RequestID: a.RequestID}); err != nil {
				return err
			}
		}
		if d.Delivery != nil {
			// The human's own decision re-certifies the round's read state:
			// the delivery compares later feedback against what the human
			// just acted on, never against a transcript their decision
			// superseded.
			cs, cErr := teamComments(ctx, s.hosts[pr.Name], i.ID, d)
			if cErr != nil {
				return cErr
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
			return s.audit(a)
		}
		if a.Action == "resume" && d.Hold == "paused" && d.Delivery != nil && !d.Delivery.PR.Merged && d.Delivery.Policy == policy(pr) &&
			d.Delivery.Review.Digest == digest(i) {
			// Only the exact version its review judged resumes into approval;
			// a changed issue falls through and the round is withdrawn below
			// with its facts kept for the next claim. The spent wait budget
			// the pause kept for its diagnostics goes with the pause: the
			// resumed delivery acts on the human's decision, not on an old
			// schedule, and the next failure arms a fresh chain.
			d.Hold = "approval"
			d.Detail = d.Delivery.Summary
			d.resetQueueFailures()
			d.Wait = nil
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
		keepRound(&d, "人工在对话中提出了新的要求，上一轮交付已退回。")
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
	if e := s.audit(a); e != nil {
		return e
	}
	if err := d.save(ctx, pr, i.ID); err != nil {
		return err
	}
	return s.release(s.owner(pr.Name, i.ID), i, &d)
}
