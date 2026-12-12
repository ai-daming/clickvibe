package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

type Comment = codehost.Comment

type commentPayload struct {
	ID        int64         `json:"id"`
	Body      string        `json:"body"`
	User      *actorPayload `json:"user"`
	CreatedAt time.Time     `json:"created_at"`
	HTMLURL   string        `json:"html_url"`
	// IssueURL is decoded only as identity evidence for the audit read-back
	// below; the ordinary comment reads never interpret it.
	IssueURL string `json:"issue_url"`
}

func (p commentPayload) toComment() Comment {
	author := ""
	if p.User != nil {
		author = p.User.Login
	}
	return Comment{ID: p.ID, Author: author, Body: p.Body, CreatedAt: p.CreatedAt}
}

// Comments lists all comments of an issue (or PR — same endpoint), following
// every page. A nonempty result that fails to decode is an error so callers
// (e.g. the github_comment feedback channel) fail closed instead of silently
// missing a responder reply.
func (c *Client) Comments(ctx context.Context, repo config.Repo, number int) ([]Comment, error) {
	out, err := c.apiGET(ctx, repo,
		"repos/"+repoSlug(repo)+"/issues/"+strconv.Itoa(number)+"/comments",
		"--paginate", "--slurp",
		"-f", "per_page=100",
	)
	if err != nil {
		return nil, fmt.Errorf("github: comments of %s#%d: %w", repoSlug(repo), number, err)
	}
	var pages [][]commentPayload
	if err := json.Unmarshal(out, &pages); err != nil {
		return nil, fmt.Errorf("github: decode comments of %s#%d: %w", repoSlug(repo), number, err)
	}
	comments := make([]Comment, 0, 16)
	for _, page := range pages {
		for _, p := range page {
			comments = append(comments, p.toComment())
		}
	}
	return comments, nil
}

// auditCommentMaxPages bounds how many listing pages the audit read-back
// will scan, one explicit per_page/page GET each: absence requires a short
// page that proves the listing complete, and the cap keeps the scan bounded
// by construction instead of trusting an unbounded paginated fetch.
const (
	auditCommentReadTime = 15 * time.Second
	auditCommentPageSize = 100
	auditCommentMaxPages = 10
)

// AuditCommentLookup is the conclusive outcome of the read-only audit
// milestone comment lookup.
type AuditCommentLookup struct {
	// Found reports a single conclusive match. Found=false with a nil error
	// is proven absence over a complete read-back — the only outcome the
	// durable publisher may treat as a replay candidate.
	Found bool
	// Comment identifies the matched milestone comment; never set on absence.
	Comment Comment
}

// auditCommentIdentityMatches verifies a marker-matched comment row came
// back for the requested repository and issue, so a misrouted or fabricated
// response can never ground audit evidence. Empty or foreign issue_url
// identity fails closed.
func auditCommentIdentityMatches(row commentPayload, slug string, issue int) bool {
	u, err := url.Parse(row.IssueURL)
	if err != nil || u.Scheme != "https" || u.Hostname() != "api.github.com" {
		return false
	}
	return strings.EqualFold(strings.Trim(u.Path, "/"), "repos/"+slug+"/issues/"+strconv.Itoa(issue))
}

// FindAuditCommentForReconciliation is the bounded pure read that settles
// whether the milestone comment carrying the exact audit marker line exists
// on issue number. Only audit recovery calls this read; it performs exactly
// one GitHub path — the issue comments listing, one explicit per_page/page
// GET at a time under a scoped context, capped like the review lookup — and
// no extra reads unless a candidate match then needs its ownership resolved.
//
// Replay permission requires evidence that cannot be wrong: every page must
// decode as an identity-bearing row array — a JSON null envelope, a null row
// or a row without an ID cannot rule out an existing marker and fails
// closed — and absence is concluded only from a short page, so the listing
// was complete. The conclusive evidence semantics, shared with the PR review
// lookup:
//
//   - Found=true carries the single comment whose body carries the marker
//     as one exact standalone line, whose identity names the requested
//     issue, and whose author was verified against the publishing identity
//     (the marker grammar is derivable by any issue reader, so a copied
//     marker is never owned evidence).
//   - Found=false with a nil error is proven absence: the scan completed on
//     a short page within the page bound and matched nothing.
//   - Any error is inconclusive and never a replay candidate. Classify it
//     with gitexec.FailureClassOf: typed network read failures carry the
//     CLI evidence class, definitive conflicting or malformed evidence
//     carries FailureDeterministic explicitly — two comments carrying one
//     marker, a match outside the requested issue, an unidentifiable row,
//     a foreign author, undecodable envelopes or rows, or the page limit
//     reached.
func (c *Client) FindAuditCommentForReconciliation(ctx context.Context, repo config.Repo, issue int, marker string) (AuditCommentLookup, error) {
	if !validRepo(repo.Repo) {
		return AuditCommentLookup{}, errors.New("audit comment lookup: invalid repository identity")
	}
	if issue <= 0 {
		return AuditCommentLookup{}, errors.New("audit comment lookup: invalid issue number")
	}
	canonical, ok := canonicalAuditMarker(marker)
	if !ok {
		return AuditCommentLookup{}, errors.New("audit comment lookup: marker is not a canonical audit marker line")
	}
	ctx, cancel := context.WithTimeout(ctx, auditCommentReadTime)
	defer cancel()
	var match commentPayload
	found := false
	for page := 1; page <= auditCommentMaxPages; page++ {
		path := fmt.Sprintf("repos/%s/issues/%d/comments?per_page=%d&page=%d", repoSlug(repo), issue, auditCommentPageSize, page)
		out, err := c.apiGET(ctx, repo, path)
		if err != nil {
			return AuditCommentLookup{}, fmt.Errorf("audit comment lookup: could not list comments: %w", err)
		}
		var rows []commentPayload
		if !utf8.Valid(out) || json.Unmarshal(out, &rows) != nil || rows == nil || len(rows) > auditCommentPageSize {
			return AuditCommentLookup{}, definitiveAuditEvidence(errors.New("audit comment lookup: invalid GitHub comments response"))
		}
		for _, row := range rows {
			if row.ID <= 0 {
				return AuditCommentLookup{}, definitiveAuditEvidence(errors.New("audit comment lookup: GitHub returned an unidentifiable milestone comment"))
			}
			if !bodyHasAuditMarkerLine(row.Body, canonical) {
				continue
			}
			if found {
				return AuditCommentLookup{}, definitiveAuditEvidence(errors.New("audit comment lookup: audit marker matched multiple milestone comments"))
			}
			if !auditCommentIdentityMatches(row, repo.Repo, issue) {
				return AuditCommentLookup{}, definitiveAuditEvidence(errors.New("audit comment lookup: marker match does not identify the requested issue"))
			}
			match, found = row, true
		}
		if len(rows) < auditCommentPageSize {
			if !found {
				return AuditCommentLookup{}, nil
			}
			author := ""
			if match.User != nil {
				author = match.User.Login
			}
			if err := c.verifyAuditMarkerOwnership(ctx, repo, "audit comment lookup", author); err != nil {
				return AuditCommentLookup{}, err
			}
			return AuditCommentLookup{Found: true, Comment: match.toComment()}, nil
		}
	}
	return AuditCommentLookup{}, definitiveAuditEvidence(errors.New("audit comment lookup: comment page limit reached"))
}

// PostComment publishes body on issue number and returns the created comment.
// The body travels as a gh -f argument (never through a shell), so newlines
// and hidden markers such as `<!-- clickvibe:attention ... -->` are safe.
func (c *Client) PostComment(ctx context.Context, repo config.Repo, number int, body string) (Comment, error) {
	out, err := c.api(ctx, repo,
		"repos/"+repoSlug(repo)+"/issues/"+strconv.Itoa(number)+"/comments",
		"-X", "POST",
		"-f", "body="+body,
	)
	if err != nil {
		return Comment{}, fmt.Errorf("github: post comment on %s#%d: %w", repoSlug(repo), number, err)
	}
	var p commentPayload
	if err := json.Unmarshal(out, &p); err != nil {
		return Comment{}, fmt.Errorf("github: decode posted comment on %s#%d: %w", repoSlug(repo), number, err)
	}
	return p.toComment(), nil
}

// Actor returns the login gh is authenticated as under repo's identity.
func (c *Client) Actor(ctx context.Context, repo config.Repo) (string, error) {
	out, err := c.apiGET(ctx, repo, "user", "--jq", ".login")
	if err != nil {
		return "", fmt.Errorf("github: resolve actor for %s: %w", repoSlug(repo), err)
	}
	login := strings.TrimSpace(string(out))
	if login == "" || login == "null" {
		return "", fmt.Errorf("github: empty actor for %s", repoSlug(repo))
	}
	return login, nil
}
