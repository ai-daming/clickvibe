package github

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
)

type prMergeCommit struct {
	OID string `json:"oid"`
}

type prIdentity struct {
	Number           int    `json:"number"`
	URL              string `json:"url"`
	Title            string `json:"title"`
	Body             string `json:"body"`
	State            string `json:"state"`
	HeadRefName      string `json:"headRefName"`
	HeadRefOid       string `json:"headRefOid"`
	BaseRefName      string `json:"baseRefName"`
	BaseRefOid       string `json:"baseRefOid"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
	IsDraft          bool   `json:"isDraft"`
}

type prPayload struct {
	prIdentity
	// mergeCommit sits outside prIdentity so the merged-PR readback identity
	// comparison stays stable regardless of its presence.
	MergeCommit *prMergeCommit        `json:"mergeCommit"`
	Checks      []merge.CheckEvidence `json:"statusCheckRollup"`
	// A missing or null flag cannot authorize branch deletion.
	IsCrossRepository *bool `json:"isCrossRepository"`
}

func (p prPayload) crossRepository() bool {
	return p.IsCrossRepository != nil && *p.IsCrossRepository
}

// prFields is the full evidence read reserved for the live merge guard and
// review boundaries: it adds mergeability, gate state and rollup checks. The
// lifecycle read below stays deliberately narrow and carries only the merged
// commit used as reviewed merge-delivery proof; the delivery read stays a
// narrow body read.
const prFields = "number,url,title,body,state,headRefName,headRefOid,baseRefName,baseRefOid,mergeable,mergeStateStatus,isDraft,isCrossRepository,mergeCommit,statusCheckRollup"
const prLifecycleFields = "number,url,state,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository,mergeCommit"
const prDeliveryFields = "number,url,body,state,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository"

func (c *Client) viewPR(ctx context.Context, repo config.Repo, number int, fields string) (prPayload, error) {
	if number <= 0 {
		return prPayload{}, fmt.Errorf("read PR: a positive PR number is required")
	}
	out, err := c.runReadOnly(ctx, repo, "pr", "view", strconv.Itoa(number), "--repo", repoSlug(repo), "--json", fields)
	if err != nil {
		return prPayload{}, fmt.Errorf("read PR #%d: %w", number, err)
	}
	var result prPayload
	if err := json.Unmarshal(out, &result); err != nil {
		return prPayload{}, fmt.Errorf("invalid PR evidence: %w", err)
	}
	if result.Number != number || result.URL == "" || result.HeadRefOid == "" ||
		result.HeadRefName == "" || result.BaseRefOid == "" || result.BaseRefName == "" {
		return prPayload{}, fmt.Errorf("incomplete evidence for PR #%d", number)
	}
	return result, nil
}

// GetPRLifecycle reads the identity and state used at Lead lifecycle boundaries.
func (c *Client) GetPRLifecycle(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	p, err := c.viewPR(ctx, repo, number, prLifecycleFields)
	if err != nil {
		return merge.PullRequest{}, err
	}
	if p.crossRepository() {
		return merge.PullRequest{}, fmt.Errorf("PR #%d head belongs to a different repository", number)
	}
	pr := p.toPR()
	switch pr.State {
	case "open", "closed", "merged":
		return pr, nil
	default:
		return merge.PullRequest{}, fmt.Errorf("PR #%d has invalid lifecycle state", number)
	}
}

// GetPRDelivery reads the identity, state and body used by delivery recovery
// read-back. It deliberately omits mergeability and required-check evidence:
// CI gate reads stay reserved for the review and merge boundaries, so a
// delivery read-back is a narrow body read even for a PR discovered by
// branch.
func (c *Client) GetPRDelivery(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	p, err := c.viewPR(ctx, repo, number, prDeliveryFields)
	if err != nil {
		return merge.PullRequest{}, err
	}
	if p.crossRepository() {
		return merge.PullRequest{}, fmt.Errorf("PR #%d head belongs to a different repository", number)
	}
	pr := p.toPR()
	switch pr.State {
	case "open", "closed", "merged":
		return pr, nil
	default:
		return merge.PullRequest{}, fmt.Errorf("PR #%d has invalid lifecycle state", number)
	}
}

func (c *Client) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	p, err := c.viewPR(ctx, repo, number, prFields)
	if err != nil {
		return merge.PullRequest{}, err
	}
	pr := p.toPR()
	if p.crossRepository() {
		return merge.PullRequest{}, fmt.Errorf("PR #%d head belongs to a different repository", number)
	}
	if pr.State != "open" {
		return pr, nil
	}
	if p.Mergeable == "CONFLICTING" || p.MergeStateStatus == "DIRTY" || p.IsDraft {
		pr.Conflicting = true
		return pr, nil
	}
	if p.Mergeable != "MERGEABLE" || p.MergeStateStatus == "UNKNOWN" {
		pr.ChecksPending = true
		return pr, nil
	}

	out, err := c.runReadOnly(ctx, repo, "pr", "checks", strconv.Itoa(number), "--repo", repoSlug(repo),
		"--required", "--json", "bucket,state,name")
	var exit *commandError
	noChecks := errors.As(err, &exit) && exit.noChecks
	if err != nil && !noChecks {
		return merge.PullRequest{}, fmt.Errorf("read required checks of PR #%d: %w", number, err)
	}
	latest, err := c.viewPR(ctx, repo, number, prFields)
	if err != nil {
		return merge.PullRequest{}, err
	}
	if latest.crossRepository() {
		return merge.PullRequest{}, fmt.Errorf("PR #%d head belongs to a different repository", number)
	}
	if p.prIdentity != latest.prIdentity {
		pr = latest.toPR()
		pr.ChecksPending = pr.State == "open"
		pr.Conflicting = latest.IsDraft || latest.Mergeable == "CONFLICTING" || latest.MergeStateStatus == "DIRTY"
		return pr, nil
	}
	pr = latest.toPR()
	pr.ChecksGreen, pr.ChecksPending, pr.RequiredFailedChecks, err = checkGateWithFailures(p.MergeStateStatus, out, noChecks, latest.Checks)
	return pr, err
}

func (p prPayload) toPR() merge.PullRequest {
	return merge.PullRequest{
		Number: p.Number, URL: p.URL, Title: p.Title, Body: p.Body, State: strings.ToLower(p.State),
		HeadBranch: p.HeadRefName, HeadSHA: p.HeadRefOid, BaseBranch: p.BaseRefName, BaseSHA: p.BaseRefOid,
		Mergeable: p.Mergeable, MergeStatus: p.MergeStateStatus, IsDraft: p.IsDraft, Checks: p.Checks,
		MergeCommitOID: p.mergeCommitOID(), SameRepositoryHead: p.IsCrossRepository != nil && !*p.IsCrossRepository,
	}
}

// mergeCommitOID exposes the merged commit OID only for a merged snapshot:
// an open PR has no merge commit, so its OID stays empty.
func (p prPayload) mergeCommitOID() string {
	if !strings.EqualFold(p.State, "merged") || p.MergeCommit == nil {
		return ""
	}
	return p.MergeCommit.OID
}

type checkPayload struct {
	Bucket string `json:"bucket"`
	State  string `json:"state"`
	Name   string `json:"name"`
}

func checkGate(mergeStatus string, out []byte, noChecks bool, rollup []merge.CheckEvidence) (green, pending bool, err error) {
	green, pending, _, err = checkGateWithFailures(mergeStatus, out, noChecks, rollup)
	return green, pending, err
}

// "No required checks reported" can also mean expected contexts have not
// reported yet. Only a CLEAN GitHub merge state proves an empty gate.
func checkGateWithFailures(mergeStatus string, out []byte, noChecks bool, rollup []merge.CheckEvidence) (green, pending bool, failures []merge.CheckEvidence, err error) {
	var checks []checkPayload
	if !noChecks {
		if err := json.Unmarshal(out, &checks); err != nil || checks == nil {
			return false, false, nil, fmt.Errorf("invalid required-check evidence")
		}
	}
	// Validate every required entry before deciding so a failure cannot mask
	// malformed evidence that appears later in the list. Required failures
	// still take priority over pending checks in either input order.
	requiredFailed := false
	requiredPending := false
	for _, check := range checks {
		switch strings.ToLower(strings.TrimSpace(check.Bucket)) {
		case "pass", "skipping":
		case "pending":
			requiredPending = true
		case "fail", "cancel":
			requiredFailed = true
		default:
			return false, false, nil, fmt.Errorf("unknown required-check state")
		}
	}
	if requiredFailed {
		return false, false, requiredFailedChecks(checks), nil
	}
	if requiredPending {
		return false, true, nil, nil
	}
	if mergeStatus == "CLEAN" || (len(checks) > 0 && mergeStatus == "HAS_HOOKS") {
		return true, false, nil, nil
	}
	if mergeStatus == "BLOCKED" || mergeStatus == "UNKNOWN" || mergeStatus == "BEHIND" {
		return false, true, nil, nil
	}
	if mergeStatus == "UNSTABLE" {
		return unstableFallbackGate(rollup)
	}
	return false, false, nil, nil
}

// unstableFallbackGate consumes the ordinary rollup only when GitHub reports
// UNSTABLE without required-check failures. Any pending or indeterminate rollup
// evidence keeps the gate pending so missing check state is never treated as a
// confirmed failure or as green. A fully terminal rollup follows the existing
// failure path; its failures remain available through PullRequest.Checks for
// diagnostics, never as confirmed required failures.
func unstableFallbackGate(rollup []merge.CheckEvidence) (green, pending bool, failures []merge.CheckEvidence, err error) {
	if len(rollup) == 0 {
		return false, true, nil, nil
	}
	allTerminal := true
	for _, check := range rollup {
		if checkEvidencePending(check) {
			return false, true, nil, nil
		}
		if !checkEvidenceTerminal(check) {
			allTerminal = false
		}
	}
	if !allTerminal {
		return false, true, nil, nil
	}
	return false, false, nil, nil
}

func checkEvidencePending(check merge.CheckEvidence) bool {
	for _, value := range []string{check.State, check.Status, check.Conclusion} {
		switch strings.ToUpper(strings.TrimSpace(value)) {
		case "PENDING", "EXPECTED", "QUEUED", "IN_PROGRESS", "WAITING", "REQUESTED":
			return true
		}
	}
	return false
}

func checkEvidenceTerminal(check merge.CheckEvidence) bool {
	for _, value := range []string{check.Status, check.State, check.Conclusion} {
		switch strings.ToUpper(strings.TrimSpace(value)) {
		case "COMPLETED", "SUCCESS", "FAILURE", "ERROR", "NEUTRAL", "CANCELLED", "TIMED_OUT", "ACTION_REQUIRED", "SKIPPED", "STALE", "STARTUP_FAILURE":
			return true
		}
	}
	return false
}

func requiredFailedChecks(checks []checkPayload) []merge.CheckEvidence {
	var failures []merge.CheckEvidence
	for _, check := range checks {
		if strings.TrimSpace(check.Name) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(check.Bucket)) {
		case "fail":
			failures = append(failures, merge.CheckEvidence{Name: check.Name, Conclusion: check.State})
		case "cancel":
			failures = append(failures, merge.CheckEvidence{Name: check.Name, Conclusion: "CANCELLED"})
		}
	}
	return failures
}

func (c *Client) MergePR(ctx context.Context, repo config.Repo, number int, expectedHead string) error {
	if number <= 0 || expectedHead == "" {
		return fmt.Errorf("merge requires a PR number and the reviewed HEAD")
	}
	// The synchronous REST endpoint pins the HEAD and returns the observed merge
	// result. The CLI merge command can succeed after only adding a queue entry.
	path := "repos/" + repoSlug(repo) + "/pulls/" + strconv.Itoa(number) + "/merge"
	out, err := c.api(ctx, repo, path, "--method", "PUT", "-f", "sha="+expectedHead, "-f", "merge_method=merge")
	if err != nil {
		return err
	}
	var result struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	if err := json.Unmarshal(out, &result); err != nil || !result.Merged || result.SHA == "" {
		return fmt.Errorf("GitHub did not confirm a completed merge")
	}
	return nil
}

type restRef struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

type restPR struct {
	Number  int     `json:"number"`
	HTMLURL string  `json:"html_url"`
	Title   string  `json:"title"`
	Body    string  `json:"body"`
	State   string  `json:"state"`
	Head    restRef `json:"head"`
	Base    restRef `json:"base"`
}

func (c *Client) CreatePR(ctx context.Context, repo config.Repo, head, title, body string) (merge.PullRequest, error) {
	out, err := c.api(ctx, repo, "repos/"+repoSlug(repo)+"/pulls", "--method", "POST",
		"-f", "head="+head, "-f", "base="+repo.BaseBranch, "-f", "title="+title, "-f", "body="+body)
	if err != nil {
		return merge.PullRequest{}, fmt.Errorf("create PR: %w", err)
	}
	var p restPR
	if err := json.Unmarshal(out, &p); err != nil || !matchesPR(p, repo, head) || p.State != "open" {
		return merge.PullRequest{}, fmt.Errorf("GitHub did not confirm the new PR identity")
	}
	return merge.PullRequest{
		Number: p.Number, URL: p.HTMLURL, Title: p.Title, Body: p.Body, State: p.State, HeadSHA: p.Head.SHA,
		HeadBranch: p.Head.Ref, BaseSHA: p.Base.SHA, BaseBranch: p.Base.Ref,
	}, nil
}

// prBodyReadbackError marks a single-shot PR body edit that failed with the
// known statusless GraphQL server diagnostic: the write outcome is uncertain,
// but the failure is not transport-transient, so only an authoritative
// readback — never an automatic replay — may settle it. It delegates to the
// untouched commandError so the bounded redacted cause and typed evidence
// stay identical to every other single-shot failure.
type prBodyReadbackError struct{ cause *commandError }

func (e *prBodyReadbackError) Error() string { return e.cause.Error() }
func (e *prBodyReadbackError) Unwrap() error { return e.cause }

// prBodyGraphQLNoStatusPattern matches the known GraphQL server diagnostic at
// the start of a stderr line, without any explicit HTTP status.
var prBodyGraphQLNoStatusPattern = regexp.MustCompile(`(?im)^graphql: something went wrong while executing your query\b`)

// prBodyReadbackHTTPStatusPattern vetoes the readback-only class when the
// complete capture carries an explicit HTTP status token (HTTP 200,
// HTTP 302, HTTP/2 403, ...). These responses keep their existing
// classification, including the transport-uncertain 499 and 5xx cases.
var prBodyReadbackHTTPStatusPattern = regexp.MustCompile(`(?i)\bhttp(?:/[0-9.]+)?[[:space:]]+[1-5][0-9]{2}\b`)

// prBodyRejectionLinePattern conservatively rejects statusless stderr lines
// that name a definitive client-side rejection (auth, permission, not
// accessible, validation, rate limit), optionally prefixed with
// graphql:/gh:. Such lines are permanent failures, never uncertain writes.
var prBodyRejectionLinePattern = regexp.MustCompile(`(?im)^[[:blank:]]*(?:(?:graphql|gh):[[:blank:]]*)?(?:bad credentials|requires authentication|forbidden|permission denied|resource not accessible|validation failed|api rate limit exceeded)\b`)

// prBodyReadbackUncertain classifies one single-shot PR body edit failure as
// readback-only. Everything else — missing command evidence, truncated
// captures, explicit HTTP status tokens, statusless rejection lines, mixed
// transport or permanent signals — keeps the established classification
// untouched. Both veto checks run on the complete source, never on a
// whitespace-folded copy.
func prBodyReadbackUncertain(err error) *prBodyReadbackError {
	var exit *commandError
	if !errors.As(err, &exit) || exit.code != 1 || exit.transientPRBodyUpdate {
		return nil
	}
	source, complete := exit.capture.Source()
	if !complete || !prBodyGraphQLNoStatusPattern.MatchString(source) {
		return nil
	}
	if prBodyReadbackHTTPStatusPattern.MatchString(source) || prBodyRejectionLinePattern.MatchString(source) {
		return nil
	}
	return &prBodyReadbackError{cause: exit}
}

func (c *Client) UpdatePRBody(ctx context.Context, repo config.Repo, number int, body string) error {
	if number <= 0 {
		return fmt.Errorf("update PR body requires a PR number")
	}
	_, err := c.run(ctx, repo, "pr", "edit", strconv.Itoa(number), "--repo", repoSlug(repo), "--body="+body)
	if err != nil {
		if readback := prBodyReadbackUncertain(err); readback != nil {
			return fmt.Errorf("update PR #%d body: %w", number, readback)
		}
		return fmt.Errorf("update PR #%d body: %w", number, err)
	}
	return nil
}

func matchesPR(p restPR, repo config.Repo, head string) bool {
	return p.Number > 0 && p.HTMLURL != "" && p.Head.Ref == head && p.Head.SHA != "" && p.Base.Ref == repo.BaseBranch &&
		strings.EqualFold(p.Head.Repo.FullName, repo.Repo) && strings.EqualFold(p.Base.Repo.FullName, repo.Repo)
}

func (c *Client) FindPR(ctx context.Context, repo config.Repo, head string) (merge.PullRequest, bool, error) {
	owner, _, _ := strings.Cut(repo.Repo, "/")
	rows, err := fetchPages[restPR](ctx, c, repo, "repos/"+repoSlug(repo)+"/pulls",
		"state=all", "head="+owner+":"+head)
	if err != nil {
		return merge.PullRequest{}, false, err
	}
	var candidate int
	for _, p := range rows {
		if !matchesPR(p, repo, head) || candidate != 0 {
			return merge.PullRequest{}, false, fmt.Errorf("GitHub branch has an ambiguous PR identity")
		}
		candidate = p.Number
	}
	if candidate == 0 {
		return merge.PullRequest{}, false, nil
	}
	// The recovered PR is confirmed with the narrow delivery read: identity,
	// state and body without any CI gate query.
	pr, err := c.GetPRDelivery(ctx, repo, candidate)
	return pr, err == nil, err
}

// restCommit is the projection of the repo-scoped Git commit endpoint used
// as merge evidence. The daemon reads an exact, already-observed commit OID;
// it never resolves symbolic refs here.
type restCommit struct {
	SHA     string `json:"sha"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

// GetCommit performs the phase-local, repo-scoped exact GET
// repos/{repo}/git/commits/{oid} for one already-observed commit OID and
// returns its identity plus the ordered parent SHAs. It is a pure read: the
// apiGET wrapper may retry transient failures but the endpoint is never
// used for writes. Wire integrity is enforced here — the identifier must be
// a full 40-hex OID, the response SHA must be the requested one and every
// parent must be a full OID — while the delivery policy (identity against
// the PR snapshot, ordered parents against the frozen pair) stays in the
// runner. Error text never echoes remote SHA strings. Missing evidence is
// an error, not an empty result: callers must fail closed.
func (c *Client) GetCommit(ctx context.Context, repo config.Repo, oid string) (merge.Commit, error) {
	if !merge.ValidCommitOID(oid) {
		return merge.Commit{}, fmt.Errorf("read merged commit: the reported commit identifier is not a full Git OID")
	}
	out, err := c.apiGET(ctx, repo, "repos/"+repoSlug(repo)+"/git/commits/"+oid)
	if err != nil {
		return merge.Commit{}, fmt.Errorf("read merged commit: %w", err)
	}
	var result restCommit
	if err := json.Unmarshal(out, &result); err != nil {
		return merge.Commit{}, fmt.Errorf("invalid merged-commit evidence: %w", err)
	}
	if !merge.ValidCommitOID(result.SHA) || result.SHA != oid {
		return merge.Commit{}, fmt.Errorf("GitHub returned a commit other than the requested merged commit")
	}
	commit := merge.Commit{SHA: result.SHA}
	for _, parent := range result.Parents {
		if !merge.ValidCommitOID(parent.SHA) {
			return merge.Commit{}, fmt.Errorf("invalid merged-commit evidence: malformed parent identifier")
		}
		commit.Parents = append(commit.Parents, parent.SHA)
	}
	return commit, nil
}

func (c *Client) GetBranchSHA(ctx context.Context, repo config.Repo, branch string) (string, bool, error) {
	path := "repos/" + repoSlug(repo) + "/git/ref/heads/" + url.PathEscape(branch)
	var result struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	err := c.fetchAPI(ctx, repo, path, &result)
	var exit *commandError
	if errors.As(err, &exit) && exit.notFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if result.Ref != "refs/heads/"+branch || result.Object.Type != "commit" || result.Object.SHA == "" {
		return "", false, fmt.Errorf("GitHub did not confirm exact branch identity")
	}
	return result.Object.SHA, true, nil
}

// DeleteBranch deletes one exact branch ref in the configured repository.
// GitHub may already have deleted it automatically when the PR merged.
func (c *Client) DeleteBranch(ctx context.Context, repo config.Repo, branch string) error {
	if branch == "" {
		return fmt.Errorf("delete remote branch: a branch name is required")
	}
	path := "repos/" + repoSlug(repo) + "/git/refs/heads/" + url.PathEscape(branch)
	out, err := c.commandWithResult(ctx, repo, ModeSingle, 1, branchAlreadyDeleted,
		"gh", "api", "--hostname", "github.com", path, "--method", "DELETE", "--include")
	if err == nil {
		return nil
	}
	if status, _ := includedAPIResponse(out); status != 0 {
		return fmt.Errorf("delete remote branch (HTTP %d): %w", status, err)
	}
	var exit *commandError
	if errors.As(err, &exit) && exit.detail == "" {
		return fmt.Errorf("delete remote branch: gh returned no diagnostic output; check CLI authentication and connectivity: %w", err)
	}
	return fmt.Errorf("delete remote branch: %w", err)
}

func branchAlreadyDeleted(out []byte) bool {
	status, body := includedAPIResponse(out)
	switch status {
	case http.StatusNotFound:
		return true
	case http.StatusUnprocessableEntity:
		var response struct {
			Message string `json:"message"`
		}
		return json.Unmarshal(body, &response) == nil && response.Message == "Reference does not exist"
	default:
		return false
	}
}

// includedAPIResponse reads the status from gh api --include framing, before
// any stderr redaction or truncation. Error text and body contents cannot
// substitute for the response status. Headers and body stay local.
func includedAPIResponse(out []byte) (int, []byte) {
	line, headersAndBody, ok := bytes.Cut(out, []byte("\n"))
	if !ok {
		return 0, nil
	}
	protocol, rest, _ := strings.Cut(string(line), " ")
	if _, _, ok := http.ParseHTTPVersion(protocol); !ok {
		return 0, nil
	}
	code, _, _ := strings.Cut(strings.TrimSuffix(rest, "\r"), " ")
	if len(code) != 3 {
		return 0, nil
	}
	status, err := strconv.Atoi(code)
	if err != nil || status < 100 || status > 599 {
		return 0, nil
	}
	// gh writes the status line with LF and the headers with CRLF. Read
	// through the blank header line and keep any buffered body bytes.
	source := bytes.NewReader(headersAndBody)
	buffered := bufio.NewReader(source)
	if _, err := textproto.NewReader(buffered).ReadMIMEHeader(); err != nil {
		return 0, nil
	}
	consumed := len(headersAndBody) - source.Len() - buffered.Buffered()
	return status, headersAndBody[consumed:]
}
