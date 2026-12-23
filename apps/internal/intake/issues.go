package intake

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// issueAccess carries this round's on-demand issue reading, hung on
// chatActions. The callbacks are fixed to the project chosen by the
// authenticated channel: no tool accepts a project from the model, and
// issue facts reach the model only through these callbacks. Discussion
// rounds no longer preload the open-issue list; querying, deduplication
// and drafting fetch issues here instead.
type issueAccess struct {
	mu sync.Mutex
	// listItems returns the current open-issue items of the round's fixed
	// project. The callback carries the round context; failures surface to
	// the model as a retriable tool error without ending the round.
	listItems func(ctx context.Context) ([]protocol.Item, error)
	// readItem returns one issue of the fixed project by ID. Unknown,
	// closed or cross-project IDs follow the same project-isolation rules
	// as validateDuplicates.
	readItem func(ctx context.Context, id string) (protocol.Item, error)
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

var issuesTool = modeltools.Definition{Name: "cv_issues", Description: "List the open issues of this project on demand: ID, title, status and a short body excerpt for deduplication. Pass an issue ID to read one issue's full contract instead.", Schema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Read this one issue's full content instead of listing"}},"additionalProperties":false}`)}

var prepareIssueTool = modeltools.Definition{Name: "cv_prepare_issue", Description: "Load the full issue contract plus the current open-issue deduplication snapshot before drafting or creating. Submit cv_draft or cv_create_issue only after this round's cv_prepare_issue.", Schema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}

// tools wires cv_issues and cv_prepare_issue into the round's tool chain.
// Skeleton only: the call branch stays unwired and downstream
// implementation lands separately.
func (a *issueAccess) tools(h modeltools.Handler) modeltools.Handler {
	h.Definitions = append(h.Definitions, issuesTool, prepareIssueTool)
	return h
}
