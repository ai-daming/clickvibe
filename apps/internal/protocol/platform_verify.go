package protocol

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Shared cross-platform verification protocol skeleton (#828).
//
// The original Team Lead requests verification of the exact uploaded
// development-progress candidate it already holds, naming the missing target
// platform (GOOS and optional GOARCH), concrete acceptance commands and the
// declared scope. An idle authorized Runner that actually runs on that
// platform independently claims a short-lived verification lease, fetches the
// pinned candidate through the existing Git Smart HTTP channel, runs only the
// requested commands and posts a receipt carrying the real execution facts.
// The original Team queries the request under its own claim and receives the
// evidence together with explicit untested items; ordinary review, checks,
// delivery and issue ownership stay in the existing workflow.
//
// Wire surface, all on the existing authenticated /api/v1/exec/ handler:
//
//	POST /api/v1/exec/platform-verify/request  original Team, X-ClickVibe-Claim
//	POST /api/v1/exec/platform-verify/query    original Team, X-ClickVibe-Claim
//	POST /api/v1/exec/platform-verify/claim    idle Runner, existing runner headers
//	POST /api/v1/exec/platform-verify/receipt  claiming Runner, X-ClickVibe-Verify
//
// The candidate bundle is fetched through the existing Git Smart HTTP routes
// (/api/v1/exec/git/info/refs?service=git-upload-pack and
// /api/v1/exec/git/git-upload-pack) with Authorization: Bearer and the
// short-lived X-ClickVibe-Verify lease. No new Git/bundle route, no model
// call, no delivery/review/merge authority and no issue ownership change are
// added by this contract.
//
// Call conventions for the follow-up wiring: every endpoint is POST with the
// existing JSON decoder (unknown fields rejected) and the existing execution
// Bearer token. Request and query authenticate the original Team with
// X-ClickVibe-Claim; claim uses the existing Runner identity headers and
// returns 204 when no pending request matches; receipt authenticates with
// X-ClickVibe-Verify and answers PlatformVerifyReceiptAck (a stale or
// conflicting receipt leaves the current status unchanged). Compatibility is
// additive: an older Server answers 404 for the new operations, so a new
// Runner can disable the capability without touching ordinary claims, and an
// older Runner simply never polls it; a single-runner ordinary task never
// needs to call any of these endpoints.
//
// Security boundary: the original claim key is never copied into a request,
// claim, receipt or status. The binding uses RunSession(originClaim) — the
// same non-secret claim-derived marker used by archived Team events — while
// the Server authenticates the original Team's request/query with
// X-ClickVibe-Claim and keeps the raw claim key private. A verification lease
// is short-lived, read-only for the pinned candidate, and is not an ordinary
// claim key: it can neither renew an issue lease nor write results/events,
// reviews, approvals or merges, and it never changes who owns the issue.

const (
	// PlatformVerifyRequestPath, PlatformVerifyQueryPath, PlatformVerifyClaimPath
	// and PlatformVerifyReceiptPath are operation names under the existing
	// /api/v1/exec/ execution channel.
	PlatformVerifyRequestPath = "platform-verify/request"
	PlatformVerifyQueryPath   = "platform-verify/query"
	PlatformVerifyClaimPath   = "platform-verify/claim"
	PlatformVerifyReceiptPath = "platform-verify/receipt"

	// PlatformVerifyLeaseHeader carries the short-lived verification lease
	// returned by PlatformVerifyClaim. It is accepted only for the receipt and
	// the read-only fetch of the bound candidate, never as an issue claim.
	PlatformVerifyLeaseHeader = "X-ClickVibe-Verify"

	// PlatformVerifyEntry is the default bounded execution-entry word a Runner
	// reports for this direct verification path; the same word is what the
	// receipt's Entry records as the actual entry that launched the commands.
	PlatformVerifyEntry = "platform-verify"
)

// Request/status lifecycle states. Command-result outcomes share the terminal
// vocabulary passed, failed and untested so one fact has one spelling.
const (
	PlatformVerifyPending  = "pending"
	PlatformVerifyClaimed  = "claimed"
	PlatformVerifyPassed   = "passed"
	PlatformVerifyFailed   = "failed"
	PlatformVerifyUntested = "untested"
)

// Receipt acknowledgement outcomes. A stale or conflicting receipt never
// replaces the current status; an exact replay of the accepted receipt stays
// idempotent and changes nothing.
const (
	PlatformVerifyReceiptAccepted  = "accepted"
	PlatformVerifyReceiptDuplicate = "duplicate"
	PlatformVerifyReceiptStale     = "stale"
	PlatformVerifyReceiptConflict  = "conflict"
)

const (
	// PlatformVerifyDefaultWaitSeconds is the bounded wait used when the
	// request leaves WaitSeconds unset (zero). PlatformVerifyMaxWaitSeconds is
	// the hard ceiling a receiver enforces; a request beyond it is invalid and
	// a caller can never create an unbounded wait.
	PlatformVerifyDefaultWaitSeconds = 300
	PlatformVerifyMaxWaitSeconds     = 1800

	// PlatformVerifyLeaseTTL is the upper bound for one short-lived
	// verification claim lease. The Server bounds a lease by both this TTL and
	// the request deadline; an expired unreturned lease returns the request to
	// pending until the deadline, and a late receipt from that attempt is
	// stale.
	PlatformVerifyLeaseTTL = 2 * time.Minute
)

// Structural bounds keep every record small, printable and independently
// checkable on both ends of the protocol.
const (
	PlatformVerifyMaxCommands     = 16
	PlatformVerifyMaxArgv         = 64
	PlatformVerifyMaxCommandBytes = 8 << 10
	PlatformVerifyMaxGaps         = 16
	PlatformVerifyMaxScopeRunes   = 2048
	PlatformVerifyMaxCauseRunes   = 1024
	PlatformVerifyMaxGapRunes     = 400
	PlatformVerifyMaxIDRunes      = 128
)

// Stale reasons explain why a binding no longer describes the current claim,
// project, issue, candidate, baseline or requirement. Empty means applicable.
const (
	PlatformVerifyStaleOrigin      = "origin-changed"
	PlatformVerifyStaleClaim       = "claim-changed"
	PlatformVerifyStaleCandidate   = "candidate-changed"
	PlatformVerifyStaleBaseline    = "baseline-changed"
	PlatformVerifyStaleRequirement = "requirement-changed"
	PlatformVerifyStaleProgress    = "progress-changed"
)

// Explicit untested reasons used when no accepted receipt exists. Without an
// accepted receipt the view must still name every requested command as
// untested and state why, instead of reporting a false pass or an open wait.
const (
	PlatformVerifyReasonNoMatchingRunner = "no-matching-runner"
	PlatformVerifyReasonNoResult         = "no-result"
	PlatformVerifyReasonPartial          = "partial"
)

// PlatformVerifyBinding pins a verification request to the exact original
// Team claim and uploaded progress candidate it was requested for. Project,
// Issue, Head, Base, Digest, ProgressRef and ProgressVersion are the exact
// facts a later candidate, baseline, requirement or progress change must be
// able to refute. OriginSession is RunSession(originClaim): the non-secret
// association with the original claim; the raw claim key is never carried
// on this wire.
type PlatformVerifyBinding struct {
	Project         string `json:"project"`
	Issue           string `json:"issue"`
	OriginSession   string `json:"origin_session"`
	Head            string `json:"head"`             // uploaded progress candidate head (JobProgress.ResumeHead())
	Base            string `json:"base"`             // candidate baseline
	Digest          string `json:"digest"`           // requirement version the candidate was built against
	ProgressRef     string `json:"progress_ref"`     // exact progress ref, derived from Issue
	ProgressVersion string `json:"progress_version"` // exact uploaded progress metadata commit
}

func validPlatformVerifyID(s string) bool {
	if s == "" || len(s) > PlatformVerifyMaxIDRunes || s == "." || s == ".." {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func validPlatformVerifyText(s string, maxRunes int) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxRunes {
		return false
	}
	if strings.TrimSpace(s) == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validPlatformVerifyToken(s string) bool {
	if len(s) < 1 || len(s) > 16 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// Validate checks one binding's structure. Git ancestry and that the progress
// ref currently resolves to ProgressVersion remain the Git layer's check.
func (b PlatformVerifyBinding) Validate() error {
	if !validPlatformVerifyText(b.Project, PlatformVerifyMaxIDRunes) {
		return errors.New("platform verify: invalid project")
	}
	if !validPlatformVerifyText(b.Issue, PlatformVerifyMaxIDRunes) {
		return errors.New("platform verify: invalid issue")
	}
	if !progressHex(b.OriginSession, 32) {
		return errors.New("platform verify: invalid original claim session")
	}
	if !progressOID(b.Head) {
		return errors.New("platform verify: invalid candidate head")
	}
	if !progressOID(b.Base) {
		return errors.New("platform verify: invalid baseline")
	}
	if !validPlatformVerifyText(b.Digest, 256) {
		return errors.New("platform verify: invalid requirement digest")
	}
	ref, err := ProgressRef(b.Issue)
	if err != nil || b.ProgressRef != ref {
		return errors.New("platform verify: progress ref does not match the issue")
	}
	if !progressOID(b.ProgressVersion) {
		return errors.New("platform verify: invalid progress version")
	}
	return nil
}

// platformVerifyProgressHead is the code commit an uploaded progress snapshot
// resumes at: the integrated candidate when present, otherwise the v2 Start
// head. It mirrors ProgressCommitMeta.ResumeHead for a saved JobProgress.
func platformVerifyProgressHead(progress JobProgress) string {
	if progress.Candidate != "" {
		return progress.Candidate
	}
	return progress.Start
}

// PlatformVerifyBindingFor builds the exact binding for one uploaded progress
// snapshot of an active Job. The progress must belong to the Job's issue and
// current requirement version; the origin claim is represented only by its
// non-secret RunSession marker.
func PlatformVerifyBindingFor(job Job, progress JobProgress) (PlatformVerifyBinding, error) {
	if job.Claim == "" {
		return PlatformVerifyBinding{}, errors.New("platform verify: missing origin claim")
	}
	if strings.TrimSpace(job.Project.Name) == "" {
		return PlatformVerifyBinding{}, errors.New("platform verify: missing project")
	}
	if strings.TrimSpace(job.Issue.ID) == "" {
		return PlatformVerifyBinding{}, errors.New("platform verify: missing issue")
	}
	if err := progress.Valid(); err != nil {
		return PlatformVerifyBinding{}, fmt.Errorf("platform verify: invalid progress snapshot: %w", err)
	}
	ref, err := ProgressRef(job.Issue.ID)
	if err != nil {
		return PlatformVerifyBinding{}, fmt.Errorf("platform verify: %w", err)
	}
	if progress.Ref != ref {
		return PlatformVerifyBinding{}, errors.New("platform verify: progress ref does not belong to this issue")
	}
	if job.Digest == "" || progress.Digest != job.Digest {
		return PlatformVerifyBinding{}, errors.New("platform verify: progress snapshot belongs to a different requirement version")
	}
	binding := PlatformVerifyBinding{
		Project:         job.Project.Name,
		Issue:           job.Issue.ID,
		OriginSession:   RunSession(job.Claim),
		Head:            platformVerifyProgressHead(progress),
		Base:            progress.Base,
		Digest:          progress.Digest,
		ProgressRef:     progress.Ref,
		ProgressVersion: progress.Version,
	}
	if err := binding.Validate(); err != nil {
		return PlatformVerifyBinding{}, err
	}
	return binding, nil
}

// StaleReason returns the first fact that no longer matches the current Job
// and uploaded progress snapshot, or empty when the binding is still
// applicable. current is the latest progress metadata read for the issue;
// nil means no saved progress currently backs the binding. A non-empty reason
// makes any earlier request or receipt non-applicable: it must not be reused
// as current evidence or overwrite the current conclusion.
func (b PlatformVerifyBinding) StaleReason(job Job, current *JobProgress) string {
	if job.Project.Name != b.Project || job.Issue.ID != b.Issue {
		return PlatformVerifyStaleOrigin
	}
	if RunSession(job.Claim) != b.OriginSession {
		return PlatformVerifyStaleClaim
	}
	if job.Digest != b.Digest {
		return PlatformVerifyStaleRequirement
	}
	if current == nil || current.Valid() != nil {
		return PlatformVerifyStaleProgress
	}
	if current.Digest != b.Digest {
		return PlatformVerifyStaleRequirement
	}
	if current.Base != b.Base {
		return PlatformVerifyStaleBaseline
	}
	if platformVerifyProgressHead(*current) != b.Head {
		return PlatformVerifyStaleCandidate
	}
	if current.Ref != b.ProgressRef || current.Version != b.ProgressVersion {
		return PlatformVerifyStaleProgress
	}
	return ""
}

// PlatformTarget is the requested GOOS with optional GOARCH. Empty arch
// accepts any architecture on that OS; it never substitutes another OS.
type PlatformTarget struct {
	HostOS   string `json:"host_os"`
	HostArch string `json:"host_arch,omitempty"`
}

func (t PlatformTarget) Validate() error {
	if !validPlatformVerifyToken(t.HostOS) {
		return errors.New("platform verify: target requires a GOOS token")
	}
	if t.HostArch != "" && !validPlatformVerifyToken(t.HostArch) {
		return errors.New("platform verify: target architecture is invalid")
	}
	return nil
}

func (t PlatformTarget) validateComplete() error {
	if !validPlatformVerifyToken(t.HostOS) || !validPlatformVerifyToken(t.HostArch) {
		return errors.New("platform verify: actual platform requires GOOS and GOARCH")
	}
	return nil
}

// Matches reports whether actualOS/actualArch satisfies this target. Both
// actual values are required; a request for an OS without arch matches any
// arch on that OS, and a mismatched OS or arch never matches.
func (t PlatformTarget) Matches(actualOS, actualArch string) bool {
	if t.Validate() != nil || !validPlatformVerifyToken(actualOS) || !validPlatformVerifyToken(actualArch) {
		return false
	}
	if actualOS != t.HostOS {
		return false
	}
	return t.HostArch == "" || t.HostArch == actualArch
}

// PlatformVerifyCommand names one concrete acceptance command as an argv
// vector (never a shell string). Name is the stable per-request result key;
// Argv is exactly what the Runner must execute on the candidate checkout.
// Required optionally names the Go test cases that must actually run and
// pass under this command (#1190): matching is exact on the package import
// path and the full test/subtest name, and the request spec — including
// these cases — participates in the request identity, so a replayed RequestID
// keeps the same required cases and a changed spec is a conflict.
type PlatformVerifyCommand struct {
	Name     string                 `json:"name"`
	Argv     []string               `json:"argv"`
	Required []PlatformVerifyGoCase `json:"required,omitempty"`
}

func validatePlatformVerifyArgv(argv []string) error {
	if len(argv) == 0 || len(argv) > PlatformVerifyMaxArgv {
		return errors.New("platform verify: command requires a bounded argv vector")
	}
	if strings.TrimSpace(argv[0]) == "" {
		return errors.New("platform verify: command requires an executable")
	}
	total := 0
	for _, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return errors.New("platform verify: command argument contains NUL")
		}
		total += len(arg)
	}
	if total > PlatformVerifyMaxCommandBytes {
		return errors.New("platform verify: command exceeds the byte limit")
	}
	return nil
}

func (c PlatformVerifyCommand) Validate() error {
	if !validPlatformVerifyID(c.Name) {
		return errors.New("platform verify: invalid command name")
	}
	if err := validatePlatformVerifyArgv(c.Argv); err != nil {
		return err
	}
	return validatePlatformVerifyGoCaseList(c.Required)
}

// PlatformVerifyRequest is the original Team Lead's request on one uploaded
// progress candidate. RequestID is the idempotency key scoped to the origin
// claim: replaying the identical request returns the same request/status,
// while reusing the ID with different content is a conflict.
type PlatformVerifyRequest struct {
	RequestID   string                  `json:"request_id"`
	Binding     PlatformVerifyBinding   `json:"binding"`
	Target      PlatformTarget          `json:"target"`
	Scope       string                  `json:"scope"`
	Commands    []PlatformVerifyCommand `json:"commands"`
	WaitSeconds int                     `json:"wait_seconds,omitempty"`
}

func (r PlatformVerifyRequest) Validate() error {
	if !validPlatformVerifyID(r.RequestID) {
		return errors.New("platform verify: invalid request id")
	}
	if err := r.Binding.Validate(); err != nil {
		return err
	}
	if err := r.Target.Validate(); err != nil {
		return err
	}
	if !validPlatformVerifyText(r.Scope, PlatformVerifyMaxScopeRunes) {
		return errors.New("platform verify: scope must be non-empty bounded text")
	}
	if len(r.Commands) == 0 || len(r.Commands) > PlatformVerifyMaxCommands {
		return errors.New("platform verify: request requires bounded commands")
	}
	seen := make(map[string]bool, len(r.Commands))
	for _, c := range r.Commands {
		if err := c.Validate(); err != nil {
			return err
		}
		if seen[c.Name] {
			return fmt.Errorf("platform verify: duplicate command name %q", c.Name)
		}
		seen[c.Name] = true
	}
	if r.WaitSeconds < 0 || r.WaitSeconds > PlatformVerifyMaxWaitSeconds {
		return fmt.Errorf("platform verify: wait_seconds must be between 1 and %d, or 0 for the default", PlatformVerifyMaxWaitSeconds)
	}
	return nil
}

// WaitDuration returns the bounded wait duration for this request. Zero keeps
// the default and an oversized value is clamped to the hard ceiling, so even
// an unvalidated value can never create an unbounded wait.
func (r PlatformVerifyRequest) WaitDuration() time.Duration {
	seconds := r.WaitSeconds
	if seconds <= 0 {
		seconds = PlatformVerifyDefaultWaitSeconds
	}
	if seconds > PlatformVerifyMaxWaitSeconds {
		seconds = PlatformVerifyMaxWaitSeconds
	}
	return time.Duration(seconds) * time.Second
}

// Deadline returns the bounded request deadline from now.
func (r PlatformVerifyRequest) Deadline(now time.Time) time.Time {
	return now.Add(r.WaitDuration())
}

// Equal is the idempotency comparison for one RequestID replay: every request
// fact, including order and exact argv, must match.
func (r PlatformVerifyRequest) Equal(o PlatformVerifyRequest) bool {
	if r.RequestID != o.RequestID || r.Binding != o.Binding || r.Target != o.Target ||
		r.Scope != o.Scope || r.WaitSeconds != o.WaitSeconds || len(r.Commands) != len(o.Commands) {
		return false
	}
	for i := range r.Commands {
		if r.Commands[i].Name != o.Commands[i].Name || !slices.Equal(r.Commands[i].Argv, o.Commands[i].Argv) ||
			!slices.Equal(r.Commands[i].Required, o.Commands[i].Required) {
			return false
		}
	}
	return true
}

// PlatformVerifyQuery asks the Server for the current request/status under
// the original claim.
type PlatformVerifyQuery struct {
	RequestID string `json:"request_id"`
}

func (q PlatformVerifyQuery) Validate() error {
	if !validPlatformVerifyID(q.RequestID) {
		return errors.New("platform verify: invalid request id")
	}
	return nil
}

// PlatformVerifyClaimPoll is an idle Runner's independent claim poll carrying
// the actual runtime.GOOS/GOARCH of that Runner process. Authorization and
// Runner identity come from the existing execution/runner headers; the Server
// hands out only a pending request whose target matches and that this Runner
// is authorized to execute, and returns no claim (204) when none matches.
type PlatformVerifyClaimPoll struct {
	HostOS   string `json:"host_os"`
	HostArch string `json:"host_arch"`
}

func (p PlatformVerifyClaimPoll) Validate() error {
	return PlatformTarget{HostOS: p.HostOS, HostArch: p.HostArch}.validateComplete()
}

func (p PlatformVerifyClaimPoll) Target() PlatformTarget {
	return PlatformTarget{HostOS: p.HostOS, HostArch: p.HostArch}
}

// PlatformVerifyClaim is one short-lived verification lease handed to a
// matching authorized Runner. Lease is the credential sent as
// X-ClickVibe-Verify on the candidate fetch and receipt; Attempt is the
// 1-based lease generation echoed in the receipt so a late or duplicate
// receipt from an expired attempt is isolated from the current one.
type PlatformVerifyClaim struct {
	Request    PlatformVerifyRequest `json:"request"`
	Attempt    int                   `json:"attempt"`
	Lease      string                `json:"lease"`
	LeaseUntil time.Time             `json:"lease_until,omitzero"`
}

func (c PlatformVerifyClaim) Validate() error {
	if err := c.Request.Validate(); err != nil {
		return err
	}
	if c.Attempt < 1 {
		return errors.New("platform verify: claim attempt must be positive")
	}
	if !validPlatformVerifyID(c.Lease) {
		return errors.New("platform verify: invalid verification lease")
	}
	if c.LeaseUntil.IsZero() {
		return errors.New("platform verify: claim lease requires an expiry")
	}
	return nil
}
