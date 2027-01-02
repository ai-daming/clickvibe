// Package protocol contains the small contract shared by the project server,
// its intake channels and a replaceable execution team. All IDs are opaque.
package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Artifact retention sentinels shared by the Server's pin action and the
// console/connector mapping: an expired artifact is gone and a damaged
// archive is a distinct failure — each answers with its own status.
var (
	ErrArtifactGone    = errors.New("artifact expired")
	ErrArtifactCorrupt = errors.New("工单归档损坏")
)

// FeedbackDigest identifies the feedback content a result acknowledged.
func FeedbackDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ErrBaseChanged is returned only when the host detected a moved target
// before attempting the write. Never use it for an ambiguous write.
var ErrBaseChanged = errors.New("target branch advanced")

// ErrIssueUnavailable reports that a sink cannot serve the platform's
// current issue state — a server older than the issue endpoint during a
// rolling upgrade. The Team then relies on delivery-time verification.
var ErrIssueUnavailable = errors.New("issue state unavailable")

// Digest identifies the exact version of an issue: its ID, title and body.
// The Server binds claims, recorded plans, reviews and proposals to it, and
// the Team compares it against the platform's current state.
func Digest(i Issue) string {
	sum := sha256.Sum256([]byte(i.ID + "\x00" + i.Title + "\x00" + i.Body))
	return hex.EncodeToString(sum[:])
}

// A profile is optional. Team-local names alone never establish a shared identity.
type Profile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// A Specialist is a Runner-side professional definition for one of the
// three actual roles, bound per role via Models.Bindings: what members of
// that role are good at, their own guidance, model command, skill files and
// an optional narrowing of the team tools they may call. Definitions never
// grant permissions beyond the member's actual role — the role set is the
// ceiling, and the effective capability is the intersection of declared and
// role tools. The same definition may serve several roles.
type Specialist struct {
	ID          string   `json:"id"`
	Name        string   `json:"name,omitempty"`
	Description string   `json:"description,omitempty"`
	Prompt      string   `json:"prompt,omitempty"`
	Model       []string `json:"model,omitempty"`  // argv; empty keeps the role's configured command
	Skills      []string `json:"skills,omitempty"` // paths of trusted skill files; contents load at Team start
	Tools       []string `json:"tools,omitempty"`  // team tool allowlist; empty keeps the role's set
	// Role is the unified identity's declared permission scope, set only
	// for definitions that come from a frozen identity snapshot (#1086).
	// Empty keeps the legacy Runner-local behaviour: any definition may be
	// staffed into any role (the role's own tool ceiling still applies).
	// A declared role restricts staffing to that role only — a frozen
	// reviewer identity can never run as a worker, and vice versa.
	Role string `json:"role,omitempty"`
}

// reservedIDs name built-in participants. They are never valid identifiers
// for members or definitions, so no configuration can impersonate them.
var reservedIDs = map[string]bool{"lead": true, "review": true, "reviewer": true, "team": true, "system": true, "all": true}

// ValidID reports whether id is a safe opaque identifier: 1–64 characters of
// [A-Za-z0-9._-], never "." or "..", never a reserved participant name.
func ValidID(id string) bool {
	if id == "" || len(id) > 64 || id == "." || id == ".." || reservedIDs[id] {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// ValidToolName reports whether name is a well-formed team tool name.
func ValidToolName(name string) bool {
	if !strings.HasPrefix(name, "cv_") || len(name) < 4 {
		return false
	}
	for _, r := range name[3:] {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// bindingRoles are the actual team roles a definition can be bound to.
var bindingRoles = map[string]bool{"lead": true, "worker": true, "reviewer": true}

// ValidateSpecialists checks the structural safety of professional
// definitions and role bindings: unique safe IDs, non-empty model arguments
// and skill paths, well-formed tool names, and binding keys that name an
// actual role with references that resolve. Checks against a role's tool
// ceiling happen where the Team binds definitions, never here.
func (m Models) ValidateSpecialists() error {
	seen := map[string]bool{}
	for i := range m.Specialists {
		s := &m.Specialists[i]
		switch {
		case !ValidID(s.ID):
			return fmt.Errorf("specialist %d: invalid id %q", i, s.ID)
		case seen[s.ID]:
			return fmt.Errorf("specialist id %q is defined more than once", s.ID)
		}
		seen[s.ID] = true
		for _, a := range s.Model {
			if a == "" {
				return fmt.Errorf("specialist %q: empty model command argument", s.ID)
			}
		}
		for _, path := range s.Skills {
			if path == "" {
				return fmt.Errorf("specialist %q: empty skill file path", s.ID)
			}
		}
		for _, name := range s.Tools {
			if !ValidToolName(name) {
				return fmt.Errorf("specialist %q: invalid tool name %q", s.ID, name)
			}
		}
	}
	roles := make([]string, 0, len(m.Bindings))
	for role := range m.Bindings {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		id := m.Bindings[role]
		if id == "" {
			continue // an empty binding keeps the role default
		}
		if !bindingRoles[role] {
			return fmt.Errorf("binding %q: unknown role", role)
		}
		if !seen[id] {
			return fmt.Errorf("binding %q: references undefined specialist %q", role, id)
		}
	}
	return nil
}

// Command returns the argv one role runs with: the bound specialist's own
// model command when it carries one, otherwise the role's configured
// command. Runner validation and Team.Run resolve every role through this
// one source, so a definition's model replaces the empty role default and
// a definition without one keeps it.
func (m Models) Command(role string) []string {
	if id := m.Bindings[role]; id != "" {
		for i := range m.Specialists {
			if m.Specialists[i].ID == id && len(m.Specialists[i].Model) > 0 {
				return m.Specialists[i].Model
			}
		}
	}
	switch role {
	case "lead":
		return m.Lead
	case "worker":
		return m.Worker
	case "reviewer":
		return m.Reviewer
	}
	return nil
}

type Project struct {
	WorkerProfiles map[string]Profile `json:"worker_profiles,omitempty"`
	Name           string             `json:"name"`
	Kind           string             `json:"kind"`           // local or github
	Path           string             `json:"path,omitempty"` // Server checkout, omitted from execution jobs
	Repo           string             `json:"repo,omitempty"` // GitHub owner/name
	Base           string             `json:"base"`
	Checks         [][]string         `json:"checks"`                   // argv, run on the candidate
	AllNewIssues   bool               `json:"all_new_issues,omitempty"` // GitHub: accept issues created after enrollment without a label
	// TrialIssueID (#1028) is the one existing issue the import explicitly
	// verified and confirmed; it alone may predate the enrollment boundary.
	// It is published with the project entry's atomic scope, is never
	// cleared or widened at runtime, and never sets the manual rule.
	TrialIssueID      string   `json:"trial_issue_id,omitempty"`
	RequiredLabel     string   `json:"required_label,omitempty"`
	Manual            bool     `json:"manual,omitempty"`
	ProtectedPaths    []string `json:"protected_paths,omitempty"`
	ProtectedBranches []string `json:"protected_branches,omitempty"`
	RequireSpec       bool     `json:"require_spec,omitempty"`
	// Guardrails overrides the job-level unattended-run hard-stop
	// thresholds for this project; nil keeps the node-level configuration
	// and the safe defaults. A pointer keeps the projection (and the lease
	// policy hash) unchanged for configurations that never set it.
	Guardrails *Guardrails `json:"guardrails,omitempty"`

	CheckEvidence map[int]CheckEvidenceConfig `json:"check_evidence,omitempty"` // per-check project reports, indexed by checks position

	// Services declares the task-scoped container services a check opts
	// into with the ServiceCheckMarker head; see project_services.go.
	Services map[string]Service `json:"services,omitempty"`
}

// IssuePager lets remote hosts stream oldest-first open issues. Prior IDs
// are explicitly handed-over older issues, in creation order. The caller
// verifies creation times because hosts may only filter by update time.
type IssuePager interface {
	OpenIssues(ctx context.Context, since time.Time, prior []string) iter.Seq2[[]Issue, error]
}

type Issue struct {
	CreatedAt time.Time `json:"created_at,omitzero"`
	// nil means unknown. An empty non-nil list confirms no open blockers.
	OpenBlockers []string `json:"-"`
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Body         string   `json:"body"`
	URL          string   `json:"url,omitempty"`
	Closed       bool     `json:"closed,omitempty"`
	// Cancelled reports a cancellation the source host records on the
	// issue itself (#843), such as a GitSocial issue in its native
	// canceled state. Hosts without a native cancel state leave it false;
	// history then reads a cancellation from the local decision records.
	Cancelled    bool     `json:"cancelled,omitempty"`
	Labels       []string `json:"labels,omitempty"`
	Dependencies []string `json:"dependencies,omitempty"`
}
type PR struct {
	ID     string `json:"id"`
	URL    string `json:"url,omitempty"`
	Branch string `json:"branch"`
	Head   string `json:"head"`
	Base   string `json:"base"` // SHA
	// BaseBranch is the target branch the platform itself records for this
	// PR — not a value derived from the project configuration. A resume
	// verification needs the platform's own word on where the PR merged;
	// hosts that cannot observe it leave it empty.
	BaseBranch string `json:"baseBranch,omitempty"`
	// MergeCommit is the commit the platform created when it merged this
	// PR, read back from the platform's own record — distinct from both
	// the PR head and the base. Empty while the platform has not merged
	// the PR or does not report the commit.
	MergeCommit string `json:"mergeCommit,omitempty"`
	Merged      bool   `json:"merged"`
	Closed      bool   `json:"closed"`

	// CIRecheck applies only to this read. The Server derives it from the
	// candidate's existing poll or approval, never from a remote PR.
	CIRecheck bool `json:"-"`
}

// Proposal is the Lead's proposed correction of an Issue body, bound to the
// issue digest it was written against. The body only changes after the
// original proposer explicitly accepts it through a channel's confirmation
// entry; no words in comments or chat can confirm it. ID is the proposal's
// own version token: a proposal replaced on the same issue version gets a
// new one, so an entry bound to an older proposal can never act on the
// replacement.
type Proposal struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Reason string `json:"reason,omitempty"`
	Digest string `json:"digest"`       // issue digest the proposal is bound to
	ID     string `json:"id,omitempty"` // proposal version token, set by the Server
	// QuestionID is the ask request the Lead will post with this proposal.
	// A newer Lead sends it with Propose so an early rejection can bind its
	// record before the ask exists; older callers omit it and the Server
	// links the ask when it is posted.
	QuestionID string `json:"question_id,omitempty"`
}

// Restricted claims use distinct execution paths. An older Server ignores
// query parameters but rejects unknown paths before creating a lease.
const (
	ClaimAny   = "claim"
	ClaimQueue = "claim/queue"
	ClaimWork  = "claim/work"
)

// ExecVerifyPath is the read-only execution-surface verification probe
// (#1026): a GET under /api/v1/exec/ answered with the execution token only.
// It authorizes no claim, registration or write; the answer carries counts
// so a joining Runner can confirm reachability, identity and authorization
// scope without side effects.
const ExecVerifyPath = "verify"

// VerifyAccess is the bounded, secret-free answer of ExecVerifyPath. Issues
// is nil when the Server cannot count them right now, so a missing count
// stays unknown instead of reading as zero.
type VerifyAccess struct {
	Projects int  `json:"projects"`
	Issues   *int `json:"issues"`
}

type Job struct {
	NativeCheck string   `json:"native_check,omitempty"` // Previous Team request, never verification or permission.
	Platforms   []string `json:"platforms,omitempty"`    // Observed execution platforms, never proof of access.

	PriorPR PR      `json:"prior_pr"` // read at claim, independent of the local candidate branch
	Claim   string  `json:"claim"`
	Project Project `json:"project"`
	Issue   Issue   `json:"issue"`
	Branch  string  `json:"branch"`         // stable local submission branch
	Base    string  `json:"base"`           // SHA
	Head    string  `json:"head,omitempty"` // last saved SHA, may be empty
	Digest  string  `json:"digest"`
	// Spec is the implementation plan recorded for the issue version Digest
	// identifies. SpecDigest is the issue digest the plan was recorded
	// against; a mismatch means the plan predates the current body and is
	// handed over as superseded context only. A missing digest is never
	// applicable either: only an exact match counts.
	Spec       string `json:"spec,omitempty"`
	SpecDigest string `json:"spec_digest,omitempty"`
	// Handoff is the previous delivery round's verifiable context for this
	// issue, kept across claims: the round's issue version, candidate,
	// baseline, review conclusion and evidence. Lead and Reviewer read it to
	// judge what a change invalidated and what still applies; Workers only
	// receive their own assignment materials. A handoff never revives an
	// expired approval.
	Handoff *Handoff `json:"handoff,omitempty"`
	// ProgressFormat acknowledges the claim's progress capability on ordinary
	// jobs. Empty selects the legacy contract. "v2" with nil Progress means
	// the Server checked and found no saved progress. Queue jobs leave it empty.
	ProgressFormat string `json:"progress_format,omitempty"`
	// Progress is the optional saved development-progress summary. It locates
	// the exact Git object to fetch and carries no review or approval.
	Progress *JobProgress `json:"progress,omitempty"`
	// WorkerProgress supplies collaboration facts for Worker sources in the
	// exact v2 snapshot identified by Progress.Version.
	WorkerProgress []WorkerProgressSummary `json:"worker_progress,omitempty"`
	// Queue turns this claim into the merge queue's mechanical
	// re-verification of one reviewed candidate: integrate the exact
	// candidate onto the current target tip and re-run the project checks
	// in the Runner's isolated checkout. No model runs and no approval is
	// implied; the Server keeps gating the synthesized candidate.
	Queue *QueueVerify `json:"queue_verify,omitempty"`
	// Rounds is the issue's formal review history the Server already holds,
	// oldest first: every recorded conclusion with its round number,
	// reviewer identity, guidance version, scope, findings and evidence. It
	// lets a changed or re-formed team restore what previous reviewers
	// found, on what basis, and what is still unresolved.
	Rounds []Review `json:"rounds,omitempty"`
	// ResumeEvidence is the verified delivery evidence for the standing
	// approval of this exact job. Empty means ordinary Team execution.
	ResumeEvidence string `json:"resume_evidence,omitempty"`
	// Recovery names a formal approval the Server could verify against its
	// persisted review record whose delivery evidence is incomplete
	// (#820): the team reuses that approval and produces only what
	// Recovery.Missing names. Unverified approvals leave it unset and take
	// ordinary execution; complete ready receipts keep travelling in
	// ResumeEvidence.
	Recovery *DeliveryRecovery `json:"recovery,omitempty"`
	// ArchivedArtifacts previews shared publications separately from Git progress.
	ArchivedArtifacts *ArchivedArtifactRecovery `json:"archived_artifacts,omitempty"`
	// ResumeUnavailableReason is a short, safe Server explanation of why
	// this claim did not use archived delivery recovery. It is display-only
	// and must never affect recovery or delivery decisions. Empty means no
	// explanation was supplied, including by older Servers.
	ResumeUnavailableReason string `json:"resume_unavailable_reason,omitempty"`
	// IdentitySnapshot is the optional frozen set of effective identities
	// the Server resolved at claim time (#1086): enabled identities only,
	// layer 2 already expanded, concrete model selection and the narrowed
	// tool whitelist per identity, sealed with a content digest. A Team in
	// flight consumes exactly this snapshot; absent (an old Server), the
	// Runner falls back to its local specialists and Skills paths.
	IdentitySnapshot *IdentitySnapshot `json:"identity_snapshot,omitempty"`
	Feedback         string            `json:"-"` // In-process rendering only. A Team reads the Issue before its first turn.
	// ToolchainDirs is the Runner-owned immutable snapshot of the effective
	// development-tool directories (#1198 wave 1), filled at dispatch time
	// from the Runner's own path configuration. Servers never send it and
	// never read it; it crosses the Runner→team process boundary with the
	// job so the Team reads the latest revision at execution time.
	ToolchainDirs *ToolchainDirs `json:"toolchain_dirs,omitempty"`
	// FeedbackHuman is the claim-time digest of the thread's human feedback,
	// persisted with the lease so a failed round can tell its own progress
	// conversation apart from late user feedback after a restart. It is a
	// digest, never the raw transcript — the full Feedback stays the Team's
	// to read. Ready and wait results keep comparing the full transcript.
	FeedbackHuman string `json:"feedback_human,omitempty"`
	Board         bool   `json:"board"`
	LocalRepo     string `json:"-"` // Runner-only repository for this claim.
	BranchMissing bool   `json:"-"` // Server-only: Head came from a PR with no local task ref.
}

// Handoff carries one finished delivery round's facts to the next claim.
// It is context for independent judgment, never an authorization.
type Handoff struct {
	Reason string `json:"reason,omitempty"` // why the round returned to the Lead
	Digest string `json:"digest,omitempty"` // issue version the round was reviewed against
	Title  string `json:"title,omitempty"`  // issue title of that version
	Body   string `json:"body,omitempty"`   // issue body of that version
	Head   string `json:"head,omitempty"`   // delivered candidate
	Base   string `json:"base,omitempty"`   // target baseline it was built on
	// PR is the hosted pull-request reference the round published — the
	// retained receipt of the original PR. A resume that finds the prior
	// PR already merged reads back this exact number, so a later PR opened
	// or moved onto the same branch can never stand in for the reviewed
	// round (#992). Legacy handoffs recorded before the field existed read
	// as empty and bind through the issue's audited publish history only.
	Merged   bool   `json:"merged,omitempty"`   // whether that candidate was already merged
	PR       string `json:"pr,omitempty"`       // hosted PR reference the round published
	Decision string `json:"decision,omitempty"` // independent review decision
	Message  string `json:"message,omitempty"`  // reviewer conclusion
	Evidence string `json:"evidence,omitempty"` // verified facts of the round
	Summary  string `json:"summary,omitempty"`  // delivery summary
	// Queue documents a merge queue's mechanical derivation when the
	// round's verified facts were produced by one: the reviewed candidate
	// and baseline the round stands on, and the synthesized candidate and
	// baseline the checks actually re-ran on. It keeps the machine evidence
	// from masquerading as facts of the reviewed commit — and never
	// authorizes anything.
	Queue *QueueDerivation `json:"queue,omitempty"`
	// CI is the structured, secret-redacted hosted-CI failure diagnosis of
	// the exact candidate whose checks failed. It tells the next Lead which
	// required jobs failed and what their bounded root-cause tails show; it
	// is machine evidence bound to CI.Head and never an authorization.
	CI *CIDiagnosis `json:"ci,omitempty"`
}

// CISource names the reviewed candidate the handoff's pending hosted-CI
// failure is about. The diagnosis itself is bound to the exact candidate
// the failed checks ran on — the synthesized head of the handoff's own
// queue derivation when a merge queue produced it — and the reviewed
// origin that derivation stands on is the same failing change. A
// diagnosis of another candidate, or of a synthesized head with no
// recorded derivation, stays bound to its own head only.
func (h *Handoff) CISource() string {
	if h == nil || h.CI == nil || h.CI.Head == "" {
		return ""
	}
	if q := h.Queue; q != nil && h.CI.Head == q.Synth && q.Origin != "" {
		return q.Origin
	}
	return h.CI.Head
}

// BindsCI reports whether the handoff's pending hosted-CI failure is
// bound to candidate cand: the diagnosis names cand directly, or it names
// the synthesized candidate of the handoff's own queue derivation whose
// reviewed origin is cand (#988). A failure bound to another candidate
// never binds this one, so an unrelated recovery or receipt stays free to
// resume.
func (h *Handoff) BindsCI(cand string) bool {
	if h == nil || h.CI == nil || h.CI.Head == "" || cand == "" {
		return false
	}
	if h.CI.Head == cand {
		return true
	}
	return h.CISource() == cand
}

// CIDiagnosis is the platform-neutral shape of a hosted-CI failure
// diagnosis. Head is the exact candidate the failed checks ran on — a
// diagnosis naming another head is stale evidence, never presented.
// Note carries a bounded, redacted fetch limitation when the evidence is
// incomplete, so a diagnosis without logs still names what is known.
type CIDiagnosis struct {
	Head   string      `json:"head"`
	Failed []CIFailure `json:"failed,omitempty"`
	Note   string      `json:"note,omitempty"`
}

// CIFailure names one failed required check with what is known about it.
// Cause is the platform-neutral known reason; Log is the bounded,
// secret-redacted tail of the failure evidence, empty when it could not
// be fetched.
type CIFailure struct {
	Job   string `json:"job"`
	Cause string `json:"cause,omitempty"`
	Log   string `json:"log,omitempty"`
	// URL is the run link the platform's own rollup pinned for this judged
	// failure; it is empty when the platform pinned nothing or pinned
	// several runs ambiguously — an absent link is never guessed.
	URL string `json:"url,omitempty"`
}

// CIDiagnoser is implemented by hosts that can diagnose a hosted-CI
// failure on one exact candidate. It is a read-only capability: every
// call only reads remote state under a bounded timeout, and a failed
// fetch returns a diagnosis that keeps what is already known instead of
// blocking the caller. Hosts without hosted CI do not implement it.
type CIDiagnoser interface {
	CIDiag(ctx context.Context, pr PR) (CIDiagnosis, error)
}

// CIVerdict is implemented by hosts whose merge gate reads hosted checks:
// a read-only verdict of one exact candidate before any approval or merge
// write. It returns nil when all reported checks pass, or the same
// typed verdict the merge gate returns — pending while checks are still
// running or unreported, failed on explicit failure, interrupted on cancellation or timeout. It never
// issues a merge; hosts without a hosted merge gate do not implement it.
type CIVerdict interface {
	CIVerdict(ctx context.Context, pr PR) error
}

// QueueDerivation names one merge-queue synthesis: the reviewed origin
// candidate the round was judged on and the synthesized candidate the
// checks re-ran on, each with its exact baseline.
type QueueDerivation struct {
	Origin     string `json:"origin"`
	OriginBase string `json:"origin_base"`
	Synth      string `json:"synth"`
	SynthBase  string `json:"synth_base"`
}

// QueueVerify is the merge queue's re-verification directive. Review is
// the recorded approving round the synthesized candidate stands on: the
// Runner echoes it back untouched — rewriting its Head or Base to the
// synthesized candidate is a forgery of the reviewer's judgment and is
// refused. CandidateBase is the exact baseline the carried candidate was
// verified or synthesized on, and Base is the target tip read at dispatch:
// the patch identity — CandidateBase→Head must equal Base→synthesized — is
// what proves the synthesis introduces nothing beyond the reviewed patch.
// If the target moved while the checks ran, the result is stale and the
// queue re-dispatches instead of merging. The Runner imports the
// synthesized commit as objects only and moves no ref: the branch is
// published by the Server with one compare-and-swap after the evidence is
// verified, so an interrupted or stale job can never strand a candidate.
type QueueVerify struct {
	Review        Review `json:"review"`
	Base          string `json:"base"`
	CandidateBase string `json:"candidate_base"`
}

type Event struct {
	Profile *Profile `json:"profile,omitempty"`
	Project string   `json:"project,omitempty"`
	Issue   string   `json:"issue,omitempty"`
	ID      string   `json:"id"`   // unique per job
	Time    string   `json:"time"` // RFC3339Nano
	Agent   string   `json:"agent"`
	Role    string   `json:"role"`
	Kind    string   `json:"kind"`
	To      string   `json:"to,omitempty"`
	Text    string   `json:"text"`
	// Private is a transport-only hint on an original publish (#1194): the
	// producer sets it from known selection semantics (never content
	// inspection) and the upload turns it into the OriginalPrivateKind
	// ingress the old Servers reject before writing. It is deliberately
	// never serialized — the logged event stays an ordinary Kind=original
	// event with no visibility trace, and recovery re-derives the hint from
	// the durable pending-entry marker the transport writes from it.
	Private bool `json:"-"`
	// Collaboration facts the Team adds so a Server-side projection can
	// show who did what without parsing log wording. All are optional and
	// additive: older events leave them empty, and kinds outside the
	// recorded facts never invent them. They carry only identifiers,
	// display names, content versions and commit SHAs — never a claim key,
	// a model command, a skill body or other private configuration.
	//
	// Session groups the events of one Team run under a non-secret marker
	// derived from the run's claim (RunSession), so same-named member
	// identities of different claims stay distinguishable without exposing
	// the claim credential, and the Server can tie an archived run to the
	// active lease it came from. Delegation is
	// the member's delegation round within that run, 1-based, recorded on
	// the events a worker round produces (assign, done, failure, command,
	// artifact, adopt, stop and the worker's profile). Member is the frozen
	// professional identity a member registered with (profile events).
	// Commits lists the full commit SHAs a result delivered (done) or that
	// were merged into a candidate (adopt), and Candidate names the exact
	// candidate SHA an adoption landed in (adopt). Messages and artifacts
	// keep their existing parties and digest; nothing duplicates their
	// bodies here.
	//
	// ReviewRound is the formal round number (the decision record's Round)
	// that one reviewer conclusion event answers, set by the Team on its own
	// decision events so the Server's projection can attribute the round to
	// the member instance that concluded it — by session and member id, never
	// by name. Zero on every other event and on records from before the
	// linkage existed: the round's body always stays in the decision record,
	// and a missing linkage is shown as missing, never guessed.
	Session     string          `json:"session,omitempty"`
	Delegation  int             `json:"delegation,omitempty"`
	Member      *MemberInstance `json:"member,omitempty"`
	Commits     []string        `json:"commits,omitempty"`
	Candidate   string          `json:"candidate,omitempty"`
	ReviewRound int             `json:"review_round,omitempty"`
	// WorkerSource names the earlier delegation an assign resumes, a stop
	// withdraws, or an adopt incorporates. Session and Delegation still
	// describe the event in the acting Team. Older events omit this link.
	WorkerSource *WorkerSource `json:"worker_source,omitempty"`
	// WorkerDigest is the requirement version covered by this Worker done
	// event. Older events did not record that version.
	WorkerDigest string `json:"worker_digest,omitempty"`
	// Mentions lists the member IDs a group message (To "all") explicitly
	// at-marked. It is additive: private messages and older events leave it
	// empty, and it carries only identifiers, never message bodies.
	Mentions []string `json:"mentions,omitempty"`
	// Call, Provider, Model, Result and PR are optional structured
	// identifiers a producer may record explicitly: they let the log
	// filters select an exact call, provider, model, result or pull
	// request without parsing free text or guessing from session/profile.
	// Older records leave them empty and never match a filter asking for
	// one; a query without them still sees every old record. They are
	// authored facts (their replay fingerprint includes them) and are
	// cleared from client-posted values only where the Server owns the
	// projection, exactly like the other event facts.
	Call     string `json:"call,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Result   string `json:"result,omitempty"`
	PR       string `json:"pr,omitempty"`
	// ArchivePhase is the read-only archival phase the Server sets when
	// events are queried or displayed: "online" inside the live record
	// (also the default when the field is empty), "compressed" once the
	// issue's events live in the per-issue archive and "compacted" once
	// only durable evidence remains. It is cleared from anything a client
	// posts — a caller can never forge its own archival state — and never
	// stored with a record.
	ArchivePhase string `json:"archive_phase,omitempty"`
	// ArtifactStatus is the read-only retention state of the artifact an
	// "artifact" event points at: "online", "archived" (compressed but
	// still downloadable), "expired", "corrupt" or "missing". Set only
	// by the Server at query time, never stored, never client-authored.
	ArtifactStatus string `json:"artifact_status,omitempty"`
	// ArtifactPinned reports the explicit long-term keep marker on the
	// artifact an "artifact" event points at; false by default.
	ArtifactPinned bool `json:"artifact_pinned,omitempty"`
	// Audit carries the structured operation-audit facts of one manual or
	// channel action, recording only what the Server or an authenticated
	// channel can prove. It is additive and optional: older events leave it
	// nil and every missing value means unknown, never guessed. The Server
	// normalizes and redacts it before storing and never accepts it from an
	// untrusted claim event.
	Audit *Audit `json:"audit,omitempty"`
}

// Audit is the optional structured audit payload on an Event. Project,
// Issue, ID, Time, Candidate, ReviewRound and the body fields stay on their
// existing Event fields; this payload carries only the entry/source, the
// recognized actor, request/message correlation, the seen version token
// when it is not the candidate, and the bounded outcome facts. It exists
// for manual actions (Web/Feishu), channel receipts and delivery attempts.
type Audit struct {
	Source    string `json:"source,omitempty"`     // entry/source channel: web, feishu, server, github, gitsocial
	Entry     string `json:"entry,omitempty"`      // precise entry/step (e.g. web_actions, feishu_card, card_patch)
	Actor     string `json:"actor,omitempty"`      // recognized account/subject; empty means unknown
	RequestID string `json:"request_id,omitempty"` // request/callback correlation id
	MessageID string `json:"message_id,omitempty"` // platform message id or receipt id
	Version   string `json:"version,omitempty"`    // seen version token not already carried by Event.Candidate
	Outcome   string `json:"outcome,omitempty"`    // accepted, rejected, ignored, routed, sent, failed, unknown, ...
	Reason    string `json:"reason,omitempty"`     // bounded, redacted rejection/failure reason or stage
	Effect    string `json:"effect,omitempty"`     // bounded, redacted actual result, receipt or next check
	// CI is the structured hosted-CI verdict the chain actually read, bound
	// to its own candidate head. It keeps every round's run identity, links
	// and failure evidence in the audit history instead of only the latest
	// handoff snapshot; fields the platform does not provide stay empty.
	CI *CIDiagnosis `json:"ci,omitempty"`
}

// MemberInstance identifies the frozen professional guidance one member
// instance runs with: the definition's ID, its display name and the
// snapshot's content version. Specialist reuses the recorded review
// contract's convention: the definition ID, or "builtin" when the member
// runs the role's built-in guidance, whose own content version Version
// carries. Display names never resolve an identity — the ID and version do.
type MemberInstance struct {
	Specialist string `json:"specialist,omitempty"`
	Name       string `json:"name,omitempty"`
	Version    string `json:"version,omitempty"`
}

// RunSession derives the non-secret session marker a Team run records on
// its events from the run's claim key: a one-way, claim-sized derivation
// that lets the Server tie archived events to the active lease they came
// from — the authoritative current-team fact — without exposing, reusing
// or guessing the claim credential. It is stable for the run and unique
// per claim, so a re-claim or a parallel run never shares a marker, and
// recent events are never needed to identify the current team. An empty
// claim — the Team package's own tests — derives nothing and keeps a
// random marker.
func RunSession(claim string) string {
	if claim == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("clickvibe team session\x00" + claim))
	return hex.EncodeToString(sum[:16])
}

type Result struct {
	Status         string    `json:"status"` // ready, needs_input, failed, no_changes, wait
	Summary        string    `json:"summary"`
	Head           string    `json:"head,omitempty"`
	Review         Review    `json:"review,omitempty"`
	Evidence       string    `json:"evidence,omitempty"`
	Spec           string    `json:"spec,omitempty"`
	FeedbackDigest string    `json:"feedback_digest,omitempty"`
	RetryAt        time.Time `json:"retry_at,omitempty"`
	// Wait carries failure facts for status "wait". Legacy results omit it.
	// Summary carries execution facts and recorded progress. RetryAt is a
	// suggested retry time, with the actual schedule determined by the Server.
	Wait *WaitFailure `json:"wait,omitempty"`
	// EnvMissing carries one proved pre-start missing-prerequisite fact,
	// from a merge-queue re-verification (#1025) or, since #1024, from an
	// ordinary claim bound to its lease instead of a queue synthesis.
	// It is additive: older
	// results omit it. It rides status "wait" and is a dedicated
	// disposition: it is never a real task failure, never a substitute for
	// the formal checks, and never inferred from an exit status or error
	// text — only a typed preparation failure may produce it. A nil
	// EnvMissing on a wait result stays an interruption, exactly as before.
	EnvMissing *EnvMissing `json:"env_missing,omitempty"`
	// IssueTitle and IssueBody carry the exact issue version this run's
	// review judged, so the Server can verify the review's digest pairing
	// instead of trusting it, and a returned round hands over the version
	// it was actually judged against. Older results without them are still
	// checked against the platform's current version.
	IssueTitle string `json:"issue_title,omitempty"`
	IssueBody  string `json:"issue_body,omitempty"`
}

type WaitStage string

const (
	WaitStagePlatform         WaitStage = "platform"
	WaitStageModelService     WaitStage = "model_service"
	WaitStageProjectStateRead WaitStage = "project_state_read"
)

// WaitFailure describes the external failure that interrupted the run.
type WaitFailure struct {
	Platform string    `json:"platform,omitempty"`
	Stage    WaitStage `json:"stage"`
	Reason   string    `json:"reason"` // bounded, redacted cause, prepared with DiagnosticTail
	// Capability is the optional single capability whose absence blocked
	// the run (#1064). Additive: legacy results omit it and keep their
	// current meaning. It names the gap only — it never carries
	// credentials and never grants an exemption.
	Capability *CapabilityRequirement `json:"capability,omitempty"`
}

const (
	BoardDefaultLimit = 20
	BoardMaxLimit     = 100
	BoardMaxIDLen     = 128

	BoardSortNewest = "newest"
	BoardSortQuoted = "quoted"
)

// ValidBoardSort reports whether sort is a supported board read ordering.
// Empty selects the default order (pinned visible posts first, then newest).
func ValidBoardSort(sort string) bool {
	return sort == "" || sort == BoardSortNewest || sort == BoardSortQuoted
}

// ValidBoardPostID reports whether id has a valid opaque post-ID shape:
// non-empty, bounded, and free of whitespace or control characters.
func ValidBoardPostID(id string) bool {
	if id == "" || len(id) > BoardMaxIDLen {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// BoardFilter narrows a shared-board read. IDs, including the cursor, are opaque.
// ID selects one exact visible post and cannot be combined with other filters
// except Limit. Sort accepts "" (pinned first, then newest), "newest", or
// "quoted" (most-cited visible posts first, incompatible with Before).
type BoardFilter struct {
	ID      string `json:"id,omitempty"`
	Project string `json:"project,omitempty"`
	Issue   string `json:"issue,omitempty"`
	Worker  string `json:"worker,omitempty"`
	Mine    bool   `json:"mine,omitempty"`
	Sort    string `json:"sort,omitempty"`
	Pinned  bool   `json:"pinned,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Before  string `json:"before,omitempty"`
}

type BoardRequest struct {
	ID     string       `json:"id"`
	Agent  string       `json:"agent"`
	Role   string       `json:"role"`
	Op     string       `json:"op"` // read or post
	Text   string       `json:"text,omitempty"`
	Query  string       `json:"query,omitempty"`
	Filter *BoardFilter `json:"filter,omitempty"`
	Quotes []string     `json:"quotes,omitempty"`
}

// BoardTopicRequest creates a human topic post for one hosted project.
// Text is required. TTLHours is optional: nil selects the 24-hour default,
// while an explicit value must be greater than zero and at most 48 hours.
type BoardTopicRequest struct {
	Project  string   `json:"project"`
	Text     string   `json:"text"`
	TTLHours *float64 `json:"ttl_hours,omitempty"`
}

type BoardQuote struct {
	ID            string `json:"id"`
	Project       string `json:"project"`
	Issue         string `json:"issue"`
	AuthorDisplay string `json:"author_display"`
	Role          string `json:"role"`
	Excerpt       string `json:"excerpt"`
}

type Post struct {
	Profile *Profile `json:"profile,omitempty"`
	BoardRequest
	Time    string `json:"time"`
	Project string `json:"project"`
	Issue   string `json:"issue"`
	// Read-only metadata. Keep the execution API's array response for existing clients.
	AuthorDisplay string       `json:"author_display,omitempty"`
	QuotePreviews []BoardQuote `json:"quote_previews,omitempty"`
	QuoteCount    int          `json:"quote_count,omitempty"`
	Pinned        bool         `json:"pinned,omitempty"`
	PinnedAt      string       `json:"pinned_at,omitempty"`
	// PinExpiresAt is the RFC3339 expiry of an active time-limited pin.
	PinExpiresAt string `json:"pin_expires_at,omitempty"`
	NextBefore   string `json:"next_before,omitempty"` // last returned post only, if another page exists
}

// DisplayAuthor uses the identity captured at publication, even after a profile changes.
func (p Post) DisplayAuthor() string {
	if p.AuthorDisplay != "" {
		return p.AuthorDisplay
	}
	if p.Profile != nil && p.Profile.Name != "" {
		return p.Profile.Name
	}
	if p.Role == "human" {
		return "human"
	}
	return p.Agent
}

// Host is always bound to exactly one project. The caller serializes writes.
type Host interface {
	Comments(ctx context.Context, issue string) ([]Comment, error)
	Comment(ctx context.Context, issue string, c Comment) error
	List(ctx context.Context) ([]Issue, error)
	Get(ctx context.Context, id string) (Issue, error)
	Create(ctx context.Context, title, body, requestID string) (Issue, error)
	// FindCreate reports the issue an earlier Create call of requestID
	// produced, using the backend's exact request-marker lookup across all
	// states without writing anything. found is false when no issue carries
	// the marker; whether a miss proves that nothing was created depends on
	// the backend (host.CreateMissFinal).
	FindCreate(ctx context.Context, requestID string) (Issue, bool, error)
	Base(ctx context.Context) (string, error)
	Lookup(ctx context.Context, issueID, branch string) (PR, error) // empty PR if absent
	Publish(ctx context.Context, issue Issue, branch, head, base, summary string) (PR, error)
	RecordReview(ctx context.Context, pr PR, review Review) error
	Merge(ctx context.Context, pr PR) error // verify exact head/base and hosted checks
	Close(ctx context.Context, id string) error
}

// PRReader reads one specific pull request back by its platform number.
// A resume verification of an externally merged PR must read the exact
// recorded PR — the ordinary Lookup is keyed by issue and branch, so a
// replacement PR with the same head would be indistinguishable from the
// original. Absent follows Lookup: an empty PR when the number names no
// readable PR of this issue. Hosts without the capability do not
// implement it (#992).
type PRReader interface {
	ReadPR(ctx context.Context, issueID, id string) (PR, error)
}

// PreflightError marks a Create failure that happened before any remote
// mutation was attempted (for example a failed read-only idempotency
// preflight), so a retry may safely write again: the caller may unbind a
// digest-only create receipt instead of keeping it permanently
// reconcile-only.
type PreflightError struct{ Err error }

func (e *PreflightError) Error() string { return e.Err.Error() }
func (e *PreflightError) Unwrap() error { return e.Err }

// Preflight reports whether err is a definite preflight create failure.
func Preflight(err error) bool {
	var p *PreflightError
	return errors.As(err, &p)
}

// Sink is already bound to the current claim. Calls must be safe concurrently.
type Sink interface {
	Base(context.Context) (string, error)
	Comments(context.Context) ([]Comment, error)
	// Issue reads the issue as the platform holds it right now, so the Team
	// can detect an edit that arrived after the claim. Sinks that cannot
	// serve it return ErrIssueUnavailable; delivery-time checks stay
	// authoritative then.
	Issue(context.Context) (Issue, error)
	Comment(context.Context, Comment) error
	// Spec persists the Lead's implementation plan for the issue version
	// digest identifies — the exact version the Lead actually saw. The
	// Server accepts it only while that version is the platform's current
	// one. A failed write must stop the run: an unpersisted plan would
	// silently vanish on the next takeover.
	Spec(ctx context.Context, digest, spec string) error
	// Propose records the Lead's body-change proposal bound to the claimed
	// issue version, before the question is posted. A failed record must
	// stop the run: asking without a recorded proposal would invite a
	// confirmation the Server cannot honour.
	Propose(context.Context, Proposal) error
	Log(context.Context, Event) error
	Board(context.Context, BoardRequest) ([]Post, error)
}

// ReviewRecorder is implemented by sinks that persist formal review
// records — the Lead's invitation and design-reset records and every
// reviewer conclusion — while the run continues. Acceptance and persistence
// are one boundary: a formal handoff is accepted only once the Server
// confirms the exact record (or its authoritative history already holds it),
// so an accepted conclusion survives interruption and cross-Runner reclaim
// through the Server's durable history, while one interrupted before
// confirmation leaves no record and is restated by the Reviewer. Recording
// is mandatory for formal review: a sink without this capability fails
// closed instead of reporting an unpersisted round as recorded, and a failed
// or unconfirmed write stays a visible gap, never a false approval. The
// Server accepts a record only under the live claim.
type ReviewRecorder interface {
	RecordReview(ctx context.Context, r Review) error
}

// ReviewHistoryReader is implemented by sinks that can read the issue's
// recorded formal review history under the live claim. The Team uses it to
// reconcile a record write whose outcome is unknown: it checks the Server's
// authoritative facts before retrying, adopts a record that already landed,
// and only re-submits the exact same record after confirming the Server does
// not hold it and the round is still next in order under the live claim.
type ReviewHistoryReader interface {
	ReviewRounds(ctx context.Context) ([]Review, error)
}

// WriteRejectedError marks an external write the backend definitively refused
// before applying anything — for example a validation rejection or a revoked
// claim. The caller may report it as not written; any other write failure is
// an unknown outcome whose authoritative facts must be checked first.
type WriteRejectedError interface {
	error
	WriteRejected() bool
}

// BodyEditor is implemented by hosts whose backend can edit an issue's
// title and body. The Server is the single writer of confirmed body
// corrections; an unknown write outcome is resolved by reading back.
type BodyEditor interface {
	UpdateBody(ctx context.Context, id, title, body string) (Issue, error)
}
type Models struct {
	ShellFallback     []string   `json:"shell_fallback,omitempty"` // authorized wrapper executable paths without native commands
	Lead              []string   `json:"lead"`
	Worker            []string   `json:"worker"`
	Reviewer          []string   `json:"reviewer"`
	LeadFallbacks     [][]string `json:"lead_fallbacks,omitempty"`
	WorkerFallbacks   [][]string `json:"worker_fallbacks,omitempty"`
	ReviewerFallbacks [][]string `json:"reviewer_fallbacks,omitempty"`
	MaxWorkers        int        `json:"max_workers"`
	TimeoutSeconds    int        `json:"timeout_seconds"`
	// Unattended-run guardrails. Zero keeps the safe default; a negative
	// value is rejected when the configuration loads (ValidateGuardrails).
	// The three job-level breakers can be overridden per project
	// (Project.Guardrails), which wins over the node-level value here.
	MaxRunSeconds     int               `json:"max_run_seconds,omitempty"`         // total active work per job, human waits excluded
	MaxConsecReviews  int               `json:"max_consecutive_reviews,omitempty"` // consecutive formal conclusions without an approval
	MaxConsecResets   int               `json:"max_consecutive_resets,omitempty"`  // design resets since the last settling approval
	NoProgressSeconds int               `json:"no_progress_seconds,omitempty"`     // member watchdog: kill a silent model session
	RotateContextKB   int               `json:"rotate_context_kb,omitempty"`       // member prompt size that rotates its chat history
	Specialists       []Specialist      `json:"specialists,omitempty"`             // Runner-side professional definitions
	Bindings          map[string]string `json:"bindings,omitempty"`                // role (lead|worker|reviewer) → specialist ID
}

// Fallbacks returns the optional ordered fallback commands configured for role.
func (m Models) Fallbacks(role string) [][]string {
	switch role {
	case "lead":
		return m.LeadFallbacks
	case "worker":
		return m.WorkerFallbacks
	case "reviewer":
		return m.ReviewerFallbacks
	default:
		return nil
	}
}

// ValidateFallbacks rejects empty command slices or empty argument strings in
// any role's fallback list.
func (m Models) ValidateFallbacks() error {
	for _, r := range []struct {
		role string
		list [][]string
	}{
		{"lead", m.LeadFallbacks},
		{"worker", m.WorkerFallbacks},
		{"reviewer", m.ReviewerFallbacks},
	} {
		for i, cmd := range r.list {
			if len(cmd) == 0 {
				return fmt.Errorf("%s_fallbacks[%d]: empty command", r.role, i)
			}
			for j, arg := range cmd {
				if arg == "" {
					return fmt.Errorf("%s_fallbacks[%d][%d]: empty command argument", r.role, i, j)
				}
			}
		}
	}
	return nil
}

// Guardrails are the job-level hard-stop thresholds a project may override.
// A zero field keeps the node-level value (or the safe default); a negative
// value is rejected when the configuration loads. The struct ships as a
// pointer on Project, so configurations that never set it keep their exact
// projection — and therefore their lease policy hash — across upgrades.
type Guardrails struct {
	MaxRunSeconds    int `json:"max_run_seconds,omitempty"`
	MaxConsecReviews int `json:"max_consecutive_reviews,omitempty"`
	MaxConsecResets  int `json:"max_consecutive_resets,omitempty"`
}

func (g Guardrails) Validate() error {
	switch {
	case g.MaxRunSeconds < 0:
		return errors.New("guardrails.max_run_seconds must not be negative")
	case g.MaxConsecReviews < 0:
		return errors.New("guardrails.max_consecutive_reviews must not be negative")
	case g.MaxConsecResets < 0:
		return errors.New("guardrails.max_consecutive_resets must not be negative")
	}
	return nil
}

// ValidateGuardrails rejects negative guardrail thresholds at load: a
// silently ignored negative value would read as "disabled" and remove the
// unattended-run protection the defaults exist to provide.
func (m Models) ValidateGuardrails() error {
	for _, c := range []struct {
		name  string
		value int
	}{
		{"timeout_seconds", m.TimeoutSeconds},
		{"max_run_seconds", m.MaxRunSeconds},
		{"max_consecutive_reviews", m.MaxConsecReviews},
		{"max_consecutive_resets", m.MaxConsecResets},
		{"no_progress_seconds", m.NoProgressSeconds},
		{"rotate_context_kb", m.RotateContextKB},
	} {
		if c.value < 0 {
			return fmt.Errorf("%s must not be negative", c.name)
		}
	}
	return nil
}

type Item struct {
	QuestionID string `json:"question_id,omitempty"` // Active Lead's unanswered comment request ID.
	Project    string `json:"project"`
	Issue      Issue  `json:"issue"`
	Status     string `json:"status"` // available,starting,running,blocked,needs_input,approval,closed,paused
	Detail     string `json:"detail,omitempty"`
	// Result carries verified execution facts when available. Older items may
	// only carry Detail, QuestionID or Proposal.
	Result *ResultFact `json:"result,omitempty"`
	// WaitText carries the Server's complete, channel-ready automatic wait
	// explanation. The Console uses Detail and WaitNext to show local time.
	WaitText string `json:"-"`
	// WaitKind names the automatic wait's interrupted step when the blocked
	// status is a persisted auto-wait; "checks" renders a hosted-CI wait
	// instead of a fault wording. Optional and backward compatible.
	WaitKind string `json:"wait_kind,omitempty"`
	// WaitNext is the automatic wait's absolute next retry (or re-check)
	// instant, carried with its own zone so any reader can render it in the
	// display zone it owes its user. The stored Detail no longer embeds a
	// bare clock time — a host-timezone string misread as local time is
	// exactly the failure this field removes — so older readers keep the
	// wording without a time instead of a wrong one. Nil on human holds and
	// on records persisted before the field existed.
	WaitNext *time.Time `json:"wait_next,omitempty"`
	// BlockedBy lists dependency references known for this item (native open
	// blockers plus declared dependencies), normalized to "<project>#<id>"
	// for configured projects or the raw reference otherwise.
	BlockedBy []string `json:"blocked_by,omitempty"`
	// WaitingFor carries only the dependency references this item is
	// actually waiting on right now — the real errBlocked sources passed
	// through from the claim eligibility check, never the rendered detail
	// text. Same normalization as BlockedBy ("<project>#<id>" for
	// configured projects). Set only on a dependency wait: an admission or
	// label block, a hosted-CI wait or an automatic retry leaves it unset
	// even when BlockedBy lists open items, and a closed dependency never
	// appears. Optional and additive: records persisted before the field
	// existed deserialize as nil, which readers render as not waiting.
	WaitingFor []string `json:"waiting_for,omitempty"`
	// PreEnrollment (#974) marks an issue whose stored original creation
	// time is at or before its project's verified enrollment boundary. It is
	// a display annotation computed on the shared Items and History
	// payloads: the project issue list (开放/历史/全部 and search) drops such
	// rows, while every other consumer of the same read — TodoPage, the
	// dependency graph, OpsOverview, conversation todo references, intake —
	// keeps the original facts. Optional and additive: readers from before
	// the field existed ignore it, and a zero boundary (legacy "true"
	// markers, label projects) never sets it.
	PreEnrollment bool `json:"pre_enrollment,omitempty"`
	PR            PR   `json:"pr"`
	// Proposal is the open body correction awaiting the original proposer's
	// explicit accept or reject; nil when none is pending.
	Proposal *Proposal `json:"proposal,omitempty"`
	// Approval is the Server's decision context for the candidate awaiting
	// human approval. Older items may omit it even when Status is "approval".
	Approval *ApprovalContext `json:"approval,omitempty"`

	// EnvBlock (#1027) is the additive environment-block projection on the
	// original issue: stage, affected commands, required-vs-actual
	// conditions and the in-place re-verify affordance. Nil keeps every
	// existing rendering byte-identical; see protocol/envblock.go for the
	// field contract. Populated only when the ordinary/queue or platform-
	// verify projection finds a live, settled environment block.
	EnvBlock *EnvBlock `json:"env_block,omitempty"`

	Progress *ProgressSummary `json:"progress,omitempty"`

	// RunSeconds is the issue's accumulated actually-executing time across
	// all runs (running and merge-queue verification), excluding waits,
	// pauses, approvals and unanswered questions. It includes settled
	// seconds and any closed lease segments. The current open segment is
	// represented separately by RunStartedAt and RunUntil. Records persisted
	// before the field existed deserialize as 0.
	RunSeconds int `json:"run_seconds,omitempty"`
	// RunStartedAt is the current execution round's start instant (RFC3339
	// in JSON). Set only while the issue is actively executing; nil (or
	// absent) otherwise — including on records persisted before the field
	// existed — so readers fall back to RunSeconds alone and never
	// extrapolate a running clock without an authoritative start.
	RunStartedAt *time.Time `json:"run_started_at,omitempty"`
	// RunUntil caps extrapolation of the current segment at lease expiry.
	RunUntil *time.Time `json:"run_until,omitempty"`

	// FirstStart and StartMissing are the optional shared runtime display
	// facts (#832): the issue's first execution start, proven only by a
	// real Team start event (a claim, Runner or queue-dispatch stamp never
	// fills it), or why no start fact is shown (never started, no surviving
	// start fact, or an unreadable archive). RunStartedAt above stays the
	// current open segment; these never replace the run clock. Absent on
	// responses from older Servers and omitted when unset.
	FirstStart   *FirstStart `json:"first_start,omitempty"`
	StartMissing string      `json:"start_missing,omitempty"`
	// Usage is the compact issue usage total for list/dependency display
	// (#832), precomputed by the same deduplicated archive read that serves
	// /api/usage — a list must never rescan system logs or usage per row.
	// Nil when no usage read was assembled; counts and token sums keep the
	// UsageRow missing-vs-zero semantics.
	Usage *UsageSummary `json:"usage,omitempty"`

	// Outcome is the optional verified terminal state of a historical
	// issue (#843): delivered, closed or cancelled, per HistoryOutcome.
	// It never appears on open items or default open-list responses, and
	// the original Status stays authoritative for existing callers.
	Outcome HistoryOutcome `json:"outcome,omitempty"`

	// The configured destination for delivery notices. PR.Base is a commit.
	TargetBranch string `json:"-"`
}

// ItemRuntime is the runtime statistics projection of one listed item
// (#1005): the same first-start, missing-start and usage facts the full
// Items list wires, keyed by project and issue number alone. It exists so
// the /api/items/runtime endpoint can serve the statistics independently
// of the status list — a statistics read that blocks or fails can then
// never hold back the statuses the todo view needs.
type ItemRuntime struct {
	Project string `json:"project"`
	IssueID string `json:"issue_id"`
	// Same semantics as the corresponding Item fields.
	FirstStart   *FirstStart   `json:"first_start,omitempty"`
	StartMissing string        `json:"start_missing,omitempty"`
	Usage        *UsageSummary `json:"usage,omitempty"`
}

type Action struct {
	ExpectedStatus string `json:"expected_status,omitempty"`
	// ExpectedWaitID binds the action to the waiting instance the caller saw.
	// An explicit empty string expects no current wait identity. Nil means
	// the caller supplied no wait expectation.
	ExpectedWaitID *string `json:"expected_wait_id,omitempty"`
	RequestID      string  `json:"request_id,omitempty"`
	Project        string  `json:"project"`
	Issue          string  `json:"issue"`
	Action         string  `json:"action"` // reply,approve,pause,resume,cancel,partial,adopt_body,reject_body
	Text           string  `json:"text"`
	Head           string  `json:"head,omitempty"`
	// Base is the optional candidate baseline the Web Console displayed.
	// When set, approve only executes if it still matches the desk's current
	// candidate baseline; absent keeps the legacy head-only approval binding.
	Base string `json:"base,omitempty"`
	// Digest binds adopt_body/reject_body to the exact proposal token the
	// proposer confirmed; the Server re-checks it inside its lock.
	Digest string `json:"digest,omitempty"`
	// QuestionID, when non-empty, marks Text as a direct answer to the
	// question that offered the options: Text carries the chosen option
	// verbatim. Empty keeps the ordinary free-form reply semantics.
	QuestionID string `json:"question_id,omitempty"`
	// VerifyRequestID is the env_reverify binding to the exact
	// platform-verify record the offer showed (issue #1027, verify scope
	// only). Every other action ignores it.
	VerifyRequestID string `json:"verify_request_id,omitempty"`
	// Optional channel-supplied provenance for the persistent audit record.
	// Only an authenticated entry sets these; empty means unknown and is
	// never inferred from the action body.
	Source    string `json:"source,omitempty"`     // entry/source channel: web, feishu, ...
	Actor     string `json:"actor,omitempty"`      // recognized account/subject
	MessageID string `json:"message_id,omitempty"` // platform message id (e.g. Feishu om_...)
}

// Desk is the server's authenticated intake and console facade.
type Desk interface {
	OnIssueMessage(func(Item, Comment))
	Item(context.Context, string, string) (Item, error)
	Discussion(ctx context.Context, project, issue string) (Item, []Comment, error)
	Comment(ctx context.Context, project, issue string, c Comment) error
	Projects() []string
	Items(context.Context, string) ([]Item, error)                         // empty name selects all projects
	Create(context.Context, string, string, string, string) (Issue, error) // project,title,body,request ID
	Act(context.Context, Action) error
	LogsQuery(context.Context, LogQuery) ([]Event, error) // project/issue scope, then the shared filter; empty name selects all projects
	Posts(context.Context, string) ([]Post, error)        // query
}

// AuditRecorder is the optional Desk capability channels use to persist a
// trusted internal audit event (the Server implements it). It is additive:
// a Desk that does not implement it simply records no server-side channel
// audit. Calling it writes only the local archive, never an external
// service, and it is idempotent on Event.ID. A nil error means the fact is
// durably in the authoritative archive; when the archive write did not
// confirm, the Server preserves the fact for recovery and reports that
// explicitly through AuditPreserver.
type AuditRecorder interface {
	RecordAudit(ctx context.Context, e Event) error
}

// AuditWriteOutcome classifies what happened to one audit fact.
type AuditWriteOutcome string

const (
	// AuditArchived: the authoritative archive already holds the exact fact
	// (a first write or an idempotent replay/dedupe).
	AuditArchived AuditWriteOutcome = "archived"
	// AuditPreservedPending: the archive write did not confirm, but the
	// canonical fact (with its ID, time and redacted payload) is durably
	// held for replay once the archive is writable again.
	AuditPreservedPending AuditWriteOutcome = "preserved_pending"
	// AuditUnpreserved: neither the archive nor the durable preservation
	// holds the fact (validation/conflict, or both writes failed).
	AuditUnpreserved AuditWriteOutcome = "unpreserved"
)

// AuditWriteResult is the caller-visible result of persisting one audit
// fact. Diagnostic is a bounded, redacted cause when the outcome is not
// Archived; it never carries a managed filesystem path or credential.
type AuditWriteResult struct {
	Outcome    AuditWriteOutcome `json:"outcome"`
	EventID    string            `json:"event_id,omitempty"`
	Diagnostic string            `json:"diagnostic,omitempty"`
}

// AuditGap reports one bounded, redacted audit preservation gap. Scope is
// derived only from the recorded project/issue; an unrouted fact stays
// "*" and never invents a route. PreservedAt names when a durable copy was
// kept; At names when an unpreserved failure was observed.
type AuditGap struct {
	Scope       string `json:"scope"`
	EventID     string `json:"event_id,omitempty"`
	PreservedAt string `json:"preserved_at,omitempty"`
	At          string `json:"at,omitempty"`
	Reason      string `json:"reason"`
}

// AuditPreservationStatus is the bounded public view of audit facts held
// for supplement. Pending is the total count; Gaps lists at most a fixed
// bounded window and Truncated reports that more exist. Unpreserved and
// LastUnpreserved carry a bounded, redacted process-lifetime signal for
// facts whose archive and preservation writes both failed; a restart
// cannot reconstruct that memory signal. Complete is false while any
// pending or unpreserved gap remains or the spool cannot be fully read.
type AuditPreservationStatus struct {
	Pending         int        `json:"pending"`
	Complete        bool       `json:"complete"`
	Gaps            []AuditGap `json:"gaps,omitempty"`
	Truncated       bool       `json:"truncated,omitempty"`
	Unpreserved     int        `json:"unpreserved,omitempty"`
	LastUnpreserved *AuditGap  `json:"last_unpreserved,omitempty"`
	Diagnostic      string     `json:"diagnostic,omitempty"`
}

// AuditPreserver is the optional Desk capability that reports the three
// durable audit outcomes to its caller. AuditRecorder remains the legacy
// write entry for callers that only distinguish nil from error.
type AuditPreserver interface {
	PreserveAudit(ctx context.Context, e Event) AuditWriteResult
}
