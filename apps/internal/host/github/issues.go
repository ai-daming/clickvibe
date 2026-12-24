package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const issueFields = `number title body url state createdAt
 labels(first: 100) { nodes { name } pageInfo { hasNextPage } }
 blockedBy(first: 100) { nodes { number state repository { nameWithOwner } } pageInfo { hasNextPage } }`

type pageInfo struct {
	HasNextPage bool
	EndCursor   string
}

type issueNode struct {
	ghIssue
	Labels struct {
		Nodes    []ghLabel
		PageInfo pageInfo
	} `json:"labels"`
	BlockedBy struct {
		Nodes []struct {
			State      string
			Number     int
			Repository struct{ NameWithOwner string }
		}
		PageInfo *pageInfo
	}
}

func listFailure(cause string) error { return &failure{phase: "list issues", cause: cause} }

func (n issueNode) issue() (protocol.Issue, error) {
	if n.Number <= 0 || n.CreatedAt.IsZero() || (n.State != "OPEN" && n.State != "CLOSED") || n.Labels.Nodes == nil || n.Labels.PageInfo.HasNextPage {
		return protocol.Issue{}, listFailure("incomplete issue or labels")
	}
	n.ghIssue.Labels = n.Labels.Nodes
	i := n.toIssue()
	b := n.BlockedBy
	if b.Nodes == nil || b.PageInfo == nil {
		return protocol.Issue{}, listFailure("incomplete blockedBy response")
	}
	i.OpenBlockers = []string{}
	for _, d := range b.Nodes {
		if d.State == "CLOSED" {
			continue
		}
		if d.State != "OPEN" || d.Number <= 0 || d.Repository.NameWithOwner == "" {
			return protocol.Issue{}, listFailure("invalid blockedBy reference")
		}
		i.OpenBlockers = append(i.OpenBlockers, fmt.Sprintf("%s#%d", d.Repository.NameWithOwner, d.Number))
	}
	// A truncated connection proves blockage if we saw an open issue, but
	// cannot prove eligibility. Leave that case to the full REST read.
	if len(i.OpenBlockers) == 0 && b.PageInfo.HasNextPage {
		i.OpenBlockers = nil
	}
	return i, nil
}

// graphIssues accepts only complete results. gh normally reports GraphQL
// errors on stderr, but a successful exit can still carry partial data.
func (h *Host) graphIssues(ctx context.Context, query string, dst any, vars ...string) error {
	owner, name, ok := strings.Cut(h.project.Repo, "/")
	if !ok || owner == "" || name == "" {
		return listFailure("expected owner/repo")
	}
	args := []string{"api", "graphql", "-f", "owner=" + owner, "-f", "name=" + name, "-f", "query=" + strings.Join(strings.Fields(query), " ")}
	for _, v := range vars {
		args = append(args, "-f", v)
	}
	out, err := h.gh(ctx, "list issues", args...)
	if err != nil {
		return err
	}
	var resp struct {
		Data   struct{ Repository json.RawMessage }
		Errors []struct{ Type, Message string }
	}
	if json.Unmarshal([]byte(out), &resp) != nil {
		return listFailure("unparsable GraphQL response")
	}
	if len(resp.Errors) > 0 {
		var reasons []string
		for _, e := range resp.Errors {
			reasons = append(reasons, e.Type+" "+e.Message)
		}
		return newFailure("list issues", nil, strings.Join(reasons, "\n"))
	}
	if string(resp.Data.Repository) == "null" || json.Unmarshal(resp.Data.Repository, dst) != nil {
		return listFailure("missing or invalid repository")
	}
	return nil
}

// LatestOpen avoids downloading a project's backlog on first enrollment.
func (h *Host) LatestOpen(ctx context.Context) (time.Time, error) {
	var r struct {
		Issues struct {
			Nodes []struct{ CreatedAt time.Time }
		}
	}
	err := h.graphIssues(ctx, `query($owner: String!, $name: String!) {
 repository(owner: $owner, name: $name) {
 issues(first: 1, states: [OPEN], orderBy: {field: CREATED_AT, direction: DESC}) { nodes { createdAt } }
 } }`, &r)
	if err != nil {
		return time.Time{}, err
	}
	if r.Issues.Nodes == nil || (len(r.Issues.Nodes) > 0 && r.Issues.Nodes[0].CreatedAt.IsZero()) {
		return time.Time{}, listFailure("missing latest issue creation time")
	}
	if len(r.Issues.Nodes) == 0 {
		return time.Time{}, nil
	}
	return r.Issues.Nodes[0].CreatedAt.UTC(), nil
}

func (h *Host) List(ctx context.Context) ([]protocol.Issue, error) {
	var all []protocol.Issue
	for page, err := range h.OpenIssues(ctx, time.Time{}, nil) {
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
	}
	return all, nil
}

func (h *Host) OpenIssues(ctx context.Context, since time.Time, prior []string) iter.Seq2[[]protocol.Issue, error] {
	return func(yield func([]protocol.Issue, error) bool) {
		for ids := range slices.Chunk(prior, 50) {
			page, err := h.priorPage(ctx, ids)
			if !yield(page, err) || err != nil {
				return
			}
		}
		var cursor string
		for {
			page, next, err := h.openPage(ctx, since, cursor)
			if !yield(page, err) || err != nil || next == "" {
				return
			}
			cursor = next
		}
	}
}

func (h *Host) openPage(ctx context.Context, since time.Time, after string) ([]protocol.Issue, string, error) {
	var vars []string
	labelDecl, labels := "", ""
	if h.project.RequiredLabel != "" {
		labelDecl = ", $label: String!"
		labels = ", labels: [$label]"
		vars = append(vars, "label="+h.project.RequiredLabel)
	}
	if !since.IsZero() {
		vars = append(vars, "since="+since.UTC().Format(time.RFC3339))
	}
	if after != "" {
		vars = append(vars, "after="+after)
	}
	query := `query($owner: String!, $name: String!, $since: DateTime, $after: String` + labelDecl + `) {
 repository(owner: $owner, name: $name) {
 issues(first: 50, after: $after, orderBy: {field: CREATED_AT, direction: ASC},
 filterBy: {states: [OPEN], since: $since` + labels + `}) {
 nodes { ` + issueFields + ` } pageInfo { hasNextPage endCursor }
 } } }`
	var r struct {
		Issues struct {
			Nodes    []issueNode
			PageInfo *pageInfo
		}
	}
	if err := h.graphIssues(ctx, query, &r, vars...); err != nil {
		return nil, "", err
	}
	info := r.Issues.PageInfo
	if info == nil || r.Issues.Nodes == nil {
		return nil, "", listFailure("incomplete issue page")
	}
	next := ""
	if info.HasNextPage {
		next = info.EndCursor
		if next == "" || next == after {
			return nil, "", listFailure("invalid issue cursor")
		}
	}
	page := make([]protocol.Issue, 0, len(r.Issues.Nodes))
	for _, node := range r.Issues.Nodes {
		i, err := node.issue()
		if err != nil {
			return nil, "", err
		}
		page = append(page, i)
	}
	return page, next, nil
}

// HistoryIssues reads one page of a project's issues in every host state,
// oldest first (#843). cursor is "" for the first page and an opaque
// NextCursor token afterwards; "" with no further page means the listing
// is complete. The caller decides which issues are historical: this source
// stays a plain paged read, so a cancelled issue that is still open on the
// host can still reach the Server's terminal-state judgment.
func (h *Host) HistoryIssues(ctx context.Context, cursor string) ([]protocol.Issue, string, error) {
	var after string
	if cursor != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || !utf8.Valid(decoded) {
			return nil, "", listFailure("invalid history cursor")
		}
		after = string(decoded)
	}
	var vars []string
	labelDecl, labels := "", ""
	if h.project.RequiredLabel != "" {
		labelDecl = ", $label: String!"
		labels = ", labels: [$label]"
		vars = append(vars, "label="+h.project.RequiredLabel)
	}
	if after != "" {
		vars = append(vars, "after="+after)
	}
	query := `query($owner: String!, $name: String!, $after: String` + labelDecl + `) {
 repository(owner: $owner, name: $name) {
 issues(first: 50, after: $after, orderBy: {field: CREATED_AT, direction: ASC},
 filterBy: {states: [OPEN, CLOSED]` + labels + `}) {
 nodes { ` + issueFields + ` } pageInfo { hasNextPage endCursor }
 } } }`
	var r struct {
		Issues struct {
			Nodes    []issueNode
			PageInfo *pageInfo
		}
	}
	if err := h.graphIssues(ctx, query, &r, vars...); err != nil {
		return nil, "", err
	}
	info := r.Issues.PageInfo
	if info == nil || r.Issues.Nodes == nil {
		return nil, "", listFailure("incomplete issue page")
	}
	next := ""
	if info.HasNextPage {
		if info.EndCursor == "" || info.EndCursor == after {
			return nil, "", listFailure("invalid issue cursor")
		}
		next = base64.RawURLEncoding.EncodeToString([]byte(info.EndCursor))
	}
	page := make([]protocol.Issue, 0, len(r.Issues.Nodes))
	for _, node := range r.Issues.Nodes {
		i, err := node.issue()
		if err != nil {
			return nil, "", err
		}
		page = append(page, i)
	}
	return page, next, nil
}

// Resuming a historical issue changes only a local decision, so GitHub's
// updated-since filter may omit it. Batch those explicit exceptions too.
func (h *Host) priorPage(ctx context.Context, ids []string) ([]protocol.Issue, error) {
	var query strings.Builder
	query.WriteString(`query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) { `)
	for _, id := range ids {
		num, err := issueNumber(id)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&query, "i%s: issue(number: %s) { %s } ", num, num, issueFields)
	}
	query.WriteString("} }")
	var nodes map[string]issueNode
	if err := h.graphIssues(ctx, query.String(), &nodes); err != nil {
		return nil, err
	}
	var page []protocol.Issue
	for _, id := range ids {
		i, err := nodes["i"+id].issue()
		if err != nil {
			return nil, err
		}
		if i.ID != id {
			return nil, listFailure("mismatched issue number")
		}
		if !i.Closed {
			page = append(page, i)
		}
	}
	return page, nil
}
