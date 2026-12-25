package intake

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// issueIssueBodyClip bounds one cv_issues detail reply so a huge issue body
// cannot blow the tool-result budget of the round.
const issueDetailBodyClip = 16000

// issueAccess carries this round's on-demand issue reading, hung on
// chatActions. The callbacks are fixed to the project chosen by the
// authenticated channel: no tool accepts a project from the model, and
// issue facts reach the model only through these callbacks. Discussion
// rounds no longer preload the open-issue list; querying, deduplication
// and drafting fetch issues here instead.
type issueAccess struct {
	mu sync.Mutex
	// ctx is the round context captured at construction; tool callbacks run
	// inside model tool calls and reuse it so a round timeout still bounds
	// every issue read.
	ctx context.Context
	// project is the round's fixed project, used only to render the prepare
	// prompt content; no tool accepts a project from the model.
	project string
	// listItems returns the current open-issue items of the round's fixed
	// project. The callback carries the round context; failures surface to
	// the model as a retriable tool error without ending the round.
	listItems func(ctx context.Context) ([]protocol.Item, error)
	// readItem returns one issue of the fixed project by ID. Unknown,
	// closed or cross-project IDs follow the same project-isolation rules
	// as validateDuplicates.
	readItem func(ctx context.Context, id string) (protocol.Item, error)
	// prepareTried records that cv_prepare_issue was attempted this round,
	// even when it failed before a snapshot was stored. Tool state, not
	// reply content, decides whether the no-submission guard applies.
	prepareTried bool
	// prepared is the snapshot cv_prepare_issue produced this round.
	// cv_draft and cv_create_issue that draft or create an issue require a
	// prepared snapshot matching the current open set; a nil snapshot
	// blocks submission.
	prepared *preparedSnapshot
}

// preparedSnapshot is the full contract plus the duplicate-check snapshot
// cv_prepare_issue returns: the items captured at preparation time and the
// issue digest of that same set. Draft submission and creation compare the
// digest against the live list so a changed open set invalidates the
// model's earlier comparison.
type preparedSnapshot struct {
	Items  []protocol.Item
	Digest string
}

// newIssueAccess binds on-demand issue reading to one round's authenticated
// project. Both callbacks fail independently: a list failure never ends the
// round, it surfaces to the model as a retriable tool error.
func newIssueAccess(ctx context.Context, project string, desk *intakeapi.Client) *issueAccess {
	return &issueAccess{
		ctx:       ctx,
		project:   project,
		listItems: func(_ context.Context) ([]protocol.Item, error) { return desk.Items(ctx, project) },
		readItem:  func(_ context.Context, id string) (protocol.Item, error) { return desk.Item(ctx, project, id) },
	}
}

// prepareAttempted reports whether cv_prepare_issue was attempted this
// round, including attempts that failed before a snapshot was stored: a
// failed preparation followed by a success text is the same bypass shape.
func (a *issueAccess) prepareAttempted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prepareTried
}

// snapshot returns the round's prepared snapshot, or nil when the model has
// not called cv_prepare_issue yet.
func (a *issueAccess) snapshot() *preparedSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prepared
}

// prepare fetches the open-issue list, records the digest snapshot the draft
// and create paths check against, and returns the rendered full contract
// content for the model.
func (a *issueAccess) prepare() (string, error) {
	items, err := a.listItems(a.ctx)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.prepared = &preparedSnapshot{Items: items, Digest: issueDigest(items)}
	a.mu.Unlock()
	return buildPreparePrompt(a.project, items, nil, "", nil, issueContract), nil
}

// renderIssueList renders the short dedup overview: open issues only, title
// and body excerpt per issue, mirroring the facts the old preloaded prompt
// carried.
func renderIssueList(items []protocol.Item) string {
	open := sortedOpenIssues(items)
	var b strings.Builder
	if len(open) == 0 {
		return "当前项目没有开放工单。"
	}
	b.WriteString("# Open Issues\n\n")
	for _, it := range open {
		writeIssueSummary(&b, it)
	}
	return b.String()
}

// writeIssueSummary writes one issue's short overview as quoted Markdown.
func writeIssueSummary(b *strings.Builder, it protocol.Item) {
	b.WriteString("### Issue " + it.Issue.ID + "\n")
	quote := func(s string) { b.WriteString("> " + strings.ReplaceAll(s, "\n", "\n> ") + "\n") }
	quote("Title: " + it.Issue.Title)
	if len(it.Issue.Labels) > 0 {
		quote("Labels: " + strings.Join(it.Issue.Labels, ", "))
	}
	quote(clipRunes(it.Issue.Body, 300))
	quote("Status: " + statusText(it.Status) + " " + it.Status + " " + clipRunes(it.Detail, 1200))
	if it.PR.Head != "" {
		quote("PR: " + it.PR.URL + " candidate " + it.PR.Head)
	}
	b.WriteString("\n")
}

// renderIssueDetail renders one issue's full contract for cv_issues with an
// ID: complete body, status, execution detail and PR, bounded by clipping.
func renderIssueDetail(it protocol.Item) string {
	var b strings.Builder
	quote := func(s string) { b.WriteString("> " + strings.ReplaceAll(s, "\n", "\n> ") + "\n") }
	b.WriteString("# Issue " + it.Issue.ID + "\n\n")
	quote("Title: " + it.Issue.Title)
	if len(it.Issue.Labels) > 0 {
		quote("Labels: " + strings.Join(it.Issue.Labels, ", "))
	}
	b.WriteString("\n> Body:\n")
	quote(clipRunes(it.Issue.Body, issueDetailBodyClip))
	quote("Status: " + statusText(it.Status) + " " + it.Status)
	if it.Detail != "" {
		quote("Detail: " + clipRunes(it.Detail, issueDetailBodyClip))
	}
	if it.PR.Head != "" {
		quote("PR: " + it.PR.URL + " candidate " + it.PR.Head)
	}
	return b.String()
}

var issuesTool = modeltools.Definition{Name: "cv_issues", Description: "List the open issues of this project on demand: ID, title, status and a short body excerpt for deduplication. Pass an issue ID to read one issue's full contract instead.", Schema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Read this one issue's full content instead of listing"}},"additionalProperties":false}`)}

var prepareIssueTool = modeltools.Definition{Name: "cv_prepare_issue", Description: "Load the full issue contract plus the current open-issue deduplication snapshot. Reserve cv_prepare_issue for rounds that will submit a preview (cv_draft) or a build request (cv_create_issue); preparing alone creates nothing and does not allow a creation claim in the reply.", Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}

// tools wires cv_issues and cv_prepare_issue into the round's tool chain.
// Both calls read through the round's fixed-project callbacks; failures come
// back as retriable tool errors and the round continues.
func (a *issueAccess) tools(h modeltools.Handler) modeltools.Handler {
	h.Definitions = append(h.Definitions, issuesTool, prepareIssueTool)
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		switch name {
		case "cv_issues":
			var q struct {
				ID string `json:"id"`
			}
			if len(strings.TrimSpace(string(args))) > 0 {
				dec := json.NewDecoder(strings.NewReader(string(args)))
				dec.DisallowUnknownFields()
				if dec.Decode(&q) != nil {
					return modeltools.Reply("", errors.New("参数无效"))
				}
			}
			if query := strings.TrimSpace(q.ID); query != "" {
				it, err := a.readItem(a.ctx, query)
				if err != nil {
					return modeltools.Reply("", err)
				}
				return modeltools.Reply(renderIssueDetail(it), nil)
			}
			items, err := a.listItems(a.ctx)
			if err != nil {
				return modeltools.Reply("", err)
			}
			return modeltools.Reply(renderIssueList(items), nil)
		case "cv_prepare_issue":
			a.mu.Lock()
			a.prepareTried = true
			a.mu.Unlock()
			content, err := a.prepare()
			if err != nil {
				return modeltools.Reply("", err)
			}
			return modeltools.Reply(content, nil)
		}
		return next(id, name, args)
	}
	return h
}
