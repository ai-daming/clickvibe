package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func hash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// digest identifies the exact issue version; teams reconcile their working
// copy against the platform through protocol.Digest, so both must agree.
func digest(i p.Issue) string { return p.Digest(i) }
func branch(id string) string { return "clickvibe/" + hash(id)[:24] }

// Safe redacts an error for a single-line diagnostic. Filesystem errors
// embed the absolute path they touched — a managed data-directory path is
// never diagnostic and must not reach a log — so the path fields are
// stripped while the operation and the bounded underlying cause remain.
func Safe(err error) string {
	if err == nil {
		return ""
	}
	return p.Diagnostic(safeStripped(err))
}

// SafeLine keeps the same path stripping and credential redaction as Safe
// but without any length bound, so a caller that must keep both the head
// and the tail of a long joined host error bounds it itself with
// p.ExecutionDiagnosticSummary — never losing the real trailing cause to
// a fixed window applied first.
func SafeLine(err error) string {
	if err == nil {
		return ""
	}
	return p.DiagnosticLine(safeStripped(err))
}

func safeStripped(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		err = fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return err.Error()
}
func git(ctx context.Context, dir string, input []byte, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	c.Stdin = bytes.NewReader(input)
	var out, diag bytes.Buffer
	c.Stdout = &out
	c.Stderr = &diag
	start := time.Now()
	err := c.Run()
	obs.External(ctx, "git "+args[0], "", start, err)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("git %s: %w (%s)", args[0], err, Safe(errors.New(diag.String())))
	}
	return strings.TrimSpace(out.String()), nil
}

// Decisions live alongside Git, independently of logs, the runner, or the
// host's disposable index. update-ref guards against a second writer.
type decision struct {
	PublicationMismatch *publicationMismatch `json:"publication_mismatch,omitempty"`

	revision string
	Prior    *priorIssue `json:"prior_issue,omitempty"`
	Hold     string      `json:"hold,omitempty"`
	Detail   string      `json:"detail,omitempty"`
	Partial  string      `json:"partial,omitempty"`
	Branch   string      `json:"branch,omitempty"`
	// Spec is the Lead's implementation plan for the issue version
	// SpecDigest identifies. It survives a released claim so the next
	// takeover reads the same plan; a body edit only marks it stale, the
	// taking-over Team decides what still applies.
	Spec       string    `json:"spec,omitempty"`
	SpecDigest string    `json:"spec_digest,omitempty"`
	Delivery   *delivery `json:"delivery,omitempty"`
	// HumanApprovals survives replacement of the candidate and queue slot.
	// Each entry records a distinct, directly approved protected change.
	HumanApprovals []humanApproval `json:"human_approvals,omitempty"`
	// Handoff is the previous delivery round's verifiable context, handed to
	// the next claim's Job. It informs the next Lead and Reviewer; it never
	// authorizes anything.
	Handoff *p.Handoff `json:"handoff,omitempty"`
	// Seq is the merge-order number of the current delivery round: it is
	// assigned once when the candidate first becomes merge-eligible and is
	// preserved through parks and re-verifications, so the lane order and
	// its head survive a restart. Zero marks a legacy record, which neither
	// blocks nor is blocked.
	Seq int64 `json:"seq,omitempty"`
	// Lane is this issue's merge-lane position while the candidate waits to
	// merge. It lives inside the decision, so the atomic git-ref save is
	// the only write and a restarted Server rebuilds the exact order and
	// head from these records alone — there is no second queue file.
	Lane *laneSlot `json:"lane,omitempty"`
	// Drifts counts consecutive queue failures on one target baseline,
	// independent of review rounds and hosted CI fixes. A baseline advance,
	// accepted synthesis, confirmed merge or human recovery clears the streak.
	Drifts int `json:"drifts,omitempty"`
	// DriftBase is the last known baseline in the streak. Interrupted
	// Runner jobs count without supplying a baseline of their own.
	DriftBase string `json:"drift_base,omitempty"`
	// CIFixes counts this issue's consecutive hosted-CI fix rounds — the
	// rounds returned because the managed CI failed on their candidate. It
	// is independent of the review rounds and queue failures, resets only
	// on a confirmed merge or a human decision, and at its cap pauses the
	// issue for a human instead of looping overnight.
	CIFixes int `json:"ci_fixes,omitempty"`
	// Wait is the persisted automatic backoff of this issue's delivery
	// chain: the reason, attempt count and next retry of a typed transient
	// external failure. It carries no claim and no credential; a restarted
	// Server resumes the same schedule from this record alone.
	Wait *extWait `json:"wait,omitempty"`
	// EnvGap is the last proved, settled task-scope environment gap
	// (#1024), bound to the lease's authenticated RunnerID and its own
	// admitted observation. It only ever strengthens a live "env" wait:
	// the dispatch gate skips one unchanged incompatible machine while the
	// backoff is the issue's live state, and every other state leaves the
	// record inert. A restarted Server keeps the same gate from this
	// record alone.
	EnvGap *taskEnvGap `json:"env_gap,omitempty"`
	// Rounds is the issue's formal review history, oldest first: every
	// conclusion recorded while a run was live plus every delivered round's
	// review. Each entry binds its program-assigned round, reviewer identity,
	// guidance version and the exact versions it judged. It informs
	// independent judgment and finding tracking across claims. Resuming
	// an interrupted delivery also requires its archived ready evidence.
	Rounds []p.Review    `json:"rounds,omitempty"`
	Ready  *readyReceipt `json:"ready_receipt,omitempty"`
	// Result is the last stored execution result's structured fact (#876):
	// the verified kind and detail, plus a wait identity only when the run
	// verifiably ended on a concrete ask. Nil on legacy records, which the
	// read path derives from the prefixed detail line instead.
	Result *p.ResultFact `json:"result,omitempty"`
	// ResultQuestionWait records that Result.WaitID is an active Lead
	// question captured when the run stopped, not the open proposal ask.
	// Proposal waits stay bound to the live proposal and drop once it is
	// decided or replaced; a captured question keeps its own identity while
	// the needs_input hold remains.
	ResultQuestionWait bool `json:"result_question_wait,omitempty"`
	// Proposal is the open body correction awaiting the original proposer's
	// explicit decision. See body.go for the state machine.
	Proposal *proposal `json:"proposal,omitempty"`
	// RunSeconds is the issue's settled actually-executing time across all
	// run rounds: Team rounds count from the start event (not claim), stop
	// while a Lead question is open and resume on its answer; merge-queue
	// verification counts from its mechanical dispatch lease. Waiting for
	// dependencies, pauses, approvals, answers and queue positions accrue
	// nothing. It is written only at round boundaries through the decision's
	// atomic CAS save (never heartbeats or ticks); legacy records without the
	// field read as 0, and a negative value clamps to 0.
	RunSeconds int `json:"run_seconds,omitempty"`
	// RunSettled names the lease round token already folded into RunSeconds.
	// It makes settlement retries, expired-lease recovery and a crash between
	// the decision save and lease removal idempotent, so a round is counted
	// at most once.
	RunSettled string `json:"run_settled,omitempty"`
	// RunRounds preserves each recorded session's contribution to RunSeconds.
	RunRounds []settledRun `json:"run_rounds,omitempty"`
	// LeaseSettled is the opaque digest of the ordinary task lease whose
	// round an ended decision transition already committed (#1024 F2). It
	// is set on the decision transition itself, not on a timing-only fold,
	// and never carries the claim credential: a crash after that save and
	// before lease removal leaves the old lease file on disk, and this
	// marker lets a replayed finish and an expired late tick refuse to
	// revive it while an ordinary timing settlement still rotates its run
	// token and continues. Queue leases keep their own lane state and
	// never set it.
	LeaseSettled string `json:"lease_settled,omitempty"`
	// FinishNotice is the stable notification identifier of the terminal
	// completion notice still owed to the bound sessions: it persists inside
	// the decision the moment the terminal state saves, so the crash window
	// between that save and the announcement itself can no longer lose the
	// notice — a restarted Server or a replayed reconciliation pass finds the
	// identifier and re-announces under the very same id. The mark clears only
	// after the subscribers have accepted the announcement; receivers dedupe on
	// the identifier (the Web conversation by its persisted request id, the
	// Feishu reply by its derived key), so the at-least-once replay never
	// doubles the notice.
	FinishNotice string `json:"finish_notice,omitempty"`
	// ApprovalNotice is the stable notification identifier of the approval
	// notice still owed for the candidate this decision holds (#783). It is
	// armed inside the decision the moment the state saves as Hold
	// "approval" with Pending "", and it is bound to the exact candidate:
	// the decision that carries it also carries Delivery.PR.Head, and the
	// identifier derives from that head (see approvalNoticeID), so a
	// candidate that changed invalidates the owed notice and a replay or
	// restart re-announces under the very same identifier. The crash window
	// between the approval save and the channel emission can no longer lose
	// the notice. The mark clears only after the channels have settled it
	// per their NoticeReceipt class; receivers dedupe on the identifier, so
	// the at-least-once replay never doubles the card or the @ round.
	// Backward compatibility: older records lack the field, which reads as
	// no notice owed — a legacy record already resting in approval never
	// triggers a resend after the upgrade.
	ApprovalNotice string `json:"approval_notice,omitempty"`
}

func policy(pr p.Project) string {
	// Worker profiles and initial discovery do not govern delivery.
	pr.WorkerProfiles = nil
	pr.AllNewIssues = false
	data, _ := json.Marshal(pr)
	return hash(string(data))
}

type delivery struct {
	// Destination of the original approval if checks finish asynchronously.
	ApprovalMessage string `json:",omitempty"`
	// TerminalReceipt marks a terminal save that went through the afterMerge
	// transition of #1106 with this approval receipt still armed: the
	// receipt was handed off at the transition, so a crash between the
	// terminal save and the emission (or the converging save) leaves the
	// identifier owed — exactly once more, deduped by its stable id. A
	// persisted terminal record with an approval identifier and without
	// this marker is pre-#1106 residue, and it converges silently.
	TerminalReceipt bool `json:",omitempty"`
	// ApprovalReason explains why the verified candidate needs fresh human approval.
	ApprovalReason string `json:",omitempty"`
	// ApprovalContext is the display snapshot for this delivery's head and baseline.
	ApprovalContext *p.ApprovalContext `json:",omitempty"`
	Rework          bool               `json:",omitempty"`

	// Issue is the issue this delivery belongs to. The decision ref is
	// keyed by a one-way hash, so a scanned record maps back to its issue
	// only through this field — the receipt reconciliation reads it when
	// the issue has left the host's list.
	Issue string `json:",omitempty"`

	Policy     string
	PR         p.PR
	Review     p.Review
	Summary    string
	Evidence   string
	Spec       string
	Pending    string
	Authorized bool
	// PriorPR is the remote PR verified before publication. It carries PR
	// identity if a refused publish parks the candidate for re-verification.
	// An empty PR records known absence, while nil denotes no snapshot.
	PriorPR *p.PR `json:"prior_pr,omitempty"`
	// Uncertain marks a delivery hold that s.uncertain placed in needs_input
	// for human verification (#1117): the write receipt could not be
	// reconciled automatically, so it is not the automatic first-read
	// window reconcilingDelivery surfaces. Optional and omitempty so records
	// persisted before the marker stay readable and are recognized from their
	// legacy detail evidence.
	Uncertain bool `json:",omitempty"`
	// UncertainResolved records that an explicit uncertain marker was
	// cleared by a confirmed transition, so the legacy detail heuristic
	// never reclassifies the stale "<stage>: " text after resolution.
	UncertainResolved bool `json:",omitempty"`
	// UncertainNotice is the stable notification identifier of the human
	// verification notice already emitted for this uncertain receipt. It is
	// persisted before the channel emission and kept while the same uncertain
	// state remains, so repeated receipt scans never re-notify.
	UncertainNotice string `json:",omitempty"`
	// PreMerge records that the pending merge breakpoint precedes any
	// merge write: a pre-merge read failure parked the delivery in
	// needs_input while the candidate, review and approval stayed valid.
	// A human resume may continue the merge from this breakpoint — fully
	// re-verified — instead of re-running the whole round; an unconfirmed
	// merge receipt keeps PreMerge unset, so it never replays a write.
	PreMerge bool `json:",omitempty"`
	// Manual records that this delivery required a human approval by
	// project rule or protected path, including when the matching
	// protected change was already approved and inherited.
	Manual bool `json:",omitempty"`
	// GatePassed records that this exact head's hosted checks were read and
	// satisfied by the candidate's own pre-approval gate. An approval-
	// inherited candidate starts without it: its new head's first empty
	// check snapshot must arm the normal wait, never pass as a re-read of
	// an approved candidate that already judged its checks.
	GatePassed bool `json:",omitempty"`
	// FeedbackDigest identifies the human feedback the delivering round had
	// verified as read: a queue re-park carries it into its slot, so the
	// lane dispatch never silently marks later human comments as read.
	FeedbackDigest string `json:",omitempty"`
	// The exact issue version Review.Digest binds: title and body as the
	// platform held them when this round was delivered, and the version its
	// review actually judged. Version checks compare against this snapshot;
	// a handoff keeps it verbatim so the next claim sees what was judged.
	IssueTitle string `json:",omitempty"`
	IssueBody  string `json:",omitempty"`
	// Approval is the evidence of the human approval that set Authorized:
	// the exact head it bound to, the baseline it stood on and the approval
	// credentials. A queue park carries it into the lane slot; cancel and
	// any unauthorized park leave it empty.
	Approval *approvalTrace `json:",omitempty"`
	// CompletedAt is the verifiable final completion time (#978), written
	// atomically inside the same terminal decision save that sets the
	// closed hold — never derived from maintenance or update clocks. A new
	// delivery round starts from a fresh record, so the field resets with
	// its cycle. Records delivered before the field existed leave it zero;
	// their evidence is the delivery audit's completion event.
	CompletedAt time.Time `json:"completed_at,omitempty"`
	// Queue documents a merge queue's mechanical derivation of the merged
	// candidate: the reviewed candidate it stands on and the synthesized
	// candidate the checks re-ran on. It is a diagnosis, not an
	// authorization; the recorded review history keeps the origin facts.
	Queue *queueTrace `json:",omitempty"`
}

// queueTrace records one merge queue synthesis: the reviewed origin
// candidate and baseline, and the synthesized commit the queue re-verified
// and merged on the current baseline.
type queueTrace struct {
	Origin     string
	OriginBase string
	Synth      string
	SynthBase  string
	// ApprovalHead and ApprovalBase are the authoritative human approval
	// the carried chain inherits from — the exact commit and baseline the
	// human approved, kept verbatim through every further inherited
	// synthesis so repeated advances stay bound to one human decision.
	// They are distinct from the model-review Origin above, which names
	// the reviewed candidate, not the approval. Legacy records without
	// them still inherit through the origin or prior-synthesis bindings;
	// anything unprovable fails closed.
	ApprovalHead string `json:",omitempty"`
	ApprovalBase string `json:",omitempty"`
}

// approvalTrace is the evidence of the original human approval a candidate
// carries: the exact commit the approval bound to, the baseline that
// candidate stood on (the comparison input for a later protected-path
// re-verification), and the approval credentials — entry channel, actor and
// request/message identifiers as the authenticated channel supplied them.
// It is captured when the human approves. Reuse also requires proof of the
// approved scope or the original queue derivation.
type approvalTrace struct {
	Head      string
	Base      string
	Source    string `json:",omitempty"`
	Actor     string `json:",omitempty"`
	RequestID string `json:",omitempty"`
	MessageID string `json:",omitempty"`
}

// derivation presents the trace in the protocol's handoff form.
func (t *queueTrace) derivation() *p.QueueDerivation {
	if t == nil {
		return nil
	}
	return &p.QueueDerivation{Origin: t.Origin, OriginBase: t.OriginBase, Synth: t.Synth, SynthBase: t.SynthBase}
}

func decisionRef(id string) string { return "refs/clickvibe/decisions/" + hash(id) }
func readDecision(ctx context.Context, pr p.Project, id string) (decision, error) {
	var d decision
	rev, e := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", decisionRef(id))
	if e != nil || rev == "" {
		return d, e
	}
	content, e := git(ctx, pr.Path, nil, "cat-file", "blob", rev)
	if e != nil {
		return d, e
	}
	if e = json.Unmarshal([]byte(content), &d); e != nil {
		return d, fmt.Errorf("decode project decision: %w", e)
	}
	// A persisted wait left over from before the entry/platform-verify empty
	// probe was retired (#1187) must not survive a restart as a permanent
	// block: the retired requirement and its combination's platform
	// preference are neutralized on restore, keeping the schedule, count,
	// candidate and every other gate exactly as saved.
	if d.Wait != nil && d.Wait.Capability.IsLegacyPlatformVerify() {
		neutralizeLegacyCapabilityWait(d.Wait)
		d.Detail = stripLegacyCapabilitySummary(d.Detail)
	}
	d.revision = rev
	return d, nil
}
func (d *decision) save(ctx context.Context, pr p.Project, id string) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	rev, err := git(ctx, pr.Path, data, "hash-object", "-w", "--stdin")
	if err != nil {
		return err
	}
	if _, err = git(ctx, pr.Path, nil, "update-ref", decisionRef(id), rev, d.revision); err != nil {
		return err
	}
	d.revision = rev
	return nil
}

var errBlocked = errors.New("waiting for dependency")

// blockedErr carries the raw dependency references an errBlocked failure
// waited on, so the structured waiting_for projection passes the real
// blocked source through instead of parsing the rendered detail text.
type blockedErr struct {
	err  error
	refs []string
}

func (e *blockedErr) Error() string { return e.err.Error() }
func (e *blockedErr) Unwrap() error { return e.err }

// errBlockedRefs renders the dependency wait exactly as before while
// keeping the waited-on references structured for the item projection.
func errBlockedRefs(refs ...string) error {
	return &blockedErr{err: fmt.Errorf("%w: %s", errBlocked, strings.Join(refs, ", ")), refs: refs}
}

var dep = regexp.MustCompile(`(?im)^[ \t]*(?:depends-on|dependencies):[ \t]*(.*)$`)
var depID = regexp.MustCompile(`(?:([\w./-]+))?#([\w.-]+)`)

func dependencies(i p.Issue) []string {
	result := append([]string{}, i.Dependencies...)
	for _, m := range dep.FindAllStringSubmatch(i.Body, -1) {
		for _, match := range depID.FindAllStringSubmatch(m[1], -1) {
			result = append(result, match[1]+"#"+match[2])
		}
	}
	return result
}
func admits(pr p.Project, i p.Issue) bool {
	if i.Closed {
		return false
	}
	if pr.TrialIssueID != "" && i.ID != pr.TrialIssueID {
		return false
	}
	// The single confirmed trial (#1028) scopes admission to exactly that
	// issue: while a trial ID is configured, every other open issue — fresh
	// or historical — stays out, on claim scan, dispatch, lease recovery,
	// eligibility and display alike, before and after the trial closes,
	// goes missing, reopens or the server restarts. Only removing the
	// trial from the configuration widens the pool. The trial itself still
	// answers to the label, exclusion and dependency rules below its gate.
	return exclusionLabel(i) == "" && (pr.RequiredLabel == "" || hasRequiredLabel(pr, i))
}

// exclusionLabel names the first label that keeps an issue out of the
// claim pool, or "" when none applies.
func exclusionLabel(i p.Issue) string {
	for _, v := range i.Labels {
		switch strings.ToLower(v) {
		case "clickvibe:ignore", "clickvibe:ignored", "draft", "question", "wontfix":
			return v
		}
	}
	return ""
}

func hasRequiredLabel(pr p.Project, i p.Issue) bool {
	for _, v := range i.Labels {
		if strings.EqualFold(v, pr.RequiredLabel) {
			return true
		}
	}
	return false
}

// stalledStatus says whether a card status is one of the hold states a
// list reason line covers; queue and the active states never carry one.
func stalledStatus(status string) bool {
	switch status {
	case "blocked", "paused", "approval", "needs_input":
		return true
	}
	return false
}

// stallDetail derives the list card's one-line stall reason for hold
// states recorded without an explicit detail, so an empty card never
// reads as a broken page. It reads only admission and hold facts; any
// dynamic part (labels) passes through Diagnostic's redaction and
// bound, matching every other user-facing diagnostic.
func stallDetail(pr p.Project, i p.Issue, status string) string {
	switch status {
	case "blocked":
		if pr.TrialIssueID != "" && i.ID != pr.TrialIssueID {
			return p.Diagnostic("项目已确认试单，仅处理指定工单，暂不领取")
		}
		if v := exclusionLabel(i); v != "" {
			return p.Diagnostic("带排除标签 " + v + "，暂不领取")
		}
		if pr.RequiredLabel != "" && !hasRequiredLabel(pr, i) {
			return p.Diagnostic("缺少所需标签 " + pr.RequiredLabel + "，暂不领取")
		}
		return "等待依赖或项目条件满足，暂不领取"
	case "approval":
		return "等待批准合并 PR"
	case "needs_input":
		return "等待你答复，请打开工单处理"
	case "paused":
		return "已暂停，等待人工恢复"
	}
	return ""
}
func (s *Server) eligible(ctx context.Context, pr p.Project, i p.Issue) error {
	if !admits(pr, i) {
		return errors.New("not admitted by project rules")
	}
	if err := s.checkBlockers(ctx, pr, i); err != nil {
		return err
	}
	return s.checkDependencies(ctx, pr, dependencies(i), nil)
}

func (s *Server) checkBlockers(ctx context.Context, pr p.Project, i p.Issue) error {
	refs, err := s.openBlockers(ctx, pr, i)
	if err != nil {
		return err
	}
	if len(refs) > 0 {
		return errBlockedRefs(refs...)
	}
	return nil
}

func (s *Server) openBlockers(ctx context.Context, pr p.Project, i p.Issue) ([]string, error) {
	if native, ok := s.hosts[pr.Name].(interface {
		Blockers(context.Context, string) ([]string, error)
	}); ok && i.OpenBlockers == nil {
		refs, err := native.Blockers(ctx, i.ID)
		if err != nil {
			return nil, fmt.Errorf("native blockers: %w", err)
		}
		return refs, nil
	}
	return i.OpenBlockers, nil
}

func (s *Server) resolveDependency(pr p.Project, ref string) (name, id string) {
	key, id, ok := strings.Cut(ref, "#")
	if !ok {
		key, id = "", ref
	}
	name = pr.Name
	if key != "" && !strings.EqualFold(key, pr.Repo) && key != pr.Name {
		name = key
		for _, other := range s.projects {
			if strings.EqualFold(other.Repo, key) || other.Name == key {
				name = other.Name
				break
			}
		}
	}
	return name, id
}

// itemBlockedBy returns the deduplicated dependency references known for i,
// combining native open blockers and declared dependencies, each normalized
// to "<project>#<id>" when its repository matches a configured project.
func (s *Server) itemBlockedBy(project string, i p.Issue) []string {
	pr, ok := s.projects[project]
	if !ok {
		pr = p.Project{Name: project}
	}
	raw := make([]string, 0, len(i.OpenBlockers)+len(i.Dependencies))
	raw = append(raw, i.OpenBlockers...)
	raw = append(raw, dependencies(i)...)
	return s.normRefs(pr, raw, i.ID)
}

// normRefs normalizes raw dependency references to "<project>#<id>" when
// the repository matches a configured project, deduplicates, and drops
// empty references and the issue's own self-reference (self != "").
func (s *Server) normRefs(pr p.Project, raw []string, self string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, ref := range raw {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		name, id := s.resolveDependency(pr, ref)
		if id == "" || (self != "" && name == pr.Name && id == self) {
			continue
		}
		norm := name + "#" + id
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *Server) checkDependencies(ctx context.Context, pr p.Project, refs []string, open map[string]bool) error {
	type target struct{ name, id, ref string }
	targets := make([]target, 0, len(refs))
	for _, ref := range refs {
		name, id := s.resolveDependency(pr, ref)
		if name == pr.Name && open[id] {
			return errBlockedRefs(ref)
		}
		targets = append(targets, target{name, id, ref})
	}
	for _, dep := range targets {
		h := s.hosts[dep.name]
		if h == nil {
			return fmt.Errorf("dependency project not available: %s", dep.name)
		}
		issue, err := h.Get(ctx, dep.id)
		if err != nil {
			return fmt.Errorf("dependency %s: %w", dep.ref, err)
		}
		if !issue.Closed {
			if open != nil && dep.name == pr.Name {
				open[dep.id] = true
			}
			return errBlockedRefs(dep.ref)
		}
	}
	return nil
}

// approvalRequirement judges whether the change from base to head falls
// under a human-approval gate — the globally manual project rule, a
// protected target branch, or a changed protected path. branchWide is true
// when the gate covers the whole change (global manual or protected target
// branch) rather than only the protected paths, so approval inheritance must
// compare the whole tree delta there. Malformed protected patterns and
// unreadable diffs are returned to the caller, never swallowed.
func approvalRequirement(ctx context.Context, pr p.Project, base, head string) (needs, branchWide bool, err error) {
	if wide, err := branchApprovalRequirement(pr); wide || err != nil {
		return true, wide, err
	}
	if len(pr.ProtectedPaths) == 0 {
		return false, false, nil
	}
	if e := validateProtectedPaths(pr); e != nil {
		return true, false, e
	}
	paths, e := git(ctx, pr.Path, nil, "diff", "--no-renames", "--name-only", "-z", base, head, "--")
	if e != nil {
		return true, false, e
	}
	for _, name := range strings.Split(paths, "\x00") {
		if hit, e := protectedPathHit(pr, name); e != nil || hit {
			return true, false, e
		}
	}
	return false, false, nil
}

func branchApprovalRequirement(pr p.Project) (bool, error) {
	if pr.Manual {
		return true, nil
	}
	for _, v := range pr.ProtectedBranches {
		if _, e := path.Match(v, ""); e != nil {
			return true, e
		}
	}
	for _, v := range pr.ProtectedBranches {
		if ok, _ := path.Match(v, pr.Base); ok {
			return true, nil
		}
	}
	return false, nil
}

// validateProtectedPaths rejects malformed protected-path patterns before
// any comparison can swallow them as a non-match.
func validateProtectedPaths(pr p.Project) error {
	for _, v := range pr.ProtectedPaths {
		if _, e := path.Match(v, ""); e != nil {
			return e
		}
	}
	return nil
}

// protectedPathHit reports whether one changed path hits a protected-path
// pattern; a malformed pattern counts as a hit with its error.
func protectedPathHit(pr p.Project, name string) (bool, error) {
	for _, v := range pr.ProtectedPaths {
		prefix := strings.TrimSuffix(strings.TrimSuffix(v, "/**"), "/")
		if ok, e := path.Match(v, name); e != nil || ok || strings.HasPrefix(name, prefix+"/") || name == prefix {
			return true, e
		}
	}
	return false, nil
}
func verify(ctx context.Context, pr p.Project, head, base string) error {
	for _, sha := range []string{head, base} {
		if !validCandidateRevision(sha) {
			return errors.New("invalid candidate revision")
		}
	}
	if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", base, head); err != nil {
		return fmt.Errorf("candidate base: %w", err)
	}
	if head == base {
		return errors.New("candidate has no new commits")
	}
	return nil
}

func validCandidateRevision(sha string) bool {
	b, err := hex.DecodeString(sha)
	return err == nil && (len(b) == 20 || len(b) == 32)
}

func verifyObject(ctx context.Context, dir, sha string) error {
	if b, e := hex.DecodeString(sha); e != nil || (len(b) != 20 && len(b) != 32) {
		return errors.New("invalid commit revision")
	}
	_, e := git(ctx, dir, nil, "cat-file", "-e", sha+"^{commit}")
	return e
}
