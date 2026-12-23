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
	"path/filepath"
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
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		err = fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return p.Diagnostic(err.Error())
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
	// Rounds is the issue's formal review history, oldest first: every
	// conclusion recorded while a run was live plus every delivered round's
	// review. Each entry binds its program-assigned round, reviewer identity,
	// guidance version and the exact versions it judged. It informs
	// independent judgment and finding tracking across claims; it never
	// authorizes anything, so an interrupted or expired execution cannot
	// turn history into an approval.
	Rounds []p.Review `json:"rounds,omitempty"`
	// Proposal is the open body correction awaiting the original proposer's
	// explicit decision. See body.go for the state machine.
	Proposal *proposal `json:"proposal,omitempty"`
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
	// Manual records that this delivery required a human approval by
	// project rule or protected path. A queue-synthesized head never
	// inherits the approval of the old candidate when this is set.
	Manual bool `json:",omitempty"`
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
	refs := i.OpenBlockers
	if native, ok := s.hosts[pr.Name].(interface {
		Blockers(context.Context, string) ([]string, error)
	}); ok && refs == nil {
		var err error
		refs, err = native.Blockers(ctx, i.ID)
		if err != nil {
			return fmt.Errorf("native blockers: %w", err)
		}
	}
	if len(refs) > 0 {
		return fmt.Errorf("%w: %s", errBlocked, strings.Join(refs, ", "))
	}
	return nil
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
		if id == "" || (name == pr.Name && id == i.ID) {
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
			return fmt.Errorf("%w: %s", errBlocked, ref)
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
			return fmt.Errorf("%w: %s", errBlocked, dep.ref)
		}
	}
	return nil
}

func protected(ctx context.Context, pr p.Project, base, head string) (bool, error) {
	if pr.Manual {
		return true, nil
	}
	for _, v := range pr.ProtectedBranches {
		if ok, e := filepath.Match(v, pr.Base); e != nil || ok {
			return ok, e
		}
	}
	if len(pr.ProtectedPaths) == 0 {
		return false, nil
	}
	paths, e := git(ctx, pr.Path, nil, "diff", "--no-renames", "--name-only", "-z", base, head, "--")
	if e != nil {
		return false, e
	}
	for _, name := range strings.Split(paths, "\x00") {
		for _, v := range pr.ProtectedPaths {
			prefix := strings.TrimSuffix(strings.TrimSuffix(v, "/**"), "/")
			if ok, e := filepath.Match(v, name); e != nil || ok || strings.HasPrefix(name, prefix+"/") || name == prefix {
				return true, e
			}
		}
	}
	return false, nil
}
func verify(ctx context.Context, pr p.Project, head, base string) error {
	for _, sha := range []string{head, base} {
		if b, e := hex.DecodeString(sha); e != nil || (len(b) != 20 && len(b) != 32) {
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

func verifyObject(ctx context.Context, dir, sha string) error {
	if b, e := hex.DecodeString(sha); e != nil || (len(b) != 20 && len(b) != 32) {
		return errors.New("invalid commit revision")
	}
	_, e := git(ctx, dir, nil, "cat-file", "-e", sha+"^{commit}")
	return e
}
