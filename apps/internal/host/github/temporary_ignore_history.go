// Repository-fact reading for the GitHub temporary-ignore capability:
// strict, fully paginated GraphQL reads of an issue's current labels and
// its labeled/unlabeled history. Every page must carry complete facts —
// a missing pageInfo, a missing node list, a stalled cursor or an issue
// identity that changes between pages makes the read unusable, and the
// caller preserves instead of verifying with partial facts. Int! query
// variables are passed with -F: gh's -f always sends JSON strings, which
// GitHub refuses to coerce to Int (verified live).
package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// ghLabelNode is a GraphQL label node: ID is the global node id, the same
// immutable string the create write's response carries.
type ghLabelNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ghTimelineEvent is one LabeledEvent/UnlabeledEvent node. A nil Label or
// an empty Label.ID is unidentifiable history and always preserves.
type ghTimelineEvent struct {
	Type  string       `json:"__typename"`
	Label *ghLabelNode `json:"label"`
}

// ghPageInfo is the strict pagination view: a missing or null hasNextPage
// makes the page unusable — an absent field must never be read as "the
// history ends here".
type ghPageInfo struct {
	HasNextPage *bool  `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

func (p ghPageInfo) valid() bool { return p.HasNextPage != nil }

func (p ghPageInfo) hasNext() bool { return p.HasNextPage != nil && *p.HasNextPage }

// maxLabelEventPages bounds the full pagination of the label list and the
// label-event history (100 entries each per page). A history beyond the
// bound cannot be verified exhaustively, so it preserves instead of
// guessing — the caller decides how to proceed.
const maxLabelEventPages = 50

func repoOwnerName(repo string) (string, string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", &failure{phase: "remove temporary ignore", cause: "project repo must be owner/name"}
	}
	return owner, name, nil
}

// graphql runs one `gh api graphql` call and rejects any GraphQL-level
// errors array: a partial response is never treated as complete facts.
// Diagnostics carry only bounded, fixed wording — never the provider's
// raw response text and never the proof credential.
func (h *Host) graphql(ctx context.Context, phase, query string, args []string) (string, error) {
	all := append([]string{"api", "graphql", "-f", "query=" + query}, args...)
	out, err := h.gh(ctx, phase, all...)
	if err != nil {
		return "", err
	}
	var r struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if uerr := json.Unmarshal([]byte(out), &r); uerr != nil {
		return "", &failure{phase: phase, cause: "unparsable GraphQL response"}
	}
	if len(r.Errors) > 0 {
		return "", &failure{phase: phase, cause: fmt.Sprintf("GraphQL rejected the call with %d error(s)", len(r.Errors))}
	}
	return out, nil
}

// strictLabelsPage decodes one labels page, rejecting a missing/null
// repository, issue, labels connection, pageInfo or nodes list: every
// part must be present and finite for the page to count as facts.
func strictLabelsPage(out string) (issueID string, nodes []ghLabelNode, pageInfo ghPageInfo, err error) {
	var r struct {
		Data struct {
			Repository *struct {
				Issue *struct {
					ID     string `json:"id"`
					Labels *struct {
						PageInfo ghPageInfo    `json:"pageInfo"`
						Nodes    []ghLabelNode `json:"nodes"`
					} `json:"labels"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
	}
	if uerr := json.Unmarshal([]byte(out), &r); uerr != nil {
		return "", nil, ghPageInfo{}, &failure{phase: "read issue labels", cause: "unparsable label page"}
	}
	repo := r.Data.Repository
	if repo == nil || repo.Issue == nil || repo.Issue.Labels == nil {
		return "", nil, ghPageInfo{}, &failure{phase: "read issue labels", cause: "the label page is missing the issue or its labels"}
	}
	if !repo.Issue.Labels.PageInfo.valid() || repo.Issue.Labels.Nodes == nil {
		return "", nil, ghPageInfo{}, &failure{phase: "read issue labels", cause: "the label page is missing pagination or node facts; the list cannot be judged complete"}
	}
	return repo.Issue.ID, repo.Issue.Labels.Nodes, repo.Issue.Labels.PageInfo, nil
}

// graphqlIssueLabels reads the issue's complete current label list. When
// wantIssueID is non-empty, every page must report exactly that issue
// node — the facts are only usable when they demonstrably come from the
// proof's issue.
func (h *Host) graphqlIssueLabels(ctx context.Context, owner, name string, num int, wantIssueID string) (string, []ghLabelNode, error) {
	const q = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){issue(number:$number){id labels(first:100){pageInfo{hasNextPage endCursor} nodes{id name}}}}}`
	issueNodeID := ""
	var labels []ghLabelNode
	cursor, prevCursor := "", ""
	for page := 0; page < maxLabelEventPages; page++ {
		query := q
		if cursor != "" {
			// The cursor is GitHub's own opaque base64 token from the
			// previous page's endCursor, embedded with %q escaping.
			query = strings.Replace(q, "labels(first:100){",
				fmt.Sprintf("labels(first:100,after:%s){", strconvQuote(cursor)), 1)
		}
		out, err := h.graphql(ctx, "read issue labels", query, []string{
			"-f", "owner=" + owner, "-f", "name=" + name,
			"-F", fmt.Sprintf("number=%d", num),
		})
		if err != nil {
			return "", nil, err
		}
		issueID, nodes, pageInfo, err := strictLabelsPage(out)
		if err != nil {
			return "", nil, err
		}
		if issueID == "" {
			return "", nil, &failure{phase: "read issue labels", cause: fmt.Sprintf("issue #%d not readable", num)}
		}
		if issueNodeID != "" && issueID != issueNodeID {
			return "", nil, &failure{phase: "read issue labels", cause: "the issue identity changed between label pages; the read cannot be trusted"}
		}
		if wantIssueID != "" && issueID != wantIssueID {
			return "", nil, &failure{phase: "read issue labels", cause: "the label facts do not come from the proven issue node"}
		}
		issueNodeID = issueID
		labels = append(labels, nodes...)
		if !pageInfo.hasNext() {
			return issueNodeID, labels, nil
		}
		cursor = pageInfo.EndCursor
		if cursor == "" || cursor == prevCursor {
			return "", nil, &failure{phase: "read issue labels", cause: "label pagination stalled (missing or repeated cursor); the label list may be incomplete"}
		}
		prevCursor = cursor
	}
	return "", nil, &failure{phase: "read issue labels",
		cause: fmt.Sprintf("label list exceeds %d pages (%d labels); it cannot be verified exhaustively", maxLabelEventPages, len(labels))}
}

// strictTimelinePage decodes one label-history page with the same
// completeness bar as the labels page.
func strictTimelinePage(out string) (issueID string, events []ghTimelineEvent, pageInfo ghPageInfo, err error) {
	var r struct {
		Data struct {
			Repository *struct {
				Issue *struct {
					ID            string `json:"id"`
					TimelineItems *struct {
						PageInfo ghPageInfo        `json:"pageInfo"`
						Nodes    []ghTimelineEvent `json:"nodes"`
					} `json:"timelineItems"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
	}
	if uerr := json.Unmarshal([]byte(out), &r); uerr != nil {
		return "", nil, ghPageInfo{}, &failure{phase: "read label history", cause: "unparsable timeline page"}
	}
	repo := r.Data.Repository
	if repo == nil || repo.Issue == nil || repo.Issue.TimelineItems == nil {
		return "", nil, ghPageInfo{}, &failure{phase: "read label history", cause: "the timeline page is missing the issue or its label history"}
	}
	if !repo.Issue.TimelineItems.PageInfo.valid() || repo.Issue.TimelineItems.Nodes == nil {
		return "", nil, ghPageInfo{}, &failure{phase: "read label history", cause: "the timeline page is missing pagination or node facts; the history cannot be judged complete"}
	}
	return repo.Issue.ID, repo.Issue.TimelineItems.Nodes, repo.Issue.TimelineItems.PageInfo, nil
}

// graphqlLabelEvents reads the issue's complete labeled/unlabeled
// history. When wantIssueID is non-empty, every page must report exactly
// that issue node.
func (h *Host) graphqlLabelEvents(ctx context.Context, owner, name string, num int, wantIssueID string) ([]ghTimelineEvent, error) {
	const q = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){issue(number:$number){id timelineItems(first:100,itemTypes:[LABELED_EVENT,UNLABELED_EVENT]){pageInfo{hasNextPage endCursor} nodes{__typename ... on LabeledEvent{label{id name}} ... on UnlabeledEvent{label{id name}}}}}}}`
	var events []ghTimelineEvent
	cursor, prevCursor := "", ""
	for page := 0; page < maxLabelEventPages; page++ {
		query := q
		if cursor != "" {
			query = strings.Replace(q, "timelineItems(first:100,itemTypes:",
				fmt.Sprintf("timelineItems(first:100,after:%s,itemTypes:", strconvQuote(cursor)), 1)
		}
		out, err := h.graphql(ctx, "read label history", query, []string{
			"-f", "owner=" + owner, "-f", "name=" + name,
			"-F", fmt.Sprintf("number=%d", num),
		})
		if err != nil {
			return nil, err
		}
		issueID, nodes, pageInfo, err := strictTimelinePage(out)
		if err != nil {
			return nil, err
		}
		if issueID == "" {
			return nil, &failure{phase: "read label history", cause: fmt.Sprintf("issue #%d not readable", num)}
		}
		if wantIssueID != "" && issueID != wantIssueID {
			return nil, &failure{phase: "read label history", cause: "the history does not come from the proven issue node"}
		}
		events = append(events, nodes...)
		if !pageInfo.hasNext() {
			return events, nil
		}
		cursor = pageInfo.EndCursor
		if cursor == "" || cursor == prevCursor {
			return nil, &failure{phase: "read label history", cause: "timeline pagination stalled (missing or repeated cursor); the history may be incomplete"}
		}
		prevCursor = cursor
	}
	return nil, &failure{phase: "read label history",
		cause: fmt.Sprintf("label history exceeds %d pages (%d events); it cannot be verified exhaustively", maxLabelEventPages, len(events))}
}

// ignoreFacts reads, with complete pagination and bound to wantIssueID,
// the issue's current label nodes and its entire labeled/unlabeled
// history. Any GraphQL error is a verification failure: the caller
// preserves without writing.
func (h *Host) ignoreFacts(ctx context.Context, num int, wantIssueID string) (issueNodeID string, labels []ghLabelNode, events []ghTimelineEvent, err error) {
	owner, name, oerr := repoOwnerName(h.project.Repo)
	if oerr != nil {
		return "", nil, nil, oerr
	}
	issueNodeID, labels, err = h.graphqlIssueLabels(ctx, owner, name, num, wantIssueID)
	if err != nil {
		return "", nil, nil, err
	}
	events, err = h.graphqlLabelEvents(ctx, owner, name, num, wantIssueID)
	if err != nil {
		return "", nil, nil, err
	}
	return issueNodeID, labels, events, nil
}

// findLabelByID returns the current label node with the exact node id, or
// nil. Matching is by the immutable id only — names can be renamed or
// reused by a recreated label, ids cannot.
func findLabelByID(labels []ghLabelNode, id string) *ghLabelNode {
	for i := range labels {
		if labels[i].ID == id && id != "" {
			return &labels[i]
		}
	}
	return nil
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
