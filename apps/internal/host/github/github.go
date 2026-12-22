// Package github implements protocol.Host on top of the gh and git
// command line tools. It never talks to the GitHub API through a library,
// never runs a shell, and never force pushes. Every remote write is a
// single attempt whose outcome is confirmed by reading the remote back.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var (
	ghBin  = "gh"
	gitBin = "git"
	// Bounded timeout for every external command; the caller's ctx may
	// cut short earlier.
	commandTimeout = 60 * time.Second
)

// ciStateError reports why a required CI check blocks the merge. Its
// CIState is exactly "pending" (missing or still running) or "failed"
// (completed unsuccessfully).
type ciStateError struct {
	job   string   // the primary job the gate judged
	jobs  []string // every known job of this state, in gate order
	state string   // pending or failed
	cause string
	// waitText, when set, replaces the rendered wait cause with the
	// verdict's own desensitized user-facing reason.
	waitText string
}

func (e *ciStateError) Error() string {
	return "github verify merge state: required check " + e.job + " " + e.cause
}

// CIWaitText renders a pending verdict as the user-facing wait cause: the
// check names still owed, in Chinese, without the internal English fault
// wording. The merge-state pseudo-job names GitHub's own merge readiness
// instead of a check nobody can read in the repository — unless the verdict
// carries its own wait text: a blocked merge state whose cause is known
// (an unreadable classic protection, for one) states that desensitized,
// actionable reason instead of the generic readiness line that would bury
// the pause's real cause.
func (e *ciStateError) CIWaitText() string {
	if e.waitText != "" {
		return e.waitText
	}
	if e.job == "merge state" {
		return "GitHub 合并状态尚未就绪（分支落后或被规则阻塞），就绪后自动重试"
	}
	jobs := e.CIJobs()
	quoted := make([]string, len(jobs))
	for i, j := range jobs {
		quoted[i] = "“" + j + "”"
	}
	return "必需检查 " + strings.Join(quoted, "、") + " 尚未上报或仍在运行"
}

func (e *ciStateError) CIState() string { return e.state }

// CIRefusalText renders the repository's own refusal — the failed
// "merge state" pseudo-job, a draft PR or a conflict — as the user-facing
// Chinese cause with the action it implies. The English verdict stays in
// the bounded diagnosis and the audit trail.
func (e *ciStateError) CIRefusalText() string {
	switch e.cause {
	case "PR is a draft":
		return "PR 仍是草稿，需在 GitHub 上退出草稿后才能合入"
	case "PR has conflicts with the base branch":
		return "PR 与目标分支存在冲突，需先解决冲突再合入"
	default:
		return "GitHub 拒绝合入，请检查 PR 状态"
	}
}

// CIJob names the required check whose state the gate judged, so a
// diagnosis that cannot fetch evidence still carries the known job name.
func (e *ciStateError) CIJob() string { return e.job }

// CIJobs lists every known job of the judged state — all failed required
// jobs of a failed gate, all pending ones of a pending gate — so a
// diagnosis names every failing job even when it can only fetch the first.
// A draft or conflict refusal keeps its merge-state semantics and lists
// the "merge state" pseudo-job.
func (e *ciStateError) CIJobs() []string {
	if len(e.jobs) == 0 {
		return []string{e.job}
	}
	return e.jobs
}

// failure carries a bounded, single-line, secret-redacted cause for a
// failed gh or git invocation, named by its lifecycle phase.
type failure struct {
	phase string
	cause string
}

func (f *failure) Error() string { return "github " + f.phase + ": " + f.cause }

// transientFailure is a failure whose cause matches a known rate-limit,
// outage or short-network wording: a bounded automatic backoff may clear
// it. Auth, permission, validation and billing refusals never wrap, so
// they surface immediately instead of blind-waiting.
type transientFailure struct{ *failure }

func (e *transientFailure) Transient() bool { return true }

// writeAttempted wraps an error raised after the external write command was
// already issued (a push, a PR create, a merge): the outcome is unknown
// even when the cause is transient, so callers reconcile by reading the
// remote back instead of re-driving the step.
type writeAttemptedError struct{ err error }

func (e *writeAttemptedError) Error() string        { return e.err.Error() }
func (e *writeAttemptedError) Unwrap() error        { return e.err }
func (e *writeAttemptedError) WriteAttempted() bool { return true }

var (
	tokenPattern = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`)
	patPattern   = regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)
	keyPattern   = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.{0,1000}?-----END [A-Z ]*PRIVATE KEY-----`)
	urlCreds     = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s:@]+:[^@\s]+@`)
	controlChars = regexp.MustCompile(`[\x00-\x1f\x7f]`)

	maxCauseChars = 200
)

// markWrite wraps an error raised after this call already issued a write
// command: the outcome is unknown however the error reads — transient,
// permanent, a lost read-back or an unparsable receipt — so the caller
// reconciles by reading the remote back instead of re-driving the step.
func markWrite(err error) error {
	if protocol.WriteWasAttempted(err) {
		return err
	}
	return &writeAttemptedError{err}
}

// newFailure builds the bounded cause from the meaningful stderr text,
// never from a bare exit status. The transient classification reads the
// whole stderr and the error text as ONE combined judgment before any
// redaction or bounding — never two judgments merged with || — so a
// deterministic refusal printed by either side outranks a retryable
// fragment printed by the other. The kept cause itself stays the single
// bounded, redacted last meaningful line.
func newFailure(phase string, err error, stderr string) error {
	transient := protocol.TransientWording(stderr + "\n" + errString(err))
	cause := lastMeaningful(stderr)
	if cause == "" {
		cause = lastMeaningful(errString(err))
	}
	if cause == "" {
		cause = "command failed"
	}
	cause = protocol.Diagnostic(redact(cause))
	if len(cause) > maxCauseChars {
		cause = cause[:maxCauseChars] + "…"
	}
	f := &failure{phase: phase, cause: cause}
	if transient {
		return &transientFailure{f}
	}
	return f
}

// lastMeaningful returns the last non-empty line that is not a bare
// process exit status.
func lastMeaningful(s string) string {
	cause := ""
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "exit status ") || line == "signal: killed" {
			continue
		}
		cause = line
	}
	return cause
}

func redact(s string) string {
	s = keyPattern.ReplaceAllString(s, "[redacted-private-key]")
	s = tokenPattern.ReplaceAllString(s, "[redacted]")
	s = patPattern.ReplaceAllString(s, "[redacted]")
	s = urlCreds.ReplaceAllString(s, "$1[redacted]@")
	s = controlChars.ReplaceAllString(s, " ")
	return s
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---- gh JSON shapes (only the fields we consume) ----

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssue struct {
	CreatedAt time.Time `json:"createdAt"`
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	URL       string    `json:"url"`
	State     string    `json:"state"`
	Labels    []ghLabel `json:"labels"`
}

func (i ghIssue) toIssue() protocol.Issue {
	out := protocol.Issue{
		ID:        strconv.Itoa(i.Number),
		CreatedAt: i.CreatedAt.UTC(),
		Title:     i.Title,
		Body:      i.Body,
		URL:       i.URL,
		Closed:    strings.EqualFold(i.State, "CLOSED"),
	}
	for _, l := range i.Labels {
		out.Labels = append(out.Labels, l.Name)
	}
	return out
}

type ghPR struct {
	Number      int    `json:"number"`
	URL         string `json:"url"`
	HeadRefName string `json:"headRefName"`
	BaseRefName string `json:"baseRefName"`
	HeadRefOid  string `json:"headRefOid"`
	BaseRefOid  string `json:"baseRefOid"`
	Body        string `json:"body"`
	State       string `json:"state"`

	// False for PRs that live in this repo. A cross-repository PR must
	// never satisfy a lookup or read back: its head branch is not ours.
	IsCrossRepository bool `json:"isCrossRepository"`
}

func (p ghPR) toPR() protocol.PR {
	return protocol.PR{
		ID:     strconv.Itoa(p.Number),
		URL:    p.URL,
		Branch: p.HeadRefName,
		Head:   p.HeadRefOid,
		Base:   p.BaseRefOid,
		Merged: strings.EqualFold(p.State, "MERGED"),
		Closed: strings.EqualFold(p.State, "CLOSED"),
	}
}

type ghCheck struct {
	Name       string `json:"name"`
	Context    string `json:"context"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
}

// checkName is the check run or status context name.
func (c ghCheck) checkName() string {
	if c.Name != "" {
		return c.Name
	}
	return c.Context
}

// verdict reports ok / failed / pending for one rollup entry, supporting
// both check runs (status + conclusion) and commit statuses (state).
func (c ghCheck) verdict() string {
	if c.State != "" { // StatusContext
		switch c.State {
		case "SUCCESS":
			return "ok"
		case "FAILURE", "ERROR":
			return "failed"
		default: // PENDING, EXPECTED
			return "pending"
		}
	}
	if c.Status != "COMPLETED" {
		return "pending"
	}
	if c.Conclusion == "SUCCESS" {
		return "ok"
	}
	return "failed"
}

// Host is bound to exactly one GitHub project.
type Host struct {
	project protocol.Project
	login   string
}

// Open verifies the gh identity and returns a host bound to the project.
func Open(p protocol.Project) (protocol.Host, error) {
	if p.Kind != "github" {
		return nil, &failure{phase: "open", cause: fmt.Sprintf("project kind %q is not github", p.Kind)}
	}
	if p.Repo == "" {
		return nil, &failure{phase: "open", cause: "project repo is empty"}
	}
	if p.Path == "" {
		return nil, &failure{phase: "open", cause: "project path is empty"}
	}
	if _, err := os.Stat(p.Path); err != nil {
		return nil, &failure{phase: "open", cause: "project path is not accessible"}
	}
	h := &Host{project: p}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := h.run(ctx, "auth", "", ghBin, "auth", "status"); err != nil {
		return nil, err
	}
	login, err := h.run(ctx, "identity", "", ghBin, "api", "user", "--jq", ".login")
	if err != nil {
		return nil, err
	}
	h.login = strings.TrimSpace(login)
	if h.login == "" {
		return nil, &failure{phase: "identity", cause: "gh identity is empty"}
	}
	return h, nil
}

func (h *Host) run(ctx context.Context, phase, dir, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	start := time.Now()
	err := cmd.Run()
	obs.External(ctx, phase, h.project.Name, start, err)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", &transientFailure{&failure{phase: phase, cause: "command timed out"}}
		}
		return "", newFailure(phase, err, errb.String())
	}
	return out.String(), nil
}

func (h *Host) gh(ctx context.Context, phase string, args ...string) (string, error) {
	return h.run(ctx, phase, "", ghBin, args...)
}

func (h *Host) git(ctx context.Context, phase string, args ...string) (string, error) {
	return h.run(ctx, phase, h.project.Path, gitBin, args...)
}

// ---- reads ----

func (h *Host) Get(ctx context.Context, id string) (protocol.Issue, error) {
	num, err := issueNumber(id)
	if err != nil {
		return protocol.Issue{}, err
	}
	out, err := h.gh(ctx, "get issue",
		"issue", "view", num, "--repo", h.project.Repo,
		"--json", "number,title,body,url,state,labels,createdAt")
	if err != nil {
		return protocol.Issue{}, err
	}
	var i ghIssue
	if err := json.Unmarshal([]byte(out), &i); err != nil {
		return protocol.Issue{}, &failure{phase: "get issue", cause: "unparsable issue"}
	}
	// gh issue view also resolves pull requests; an issue id must never
	// be satisfied by a PR.
	if strings.Contains(i.URL, "/pull/") {
		return protocol.Issue{}, &failure{phase: "get issue", cause: fmt.Sprintf("id %s refers to a pull request, not an issue", num)}
	}
	return i.toIssue(), nil
}

func issueNumber(id string) (string, error) {
	n, err := strconv.Atoi(strings.TrimSpace(id))
	if err != nil || n <= 0 {
		return "", &failure{phase: "get issue", cause: "issue id must be a positive number"}
	}
	return strconv.Itoa(n), nil
}

// UpdateBody edits an issue's title and body on GitHub. Only the Server, as
// the single writer of confirmed body corrections, calls it. The read-back
// is the receipt: an edit whose effect is visible counts as done even when
// the CLI return was lost, and an unresolved outcome is an error for the
// caller to reconcile — never a second write.
func (h *Host) UpdateBody(ctx context.Context, id, title, body string) (protocol.Issue, error) {
	num, err := issueNumber(id)
	if err != nil {
		return protocol.Issue{}, err
	}
	_, werr := h.gh(ctx, "edit issue", "issue", "edit", num, "--repo", h.project.Repo, "--title", title, "--body", body)
	fresh, rerr := h.Get(ctx, id)
	if rerr != nil {
		if werr == nil {
			return protocol.Issue{}, &failure{phase: "edit issue", cause: "write accepted but read-back failed: " + errString(rerr)}
		}
		return protocol.Issue{}, werr
	}
	if werr != nil && !bodyMatches(fresh, title, body) {
		return protocol.Issue{}, werr
	}
	return fresh, nil
}

func bodyMatches(got protocol.Issue, title, body string) bool {
	return strings.TrimSpace(got.Title) == strings.TrimSpace(title) && strings.TrimSpace(got.Body) == strings.TrimSpace(body)
}

// issueRefPattern matches "#7" but not "#17" or "#70".
func issueRefPattern(id string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[^0-9])#` + regexp.QuoteMeta(id) + `([^0-9]|$)`)
}

// ---- writes ----

const requestMarkerPrefix = "clickvibe:request:"

// RequestMarker returns the hidden HTML comment that binds a GitHub issue
// to one create request ID. Server-side reconciliation matches this marker
// against returned bodies, so the exact form has this single source.
func RequestMarker(requestID string) string {
	return "<!-- " + requestMarkerPrefix + requestID + " -->"
}

// createBody is the exact body persisted for payload: the trimmed payload
// followed by the request idempotency marker.
func createBody(payload, requestID string) string {
	return strings.TrimSpace(payload) + "\n\n" + RequestMarker(requestID)
}

func (h *Host) Create(ctx context.Context, title, body, requestID string) (protocol.Issue, error) {
	if requestID == "" {
		return protocol.Issue{}, &failure{phase: "create issue", cause: "request id is empty"}
	}
	marker := RequestMarker(requestID)
	fullBody := createBody(body, requestID)

	// Idempotency: reuse an existing issue that already carries the marker.
	// An unparsable search is a failure; writing without the read result
	// would risk a duplicate issue. The failure is a definite preflight
	// failure — nothing was written — so the caller may retry it safely.
	issue, found, err := h.findCreate(ctx, requestID)
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	if found {
		return issue, nil
	}

	args := []string{"issue", "create", "--repo", h.project.Repo,
		"--title", title, "--body", fullBody}
	if h.project.RequiredLabel != "" {
		args = append(args, "--label", h.project.RequiredLabel)
	}
	out, werr := h.gh(ctx, "create issue", args...)
	if werr != nil || issueNumberFromURL(out) == "" {
		// Uncertain write (CLI error or lost URL receipt): re-read the same
		// marker once before failing; never blind-write a duplicate issue.
		if rec, found, rerr := h.findCreate(ctx, requestID); rerr == nil && found {
			return rec, nil
		}
	}
	if werr != nil {
		return protocol.Issue{}, werr
	}
	num := issueNumberFromURL(out)
	if num == "" {
		return protocol.Issue{}, &failure{phase: "create issue", cause: "create did not return an issue URL to read back"}
	}
	fresh, gerr := h.Get(ctx, num)
	if gerr != nil {
		return protocol.Issue{}, gerr
	}
	if !strings.Contains(fresh.Body, marker) {
		return protocol.Issue{}, &failure{phase: "create issue", cause: "read back missing the idempotency marker"}
	}
	if h.project.RequiredLabel != "" && !hasLabel(fresh.Labels, h.project.RequiredLabel) {
		return protocol.Issue{}, &failure{phase: "create issue", cause: "read back missing required label " + h.project.RequiredLabel}
	}
	return fresh, nil
}

// FindCreate reports the issue an earlier Create call of requestID
// produced, scanning the backend's own exact marker-targeted all-state
// search for the request marker without writing anything. found is false
// when no issue carries the marker; because GitHub search indexing lags,
// a miss alone does not prove that no issue was created.
func (h *Host) FindCreate(ctx context.Context, requestID string) (protocol.Issue, bool, error) {
	issue, found, err := h.findCreate(ctx, requestID)
	return issue, found, err
}

// findCreate is the backend's own marker lookup: the same exact
// marker-targeted, all-state search the Create preflight uses, so recovery
// reads exactly what the preflight reads instead of a broad issue list
// that can omit closed issues.
func (h *Host) findCreate(ctx context.Context, requestID string) (protocol.Issue, bool, error) {
	if requestID == "" {
		return protocol.Issue{}, false, &failure{phase: "create issue", cause: "request id is empty"}
	}
	marker := RequestMarker(requestID)
	out, err := h.gh(ctx, "create issue",
		"issue", "list", "--repo", h.project.Repo, "--state", "all",
		"--search", markerPrefixQuery(requestID), "--limit", "10",
		"--json", "number,title,body,url,state,labels,createdAt")
	if err != nil {
		return protocol.Issue{}, false, err
	}
	var existing []ghIssue
	if err := json.Unmarshal([]byte(out), &existing); err != nil {
		return protocol.Issue{}, false, &failure{phase: "create issue", cause: "idempotency search returned unparsable output"}
	}
	for _, i := range existing {
		if strings.Contains(i.Body, marker) {
			return i.toIssue(), true, nil
		}
	}
	return protocol.Issue{}, false, nil
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

func markerPrefixQuery(requestID string) string {
	return requestMarkerPrefix + requestID + " in:body"
}

var issueURLNum = regexp.MustCompile(`/issues/(\d+)`)

func issueNumberFromURL(out string) string {
	m := issueURLNum.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	return m[1]
}

// Base returns the SHA of the latest GitHub baseline and fetches it into
// the local checkout so subsequent operations find the objects locally.
// Fetch updates the shared remote-tracking ref in place, so callers must
// serialize refreshes per repository; the returned commit SHA is immutable
// and may be verified outside that narrow refresh boundary.
func (h *Host) Base(ctx context.Context) (string, error) {
	if _, err := h.git(ctx, "fetch base", "fetch", "origin",
		"+refs/heads/"+h.project.Base+":refs/remotes/origin/"+h.project.Base); err != nil {
		return "", err
	}
	out, err := h.git(ctx, "resolve base", "rev-parse", "refs/remotes/origin/"+h.project.Base)
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(out)
	if sha == "" {
		return "", &failure{phase: "resolve base", cause: "empty base revision"}
	}
	return sha, nil
}

func (h *Host) Lookup(ctx context.Context, issueID, branch string) (protocol.PR, error) {
	p, err := h.lookupPR(ctx, issueID, branch)
	if err != nil {
		return protocol.PR{}, err
	}
	if p.Number == 0 {
		return protocol.PR{}, nil
	}
	return p.toPR(), nil
}

// lookupPR finds the PR of this repo on the branch that targets the
// project base and references the issue. Everything else on the branch is
// unrelated and treated as absent.
func (h *Host) lookupPR(ctx context.Context, issueID, branch string) (ghPR, error) {
	out, err := h.gh(ctx, "lookup pr",
		"pr", "list", "--repo", h.project.Repo, "--state", "all",
		"--head", branch, "--limit", "50",
		"--json", "number,url,headRefName,baseRefName,headRefOid,baseRefOid,body,state,isCrossRepository")
	if err != nil {
		return ghPR{}, err
	}
	var prs []ghPR
	if err := json.Unmarshal([]byte(out), &prs); err != nil {
		return ghPR{}, &failure{phase: "lookup pr", cause: "unparsable PR list"}
	}
	ref := issueRefPattern(issueID)
	for _, p := range prs {
		if p.IsCrossRepository || p.HeadRefName != branch ||
			p.BaseRefName != h.project.Base || !ref.MatchString(p.Body) {
			continue
		}
		return p, nil
	}
	return ghPR{}, nil
}

// Publish pushes the existing local branch from the given head object
// (plain push, never force, never a moved branch) and opens or reuses a PR
// with the given head and base. The base SHA must still be the GitHub tip
// of the project's base branch. The body references the issue without
// auto-close keywords, so a partial delivery never closes the issue.
func (h *Host) Publish(ctx context.Context, issue protocol.Issue, branch, head, base, summary string) (protocol.PR, error) {
	if branch == "" {
		return protocol.PR{}, &failure{phase: "publish", cause: "branch is empty"}
	}
	if head == "" || base == "" {
		return protocol.PR{}, &failure{phase: "publish", cause: "head and base must be set"}
	}
	if branch == h.project.Base {
		return protocol.PR{}, &failure{phase: "publish",
			cause: fmt.Sprintf("branch %q must not be the base branch", branch)}
	}
	tip, err := h.remoteBranchTip(ctx, "verify base", h.project.Base)
	if err != nil {
		return protocol.PR{}, err
	}
	if tip != base {
		return protocol.PR{}, fmt.Errorf("github verify base: %w (%s at %s, reviewed %s)", protocol.ErrBaseChanged, h.project.Base, tip, base)
	}

	remote, err := h.remoteBranchTip(ctx, "push branch", branch)
	if err != nil {
		return protocol.PR{}, err
	}
	// wrote stays false until a write command is actually issued; from that
	// moment every failure of this call — a later read, a lost receipt, an
	// unparsable read-back — reports an attempted write, so the caller
	// reconciles instead of re-driving the step.
	wrote := false
	if remote != head {
		// Plain push only: git rejects a moved branch (non-fast-forward)
		// on its own; we never pass force flags.
		// Push the exact head object into the branch ref; never the mutable
		// branch name as source.
		if _, err := h.git(ctx, "push branch", "push", "origin", head+":refs/heads/"+branch); err != nil {
			return protocol.PR{}, markWrite(err)
		}
		wrote = true
	}

	existing, err := h.lookupPR(ctx, issue.ID, branch)
	if err != nil {
		if wrote {
			return protocol.PR{}, markWrite(err)
		}
		return protocol.PR{}, err
	}
	if existing.Number != 0 {
		if existing.State == "MERGED" {
			return existing.toPR(), nil
		}
		pr, err := h.readBackPR(ctx, existing.Number, branch, head, base, issue.ID)
		if err != nil && wrote {
			return protocol.PR{}, markWrite(err)
		}
		return pr, err
	}

	// The body only references the issue. The summary may carry auto-close
	// keywords such as "Closes #7"; including it would close the issue on
	// delivery instead of after a confirmed merge.
	body := "Refs #" + issue.ID
	out, err := h.gh(ctx, "create pr",
		"pr", "create", "--repo", h.project.Repo,
		"--head", branch, "--base", h.project.Base,
		"--title", issue.Title, "--body", body)
	if err != nil {
		return protocol.PR{}, markWrite(err)
	}
	num := prNumberFromURL(out)
	if num == 0 {
		return protocol.PR{}, markWrite(&failure{phase: "create pr", cause: "create did not return a PR URL to read back"})
	}
	pr, err := h.readBackPR(ctx, num, branch, head, base, issue.ID)
	if err != nil {
		return protocol.PR{}, markWrite(err)
	}
	return pr, nil
}

var prURLNum = regexp.MustCompile(`/pull/(\d+)`)

func prNumberFromURL(out string) int {
	m := prURLNum.FindStringSubmatch(out)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func (h *Host) remoteBranchTip(ctx context.Context, phase, branch string) (string, error) {
	out, err := h.git(ctx, phase, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], nil
}

// readBackPR confirms an uncertain PR write by reading the remote back and
// verifying that the PR now points at the exact head that was pushed.
func (h *Host) readBackPR(ctx context.Context, num int, branch, head, base, issueID string) (protocol.PR, error) {
	out, err := h.gh(ctx, "read back pr",
		"pr", "view", strconv.Itoa(num), "--repo", h.project.Repo,
		"--json", "number,url,headRefName,baseRefName,headRefOid,baseRefOid,state,isCrossRepository,body")
	if err != nil {
		return protocol.PR{}, err
	}
	var p ghPR
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		return protocol.PR{}, &failure{phase: "read back pr", cause: "unparsable PR"}
	}
	if p.IsCrossRepository {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR %d is cross-repository", num)}
	}
	if p.BaseRefName != h.project.Base {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR targets %s, expected %s", p.BaseRefName, h.project.Base)}
	}
	if p.HeadRefName != branch {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR head branch is %s, expected %s", p.HeadRefName, branch)}
	}
	if p.Number != num {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR number is %d, expected %d", p.Number, num)}
	}
	if !issueRefPattern(issueID).MatchString(p.Body) {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR body does not reference issue #%s", issueID)}
	}
	if p.State == "CLOSED" {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR is %s, not open", strings.ToLower(p.State))}
	}
	pr := p.toPR()
	if head != "" && pr.Head != head {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR head is %s, expected %s", pr.Head, head)}
	}
	// An open PR's baseRefOid can lag the branch after a push. Resolve a
	// mismatch against the ref, never against today's tip for a merged PR.
	if p.State == "OPEN" && pr.Base != base {
		pr.Base, err = h.remoteBranchTip(ctx, "read back pr", h.project.Base)
		if err != nil {
			return protocol.PR{}, err
		}
	}
	if base != "" && pr.Base != base {
		return protocol.PR{}, &failure{phase: "read back pr",
			cause: fmt.Sprintf("PR base is %s, expected %s", pr.Base, base)}
	}
	return pr, nil
}

// normalizeText collapses whitespace runs so a multi-line comment body can
// be compared as a whole without substring fuzzy matching.
func normalizeText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// reviewCommentBody binds the review to the PR's current head and base.
func reviewCommentBody(pr protocol.PR, login string, v protocol.Review) string {
	return fmt.Sprintf("Review **%s** by @%s for #%s (head %s, base %s)\n\n%s\n\nDigest: %s",
		v.Decision, login, pr.ID, pr.Head, pr.Base,
		strings.TrimSpace(v.Message), v.Digest)
}

// ReviewRecorded reports whether a comment by this identity, bound to the
// PR's current head and base and carrying the review digest and decision,
// already exists on the PR.
func (h *Host) ReviewRecorded(ctx context.Context, pr protocol.PR, v protocol.Review) (bool, error) {
	// The review is bound to one exact candidate; a mismatch is never
	// recorded even if a same-looking comment exists.
	if v.Head != pr.Head || v.Base != pr.Base {
		return false, nil
	}
	want := normalizeText(reviewCommentBody(pr, h.login, v))
	out, err := h.gh(ctx, "read review comments", "api", "--paginate",
		fmt.Sprintf("repos/%s/issues/%s/comments", h.project.Repo, pr.ID),
		"--jq", `.[] | .user.login + "\t" + (.body | gsub("\n"; " "))`)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), "\t", 2)
		if len(parts) != 2 || parts[0] != h.login {
			continue
		}
		if normalizeText(parts[1]) == want {
			return true, nil
		}
	}
	return false, nil
}

// RecordReview records the reviewer decision as a PR comment bound to the
// PR's current head and base and the authenticated identity. It skips the
// write when the review is already recorded and confirms the write by
// reading the comments back. A comment is used instead of an approve
// review to avoid self-review restrictions.
func (h *Host) RecordReview(ctx context.Context, pr protocol.PR, v protocol.Review) error {
	recorded, err := h.ReviewRecorded(ctx, pr, v)
	if err != nil {
		return err
	}
	if recorded {
		return nil
	}
	if _, err := h.gh(ctx, "record review",
		"pr", "comment", pr.ID, "--repo", h.project.Repo,
		"--body", reviewCommentBody(pr, h.login, v)); err != nil {
		// Uncertain outcome: the comment may exist despite the error.
		// Confirm by reading the comments back before failing.
		confirmed, cerr := h.ReviewRecorded(ctx, pr, v)
		if cerr == nil && confirmed {
			return nil
		}
		return markWrite(err)
	}
	confirmed, err := h.ReviewRecorded(ctx, pr, v)
	if err != nil {
		// The comment write landed; the outcome is only unknown until the
		// caller reconciles by reading the comments back.
		return markWrite(err)
	}
	if !confirmed {
		return markWrite(&failure{phase: "record review", cause: "comment not found after write"})
	}
	return nil
}

type mergeView struct {
	Number            int       `json:"number"`
	HeadRefName       string    `json:"headRefName"`
	BaseRefName       string    `json:"baseRefName"`
	HeadRefOid        string    `json:"headRefOid"`
	BaseRefOid        string    `json:"baseRefOid"`
	State             string    `json:"state"`
	MergeStateStatus  string    `json:"mergeStateStatus"`
	Mergeable         string    `json:"mergeable"`
	IsDraft           bool      `json:"isDraft"`
	IsCrossRepository bool      `json:"isCrossRepository"`
	StatusCheckRollup []ghCheck `json:"statusCheckRollup"`
}

// Merge merges the PR only after re-verifying its identity on this repo's
// branch, base and head SHA, that it is open, not a draft and free of
// conflicts, that GitHub reports no blocking state, and that every
// required CI check passes. An already merged PR is success. Issues are
// never closed automatically.
func (h *Host) Merge(ctx context.Context, pr protocol.PR) error {
	view, err := h.mergeState(ctx, pr)
	if err != nil {
		return err
	}
	if view.State == "MERGED" {
		return nil // already merged elsewhere; identity verified above
	}
	if view.State != "OPEN" {
		return &failure{phase: "verify merge state", cause: "PR is " + strings.ToLower(view.State) + ", not open"}
	}
	if view.IsDraft {
		return &ciStateError{job: "merge state", state: "failed", cause: "PR is a draft"}
	}
	if view.Mergeable == "CONFLICTING" || view.MergeStateStatus == "DIRTY" {
		return &ciStateError{job: "merge state", state: "failed", cause: "PR has conflicts with the base branch"}
	}
	// Required CI is diagnosed before the generic blocked and not-yet-written
	// states so the caller sees which check is pending or failed.
	if err := h.checkRequiredCI(view.StatusCheckRollup); err != nil {
		return err
	}
	if view.MergeStateStatus == "BLOCKED" {
		return &ciStateError{job: "merge state", state: "pending", cause: "blocked by GitHub"}
	}
	if view.MergeStateStatus == "UNKNOWN" || view.MergeStateStatus == "BEHIND" || view.Mergeable == "UNKNOWN" {
		return &ciStateError{job: "merge state", state: "pending",
			cause: fmt.Sprintf("is %s (mergeable %s), not yet writable", view.MergeStateStatus, view.Mergeable)}
	}

	// The remote tips must still match the reviewed head and base.
	head, err := h.remoteBranchTip(ctx, "verify head", pr.Branch)
	if err != nil {
		return err
	}
	if head != pr.Head {
		return &failure{phase: "verify head",
			cause: fmt.Sprintf("head %s is no longer the tip of %s (remote is %s)", pr.Head, pr.Branch, head)}
	}
	base, err := h.remoteBranchTip(ctx, "verify base", h.project.Base)
	if err != nil {
		return err
	}
	if base != pr.Base {
		return fmt.Errorf("github verify base: %w (%s at %s, reviewed %s)", protocol.ErrBaseChanged, h.project.Base, base, pr.Base)
	}

	if _, err := h.gh(ctx, "merge pr",
		"pr", "merge", pr.ID, "--repo", h.project.Repo,
		"--merge", "--match-head-commit", pr.Head); err != nil {
		return markWrite(err)
	}
	out, err := h.gh(ctx, "verify merge",
		"pr", "view", pr.ID, "--repo", h.project.Repo,
		"--json", "state")
	if err != nil {
		// The merge command itself already ran: however this read-back
		// failure reads, the outcome is unknown until reconciled.
		return markWrite(err)
	}
	var readBack struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &readBack); err != nil {
		return markWrite(&failure{phase: "verify merge", cause: "unparsable merge read back"})
	}
	if readBack.State != "MERGED" {
		return markWrite(&failure{phase: "verify merge", cause: "merge command succeeded but the PR is not merged"})
	}
	return nil
}

// mergeState reads and identity-verifies the PR's remote state — the
// read-only part of the merge gate, shared by the merge itself and the
// pre-approval CI verdict. It proves the record is the exact PR the
// delivery published: repository branch, base name, head SHA and open
// state; a merged PR still matches its historical base.
func (h *Host) mergeState(ctx context.Context, pr protocol.PR) (mergeView, error) {
	out, err := h.gh(ctx, "verify merge state",
		"pr", "view", pr.ID, "--repo", h.project.Repo,
		"--json", "number,headRefName,baseRefName,headRefOid,state,mergeStateStatus,mergeable,isDraft,statusCheckRollup,baseRefOid,isCrossRepository")
	if err != nil {
		return mergeView{}, err
	}
	var view mergeView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return mergeView{}, &failure{phase: "verify merge state", cause: "unparsable PR state"}
	}
	if fmt.Sprintf("%d", view.Number) != pr.ID {
		return view, &failure{phase: "verify merge state",
			cause: fmt.Sprintf("PR number is %d, expected %s", view.Number, pr.ID)}
	}
	if view.HeadRefName != pr.Branch {
		return view, &failure{phase: "verify merge state",
			cause: fmt.Sprintf("PR head branch is %s, expected %s", view.HeadRefName, pr.Branch)}
	}
	if view.BaseRefName != h.project.Base {
		return view, &failure{phase: "verify merge state",
			cause: fmt.Sprintf("PR targets %s, expected %s", view.BaseRefName, h.project.Base)}
	}
	if view.HeadRefOid != pr.Head {
		return view, &failure{phase: "verify merge state",
			cause: fmt.Sprintf("PR head is %s, expected %s", view.HeadRefOid, pr.Head)}
	}
	if view.IsCrossRepository {
		return view, &failure{phase: "verify merge state", cause: "PR is cross-repository"}
	}
	// For open PRs only the remote target ref checked before the write
	// establishes drift. A merged PR must match its historical base.
	if view.State != "OPEN" && view.BaseRefOid != pr.Base {
		return view, &failure{phase: "verify merge state",
			cause: fmt.Sprintf("PR base is %s, expected %s", view.BaseRefOid, pr.Base)}
	}
	return view, nil
}

// GitHub documents (GraphQL PullRequest.mergeStateStatus) BLOCKED as the
// merge being blocked — by failing or missing required status checks, by a
// missing required review or another protection rule, or by an unverified
// signature. Every merge-state branch here is inspected for premature
// success: a closed or merged PR is reconciled by the delivery itself; a
// conflicting PR fails; configured required_ci is judged first; a BLOCKED
// state is classified against per-entry requiredness (blockedVerdict);
// UNKNOWN, BEHIND and an unknown mergeable are pending; and a writable
// state (CLEAN, UNSTABLE, HAS_HOOKS) is a pass — GitHub never leaves a
// failed or unreported required check writable, so no non-BLOCKED state
// can hide one. The gate therefore reads the authoritative requiredness
// of the PR's own check entries (GraphQL isRequired, scoped to this PR's
// base branch requirements, covering classic protection, rulesets and
// GitHub-App-pinned requirements alike) instead of matching rollup names
// against a separately read required set. A block no required check
// explains — a required review or another rule — is a human or repository
// rule, not a CI verdict: the gate passes, the candidate reaches the
// approval hold it was bound for, and the remaining non-CI blocker
// surfaces in the existing merge write flow if the approval does not
// resolve it.
func (h *Host) CIVerdict(ctx context.Context, pr protocol.PR) error {
	view, err := h.mergeState(ctx, pr)
	if err != nil {
		return err
	}
	if view.State != "OPEN" {
		// A merged or externally closed PR carries no pending verdict; the
		// delivery reconciliation reads and reports that fact itself.
		return nil
	}
	if view.Mergeable == "CONFLICTING" || view.MergeStateStatus == "DIRTY" {
		return &ciStateError{job: "merge state", state: "failed", cause: "PR has conflicts with the base branch"}
	}
	if err := h.checkRequiredCI(view.StatusCheckRollup); err != nil {
		return err
	}
	if view.MergeStateStatus == "BLOCKED" {
		return h.blockedVerdict(ctx, pr)
	}
	if view.MergeStateStatus == "UNKNOWN" || view.MergeStateStatus == "BEHIND" || view.Mergeable == "UNKNOWN" {
		return &ciStateError{job: "merge state", state: "pending",
			cause: fmt.Sprintf("is %s (mergeable %s), not yet writable", view.MergeStateStatus, view.Mergeable)}
	}
	return nil
}

// blockedVerdict classifies a BLOCKED merge state for the pre-approval
// gate against the requiredness GitHub itself reports per check entry of
// this PR (GraphQL isRequired — the authoritative judgment for classic
// protection, rulesets and GitHub-App-pinned requirements alike): a
// required check that already failed enters the CI repair loop, one still
// running keeps the checks wait, and a required one that passed — including
// one GitHub counts as satisfied via a SKIPPED or NEUTRAL conclusion — does
// not block. Because GitHub lists only checks that have reported, an absent
// requirement cannot come from this read: the branch's `protected` boolean,
// the branch rules and the classic protection reads then name the
// requirements the rollup lacks — and, when a protected branch's required
// set is unreadable, the fact that some requirement may hide unreported.
// A block a pending review decision explains is not a CI verdict at all:
// the gate passes so the candidate reaches the approval hold it was on its
// way to (the human approval is exactly the resolution a required review
// asks for). A pending review decision opens the gate only when the
// branch's readable evidence rules a hidden required check out: a required
// review coexists with required checks under the same protection, so on a
// protected branch whose required set is unreadable the gate keeps the
// checks wait — the wait timeout then pauses with a clear desensitized
// reason — whether a review explains the block or not. On a branch with no
// classic protection and no ruleset requirement, nothing CI-shaped can
// hide, and the gate passes, leaving any remaining non-CI merge blocker to
// the existing merge write flow, never as a CI state the checks wait or
// the repair loop would chase.
func (h *Host) blockedVerdict(ctx context.Context, pr protocol.PR) error {
	roll, err := h.prCheckRollup(ctx, pr)
	if err != nil {
		return err
	}
	var failed, pending []string
	for _, c := range roll.checks {
		if !c.Required {
			continue // optional: never explains BLOCKED
		}
		switch c.requirementVerdict() {
		case "failed":
			failed = append(failed, c.checkName())
		case "pending":
			pending = append(pending, c.checkName())
		}
	}
	switch {
	case len(failed) > 0:
		return &ciStateError{job: failed[0], jobs: failed, state: "failed", cause: "completed unsuccessfully"}
	case len(pending) > 0:
		return &ciStateError{job: pending[0], jobs: pending, state: "pending", cause: "is still running"}
	}
	// Every required check GitHub reports for this PR has passed (or none
	// is reported): the block may still come from a required check absent
	// from the rollup, which only the branch rules and classic protection
	// reads can name — the PR-scoped rollup lists reported checks only.
	required, err := h.branchRequiredChecks(ctx)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for _, c := range roll.checks {
		if c.Required {
			present[c.checkName()] = true
		}
	}
	var missing []string
	for name := range required.required {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return &ciStateError{job: missing[0], jobs: missing, state: "pending", cause: "is not reported by GitHub"}
	}
	// A protected branch whose classic required set this credential cannot
	// read may hide an unreported required check, and a pending review does
	// not rule that out — a required review coexists with required checks
	// under the same protection — so the gate keeps the checks wait (the
	// wait timeout then pauses with a desensitized reason) before any
	// review decision is consulted.
	if required.unreadableProtection {
		return &ciStateError{job: "merge state", state: "pending",
			cause:    "is blocked by branch protection whose required checks are not reported and not readable by this credential",
			waitText: "分支保护要求的必需检查尚未上报，且当前凭据无权读取经典分支保护的必需检查清单（该读取需要 admin 权限）；请核对凭据权限后恢复，或等待检查上报后自动继续"}
	}
	// The readable evidence rules a hidden required check out; a review
	// decision on the PR — a review required and not yet given, or changes
	// requested — is the block the approval hold itself resolves: the gate
	// passes so the human sees the candidate.
	if roll.reviewDecision != "" && roll.reviewDecision != "APPROVED" {
		return nil
	}
	// Nothing visible explains the block: not a CI matter.
	return nil
}

// ghGQLCheck is one node of the PR-scoped status check rollup read by
// GraphQL. Unlike the pr view rollup it carries, per entry, whether GitHub
// itself judges the entry required for this PR — the authoritative
// requiredness for classic branch protection, rulesets and GitHub-App-
// pinned requirements alike, which the REST rollup cannot report.
type ghGQLCheck struct {
	ghCheck
	Required bool `json:"isRequired"`
}

// requirementVerdict judges one rollup entry as a branch requirement.
// GitHub counts a required check concluded SKIPPED or NEUTRAL as satisfied
// — such a conclusion cannot explain the block. Commit statuses have no
// such conclusions; everything else is the plain verdict.
func (c ghGQLCheck) requirementVerdict() string {
	if c.State == "" && c.Status == "COMPLETED" &&
		(c.Conclusion == "SKIPPED" || c.Conclusion == "NEUTRAL") {
		return "ok"
	}
	return c.verdict()
}

// prRollup is the PR-scoped requiredness read's result: every reported
// rollup entry with the platform's own requiredness judgment, plus the
// PR's review decision (REVIEW_REQUIRED, CHANGES_REQUESTED, APPROVED, or
// empty when no review is requested or required).
type prRollup struct {
	checks         []ghGQLCheck
	reviewDecision string
}

// prRollupQuery is the PR-scoped requiredness read verified live against
// github.com with an ordinary repo-scoped credential: per rollup entry of
// exactly this PR, the platform's own isRequired judgment (which resolves
// classic protection, rulesets and GitHub-App-pinned requirements alike,
// keyed to this PR's base-branch requirements by the PR number) next to
// the verdict fields, alongside the PR's review decision — the second
// non-admin discriminator that says what a BLOCKED state is about.
const prRollupQuery = "query($after:String,$name:String!,$number:Int!,$owner:String!){" +
	"repository(owner:$owner,name:$name){pullRequest(number:$number){reviewDecision " +
	"statusCheckRollup{contexts(first:100,after:$after){nodes{" +
	"__typename ... on StatusContext{context state isRequired(pullRequestNumber:$number)} " +
	"... on CheckRun{name status conclusion isRequired(pullRequestNumber:$number)}}" +
	"pageInfo{hasNextPage endCursor}}}}}}"

// maxRollupPages bounds how many rollup pages the requiredness read
// follows (100 entries each) before the read fails instead of guessing.
const maxRollupPages = 10

// prCheckRollup reads the PR's status check rollup with per-entry
// requiredness, following pagination up to maxRollupPages. GraphQL-level
// errors surface with their message; the phase names the read.
func (h *Host) prCheckRollup(ctx context.Context, pr protocol.PR) (prRollup, error) {
	owner, name, ok := strings.Cut(h.project.Repo, "/")
	if !ok || owner == "" || name == "" {
		return prRollup{}, &failure{phase: "read pr required checks", cause: "project repo is not owner/name"}
	}
	var roll prRollup
	cursor := ""
	for page := 0; ; page++ {
		args := []string{"api", "graphql", "-f", "query=" + prRollupQuery,
			"-F", "owner=" + owner, "-F", "name=" + name, "-F", "number=" + pr.ID}
		if cursor != "" {
			args = append(args, "-f", "after="+cursor)
		}
		out, err := h.gh(ctx, "read pr required checks", args...)
		if err != nil {
			return prRollup{}, err
		}
		var body struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						ReviewDecision    string `json:"reviewDecision"`
						StatusCheckRollup struct {
							Contexts struct {
								Nodes    []ghGQLCheck `json:"nodes"`
								PageInfo struct {
									HasNextPage bool   `json:"hasNextPage"`
									EndCursor   string `json:"endCursor"`
								} `json:"pageInfo"`
							} `json:"contexts"`
						} `json:"statusCheckRollup"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &body); err != nil {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "unparsable PR rollup response"}
		}
		pr := body.Data.Repository.PullRequest
		roll.reviewDecision = pr.ReviewDecision
		rollup := pr.StatusCheckRollup.Contexts
		roll.checks = append(roll.checks, rollup.Nodes...)
		if !rollup.PageInfo.HasNextPage {
			return roll, nil
		}
		if page+1 >= maxRollupPages {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "PR check rollup exceeds the read bound"}
		}
		if rollup.PageInfo.EndCursor == "" {
			return prRollup{}, &failure{phase: "read pr required checks", cause: "rollup pagination returned no cursor"}
		}
		cursor = rollup.PageInfo.EndCursor
	}
}

// branchRequiredChecks reads the check names the base branch requires,
// the source for required checks absent from the PR's rollup — the one
// thing the PR-scoped requiredness read cannot see, because GitHub lists
// only checks that have reported. Repository and parent rulesets surface
// through the branch rules read. Classic branch protection needs admin on
// its required-check read, but the branch's own `protected` boolean is
// readable by an ordinary credential (verified live against github.com),
// so the branch read first decides whether the classic read can hold
// anything at all: an unprotected branch cannot answer with requirements,
// and the protection read is only made for a protected branch. When a
// protected branch's required-check read answers 404 — unreadable by this
// credential — a classic requirement no check has yet reported cannot be
// enumerated: that fact is reported in unreadableProtection and the BLOCKED
// classification stays conservative (the reported checks remain judged by
// the PR-scoped requiredness; the unexplained block keeps the checks wait),
// never a guessed "no CI".
type branchRequirements struct {
	required             map[string]bool
	unreadableProtection bool
}

func (h *Host) branchRequiredChecks(ctx context.Context) (branchRequirements, error) {
	req := branchRequirements{required: map[string]bool{}}
	// The branch read decides whether classic protection exists at all;
	// every credential with pull access sees this boolean.
	out, err := h.gh(ctx, "read required checks",
		"api", "repos/"+h.project.Repo+"/branches/"+h.project.Base)
	if err != nil {
		if strings.Contains(errString(err), "404") {
			// The base branch itself is gone; the merge flow reports that.
			return req, nil
		}
		return req, err
	}
	var branch struct {
		Protected bool `json:"protected"`
	}
	if err := json.Unmarshal([]byte(out), &branch); err != nil {
		return req, &failure{phase: "read required checks", cause: "unparsable branch response"}
	}
	out, err = h.gh(ctx, "read required checks",
		"api", "repos/"+h.project.Repo+"/rules/branches/"+h.project.Base)
	if err != nil {
		return req, err
	}
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			RequiredStatusChecks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal([]byte(out), &rules); err != nil {
		return req, &failure{phase: "read required checks", cause: "unparsable branch rules response"}
	}
	for _, r := range rules {
		if r.Type != "required_status_checks" {
			continue
		}
		for _, c := range r.Parameters.RequiredStatusChecks {
			req.required[c.Context] = true
		}
	}
	if !branch.Protected {
		return req, nil // no classic protection: nothing more to read
	}
	out, err = h.gh(ctx, "read required checks",
		"api", "repos/"+h.project.Repo+"/branches/"+h.project.Base+"/protection/required_status_checks")
	switch {
	case err == nil:
		var protection struct {
			Contexts []string `json:"contexts"`
		}
		if jsonErr := json.Unmarshal([]byte(out), &protection); jsonErr != nil {
			return req, &failure{phase: "read required checks", cause: "unparsable branch protection response"}
		}
		for _, n := range protection.Contexts {
			req.required[n] = true
		}
	case strings.Contains(errString(err), "404"):
		// The branch is protected but this credential cannot read which
		// checks it requires: a classic requirement no check has yet
		// reported cannot be enumerated here (see above).
		req.unreadableProtection = true
	default:
		return req, err
	}
	return req, nil
}

// checkRequiredCI examines every rollup entry of a required job; a single
// failed or still-running entry blocks the merge even when another entry
// of the same name already succeeded. The refusal lists every job it
// judged: all failed required jobs of a failed gate, every pending one
// (unreported before still running) of a pending gate.
func (h *Host) checkRequiredCI(rollup []ghCheck) error {
	var failed, missing, running []string
required:
	for _, required := range h.project.RequiredCI {
		found, pending := false, false
		for _, c := range rollup {
			if c.checkName() != required {
				continue
			}
			found = true
			switch c.verdict() {
			case "failed":
				failed = append(failed, required)
				continue required
			case "pending":
				pending = true
			}
		}
		if !found {
			missing = append(missing, required)
		} else if pending {
			running = append(running, required)
		}
	}
	switch {
	case len(failed) > 0:
		return &ciStateError{job: failed[0], jobs: failed, state: "failed", cause: "completed unsuccessfully"}
	case len(missing) > 0:
		jobs := append(append([]string(nil), missing...), running...)
		return &ciStateError{job: missing[0], jobs: jobs, state: "pending", cause: "is not reported by GitHub"}
	case len(running) > 0:
		return &ciStateError{job: running[0], jobs: running, state: "pending", cause: "is still running"}
	}
	return nil
}

// Close closes the issue and reads the state back. It is a single attempt;
// the caller decides on retries. Every failure raised after the close
// command was issued reports an attempted write, whatever its cause.
func (h *Host) Close(ctx context.Context, id string) error {
	num, err := issueNumber(id)
	if err != nil {
		return &failure{phase: "close issue", cause: "issue id must be a positive number"}
	}
	if _, err := h.gh(ctx, "close issue", "issue", "close", num, "--repo", h.project.Repo); err != nil {
		return markWrite(err)
	}
	out, err := h.gh(ctx, "verify close",
		"issue", "view", num, "--repo", h.project.Repo, "--json", "state")
	if err != nil {
		return markWrite(err)
	}
	// The receipt is the state field of the JSON, parsed — never a
	// substring: a payload mentioning "CLOSED" in another field is not a
	// closed issue, and an unparsable receipt stays an unknown outcome for
	// reconciliation.
	var readBack struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &readBack); err != nil {
		return markWrite(&failure{phase: "verify close", cause: "unparsable close read back"})
	}
	if readBack.State != "CLOSED" {
		return markWrite(&failure{phase: "verify close", cause: "close command succeeded but the issue is not closed"})
	}
	return nil
}
