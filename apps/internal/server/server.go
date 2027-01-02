package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

var ErrStale = errors.New("execution no longer owns issue")

// claimKeyContext binds a claim to the nested repository work of one entry
// so a refresh that waited for the repository boundary re-checks the claim
// before issuing the host base refresh. Internal only; never serialized.
type claimKeyContext struct{}

func withClaimKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, claimKeyContext{}, key)
}

func claimKeyFrom(ctx context.Context) string {
	key, _ := ctx.Value(claimKeyContext{}).(string)
	return key
}

const ttl = 90 * time.Second

type lease struct {
	RunnerID      string `json:"runner_id,omitempty"`
	RunnerName    string `json:"runner_name,omitempty"`
	QuestionID    string `json:",omitempty"`
	Job           p.Job
	Until         time.Time
	ClaimedAt     time.Time `json:"claimed_at,omitzero"` // Immutable across heartbeats and restarts.
	BranchMissing bool      `json:"branch_missing,omitempty"`
	Started       bool      // The Lead has a worktree and can receive comments.
	// Run timing (issue #677): RunSeconds is this round's already-closed
	// executing time, RunAt the start of the open segment (zero while the
	// Team has not confirmed its start or the round is stopped on an open
	// Lead question). RunTracked marks a lease whose execution clock was
	// introduced (legacy leases fall back to ClaimedAt once Started), RunID
	// is the round token that decision.RunSettled records, and Released
	// marks an ended lease kept only as a recoverable timing residue. These
	// persist with the existing lease writes so a restart resumes the round;
	// no heartbeat or tick writes the decision.
	RunSeconds int       `json:"run_seconds,omitempty"`
	RunAt      time.Time `json:"run_at,omitzero"`
	RunTracked bool      `json:"run_tracked,omitempty"`
	RunID      string    `json:"run_id,omitempty"`
	Released   bool      `json:"released,omitempty"`
	// snapshot is the lease's current optional tick observation: memory
	// only (unexported fields are never persisted), replaced wholesale
	// by the next tick, visible only while the lease is live.
	snapshot *p.TeamSnapshot
	observed time.Time // receipt time of that snapshot, never refreshed by an empty tick
	// bound is the claim's server-held member identity binding: each agent
	// id the Runner has reported on an accepted tick snapshot maps to the
	// role it was first registered with. It is persisted with the lease so
	// a Server restart keeps a running team's bound identities, only grows
	// (a revoked/stopped member stays attributable), and a later assertion
	// can never overwrite an already-bound member's role.
	Bound map[string]string `json:"bound,omitempty"`
	// BoundID is the claim's unified identity binding (identity_binding.go):
	// each agent the Team's profile event proved against this lease's frozen
	// identity snapshot — same ID, role and content version — maps to the
	// frozen identity ID it acts under. Persisted with the lease, only
	// grows, and absent whenever no snapshot or no validated instance
	// exists, so legacy jobs keep the legacy attribution exactly.
	BoundID map[string]string `json:"bound_id,omitempty"`
	// IssuedDigests records the requirement versions this claim actually
	// received through the issue endpoint, beyond its claim-time Job.Digest.
	// A progress upload may bind to any of them while this exact live lease
	// still owns the issue; another claim never inherits the list.
	IssuedDigests []string `json:"issued_digests,omitempty"`
	// Observation is the optional environment observation the Runner's
	// authenticated claim poll carried when this lease was admitted
	// (#1025 wave 2). It is bound to the lease — the lease's RunnerID is
	// the machine identity — so queue settlement can recognize an
	// unchanged incompatible environment across polls of the same machine.
	// It is evidence only: it never widens identity or grants anything
	// by itself.
	Observation *p.EnvObservation `json:"env_observation,omitempty"`
}

type Server struct {
	runnerDiagnostics sync.Mutex
	root              string
	// deskFlightMu/deskFlight track this Server's create attempts that are
	// currently dispatched (see desk_955_execution.go). They are
	// deliberately per-Server, not global: after a restart the new Server
	// starts empty and recovery settles crashed attempts from the
	// persisted facts, and concurrent test Servers sharing a series key
	// never see each other's attempts.
	deskFlightMu sync.Mutex
	deskFlight   map[string]int
	projects     map[string]p.Project // read-only after New
	hosts        map[string]p.Host
	board        bool
	// consoleLogin is the Web Console's optional in-site login gate (#995).
	// It defaults to false; cmd enables it only when the configuration
	// explicitly opts in with both admin credentials present.
	lifecycle    atomic.Pointer[context.Context]
	consoleLogin bool
	now          func() time.Time
	// locks serializes each project's decisions and deliveries. A slow
	// write of one project never blocks another project's claims,
	// heartbeats or deliveries. keyLocks is the per-issue and per-request
	// write boundary (#765). repoLocks is the narrower repository
	// boundary: it serializes baseline refresh and SHA resolution against
	// every Server writer sharing the same working repository, independent
	// of the per-project decision lock and the keyed issue locks. Lock
	// order is keyed issue lock, then project compatibility gate, then
	// repository refresh lock, then the claim writer, then the lease table.
	locks       map[string]*projectLock
	keyLocks    keyedLocks
	repoLocks   sync.Map // repository path -> *sync.Mutex
	cursorMu    sync.Mutex
	cursor      int
	laneTurn    bool // the last handed-out job was a queue verification
	waitsMu     sync.Mutex
	waits       map[string]waitNote // most recent admission failure, display only
	envMu       sync.Mutex
	envRunners  map[string]envRunnerFact // latest authenticated poll environment per runner, #1027
	leaseWrites keyedLocks
	leases      sync.Mutex
	active      map[string]*lease
	archive     sync.Mutex
	// auditMu serializes the durable audit preservation spool and its
	// recovery; lock order is auditMu -> archive, never the reverse.
	auditMu sync.Mutex
	// Bounded, process-lifetime signal for audit facts whose archive and
	// preservation writes both failed. It is deliberately not durable:
	// nothing was preserved, and a restart cannot reconstruct it.
	auditUnpreserved            int
	auditLastUnpreserved        p.AuditGap
	auditLastUnpreservedProject string
	auditLastUnpreservedIssue   string
	// #639 rebuildable SQLite log projection; archive -> index lock order.
	indexMu sync.Mutex
	// Cached open handle and compiled upsert statements for the inline
	// index write path; indexMu guards them so each audit fact does not
	// reopen the database and re-parse its SQL.
	logIndexDB        *sql.DB
	logIndexStmts     *logIndexWriter
	logSegmentDecodes atomic.Int64
	// segMaxOriginal is this server's segment roll bound; the default is
	// segMaxOriginalDef and a test may shrink its own server's bound.
	segMaxOriginal int64
	notifyMu       sync.Mutex
	notify         []notifySink
	approval       []approvalSink
	// #1085 runtime capability alert channels, behind their own mutex; the
	// wiring lives in runtime_alert.go.
	runtimeAlertMu sync.Mutex
	runtimeAlerts  []runtimeAlertSink
	finishMu       sync.Mutex
	finishPending  map[string]bool
	receiptPending map[string]bool // #1106 terminal receipt, guarded by finishMu
	runnersMu      sync.Mutex
	runners        map[string]runnerRecord // observation only, never consulted by scheduling

	// #1082 per-Runner custom-path configuration and retest reports, one
	// durable file plus memory-only observations behind one lock.
	runnerPaths pathLibrary
	// #1082 injectable retest-wait timing; a test shrinks both instead of
	// driving the wait loop's clock.
	pathProbeWait time.Duration
	pathProbePoll time.Duration

	// Cross-platform verification records (#828): durable, restored at
	// startup, and guarded by their own mutex. They never touch the lease
	// table or any issue authority.
	verify verifyTable

	// Storage & reclaim observation (#597): memory view plus a bounded
	// persisted trend. Ingest writes; the GET path never does.
	storageMu           sync.Mutex
	storageReports      map[string]storageReportRecord
	storageTrend        []trendPoint
	storageTrendLoaded  bool
	storageTrendCorrupt bool
	storageHistoryMu    sync.Mutex
	storageHistoryState storageHistoryState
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
	// runSaveFault makes the next run-timing decision save fail, so a test
	// can exercise durable residue recovery and idempotent retry.
	runSaveFault func(project, issue string) error
	// beforePersistLease, when set by a test, runs at the very beginning
	// of every lease persist: it may delay or fail the write before any
	// bytes move (#1218). Nil in production.
	beforePersistLease func(*lease) error
	// itemEventReadHook, when set by a test, observes each visible issue
	// event record the list runtime batch reads; nil in production.
	itemEventReadHook       func(project, issue string)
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
	decisionSinks   []func(project, issue string) // committed-decision wakes (#958)
	// Background notification/progress settlement counts for WaitBackground.
	// notifyPending and decisionPending are guarded by notifyMu; finish
	// notices and terminal receipts are guarded by finishMu. idleMu guards
	// only the wake channel used to block without polling.
	notifyPending   int
	decisionPending int
	idleMu          sync.Mutex
	idleCh          chan struct{}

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
	// snippets is the global prompt snippet library (#1080), lazily loaded
	// from snippets.json on first use and guarded by its own mutex.
	snippets snippetLibrary
	// identities is the unified team-identity catalog (#1083), lazily loaded
	// from identities.json on first use and guarded by its own mutex. Lock
	// order: identities.mu -> snippets.mu.
	identities identityLibrary
}

// EnableConsoleLogin turns on the Web Console's in-site login gate (#995).
// The command layer calls it only after verifying the configuration has an
// explicit admin username and password; the gate itself stays closed-by-
// default whenever this is not called.
func (s *Server) EnableConsoleLogin() { s.consoleLogin = true }

// SetLifecycle wires the server's own lifecycle context (#1133): the
// Claim poll handler derives its delivery-driving context from it, so a
// Runner poll connection's timeout or disconnect never cancels an
// in-flight resolvePending/land chain while the server's own shutdown
// (the process signal context) still cancels it promptly. Serving must
// not start before it is set; unset, every claim runs on a plain
// background context — the shape tests and a crash-recovering server see.
func (s *Server) SetLifecycle(ctx context.Context) { s.lifecycle.Store(&ctx) }

// lifecycleContext is the context claims drive deliveries under.
func (s *Server) lifecycleContext() context.Context {
	if v := s.lifecycle.Load(); v != nil {
		return *v
	}
	return context.Background()
}

func New(root string, projects []p.Project, hosts map[string]p.Host, board bool) (*Server, error) {
	s := &Server{waits: map[string]waitNote{}, envRunners: map[string]envRunnerFact{}, root: root, hosts: hosts, projects: map[string]p.Project{}, board: board, now: time.Now, active: map[string]*lease{}, locks: map[string]*projectLock{}, runners: map[string]runnerRecord{}, subs: map[[2]string][]*eventStream{}, segMaxOriginal: segMaxOriginalDef, verify: verifyTable{records: map[string]map[string]*verifyRecord{}}, pathProbeWait: 20 * time.Second, pathProbePoll: 100 * time.Millisecond}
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
	for _, dir := range []string{"leases", "events", "requests", "origins", "tmp", "ends", "issuearchive", "intake_archive", verifyDirName, artifactCleanupDir, auditSpoolDirName} {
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
	s.lastTemp = s.now()
	s.reclaimTemp(s.lastTemp)
	leaseDir := filepath.Join(root, "leases")
	if info, err := os.Lstat(leaseDir); err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, errors.New("leases path is not a managed directory")
	}
	files, e := os.ReadDir(leaseDir)
	if e != nil {
		return nil, e
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		// A lease must be a regular file for its own claim, including
		// when it was already expired before this Server started.
		if !f.Type().IsRegular() {
			continue
		}
		claim := strings.TrimSuffix(f.Name(), ".json")
		var l lease
		data, e := os.ReadFile(filepath.Join(leaseDir, f.Name()))
		if e != nil {
			return nil, e
		}
		if e = json.Unmarshal(data, &l); e != nil {
			return nil, e
		}
		if len(claim) != 48 || !hexRunPattern.MatchString(claim) || l.Job.Claim != claim || l.Job.Issue.ID == "" || l.Until.IsZero() {
			continue
		}
		if pr, ok := s.projects[l.Job.Project.Name]; ok {
			if now := s.now(); !l.Released && policy(pr) != policy(l.Job.Project) && now.Before(l.Until) {
				// Changed policy ends write access immediately. Keep the
				// record so a scan or replacement can retire it.
				l.Until = now.UTC()
			}
			s.active[claim] = &l
		}
	}
	s.recoverReleasedLeases()
	if err := s.restoreVerifyRecords(); err != nil {
		return nil, err
	}
	// Reconcile any cleanup batch interrupted by a previous process
	// against the real disk state before accepting new work.
	if err := s.reconcileArtifactCleanup(); err != nil {
		fmt.Fprintln(os.Stderr, "artifact cleanup:", Safe(err))
	}
	s.importStorageReclaimHistory()
	// Audit facts preserved by an earlier process replay once the archive
	// is writable again; a still-unavailable archive keeps them pending.
	s.RecoverAuditPreservation(context.Background())
	return s, nil
}

// recoverReleasedLeases settles timing residues whose release decision
// save failed before a restart. Each residue already carries its release
// boundary; the idempotent decision fold and file removal make startup
// recovery safe to repeat and never write a decision for a live lease.
func (s *Server) recoverReleasedLeases() {
	for key, lptr := range s.active {
		if lptr == nil || !lptr.Released || !leaseHasTiming(lptr) {
			continue
		}
		l := *lptr
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err := s.settleRunDecision(ctx, l.Job.Project, l.Job.Issue.ID, &l, l.Until)
		cancel()
		if err != nil {
			slog.Warn("run timing startup recovery failed", "project", l.Job.Project.Name, "issue", l.Job.Issue.ID, "err", Safe(err))
			continue
		}
		path := filepath.Join(s.root, "leases", key+".json")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("run timing residue removal failed", "project", l.Job.Project.Name, "issue", l.Job.Issue.ID, "err", Safe(err))
			continue
		}
		delete(s.active, key)
	}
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

// repoLock returns the refresh lock shared by every project bound to the
// same working repository. Git fetch updates refs/remotes/origin/<base>
// in place and resolve reads that shared ref, so two refreshes of one
// repository must not interleave. A project path is immutable after New;
// an unknown or empty path falls back to the project name so a stale
// request still gets a real mutex rather than a fresh unshared one.
func (s *Server) repoLock(pr p.Project) *sync.Mutex {
	key := filepath.Clean(pr.Path)
	if pr.Path == "" {
		key = "project:" + pr.Name
	}
	lk, _ := s.repoLocks.LoadOrStore(key, &sync.Mutex{})
	return lk.(*sync.Mutex)
}
func (s *Server) persist(l *lease) error {
	if hook := s.beforePersistLease; hook != nil {
		if err := hook(l); err != nil {
			return err
		}
	}
	return s.atomicWrite(leasePath(s.root, l.Job.Claim), l)
}
func (s *Server) owner(name, id string) string {
	key, _, _ := s.ownership(name, id)
	return key
}

// waitNote is the display-only note a failed claim admission left behind:
// the redacted one-line reason and, when the failure was a real dependency
// wait, the raw references the item is actually waiting on (normalized to
// the blocked_by format once, at write time). at stamps the write for the
// env-block generation binding (#1027); it is memory-only like the note.
type waitNote struct {
	text       string
	waitingFor []string
	at         time.Time
}

// waitNote returns the whole display note under one lock, so the reason
// text and its dependency references always come from the same write and
// a concurrent claim update can never pair a new reason with old refs.
func (s *Server) waitNote(name, id string) waitNote {
	s.waitsMu.Lock()
	defer s.waitsMu.Unlock()
	return s.waits[hash(name, id)]
}

func (s *Server) setWait(name, id, text string) {
	s.waitsMu.Lock()
	s.waits[hash(name, id)] = waitNote{text: text, at: s.now()}
	s.waitsMu.Unlock()
}

// setBlockedWait records a failed claim admission. When the failure was
// wrapped errBlocked, refs are its real waited-on dependency references;
// any other failure passes nil so an admission or label block never reads
// as a dependency wait.
func (s *Server) setBlockedWait(pr p.Project, id, text string, refs []string) {
	normalized := s.normRefs(pr, refs, id)
	s.waitsMu.Lock()
	s.waits[hash(pr.Name, id)] = waitNote{text: text, waitingFor: normalized, at: s.now()}
	s.waitsMu.Unlock()
}

func (s *Server) clearWait(name, id string) {
	s.waitsMu.Lock()
	delete(s.waits, hash(name, id))
	s.waitsMu.Unlock()
}

// activeLease reports only live ownership; expired records are retained for tick.
func (s *Server) activeLease(name, id string) (lease, bool) {
	key, l := s.ownedLease(name, id)
	return l, key != ""
}

func (s *Server) ownership(name, id string) (string, bool, string) {
	key, l := s.ownedLease(name, id)
	return key, l.Started, l.QuestionID
}

func (s *Server) ownedLease(name, id string) (string, lease) {
	return s.issueLease(name, id, false)
}

// issueLease can retain an expired or released lease for its unsettled
// timing. Its empty key still indicates that there is no live owner.
func (s *Server) issueLease(name, id string, includeStopped bool) (string, lease) {
	s.leases.Lock()
	defer s.leases.Unlock()
	now := s.now()
	var stopped lease
	for k, l := range s.active {
		if !l.matchesIssue(name, id) {
			continue
		}
		if !l.Released && now.Before(l.Until) {
			return k, *l
		}
		if includeStopped && leaseHasTiming(l) && l.Until.After(stopped.Until) {
			stopped = *l
		}
	}
	return "", stopped
}
func (s *Server) current(key string, renew bool) (p.Job, error) {
	l, err := s.currentLease(key, renew)
	return l.Job, err
}

func (s *Server) currentLease(key string, renew bool) (lease, error) {
	if renew {
		unlock := s.lockLeaseWrite(key)
		defer unlock()
	}
	l, ok := s.leaseSnapshot(key)
	if !ok || l.Released {
		return lease{}, ErrStale
	}
	if !s.now().Before(l.Until) {
		return lease{}, errLeaseExpired
	}
	if renew {
		if err := s.renewLease(&l, runnerIdentity{}); err != nil {
			return lease{}, err
		}
	}
	return l, nil
}

// locked resolves the claim's job and holds its issue write lock (under
// the project's shared compatibility gate) with the lease re-checked under
// that lock: a lease revoked or expired while this goroutine waited for a
// busy issue or legacy project lock fails with ErrStale instead of reading
// or writing with a dead claim. The acquisition is context-cancellable, so
// a cancelled wait never writes late. The lock order is keyed issue lock,
// then shared project gate, then repository refresh lock when a base is
// refreshed, then leases — never the reverse. The returned
// unlock releases the issue lock and gate, and callers defer it on every
// path. Heartbeat keeps renewing outside the lock, and Finish keeps its
// own renewing re-check, because delivery extends the live lease it
// confirms. Expired ticks take the legacy project lock before re-acquiring.
func (s *Server) locked(ctx context.Context, key string) (p.Job, func(), error) {
	if err := ctx.Err(); err != nil {
		return p.Job{}, nil, err
	}
	j, err := s.current(key, false)
	if err != nil {
		return p.Job{}, nil, err
	}
	unlock, err := s.lockIssue(ctx, j.Project.Name, j.Issue.ID)
	if err != nil {
		return p.Job{}, nil, err
	}
	cur, err := s.currentLease(key, false)
	if err != nil {
		unlock()
		return p.Job{}, nil, err
	}
	// A claim-bound write (progress, review round, spec, proposal, lead
	// comment) shares the same settled-round gate as Finish (#1024 F2): a
	// lease residue whose decision already ended the round must not write
	// business state just because its leftover lease file still looks live.
	// Queue leases keep their own lane path and are not judged here.
	if cur.Job.Queue == nil {
		pr, ok := s.projects[cur.Job.Project.Name]
		if !ok || pr.Path != cur.Job.Project.Path {
			unlock()
			return p.Job{}, nil, ErrStale
		}
		d, derr := readDecision(ctx, pr, cur.Job.Issue.ID)
		if derr != nil {
			unlock()
			return p.Job{}, nil, derr
		}
		if leaseRoundEnded(d, cur) {
			unlock()
			return p.Job{}, nil, ErrStale
		}
	}
	return j, unlock, nil
}

// Caller holds the issue's authority. Announce the result only once the
// project decision has been saved and the claim has actually been
// released. The ownership change serializes on the claim's own writer;
// the writer is released before the announcement side effects.
func (s *Server) release(ctx context.Context, key string, issue p.Issue, d *decision) error {
	if key == "" {
		return nil
	}
	unlockLease := s.lockLeaseWrite(key)
	l, ok := s.leaseSnapshot(key)
	if !ok {
		unlockLease()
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
	if !leaseHasTiming(&l) {
		// Starting phase only: no execution was counted and no decision
		// write is needed; drop the claim directly.
		err := s.dropLeaseCommitted(key)
		unlockLease()
		if err != nil {
			return err
		}
		err = s.announceRelease(key, l, issue, d)
		s.releaseTerminalBranchAfter(d, project, issue.ID)
		return err
	}
	// Mark the lease unusable while its timing is settled so a heartbeat
	// that does not hold the issue lock cannot renew or extend it.
	lv := l
	l.Released = true
	s.publishLease(&l)
	end := s.now()
	if lv.Until.Before(end) {
		end = lv.Until
	}

	// Fold this round into the decision BEFORE removing the lease. The
	// idempotent RunSettled marker keeps an ambiguous save recoverable; a
	// failed save keeps the lease as an expired residue instead of losing
	// the round or blocking the delivery that already saved its state.
	if settled, err := s.settleRunDecision(ctx, lv.Job.Project, lv.Job.Issue.ID, &lv, end); err != nil {
		slog.Warn("run timing settlement failed", "project", project, "issue", issue.ID, "err", Safe(err))
		s.revokeLeaseTombstone(key, end)
	} else {
		if d != nil {
			*d = settled
		}
		if err := s.dropLeaseCommitted(key); err != nil {
			s.revokeLeaseTombstone(key, end)
			unlockLease()
			return err
		}
	}
	unlockLease()
	err := s.announceRelease(key, lv, issue, d)
	s.releaseTerminalBranchAfter(d, project, issue.ID)
	return err
}

// releaseTerminalBranchAfter retries the close-time branch cleanup once
// the closing lease has been released: the in-pass attempt kept the
// branch when its own live lease still named it. The terminal state is
// already durable, so a failure only leaves a bounded diagnostic. A
// genuinely live lease of another round keeps the branch.
func (s *Server) releaseTerminalBranchAfter(d *decision, project, issueID string) {
	if d == nil || !terminalBranchCandidate(issueID, *d) {
		return
	}
	pr, ok := s.projects[project]
	if !ok {
		return
	}
	s.releaseTerminalBranch(context.Background(), pr, issueID)
}

func (s *Server) announceRelease(key string, l lease, issue p.Issue, d *decision) error {
	it := s.releaseItem(l.Job.Project.Name, issue, d)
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
	h := s.hosts[name]
	if h == nil || id == "" {
		return p.Item{}, errors.New("unknown project or issue")
	}
	issue, err := h.Get(ctx, id)
	if err != nil {
		return p.Item{}, err
	}
	pr := s.projects[name]
	d, err := readDecision(ctx, pr, id)
	if err != nil {
		return p.Item{}, err
	}
	it, d2, l := s.liveItemWithLease(ctx, name, issue, d)
	// #1027 binding point: the additive environment-block projection, the
	// same one itemStatusRows attaches for the list — the single-issue desk
	// query behind GET discussion and the channel item reads carries it too.
	it.EnvBlock = s.envBlockForItem(ctx, name, issue, &it, &d2, &l)
	return it, nil
}
func (s *Server) item(n string, i p.Issue, d decision) p.Item {
	it, _, _ := s.itemWithLease(n, i, d)
	return it
}

// itemWithLease builds one display item and returns the adjusted decision and
// the single lease snapshot it rendered, so a list's runtime projection agrees
// with the run clock shown on the same item instead of reading the lease twice.
func (s *Server) itemWithLease(n string, i p.Issue, d decision) (p.Item, decision, lease) {
	_, l := s.issueLease(n, i.ID, true)
	return s.displayItemFor(n, i, d, l), d, l
}

// displayItemFor applies the pre-enrollment hold adjustment and the shared
// display projection against the caller's one lease snapshot — the lease is
// passed in rather than re-read, so read-only observers (#982) can render a
// whole overview against a single captured identity snapshot without the
// per-issue reread that could mix two moments of lease state.
func (s *Server) displayItemFor(n string, i p.Issue, d decision, l lease) p.Item {
	// The confirmed trial issue alone (#1028) renders claimable despite its
	// pre-enrollment creation time, matching the claim path exactly.
	if d.revision == "" && historical(i, s.pl(n).enrolledAt()) && i.ID != s.projects[n].TrialIssueID {
		d.Hold = "paused"
		d.clearResult()
		d.Detail = "接入前已存在的工单，确认交办后可恢复执行。"
	}
	if l.Released {
		// A release inside its visibility window keeps the release-transition
		// rendering — the Team stays, running stays — while the settled round
		// timing still lands on the item (#1070). Only an expired claim loses
		// its lease render: the lease has left the Teams, so the issue is
		// claimable again and must not stay in the running column (#982).
		it := s.displayItem(n, i, d, l)
		projectItemRun(&it, d, &l, s.now(), false)
		return it
	}
	if l.Job.Claim != "" && !s.now().Before(l.Until) {
		it := s.displayItem(n, i, d, lease{})
		projectItemRun(&it, d, &l, s.now(), false)
		return it
	}
	return s.displayItem(n, i, d, l)
}

// Live reads reuse prefetched native blockers and fill in missing facts for
// waits that resume through Claim. Pending delivery receipts have their own
// recovery path.
func (s *Server) liveItemWithLease(ctx context.Context, n string, i p.Issue, d decision) (p.Item, decision, lease) {
	it, d, l := s.itemWithLease(n, i, d)
	if it.WaitKind == "" || !waitNeedsClaim(&d) || i.OpenBlockers != nil {
		s.resolveItemQuestion(ctx, n, &it)
		return it, d, l
	}
	refs, err := s.openBlockers(ctx, s.projects[n], i)
	if err != nil {
		it.Detail = s.waitUnknownEligibilityLine(d.Wait)
		it.WaitKind, it.WaitNext, it.WaitText = "", nil, ""
	} else if len(refs) != 0 {
		i.OpenBlockers = refs
		it = s.displayItemFor(n, i, d, l)
	}
	s.resolveItemQuestion(ctx, n, &it)
	return it, d, l
}

// displayItem is also used by read-only progress observers. The caller
// selects one lease snapshot for status, question and activity together.
func (s *Server) displayItem(n string, i p.Issue, d decision, l lease) p.Item {
	x := p.Item{Project: n, Issue: i, Status: d.Hold, Detail: d.Detail, BlockedBy: s.itemBlockedBy(n, i), Proposal: itemProposal(&d)}
	// A verified terminal outcome rides on every view of the item (#843),
	// so the history detail of a known number carries the same semantics
	// as the history listing. Open work keeps it empty; Status stays
	// authoritative for existing callers.
	x.Outcome = historyOutcome(i, d)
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
	note := s.waitNote(n, i.ID)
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
	case autoWaiting(&d) && (!admits(s.projects[n], i) || (waitNeedsClaim(&d) && len(i.OpenBlockers) != 0)):
		// The schedule is stored, while the explanation reflects findings
		// from the current admission read.
		x.Status = "blocked"
		x.Detail = s.waitEligibilityDetail(s.projects[n], i, d.Wait, nil)
	case autoWaiting(&d):
		// A persisted auto-wait — running, or already due but not yet
		// re-scheduled — reads as an automatic wait with its absolute next
		// retry. The issue copy here is fresh (Item and List both read the
		// host live), so removing an admission block restores the automatic
		// reading. The approval, question or queue
		// marker the wait interrupted stays beneath it: an automatic wait
		// never presents a human to-do, not even for the moment between due
		// and re-drive. The release announcement is the one render from the
		// stale claim-time copy — releaseItem keeps the handoff annotation
		// there.
		x.Status = "blocked"
		x.WaitKind = d.Wait.Kind
		if d.Wait.Kind == "checks" && d.Wait.Fault {
			x.WaitKind = "external"
		}
		// A queued handoff's adjudicated phrase (#1199) names a standing
		// automatic wait, not a scheduled retry: no next clock travels.
		if !d.Wait.Next.IsZero() && d.Wait.Load == "" {
			next := d.Wait.Next.UTC()
			x.WaitNext = &next
		}
		if d.Wait.Capability != nil {
			x.Detail = s.capabilityWaitDetail(d.Wait)
			x.WaitText = s.capabilityWaitText(d.Wait)
		} else {
			x.Detail = waitLine(d.Wait)
			x.WaitText = renderWaitLine(d.Wait, true)
		}
		// A live dependency note (#1199) rides its real waited-on references
		// on the queued plain platform handoff's item view: the same note read
		// below, gone the moment the note clears — no extra state. Only a
		// plain handoff shows them: a capability wait has its own identity,
		// and an env, external or claim-retry wait must not borrow a stale
		// note's dependency references as its own.
		if d.Wait.Capability == nil && d.Wait.Stage == p.WaitStagePlatform && d.Wait.Platform != "" && len(note.waitingFor) > 0 {
			x.WaitingFor = note.waitingFor
		}
	case reconcilingDelivery(&d, i):
		// The receipt scan still owns the next action, even between a
		// failed write and its first read-back after a restart.
		x.Status = "blocked"
		x.WaitKind = d.Delivery.Pending
		x.WaitText = "系统正在自动核对交付结果，无需人工介入。"
		x.Detail = x.WaitText + " " + p.Diagnostic(d.Detail)
	case d.Hold != "":
		if d.Hold == "queue" && note.text != "" {
			// A queue dispatch the platform match refused (#1022) keeps its
			// position: the reason rides on the parked item's own detail so
			// the original issue page shows the blocked entry, condition and
			// cause while the head stays untouched. The note is request-local
			// state — the next dispatch attempt rewrites or clears it.
			x.Detail = strings.TrimSpace(d.Detail + " " + note.text)
		}
		if d.Hold == "paused" && isLegacyRunnerWait(d.Wait) {
			x.Detail = legacyWaitDiagnostic(x.Detail)
		}
	case note.text != "":
		x.Status = "blocked"
		// A dependency note only describes current waiting while the issue
		// still admits claims: once an exclusion or required-label rule
		// intercepts it, the block is an ordinary interception, not a wait,
		// and the reason tracks the current admission facts instead of the
		// stale claim-time dependency text. The note is read as one record,
		// so reason and references can never disagree.
		if admits(s.projects[n], i) {
			x.Detail = note.text
			x.WaitingFor = note.waitingFor
		}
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
		if view.Status == "approval" && d.Delivery != nil && !d.Delivery.Authorized {
			pr, delivery := s.projects[n], d.Delivery
			switch {
			case delivery.ApprovalContext != nil && delivery.Policy != policy(pr):
				x.Detail = deliveryRulesChanged
			case delivery.ApprovalContext != nil && delivery.Review.Digest != digest(i):
				x.Detail = issueEdited
			case delivery.ApprovalContext != nil:
				x.Approval = delivery.ApprovalContext
				x.Detail = x.Approval.Reason
				if x.Approval.ReapprovalReason != "" {
					x.Detail = x.Approval.ReapprovalReason
				}
			case delivery.ApprovalReason != "":
				x.Detail = s.approvalText(pr, delivery.ApprovalReason)
			default:
				x.Detail = s.approvalText(pr, x.Detail)
			}
		}
		if x.Detail == "" {
			x.Detail = stallDetail(s.projects[n], i, view.Status)
		} else {
			x.Detail = p.Diagnostic(x.Detail)
		}
	}
	// The structured result fact (#876) rides only on the current hold it
	// describes: the stored result on a needs_input hold, or the active Lead
	// question while running. Only a verified no-change closure
	// retains its conclusion without a PR.
	switch {
	case view.Status == "closed" && d.Hold == "closed" && d.Result != nil && d.Result.Kind == p.ResultNoChanges:
		x.Result = &p.ResultFact{Kind: p.ResultNoChanges, Detail: p.Diagnostic(d.Result.Detail)}
	case view.Status == "needs_input":
		x.Result = itemResult(&d)
	case view.Status == "running" && x.QuestionID != "":
		x.Result = &p.ResultFact{Kind: p.ResultNeedsInput, WaitID: x.QuestionID}
	}
	view.Result = x.Result
	summary := progress(view, l.snapshot, l.observed, d.Rounds)
	x.Progress = &summary
	projectItemRun(&x, d, &l, s.now(), view.Status == "running" || view.Status == "queue")
	return x
}

// itemStatusRows is the shared status projection behind both Items and
// ItemStatuses: host list, decision and lease facts per visible issue, plus
// the already-read runtime inputs the statistics wiring consumes. It never
// takes the archive lock — only the later statistics wiring does — so a
// lightweight list stays readable while a history scan holds it.
func (s *Server) itemStatusRows(ctx context.Context, name string) ([]p.Item, []itemRuntimeRow, error) {
	items := []p.Item{}
	rows := []itemRuntimeRow{}
	for _, n := range s.Projects() {
		if name != "" && name != n {
			continue
		}
		issues, e := s.hosts[n].List(ctx)
		if e != nil {
			return nil, nil, e
		}
		records, e := scanDecisions(ctx, s.projects[n], "list issues")
		if e != nil {
			return nil, nil, e
		}
		// #974 display annotation on the shared payload: the read stays
		// complete for every consumer — Workspace shares it with TodoPage and
		// the conversation todos, OpsOverview and the dependency graph read
		// the same rows — and only the project issue list drops rows the
		// project's own verified enrollment boundary excludes.
		at := s.pl(n).displayBoundary()
		for _, i := range issues {
			it, d, l := s.liveItemWithLease(ctx, n, i, records[decisionRef(i.ID)])
			it.PreEnrollment = historical(i, at)
			// #1027 binding point: the additive environment-block projection.
			// A nil result keeps the item exactly as before; the projections
			// live in envblock_claim.go / envblock_verify.go (downstream).
			it.EnvBlock = s.envBlockForItem(ctx, n, i, &it, &d, &l)
			items = append(items, it)
			rows = append(rows, itemRuntimeRow{project: n, issue: i.ID, d: d, l: l})
		}
	}
	return items, rows, nil
}

// ItemStatuses serves the lightweight list (#1005): host list, decision and
// lease facts only — status, question, hold, run clock — with the runtime
// statistics wiring left out entirely, so it never waits on the archive
// lock and cannot be blocked by an event scan. project scopes to one
// configured project; an unknown project errors.
func (s *Server) ItemStatuses(ctx context.Context, project string) ([]p.Item, error) {
	if project != "" && s.hosts[project] == nil {
		return nil, errors.New("unknown project")
	}
	items, _, err := s.itemStatusRows(ctx, project)
	return items, err
}

func (s *Server) Items(ctx context.Context, name string) ([]p.Item, error) {
	if name != "" && s.hosts[name] == nil {
		return nil, errors.New("unknown project")
	}
	items, rows, err := s.itemStatusRows(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := s.wireItemRuntime(ctx, items, rows); err != nil {
		return nil, err
	}
	return items, nil
}

// ItemRuntime serves the runtime statistics projection alone (#1005): the
// same archive-scoped read and wiring Items performs, projected to the
// project+issue keys and the first-start / missing-start / usage facts
// only, so the /api/items/runtime endpoint can fill a status list the
// lightweight ItemStatuses already served. Unknown projects error exactly
// like Items; the scope, project isolation and archive gap reporting of
// the shared wiring are untouched.
func (s *Server) ItemRuntime(ctx context.Context, name string) ([]p.ItemRuntime, error) {
	if name != "" && s.hosts[name] == nil {
		return nil, errors.New("unknown project")
	}
	items, rows, err := s.itemStatusRows(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := s.wireItemRuntime(ctx, items, rows); err != nil {
		return nil, err
	}
	out := make([]p.ItemRuntime, len(items))
	for j := range items {
		out[j] = p.ItemRuntime{
			Project:      items[j].Project,
			IssueID:      items[j].Issue.ID,
			FirstStart:   items[j].FirstStart,
			StartMissing: items[j].StartMissing,
			Usage:        items[j].Usage,
		}
	}
	return out, nil
}

// requestReceipt is the persisted create state for one project+request ID.
// Digest is set before the remote create mutates anything, so every later
// replay — with or without a completed issue — is digest-checked against
// the exact raw input the request ID was first used with. An empty Issue
// means the outcome of the remote create is not (yet) recorded.
type requestReceipt struct {
	Digest string
	Issue  p.Issue
	// TemporaryIgnore marks a create that carried the temporary
	// clickvibe:ignore label from the moment of creation (#951). The
	// digest of such a request is bound to the temporary intent as well,
	// so the same request ID can never be replayed as an ordinary create
	// or the reverse. Legacy receipts leave it empty and keep their
	// ordinary semantics.
	TemporaryIgnore bool `json:"temporaryIgnore,omitempty"`
	// RemovePending is persisted before a removal mutates anything, so a
	// crash mid-removal reconciles read-only on recovery instead of ever
	// repeating an uncertain deletion over a possible manual decision.
	RemovePending bool `json:"removePending,omitempty"`
	// IgnoreRemoved records a removal whose readback confirmed the label
	// absent; later calls report the current state instead of removing
	// again.
	IgnoreRemoved bool `json:"ignoreRemoved,omitempty"`
	// IgnoreProof is the bounded opaque credential a proof host minted
	// from the original create response (#951). It is bound to this
	// receipt in the same write as the digest and issue, is handed back
	// only to the same host to verify a later removal, and is never
	// reconstructed from a read-back, a marker search or a lost response:
	// none of those carry the credential. It is never logged or echoed.
	// Legacy receipts and non-proof hosts leave it empty.
	IgnoreProof string `json:"ignoreProof,omitempty"`
}

func (s *Server) Create(ctx context.Context, name, title, body, id string) (p.Issue, error) {
	h := s.hosts[name]
	if h == nil || strings.TrimSpace(title) == "" || id == "" {
		return p.Issue{}, errors.New("project, title and request ID required")
	}
	// Requests are coordinated by project+request ID (#765): independent
	// request IDs create concurrently, replays of the same ID serialize,
	// and legacy project-lock writers and maintenance still exclude this
	// path through the shared compatibility gate.
	unlock, err := s.lockRequest(ctx, name, id)
	if err != nil {
		return p.Issue{}, err
	}
	defer unlock()
	path := filepath.Join(s.root, "requests", hash(name, id))
	sum := hash(title, body)
	requestID := hash(name, id)
	kind := s.projects[name].Kind
	var prev requestReceipt
	fresh := true
	if data, e := os.ReadFile(path); e == nil {
		if e = json.Unmarshal(data, &prev); e != nil {
			return p.Issue{}, e
		}
		fresh = false
	} else if !os.IsNotExist(e) {
		return p.Issue{}, e
	}
	if !fresh {
		if prev.Digest != sum {
			// The digest was bound to the raw payload before any remote
			// mutation, so even a whitespace-only variant of the original
			// content is rejected before it can reach the backend.
			return p.Issue{}, errors.New("request ID was used for different issue")
		}
		if prev.Issue.ID != "" {
			return prev.Issue, nil
		}
		// Digest-only state: an earlier call bound this payload and its
		// remote create is unconfirmed. Verify the actual facts first; a
		// recovery never writes. When a miss proves nothing (GitHub search
		// lag), stay reconcile-only — retrying blind could double-create.
		rec, found, e := host.RecoverCreate(ctx, h, requestID)
		if e != nil {
			return p.Issue{}, e
		}
		if found {
			prev.Issue = rec
			return rec, s.atomicWrite(path, prev)
		}
		if !host.CreateMissFinal(kind) {
			return p.Issue{}, errors.New("cannot confirm the earlier create for this request; not creating again to avoid a duplicate, retry later")
		}
		// A miss is a fact here: the earlier create never landed, so this
		// call owns the one create.
	} else {
		// Bind the payload before the remote mutation. A failure here is a
		// definite preflight failure: nothing was written remotely.
		if e := s.atomicWrite(path, requestReceipt{Digest: sum}); e != nil {
			return p.Issue{}, e
		}
	}
	issue, e := h.Create(ctx, title, body, requestID)
	if e != nil {
		if p.Preflight(e) {
			// The failure happened before any remote mutation, so the
			// digest-only receipt would only keep every retry permanently
			// reconcile-only. Unbind it: the next call re-binds the same
			// digest for the same payload and retries the whole create —
			// no write ever happened that a retry could duplicate.
			if rm := os.Remove(path); rm != nil && !os.IsNotExist(rm) {
				return p.Issue{}, errors.Join(e, rm)
			}
			return p.Issue{}, e
		}
		// The write may have landed despite the error; verify before any
		// further write and adopt the real result instead of the error.
		rec, found, re := host.RecoverCreate(ctx, h, requestID)
		if re == nil && found {
			prev.Digest, prev.Issue = sum, rec
			return rec, s.atomicWrite(path, prev)
		}
		if !host.CreateMissFinal(kind) {
			// Uncertain outcome: the digest-only receipt keeps the binding
			// and later calls reconcile until the marker is visible.
			return p.Issue{}, fmt.Errorf("%w (create result could not be confirmed; a later retry verifies before any further write)", e)
		}
		return p.Issue{}, e
	}
	prev.Digest, prev.Issue = sum, issue
	return issue, s.atomicWrite(path, prev)
}

// resolvePending resolves one pending delivery and emits the approval
// receipt it completed. Caller holds the issue's keyed lock.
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
	if explicitWaitSpent(d, s.now()) {
		if err := s.pauseWait(ctx, pr, i, d, d.Wait); err != nil {
			*failures = errors.Join(*failures, err)
		}
		return
	}
	// A settled terminal record — closed with no pending receipt — never
	// re-reads the remote (#1106 acceptance): the transition itself handed
	// the receipt off inside afterMerge, so a record persisted in this
	// shape is either a crash window that still owes its receipt — marked
	// by delivery.TerminalReceipt, announced once more under its stable
	// identifier and converged — or pre-#1106 residue without the marker,
	// which converges silently with zero emits on the first scan, every
	// later pass and every restart. A completion notice that is still owed
	// replays under its own stable identifier (#624), independently of the
	// residue. No GitHub Get/Lookup, no recover, no further emit.
	if d.Hold == "closed" && d.Delivery != nil && d.Delivery.Pending == "" {
		i.Closed = true
		before := d.revision
		audible := false
		if msg := d.Delivery.ApprovalMessage; msg != "" && d.Delivery.TerminalReceipt {
			// The crash window between the terminal save and the emission
			// left the receipt owed; the restart or duplicate pass emits it
			// once more under the same id — the channels dedupe it, never
			// the human. The identifier clears only after the channel
			// callbacks return (#1106), never at the in-memory enqueue.
			if err := s.emitTerminalReceipt(ctx, pr, i, d, msg); err != nil {
				*failures = errors.Join(*failures, err)
			}
			audible = true
		} else if d.Delivery.ApprovalMessage != "" || d.Delivery.TerminalReceipt {
			// Pre-#1106 residue — an identifier whose receipt already went
			// out, or a marker with no identifier — converges silently: a
			// revision-only save with no progress wake and no connector
			// callback, on the first scan, every later pass and restart.
			d.Delivery.ApprovalMessage = ""
			d.Delivery.TerminalReceipt = false
			if err := d.save(ctx, pr, i.ID); err != nil {
				*failures = errors.Join(*failures, err)
			}
		}
		// A legacy approval reminder on a settled terminal record is
		// obsolete residue: it converges silently with the same restraint.
		if d.ApprovalNotice != "" {
			d.ApprovalNotice = ""
			if err := d.save(ctx, pr, i.ID); err != nil {
				*failures = errors.Join(*failures, err)
			}
		}
		if d.FinishNotice != "" {
			if err := s.finishNotice(ctx, pr, i, d); err != nil {
				*failures = errors.Join(*failures, err)
			}
			audible = true
		}
		// A pure legacy cleanup is a revision-only change: it emits no
		// progress wake and no connector callback. Only an audible pass — a
		// replayed receipt or a completion notice — wakes the channels.
		if audible {
			s.progressOnSave(pr.Name, i, d, before)
		}
		return
	}
	// A resting approval with an owed approval notice is replayed only
	// after the recovery has verified the candidate's external facts: the
	// crash window between the approval save and the emission, or a channel
	// receipt that never confirmed, left the identifier armed, and the
	// restart or duplicate pass announces the same id once more — the
	// channels dedupe on it, never the human. The strict identity check
	// keeps a stale identifier from an earlier candidate head from ever
	// being reminded: a candidate the recovery found changed or externally
	// merged is judged on its facts, not held by an old notice.
	// The receipt is captured before the recovery on purpose: the recovery
	// may legitimately move a resting candidate off approval and clear the
	// approval fields while the already-approved receipt is still owed —
	// the captured identifier is then the only authority for the emit below.
	// The one case that must not emit again is the recovery that reached the
	// actual terminal transition: afterMerge is the sole authority for the
	// real merge closure and it hands the receipt off itself (#1106), so a
	// recovery returning with the closed terminal shape means the receipt
	// already went out under its stable identifier and the captured value
	// is stale. A no-change closure clears the delivery entirely and never
	// carries an armed receipt, so the nil-tolerant shape keeps its old
	// behavior there.
	defer s.progressOnSave(pr.Name, i, d, d.revision)
	// A legacy uncertain hold recognized from its detail evidence is
	// migrated onto the explicit marker before recovery, so normalizing its
	// detail can never lose the human-verification stop and the same
	// persisted record carries the stable notice identity.
	if d.Delivery != nil && deliveryRequiresHuman(d) && !d.Delivery.Uncertain {
		d.Delivery.markUncertain()
		if err := d.save(ctx, pr, i.ID); err != nil {
			*failures = errors.Join(*failures, err)
			return
		}
	}
	receipt := d.Delivery.ApprovalMessage
	if err := s.recover(ctx, pr, i, d); err != nil {
		*failures = errors.Join(*failures, err)
	} else if receipt != "" && (d.Delivery == nil || d.Delivery.Pending == "") && d.Hold != "approval" && !(d.Hold == "closed" && d.Delivery != nil) {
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
	// The facts are now current: replay the owed approval notice only when
	// the candidate still rests in approval under an identifier that
	// strictly belongs to the head the record carries now.
	if approvalNoticeOwed(d, pr.Name, i.ID) {
		if err := s.approvalNotice(ctx, pr, i, d); err != nil {
			*failures = errors.Join(*failures, err)
		}
	}
	// An uncertain receipt that still holds after reconciliation owes its
	// one deduplicated notice. The identifier is persisted before the
	// emission, and a repeated scan of the same state finds it armed and
	// emits nothing; a channel failure never alters the human hold.
	if deliveryRequiresHuman(d) {
		if notice := armUncertain(d, pr.Name, i.ID); notice != "" {
			if err := d.save(ctx, pr, i.ID); err != nil {
				*failures = errors.Join(*failures, err)
			} else {
				s.emitUncertainNotice(pr, i, d, notice)
			}
		}
	}
}

// admit creates the lease, the archive origin routing and the active
// entry for one handed-out job. Caller holds the issue's keyed lock, so
// competing admissions of the same issue are already serialized; the old
// claim's own writer synchronizes this replacement with any pending
// renewal on that claim before the old timer is settled. A live lease
// for the issue is refused with ErrStale, and the new claim is never
// written before the authority allows it.
func (s *Server) admit(ctx context.Context, j p.Job) error {
	name, id := j.Project.Name, j.Issue.ID
	s.clearIssueEnd(name, id)
	now := s.now().UTC()
	runner, _ := ctx.Value(claimRunnerKey{}).(runnerIdentity)
	l := &lease{Job: j, BranchMissing: j.BranchMissing, ClaimedAt: now, Until: now.Add(ttl), RunnerID: runner.id, RunnerName: runner.name}
	// Bind the poll's optional environment observation to this lease
	// (#1025): validation happened at the transport boundary, an invalid
	// or absent observation leaves the field nil and nothing degrades.
	if obs := claimObservationOf(ctx); obs != nil {
		l.Observation = obs
	}
	// A queue verification is the Runner's own claim request with no Team
	// start event: its lease begins executing at the claim handout. A Team
	// round waits for the start event recorded by started().
	if j.Queue != nil {
		l.RunTracked = true
		l.RunAt = now
	}
	// Archive routing outlives a lease. No historical record can restore
	// permission to act on the issue.
	if err := s.atomicWrite(filepath.Join(s.root, "origins", hash(j.Claim)), origin{Project: name, Issue: id, Profiles: j.Project.WorkerProfiles}); err != nil {
		return err
	}
	var oldKey string
	s.leases.Lock()
	now = s.now()
	for key, candidate := range s.active {
		if !candidate.matchesIssue(name, id) {
			continue
		}
		if !candidate.Released && now.Before(candidate.Until) {
			s.leases.Unlock()
			return ErrStale
		}
		oldKey = key
	}
	s.leases.Unlock()
	if oldKey == "" {
		// The issue lock excludes another admission. The new claim's
		// writer covers its creation up to publication.
		unlock := s.lockLeaseWrite(j.Claim)
		defer unlock()
		return s.saveLease(l)
	}

	unlockOld, err := s.lockLeaseWriteContext(ctx, oldKey)
	if err != nil {
		return err
	}
	// A heartbeat that began before expiry may have committed while
	// admission waited for the old claim's writer.
	old, ok := s.leaseSnapshot(oldKey)
	if !ok || !old.matchesIssue(name, id) || (!old.Released && s.now().Before(old.Until)) {
		unlockOld()
		return ErrStale
	}
	if _, err := s.settleRunDecision(ctx, old.Job.Project, id, &old, old.Until); err != nil {
		unlockOld()
		return err
	}
	err = s.replaceLease(&old, l)
	unlockOld()
	if err != nil {
		return err
	}
	if old.Started {
		it := p.Item{Project: name, Issue: old.Job.Issue}
		s.progressChanged(name, old.Job.Issue, false)
		s.announce(old.Job.Claim, "finish", it, "#"+id+" 原 Team 的领取权已过期，本轮尚未确认交付。")
	}
	return nil
}

// The server owns the remote. A team can only refresh its own target.
func (s *Server) base(ctx context.Context, key string) (string, error) {
	j, unlock, err := s.locked(ctx, key)
	if err != nil {
		return "", err
	}
	defer unlock()
	return s.projectBase(withClaimKey(ctx, key), j.Project)
}

// issue reads the issue as the platform holds it right now, so a Team can
// detect an edit that arrived after its claim. Unlike base, it never fetches Git refs.
// A successful read is a requirement version actually issued to this live
// claim, recorded so its async progress uploads stay verifiable after a
// later edit.
func (s *Server) issue(ctx context.Context, key string) (p.Issue, error) {
	j, err := s.current(key, false)
	if err != nil {
		return p.Issue{}, err
	}
	issue, err := s.hosts[j.Project.Name].Get(ctx, j.Issue.ID)
	issue.CreatedAt = issue.CreatedAt.UTC()
	if err == nil && ctx.Err() == nil {
		if ierr := s.recordIssuedVersion(key, j, issue); ierr != nil {
			return p.Issue{}, ierr
		}
	}
	return issue, err
}

// refreshBase runs only the host's fetch-and-resolve step under the
// repository refresh lock. Callers that carry a claim re-check it after
// waiting for that lock and before issuing any refresh, so an expired or
// revoked claim never fetches. A host failure is returned unchanged.
func (s *Server) refreshBase(ctx context.Context, pr p.Project) (string, error) {
	lock := s.repoLock(pr)
	lock.Lock()
	defer lock.Unlock()
	if key := claimKeyFrom(ctx); key != "" {
		if _, err := s.current(key, false); err != nil {
			return "", err
		}
	}
	return s.hosts[pr.Name].Base(ctx)
}

// projectBase refreshes the configured branch through its host and verifies
// the returned commit object. The refresh and SHA resolution sit inside the
// narrow repository lock; the immutable object check by SHA runs after that
// lock is released. Caller holds the project lock for decision consistency.
func (s *Server) projectBase(ctx context.Context, pr p.Project) (string, error) {
	tip, err := s.refreshBase(ctx, pr)
	if err != nil {
		return "", err
	}
	if err := verifyObject(ctx, pr.Path, tip); err != nil {
		return "", err
	}
	return tip, nil
}

func (s *Server) prepare(ctx context.Context, pr p.Project, i p.Issue, d decision, base string) (p.Job, error) {
	i.CreatedAt = i.CreatedAt.UTC()
	h := s.hosts[pr.Name]
	// base arrives from the claim gate's single per-candidate read; the
	// caller owns the transient-failure handling.
	// The dispatch-time platform match (#1022) below derives its facts
	// here, at the gate itself, against the exact tree the checks will run
	// on — the selected baseline for fresh work, the resumed candidate's
	// actual head when one exists. Advisory and fail-open: a failure only
	// logs a bounded diagnostic and the claim continues unchanged.
	b := d.Branch
	if b == "" {
		b = branch(i.ID)
	}
	// A resumed CI-paused round binds its exact original PR first and lets
	// that exact-number read drive the recovery before, and independently
	// of, the generic branch lookup (#992): the hosted lookup filters by
	// the project target branch and picks the first match, so a retargeted
	// bound PR reads as absent and an open replacement can hide a merged
	// original — both would silently fall into an ordinary claim over an
	// already-delivered issue. Ordinary claims (no CI handoff, a partial
	// delivery, an open bound PR) keep the lookup-first behavior.
	if d.Handoff != nil && d.Handoff.CI != nil && d.Partial == "" {
		done, driven, e := s.resumeExternalMerge(ctx, pr, i, &d, base, true)
		if e != nil {
			return p.Job{}, e
		}
		if driven {
			if done {
				return p.Job{}, nil
			}
			return p.Job{}, d.save(ctx, pr, i.ID)
		}
	}
	old, e := h.Lookup(ctx, i.ID, b)
	if e != nil {
		return p.Job{}, e
	}
	if (old.Merged || old.Closed) && d.Partial == "" {
		if d.Handoff != nil {
			// A resumed round with retained handoff material verifies its
			// exact original PR against the recorded round before anything
			// holds (#992): a complete, verifiable external delivery closes
			// the issue; anything else parks it with the concrete missing
			// fact. The verification reads the PR back by its exact bound
			// reference, so the branch lookup's merged/closed verdict never
			// hides a retargeted or replacement PR. A transient verification
			// read propagates — it never decides.
			done, driven, e := s.resumeExternalMerge(ctx, pr, i, &d, base, false)
			if e != nil {
				return p.Job{}, e
			}
			if done {
				return p.Job{}, nil
			}
			if driven {
				return p.Job{}, d.save(ctx, pr, i.ID)
			}
		}
		if old.Merged {
			// A legacy merged record without handoff material cannot be
			// verified against a recorded round; it parks exactly as before.
			d.Hold = "needs_input"
			d.clearResult()
			d.Detail = "Prior PR is merged, but no verifiable reviewed delivery evidence is retained (reviewed candidate, baseline and requirement version); confirm the external delivery manually."
		} else {
			d.Hold = "needs_input"
			d.clearResult()
			d.Detail = "Prior PR is closed. Verify external delivery before continuing."
		}
		return p.Job{}, d.save(ctx, pr, i.ID)
	}
	head, e := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", "refs/heads/"+b)
	if e != nil {
		return p.Job{}, e
	}
	if d.Handoff != nil && head != "" {
		head, e = alignMerge(ctx, pr, h, b, head, old)
		if e != nil {
			return p.Job{}, e
		}
	}
	branchMissing := head == "" && old.Head != ""
	if branchMissing {
		head = old.Head
	}
	if head != "" {
		if e := verifyObject(ctx, pr.Path, head); e != nil {
			return p.Job{}, e
		}
	}
	// Hand over the recorded plan together with the digest it was recorded
	// against: the taking-over Team keeps it applicable on a match and shows
	// it as superseded context on a mismatch. The previous round's facts
	// travel with it, and so does the issue's full review history, so the
	// new Lead and Reviewer can judge what a change invalidated, what
	// previous reviewers found, and what is still unresolved.
	job := p.Job{Platforms: s.onlinePlatforms(), PriorPR: old, Claim: token(), Project: pr, Issue: i, Digest: digest(i), Branch: b, Base: base, Head: head, BranchMissing: branchMissing, Spec: d.Spec, SpecDigest: d.SpecDigest, Handoff: d.Handoff, Rounds: d.Rounds, Board: s.board}
	// Freeze the project's effective identity snapshot at claim time (#1086):
	// everything the in-flight Team will judge by travels in the job from
	// here on. A failure fails this candidate loudly, as the contract
	// requires — never a degraded or silent start.
	job, e = s.withIdentitySnapshot(ctx, job, pr.Name)
	if e != nil {
		return p.Job{}, e
	}
	if d.Wait != nil && d.Wait.Stage == p.WaitStagePlatform {
		job.NativeCheck = d.Wait.Reason
	}
	job.ProgressFormat, _ = ctx.Value(claimProgressFormatKey{}).(string)
	// Read and reconcile the saved ref while dispatch still holds issue
	// authority, before an incompatible Runner could replace a retained lease.
	jp, e := s.claimProgress(ctx, job)
	if e != nil {
		return p.Job{}, e
	}
	job.Progress = jp
	job.WorkerProgress, e = s.claimWorkerProgress(ctx, job)
	if e != nil {
		return p.Job{}, fmt.Errorf("claim Worker progress: %w", e)
	}
	comments, e := teamComments(ctx, h, i.ID, d)
	if e != nil {
		return p.Job{}, e
	}
	job.Feedback = p.Transcript(comments)
	job.FeedbackHuman = humanFeedbackDigest(i.ID, comments)
	// Archived-approval resume is only offered when no new development
	// progress exists: saved progress is work the old approval never judged.
	// A publication mismatch needs the Lead to inspect the divergence.
	// Replaying archived approval would simply retry the same write.
	repair := d.PublicationMismatch != nil && *d.PublicationMismatch == publicationKey(b, head, base, old)
	if jp == nil && !repair {
		s.offerResume(ctx, &job, d)
	}
	// The complete receipt keeps its precedence: while it resumes, the job
	// carries ResumeEvidence and recovery stays out. Otherwise — a missing
	// receipt, or a recorded receipt that cannot resume because the
	// progress is retained, the receipt's log original is gone or the human
	// feedback moved — recovery re-verifies the recorded approval's basis
	// against the actual recovery candidate and names it only when that
	// basis still verifies; an unverifiable basis takes the ordinary flow
	// (#820).
	if job.ResumeEvidence == "" && !repair {
		s.offerRecovery(ctx, &job, jp, d)
	}
	// The last gate before the new lease (#1022): only the proved hard
	// platform conditions of the exact tree the checks will run on — the
	// actual starting head of a resumed round, the selected baseline for
	// fresh work — match the request's declaration, after authorization,
	// receipts and recovery all had their say. A refused dispatch counts
	// no failure and arms no backoff — the scan moves on and the next
	// request re-judges against whatever machines and baseline stand then.
	plat, declared := claimPlatformOf(ctx)
	if reason := platformDispatchBlock(s.claimEnvironment(ctx, pr, i.ID, base, head, false), plat, declared); reason != "" {
		return p.Job{}, errPlatformBlocked(reason)
	}
	s.offerArchivedArtifacts(ctx, &job)
	return job, nil
}
func (s *Server) Act(ctx context.Context, a p.Action) error {
	pr, ok := s.projects[a.Project]
	if !ok {
		return errors.New("unknown project")
	}
	// Act holds only its issue's keyed lock under the project compatibility
	// gate: waiting on a Host read or comment write for one issue never
	// delays another issue's reply, spec or review. The project merge guard
	// is taken separately around the boundaries that touch the shared merge
	// lane, target branch or a delivery drive (land, recover, the decision
	// save that persists a lane change, and the release), so these stay
	// serialized against the delivery path and the legacy scheduler.
	unlock, e := s.lockIssue(ctx, a.Project, a.Issue)
	if e != nil {
		return e
	}
	defer unlock()
	if e := optionReplyMisuse(a); e != nil {
		return e
	}
	if emptyOptionAnswer(a) {
		return s.refuse(a, "human decision requires text")
	}
	// A blank-text request-bound reply is refused locally before any host
	// read or replay (#950): postComment refuses blank text, so the write
	// such a request retries can never have happened — an unreadable thread
	// must not turn a locally decidable refusal into ErrReplyUnknown. Only
	// requests that would reach a host read are refused here; other flows
	// keep the existing refusal order (an approval-bound empty reply is
	// still judged by its breakpoint/status binding first).
	if a.Action == "reply" && strings.TrimSpace(a.Text) == "" && replyReplayBound(a) {
		return s.refuse(a, "human decision requires text")
	}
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
	if _, paged := s.hosts[pr.Name].(p.IssuePager); paged && historical(i, s.pl(pr.Name).enrolledAt()) {
		d.Prior = &priorIssue{ID: i.ID, CreatedAt: i.CreatedAt}
	}
	// An ID-carrying reply bound to its request (a Web reply, an explicit
	// option answer, or a free-text reply bound by expected_wait_id) is
	// verified against the issue's real comment thread before any status
	// check or write: a retry whose response was lost stays idempotent and
	// never clears a new round's question or hold. A new option reply is
	// additionally verified against the exact live question and its published
	// options before anything is written; only the matching answer is bound.
	// Non-web free-form calls and replies without an ID keep the ordinary path.
	optionReuse := false
	var replayCS []p.Comment
	haveReplayCS := false
	if replyReplayBound(a) {
		done, cs, e := s.webReplyReplay(ctx, s.hosts[pr.Name], pr.Name, i.ID, d.Hold, a)
		replayCS, haveReplayCS = cs, true
		if e != nil || done {
			return e
		}
		if a.QuestionID != "" {
			optionReuse, e = s.verifyOptionReply(pr.Name, i.ID, a, cs, &d)
			if e != nil {
				return e
			}
		}
	}
	// An action carrying expected_wait_id is bound to the waiting instance
	// the caller saw (#876): a replaced or unverifiable identity refuses
	// here, before any status check or external effect. A nil expectation
	// keeps the existing behavior; the idempotent replay above already
	// returned, so a lost-response retry is never refused as stale.
	if a.ExpectedWaitID != nil {
		if e := s.checkWaitIdentity(a, pr, i.ID, &d); e != nil {
			// A stale wait identity on a Web reply or Web resume is a locally
			// decidable conflict, never an unknown outcome: map it to the
			// reply-guard sentinel so the transport layers answer 409 (refresh
			// and re-decide) instead of a generic failure. A clicked option
			// (#1065) is equally a decidable conflict whatever channel it
			// arrives from — the card click must refresh, not retry — so it
			// maps too. Other sources keep the plain refusal unchanged.
			if (a.Source == "web" || a.QuestionID != "") && (a.Action == "reply" || a.Action == "resume") {
				return fmt.Errorf("%w（%s）", p.ErrReplyConflict, e)
			}
			return e
		}
	}
	if a.ExpectedStatus != "" {
		if status := s.item(pr.Name, i, d).Status; a.ExpectedStatus != status {
			e := s.refuseEffect(a, "工单状态已变化，请核对最新状态", "当前状态 "+status)
			if (a.Source == "web" || a.QuestionID != "") && (a.Action == "reply" || a.Action == "resume") {
				return fmt.Errorf("%w（%s）", p.ErrReplyConflict, e)
			}
			return e
		}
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
		d.clearResult()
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
			d.clearResult()
			d.EnvGap = nil
			// The spent wait and its exhausted budget go: the resume's own
			// reconciliation reads the remote immediately, and a transient
			// failure it observes opens a fresh bounded chain instead of
			// inheriting the spent budget and re-pausing at once. A paused
			// publish receipt's resume carries no write authorization (#1100)
			// — an old click can never publish or overwrite a newer pause's
			// candidate; it only reads the remote and follows the existing
			// current-state reconciliation.
			d.Wait = nil
			if err := d.save(ctx, pr, i.ID); err != nil {
				return err
			}
		}
		if err := s.auditAction(a, "accepted", "", "恢复并核对未核实的交付写入"); err != nil {
			return err
		}
		// recover drives only this issue's record under the issue lock;
		// its lane-touching calls (land, the parking and re-publish paths)
		// take the project merge guard themselves.
		return s.recover(ctx, pr, i, &d)
	}
	switch a.Action {
	case p.ActionEnvReverify:
		// The settled state rides the result-returning entry; the ordinary
		// switch only needs the error.
		_, err := s.envReverifyAction(ctx, a)
		return err
	case "adopt_body", "reject_body":
		if d.Proposal == nil {
			return s.refuseBodyConflict(a, "没有待确认的正文修改提案", "当前没有待确认提案")
		}
		// Bind the decision to the exact proposal inside the server lock: a
		// proposal replaced on the same body version carries a new token, so
		// an entry bound to an older proposal can never act on the replacement.
		if a.Digest == "" || a.Digest != d.Proposal.ID {
			return s.refuseBodyConflict(a, "提案已更新或已处理，请刷新后以最新提案为准", "当前提案 "+d.Proposal.ID)
		}
		// The body decision records its own outcome inside decideBody so a
		// stale/expired proposal is a rejected audit record and an actual
		// body write records its instruction before the external write.
		return s.decideBody(ctx, pr, i, &d, a)
	case "approve":
		headMismatch := d.Delivery == nil || a.Head == "" || a.Head != d.Delivery.PR.Head
		baseMismatch := d.Delivery != nil && a.Base != "" && a.Base != d.Delivery.PR.Base
		if d.Hold != "approval" || headMismatch || baseMismatch {
			cur, hold := "", d.Hold
			if d.Delivery != nil {
				cur = d.Delivery.PR.Head
			}
			effect := candidateEffect(cur)
			reason := "approval requires the currently reviewed head"
			if d.Hold == "approval" && !headMismatch && baseMismatch {
				reason = "approval requires the currently reviewed candidate baseline"
				effect = candidateEffect(cur) + "; 当前基线 " + d.Delivery.PR.Base
			} else if hold != "" && hold != "approval" {
				effect += "; 当前 hold=" + hold
			}
			return s.refuseEffect(a, reason, effect)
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
		// A delivery saved before Issue was added still belongs to the
		// issue whose decision was read under the lock for this action.
		if d.Delivery.Issue == "" {
			d.Delivery.Issue = i.ID
		}
		proofErr := recordHumanApproval(ctx, pr, &d, a)
		d.Delivery.Authorized = true
		d.Delivery.ApprovalMessage = a.RequestID
		// Keep the exact-candidate receipt for the existing whole-change queue
		// path. Only the verified issue-level evidence can authorize later
		// protected-path rework.
		d.Delivery.Approval = &approvalTrace{
			Head: a.Head, Base: d.Delivery.PR.Base,
			Source: a.Source, Actor: a.Actor,
			RequestID: a.RequestID, MessageID: a.MessageID,
		}
		// land may immediately discard this delivery and return to the Lead.
		// Save the human decision and its reusable scope under the issue lock
		// before any such transition or external write.
		if err := d.save(ctx, pr, i.ID); err != nil {
			return err
		}
		if proofErr != nil {
			s.auditDelivery(pr, i, &d, "approval-evidence", attemptRefused, Safe(proofErr), a.RequestID)
		}
		// The human's own explicit gate decision: the approver just acted
		// on the thread they read, so land runs without re-judging the
		// comments for it.
		// land takes the project merge guard itself around the FIFO
		// judgment, the one merge write and its read-back; the queue entry
		// parkDelivery records the position inside that same guard hold,
		// and the post-merge close and notification stay outside it.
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
			d.Delivery.Approval = nil
			d.Delivery.clearUncertain()
		}
		d.Hold = "paused"
		d.clearResult()
		d.Detail = a.Text
		if a.Action == "cancel" {
			d.Hold = "cancelled"
			d.Wait = nil
			d.EnvGap = nil
		} else if d.Wait != nil {
			d.Detail = s.manualWaitPauseLine(d.Wait, a.Text)
		}
		d.resetQueueFailures()
		d.CIFixes = 0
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
			targetQ := ""
			if a.Action == "reply" && a.QuestionID == "" && a.ExpectedWaitID != nil {
				if _, started, q := s.ownership(pr.Name, i.ID); started && q != "" && *a.ExpectedWaitID == q {
					targetQ = q
				}
			}
			reuse := optionReuse
			if !reuse && targetQ != "" {
				cs := replayCS
				if !haveReplayCS {
					var cErr error
					cs, cErr = s.hosts[pr.Name].Comments(ctx, i.ID)
					if cErr != nil {
						uerr := fmt.Errorf("%w（读取工单评论核对答复身份失败：%s）", p.ErrReplyUnknown, Safe(cErr))
						return s.auditFailure(a, uerr, "读取评论核对答复身份失败；未写入任何内容")
					}
				}
				// Any delivered answer to this verified question — from an
				// Act reply or a direct Comment — stands: the same words
				// reuse it without a second write, different words conflict
				// and never write.
				reused, conflict := s.deliveredAnswerReuseConflict(pr.Name, i.ID, cs, targetQ, a.Text, a.RequestID)
				if conflict {
					cerr := fmt.Errorf("%w（原问题已有其他答复，请刷新后核对）", p.ErrReplyConflict)
					return s.auditFailure(a, cerr, "原问题已有其他答复；未写入任何内容")
				}
				reuse = reused
			}
			if reuse {
				// The same question already carries this delivered answer
				// under an earlier request ID: complete that answer without
				// writing the comment a second time, clearing only that exact
				// question.
				answeredQ := a.QuestionID
				if answeredQ == "" {
					answeredQ = targetQ
				}
				s.clearLiveQuestion(pr.Name, i.ID, answeredQ)
			} else {
				c := p.Comment{Role: "user", Text: a.Text, RequestID: a.RequestID,
					QuestionID: a.QuestionID}
				// A free-text reply whose expected_wait_id matched the running
				// Team's actual question records that exact identity on the
				// delivered comment (#950): the host thread carries the auditable
				// target, and the shared postComment guard releases only the
				// matching question — the same path a direct Comment.QuestionID
				// answer takes. A reply bound to a hold's result wait identity
				// (no running Team question) stays unbound and releases nothing
				// here; a stale binding was already refused at the entry.
				if targetQ != "" {
					c.QuestionID = targetQ
				}
				if err := s.postComment(ctx, pr.Name, i.ID, c); err != nil {
					unknown := a.QuestionID != "" || (a.Source == "web" && a.RequestID != "") ||
						(a.Action == "reply" && a.ExpectedWaitID != nil)
					if unknown {
						uerr := fmt.Errorf("%w（评论写入结果未确认：%s）", p.ErrReplyUnknown, Safe(err))
						return s.auditFailure(a, uerr, "评论写入结果未确认；先核对评论实际状态，勿重复写入")
					}
					return s.auditFailure(a, err, "评论写入结果未确认；先核对评论实际状态，勿重复写入")
				}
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
			// An explicit human reply clears any model-service wait.
			if d.Wait != nil {
				d.Wait = nil
				d.EnvGap = nil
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
			d.EnvGap = nil
			if d.Delivery.Pending == "gate" {
				// A pause of the pre-approval CI gate resumes through the gate
				// itself, never straight into approval: the recovery re-reads
				// the CI verdict and re-verifies the candidate's freshness
				// before any approval hold opens.
				d.Hold = ""
				d.clearResult()
				d.Detail = d.Delivery.Summary
				if err := d.save(ctx, pr, i.ID); err != nil {
					return err
				}
				if err := s.auditAction(a, "accepted", "", "恢复并重新核对托管 CI 门禁与候选新鲜度"); err != nil {
					return err
				}
				// recover scopes the merge guard itself around the
				// lane-touching transitions through land and the parking
				// paths.
				return s.recover(ctx, pr, i, &d)
			}
			d.Hold = "approval"
			d.clearResult()
			d.Detail = d.Delivery.Summary
			if !d.Delivery.Authorized && d.Delivery.ApprovalContext == nil && d.Delivery.PR.ID != "" {
				s.captureApprovalContext(ctx, pr, d.Delivery)
			}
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
		d.clearResult()
		if d.Proposal != nil && d.Proposal.Status == "" {
			// The withdrawn round no longer holds on the proposal ask: the
			// waiting flag goes with the round that armed it, so a later
			// needs_input finish re-verifies before the ask waits again
			// (#876 round 2).
			d.Proposal.Waiting = false
		}
		d.Detail = ""
		d.Delivery = nil
		d.resetQueueFailures()
		d.CIFixes = 0
		d.PublicationMismatch = nil
		d.Wait = nil
		d.EnvGap = nil
		laneClear(&d)
	default:
		return fmt.Errorf("unknown action %q", a.Action)
	}
	if e := s.auditAction(a, "accepted", "", manualDecisionEffect(a, &d)); e != nil {
		return e
	}
	// The pause, cancel and withdrawal saves persist the lane change this
	// decision made (a cleared position, a withdrawn round); the release
	// hands the issue back. Both run under the issue's keyed authority
	// alone: clearing a position only shrinks the lane, so a FIFO scan can
	// only ever judge conservatively against it, and the merge guard stays
	// reserved for the position entries and the merge writes themselves.
	s.applyLeaseRunToDecision(&d, s.issueLeaseKey(pr.Name, i.ID), s.now())
	if err := d.save(ctx, pr, i.ID); err != nil {
		return err
	}
	// A confirmed cancel is terminal: the saved development progress goes
	// with it. The cleanup is CAS and best-effort — the cancel itself is
	// already recorded, and a leftover ref cannot restart cancelled work.
	if a.Action == "cancel" {
		s.clearProgressBestEffort(ctx, pr, i.ID)
	}
	return s.release(ctx, s.issueLeaseKey(pr.Name, i.ID), i, &d)
}
