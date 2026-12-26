// Proof-carrying temporary-ignore capability of the GitHub host, running
// parallel to the plain TemporaryIgnoreHost methods in temporary_ignore.go.
//
// The proof is minted ONLY from the response of the create write itself:
// GitHub's REST create (`POST /repos/{repo}/issues`) returns the created
// issue representation whose labels carry the immutable, repository-global
// node id of every label the single create write attached. That node id is
// the same value the GraphQL API exposes on the issue's current labels and
// on every historical LabeledEvent/UnlabeledEvent (verified live: the REST
// create 201, the issue read and the timeline event all reported the same
// LA_… id for one label; renames keep the id, deleting and recreating a
// label mints a new id). A proof therefore binds the removal to the exact
// label object this host attached in its own create write — never to a
// time window, a name or a guess. See protocol.TemporaryIgnoreProofHost.
package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// labelProof is the bounded opaque credential. The zero node id makes it
// unusable: without the create response's own label node id there is no
// ownership proof and nothing is ever written.
type labelProof struct {
	Name   string `json:"name"`
	NodeID string `json:"node_id"`
}

// ---- proof-carrying create ----

// temporaryIgnoreCreatePreflight resolves, before any write, everything
// the create write needs and verifies the caller's write capability with
// the same gh identity:
//
//   - the repository node id (the GraphQL createIssue input key);
//   - the node id of every label the write will attach — a label the
//     caller cannot resolve by name here would silently drop from a REST
//     create, so an unresolvable label refuses the operation (zero
//     creation) instead of creating a claimable issue;
//   - viewerPermission, the permission of THIS token's identity (not the
//     repo role of any other credential): attaching labels to a new issue
//     needs push, i.e. WRITE, MAINTAIN or ADMIN. Anything weaker refuses
//     before creation.
//
// Nothing is created when this fails: the error is a PreflightError the
// caller may report and retry after fixing.
func (h *Host) temporaryIgnoreCreatePreflight(ctx context.Context) (string, []string, error) {
	owner, name, oerr := repoOwnerName(h.project.Repo)
	if oerr != nil {
		return "", nil, &protocol.PreflightError{Err: oerr}
	}
	// Two labels() aliases, so one round trip resolves both names.
	query := `query($owner:String!,$name:String!,$req:String!,$ign:String!){repository(owner:$owner,name:$name){id viewerPermission req:label(name:$req){id} ign:label(name:$ign){id}}}`
	out, gerr := h.graphql(ctx, "verify temporary-ignore create capability", query, []string{
		"-f", "owner=" + owner, "-f", "name=" + name,
		"-f", "req=" + h.project.RequiredLabel,
		"-f", "ign=" + protocol.TemporaryIgnoreLabel,
	})
	if gerr != nil {
		return "", nil, &protocol.PreflightError{Err: gerr}
	}
	var r struct {
		Data struct {
			Repository *struct {
				ID               string `json:"id"`
				ViewerPermission string `json:"viewerPermission"`
				Req              *struct {
					ID string `json:"id"`
				} `json:"req"`
				Ign *struct {
					ID string `json:"id"`
				} `json:"ign"`
			} `json:"repository"`
		} `json:"data"`
	}
	if uerr := json.Unmarshal([]byte(out), &r); uerr != nil || r.Data.Repository == nil {
		return "", nil, &protocol.PreflightError{Err: &failure{phase: "verify temporary-ignore create capability",
			cause: "the repository could not be read for the create capability check"}}
	}
	repo := r.Data.Repository
	switch repo.ViewerPermission {
	case "ADMIN", "MAINTAIN", "WRITE":
	default:
		return "", nil, &protocol.PreflightError{Err: &failure{phase: "verify temporary-ignore create capability",
			cause: fmt.Sprintf("this token's identity holds %q on the repository, not the push-level access the label-carrying create needs, so the operation was refused before any write", repo.ViewerPermission)}}
	}
	if repo.Ign == nil || repo.Ign.ID == "" {
		return "", nil, &protocol.PreflightError{Err: &failure{phase: "verify temporary-ignore create capability",
			cause: "the label " + protocol.TemporaryIgnoreLabel + " does not exist in the repository; creating an issue without it would leave the issue claimable, so nothing was created"}}
	}
	labelIDs := []string{repo.Ign.ID}
	if h.project.RequiredLabel != "" {
		if repo.Req == nil || repo.Req.ID == "" {
			return "", nil, &protocol.PreflightError{Err: &failure{phase: "verify temporary-ignore create capability",
				cause: "the project's required label " + h.project.RequiredLabel + " does not exist in the repository, so the protected create was refused before any write"}}
		}
		labelIDs = append(labelIDs, repo.Req.ID)
	}
	return repo.ID, labelIDs, nil
}

// temporaryIgnoreProofMaxLen bounds the opaque credential the Server
// persists; real node ids are far shorter, so anything longer is refused
// rather than stored or trusted.
const temporaryIgnoreProofMaxLen = 512

// proofFromNodes mints the proof strictly from the labels of the create
// write's own response. A response without a usable node id for the
// temporary label yields an empty (unusable) proof — never a fabricated
// one.
func proofFromNodes(nodes []ghLabelNode) string {
	for _, l := range nodes {
		if strings.EqualFold(l.Name, protocol.TemporaryIgnoreLabel) && l.ID != "" {
			proof, err := json.Marshal(labelProof{Name: l.Name, NodeID: l.ID})
			if err != nil || len(proof) > temporaryIgnoreProofMaxLen {
				return ""
			}
			return string(proof)
		}
	}
	return ""
}

// parseProof decodes a stored proof. ok is false for the empty, over-long
// or unusable credential: those callers get the same preserve-only
// behavior as the plain RemoveTemporaryIgnore.
func parseProof(proof string) (labelProof, bool) {
	var p labelProof
	if proof == "" || len(proof) > temporaryIgnoreProofMaxLen {
		return p, false
	}
	if err := json.Unmarshal([]byte(proof), &p); err != nil {
		return labelProof{}, false
	}
	if p.NodeID == "" || len(p.NodeID) > temporaryIgnoreProofMaxLen ||
		!strings.EqualFold(p.Name, protocol.TemporaryIgnoreLabel) {
		return labelProof{}, false
	}
	return p, true
}

// ---- proof-carrying create ----

// CreateWithTemporaryIgnoreProof behaves like CreateWithTemporaryIgnore
// but additionally returns the bounded opaque proof credential minted
// from the original create write's own response: the GraphQL createIssue
// mutation returns the created issue with the labels the write attached,
// including their immutable global node ids. The proof is empty
// (unusable) whenever it does not come from this create response — a
// recovered or replayed issue proves nothing about label ownership and is
// never minted a proof from a read-back, a marker search or a lost
// receipt.
//
// The write is one GraphQL createIssue mutation carrying all label node
// ids resolved in the preflight; GitHub rejects the WHOLE mutation when a
// label id cannot be applied (verified live: an unresolvable label id
// yields createIssue:null plus errors and no issue), so there is no
// silent label drop and no partial creation.
func (h *Host) CreateWithTemporaryIgnoreProof(ctx context.Context, title, body, requestID string) (protocol.Issue, string, error) {
	if requestID == "" {
		return protocol.Issue{}, "", &failure{phase: "create issue", cause: "request id is empty"}
	}
	if err := requiredLabelConflicts(h.project); err != nil {
		return protocol.Issue{}, "", &protocol.PreflightError{Err: err}
	}
	marker := RequestMarker(requestID)
	fullBody := createBody(body, requestID)

	// Same preflight search as the ordinary create: an unparsable search is
	// a preflight failure (nothing was written) the caller may retry safely.
	issue, found, err := h.findCreate(ctx, requestID)
	if found {
		if err != nil {
			// The located issue could not be fresh-read; keep the known ID.
			return issue, "", err
		}
		if !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
			// The same request already produced an ordinary issue. Reusing it
			// cannot grant the protection the request now asks for, and a
			// second create would duplicate the request's issue: fail without
			// writing and let the caller decide.
			return issue, "", &failure{phase: "create issue",
				cause: "issue #" + issue.ID + " of the same request already exists without " + protocol.TemporaryIgnoreLabel + "; a protected creation cannot reuse it"}
		}
		issue, verr := h.verifyProtectedCreate(issue, marker)
		return issue, "", verr
	}
	if err != nil {
		return protocol.Issue{}, "", &protocol.PreflightError{Err: err}
	}

	repoID, labelIDs, perr := h.temporaryIgnoreCreatePreflight(ctx)
	if perr != nil {
		return protocol.Issue{}, "", perr
	}
	ids := make([]string, 0, len(labelIDs))
	for _, id := range labelIDs {
		ids = append(ids, strconvQuote(id))
	}
	mutation := fmt.Sprintf(
		`mutation($repo:ID!,$title:String!,$body:String!){createIssue(input:{repositoryId:$repo,title:$title,body:$body,labelIds:[%s]}){issue{id number labels(first:100){pageInfo{hasNextPage} nodes{id name}}}}}`,
		strings.Join(ids, ","))
	out, werr := h.gh(ctx, "create issue",
		"api", "graphql", "-f", "query="+mutation,
		"-f", "repo="+repoID, "-f", "title="+title, "-f", "body="+fullBody)

	if werr == nil {
		resp, perr := parseCreateIssueResponse(out)
		if perr == nil && resp.Number > 0 && !resp.LabelsTruncated {
			// Known write: the proof comes only from this response.
			num := fmt.Sprintf("%d", resp.Number)
			fresh, gerr := h.Get(ctx, num)
			if gerr != nil {
				// The identity is confirmed by the create receipt even though
				// the fresh read failed; the caller keeps the issue and
				// reconciles.
				return protocol.Issue{ID: num}, proofFromNodes(resp.Labels), gerr
			}
			issue, verr := h.verifyProtectedCreate(fresh, marker)
			return issue, proofFromNodes(resp.Labels), verr
		}
		if perr == nil && resp.LabelsTruncated {
			// A created issue whose response truncates the labels cannot be
			// judged protected or minted a proof: treat as uncertain and
			// reconcile below.
			werr = &failure{phase: "create issue", cause: "create response truncated the label list"}
		} else if perr != nil {
			werr = perr
		}
	}

	// Uncertain write (CLI error, GraphQL rejection or unusable receipt):
	// re-read the same marker once before failing; never blind-write a
	// duplicate issue. A recovered issue carries no create response, hence
	// no proof.
	if rec, found, rerr := h.findCreate(ctx, requestID); found {
		if rerr != nil {
			// Identity located, fresh read failed; keep the known ID.
			return rec, "", rerr
		}
		issue, verr := h.verifyProtectedCreate(rec, marker)
		return issue, "", verr
	}
	if werr != nil {
		return protocol.Issue{}, "", werr
	}
	return protocol.Issue{}, "", &failure{phase: "create issue", cause: "create did not return an issue number to read back"}
}

// ghCreateIssueResponse is the strict view of the createIssue mutation's
// response. Pointers distinguish a missing/null field — which makes the
// receipt unusable — from an empty one.
// ghCreatedIssue is the raw created-issue node in the mutation response.
type ghCreatedIssue struct {
	ID     string `json:"id"`
	Number int    `json:"number"`
	Labels *struct {
		PageInfo struct {
			HasNextPage bool `json:"hasNextPage"`
		} `json:"pageInfo"`
		Nodes []ghLabelNode `json:"nodes"`
	} `json:"labels"`
}

// ghCreateIssueWire is the full GraphQL envelope: data.createIssue.issue.
type ghCreateIssueWire struct {
	Data struct {
		CreateIssue *struct {
			Issue *ghCreatedIssue `json:"issue"`
		} `json:"createIssue"`
	} `json:"data"`
}

// ghCreateIssueResponse is the parsed, validated create receipt.
type ghCreateIssueResponse struct {
	Number          int
	Labels          []ghLabelNode
	LabelsTruncated bool
}

// parseCreateIssueResponse extracts the created issue. A null issue with
// GraphQL errors (the whole mutation was rejected, verified to create
// nothing) is an error, not a receipt.
func parseCreateIssueResponse(out string) (ghCreateIssueResponse, error) {
	var wire ghCreateIssueWire
	if err := json.Unmarshal([]byte(out), &wire); err != nil {
		return ghCreateIssueResponse{}, &failure{phase: "create issue", cause: "create response was not parsable"}
	}
	if wire.Data.CreateIssue == nil {
		// createIssue:null with GraphQL errors — the whole mutation was
		// rejected and, verified live, no issue was created.
		return ghCreateIssueResponse{}, &failure{phase: "create issue", cause: "the create mutation was rejected"}
	}
	if wire.Data.CreateIssue.Issue == nil || wire.Data.CreateIssue.Issue.ID == "" ||
		wire.Data.CreateIssue.Issue.Number <= 0 || wire.Data.CreateIssue.Issue.Labels == nil {

		return ghCreateIssueResponse{}, &failure{phase: "create issue", cause: "create response is missing the created issue or its labels"}
	}
	created := wire.Data.CreateIssue.Issue
	full := ghCreateIssueResponse{
		Number:          created.Number,
		Labels:          created.Labels.Nodes,
		LabelsTruncated: created.Labels.PageInfo.HasNextPage,
	}
	return full, nil
}

// ---- proof-carrying removal ----

// ghTimelineEvent is one LabeledEvent/UnlabeledEvent node. A nil Label or
// an empty Label.ID is unidentifiable history and always preserves.
type ghTimelineEvent struct {
	Type  string       `json:"__typename"`
	Label *ghLabelNode `json:"label"`
}

// maxLabelEventPages bounds the full pagination of the label list and the
// label-event history (100 entries each per page). A history beyond the
// bound cannot be verified exhaustively, so it preserves instead of
// guessing — the caller decides how to proceed.
const maxLabelEventPages = 50

// ignoreFacts reads, with complete pagination, the issue's current label
// nodes and its entire labeled/unlabeled history. Any GraphQL error is a
// verification failure: the caller preserves without writing.
func (h *Host) ignoreFacts(ctx context.Context, num int) (issueNodeID string, labels []ghLabelNode, events []ghTimelineEvent, err error) {
	owner, name, oerr := repoOwnerName(h.project.Repo)
	if oerr != nil {
		return "", nil, nil, oerr
	}
	issueNodeID, labels, err = h.graphqlIssueLabels(ctx, owner, name, num)
	if err != nil {
		return "", nil, nil, err
	}
	events, err = h.graphqlLabelEvents(ctx, owner, name, num)
	if err != nil {
		return "", nil, nil, err
	}
	return issueNodeID, labels, events, nil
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

// ghLabelNode is a GraphQL label node: ID is the global node id, the same
// immutable string the create response carries.
type ghLabelNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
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

func (h *Host) graphqlIssueLabels(ctx context.Context, owner, name string, num int) (string, []ghLabelNode, error) {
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
			// Int! variables must arrive as JSON numbers: gh's -f always
			// sends strings, so -F is required (verified live: -f number=
			// fails with "Could not coerce value to Int").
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

func (h *Host) graphqlLabelEvents(ctx context.Context, owner, name string, num int) ([]ghTimelineEvent, error) {
	const q = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){issue(number:$number){timelineItems(first:100,itemTypes:[LABELED_EVENT,UNLABELED_EVENT]){pageInfo{hasNextPage endCursor} nodes{__typename ... on LabeledEvent{label{id name}} ... on UnlabeledEvent{label{id name}}}}}}}`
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
		var r struct {
			Data struct {
				Repository *struct {
					Issue *struct {
						TimelineItems *struct {
							PageInfo ghPageInfo        `json:"pageInfo"`
							Nodes    []ghTimelineEvent `json:"nodes"`
						} `json:"timelineItems"`
					} `json:"issue"`
				} `json:"repository"`
			} `json:"data"`
		}
		if uerr := json.Unmarshal([]byte(out), &r); uerr != nil {
			return nil, &failure{phase: "read label history", cause: "unparsable timeline page"}
		}
		repo := r.Data.Repository
		if repo == nil || repo.Issue == nil || repo.Issue.TimelineItems == nil {
			return nil, &failure{phase: "read label history", cause: "the timeline page is missing the issue or its label history"}
		}
		items := repo.Issue.TimelineItems
		if !items.PageInfo.valid() || items.Nodes == nil {
			return nil, &failure{phase: "read label history", cause: "the timeline page is missing pagination or node facts; the history cannot be judged complete"}
		}
		events = append(events, items.Nodes...)
		if !items.PageInfo.hasNext() {
			return events, nil
		}
		cursor = items.PageInfo.EndCursor
		if cursor == "" || cursor == prevCursor {
			return nil, &failure{phase: "read label history", cause: "timeline pagination stalled (missing or repeated cursor); the history may be incomplete"}
		}
		prevCursor = cursor
	}
	return nil, &failure{phase: "read label history",
		cause: fmt.Sprintf("label history exceeds %d pages (%d events); it cannot be verified exhaustively", maxLabelEventPages, len(events))}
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

// RemoveTemporaryIgnoreWithProof removes TemporaryIgnoreLabel from the
// issue created by requestID, but only after the stored proof proves, from
// repository facts, that the label currently on the issue is the very
// label object the proof's create write attached and that it has been
// attached continuously since then:
//
//   - the issue carries the request marker (request binding, unchanged);
//   - the issue's current labels contain a label whose node id equals the
//     proof's node id AND whose name is still the temporary ignore label
//     (a recreated look-alike has a different id; a renamed label fails
//     the name check — both preserve);
//   - the complete paginated label history contains, for that exact id,
//     exactly one LabeledEvent and zero UnlabeledEvents (a human removal
//     or a later re-attach produces an UnlabeledEvent or a second
//     LabeledEvent — both preserve);
//   - every label history event is identifiable (a nil or id-less label
//     preserves), the pagination is complete, and the totals stay within
//     the verification bound.
//
// Every failure above is zero-write: the known issue is returned with a
// PreflightError naming the preserved label and the reason. The single
// removal write is issued by label id (removeLabelsFromLabelable), then a
// fresh read-back decides the outcome; an uncertain receipt is reconciled
// by reading the facts, never by rewriting.
func (h *Host) RemoveTemporaryIgnoreWithProof(ctx context.Context, issueID, requestID, proof string) (protocol.Issue, error) {
	p, ok := parseProof(proof)
	if requestID == "" {
		return protocol.Issue{}, &failure{phase: "remove temporary ignore", cause: "request id is empty"}
	}
	issue, err := h.removeTemporaryIgnorePreflight(ctx, issueID, requestID)
	if err != nil || !hasLabel(issue.Labels, protocol.TemporaryIgnoreLabel) {
		// Preflight failure (fails closed), or the label is already absent:
		// read-only reconciliation, same as the plain path.
		return issue, err
	}
	if !ok {
		// The label is present but the credential does not prove ownership:
		// preserve it untouched. Nothing was written.
		return issue, preservedLabelError(issue.ID,
			"the stored credential does not prove this label came from the original create write (proof lost, unusable or absent), so it is preserved")
	}

	nodeNum, nerr := strconv.Atoi(strings.TrimSpace(issue.ID))
	if nerr != nil {
		return issue, &failure{phase: "remove temporary ignore", cause: "issue id is not a number"}
	}
	issueNodeID, labels, events, ferr := h.ignoreFacts(ctx, nodeNum)
	if ferr != nil {
		// Unreadable or incomplete verification facts: preserve, zero writes,
		// bounded diagnostic with the cause kept.
		return issue, preservedLabelError(issue.ID,
			"the label history could not be verified exhaustively: "+errString(ferr))
	}

	current := findLabelByID(labels, p.NodeID)
	if current == nil {
		return issue, preservedLabelError(issue.ID,
			"no current label carries the created label's node id (the label was renamed away, removed or recreated), so it is preserved")
	}
	if !strings.EqualFold(current.Name, protocol.TemporaryIgnoreLabel) {
		return issue, preservedLabelError(issue.ID,
			fmt.Sprintf("the created label object was renamed to %q and no longer matches %q, so it is preserved", current.Name, protocol.TemporaryIgnoreLabel))
	}

	labeled, unlabeled, unidentifiable := 0, 0, 0
	for _, e := range events {
		// The typename is judged FIRST: an event type this contract does
		// not know is unidentifiable history even when its label id does
		// not match the proof — the proof cannot vouch for what it cannot
		// read.
		switch e.Type {
		case "LabeledEvent", "UnlabeledEvent":
		default:
			unidentifiable++
			continue
		}
		if e.Label == nil || e.Label.ID == "" {
			unidentifiable++
			continue
		}
		if e.Label.ID != p.NodeID {
			continue // history of other labels, including the required one
		}
		switch e.Type {
		case "LabeledEvent":
			labeled++
		case "UnlabeledEvent":
			unlabeled++
		}
	}
	if unidentifiable > 0 {
		return issue, preservedLabelError(issue.ID,
			"the label history contains unidentifiable label events, so ownership cannot be proven and the label is preserved")
	}
	if unlabeled > 0 {
		return issue, preservedLabelError(issue.ID,
			fmt.Sprintf("the label history shows %d removal event(s) of this label (a human removed it), so it is preserved", unlabeled))
	}
	if labeled != 1 {
		return issue, preservedLabelError(issue.ID,
			fmt.Sprintf("the label history shows %d attach event(s) of this label where the create write accounts for exactly one, so it is preserved", labeled))
	}

	// Proven: one guarded, single write by label id.
	mutation := fmt.Sprintf(
		`mutation{removeLabelsFromLabelable(input:{labelableId:%s,labelIds:[%s],clientMutationId:"clickvibe-remove-ti-%d"}){clientMutationId}}`,
		strconvQuote(issueNodeID), strconvQuote(p.NodeID), nodeNum)
	if _, werr := h.graphql(ctx, "remove temporary ignore", mutation, nil); werr != nil {
		// Uncertain receipt: read the facts, never rewrite blindly.
		fresh, rerr := h.Get(ctx, issue.ID)
		if rerr != nil {
			return protocol.Issue{ID: issue.ID}, &failure{phase: "remove temporary ignore",
				cause: "removal write result unknown (" + errString(werr) + ") and the read-back failed: " + errString(rerr)}
		}
		if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
			return fresh, &failure{phase: "remove temporary ignore",
				cause: "removal write reported " + errString(werr) + " and the fresh read still shows the label; the outcome stays unresolved and nothing was rewritten"}
		}
		return fresh, nil
	}

	// Fresh read-back after the write: the caller sees the labels as the
	// backend holds them now.
	fresh, rerr := h.Get(ctx, issue.ID)
	if rerr != nil {
		return protocol.Issue{ID: issue.ID}, &failure{phase: "remove temporary ignore",
			cause: "removal write was accepted but the read-back failed: " + errString(rerr)}
	}
	if hasLabel(fresh.Labels, protocol.TemporaryIgnoreLabel) {
		return fresh, &failure{phase: "remove temporary ignore",
			cause: "the fresh read-back still shows " + protocol.TemporaryIgnoreLabel + "; the removal did not take effect and nothing was rewritten"}
	}
	return fresh, nil
}

// removeTemporaryIgnorePreflight carries the request binding and absence
// reconciliation shared by the plain and proof removals: verify the issue
// is readable and carries this request's marker before anything else, and
// treat an already-absent label as a read-only fact.
// removeTemporaryIgnorePreflight carries the request binding and absence
// reconciliation shared by the plain and proof removals: verify the issue
// is readable and carries this request's marker before anything else, and
// treat an already-absent label as a read-only fact. Every preflight
// failure happens before any write, so it is wrapped in a PreflightError
// — the caller must be able to distinguish "nothing written, may retry"
// from an uncertain mutation instead of left pending forever.
func (h *Host) removeTemporaryIgnorePreflight(ctx context.Context, issueID, requestID string) (protocol.Issue, error) {
	if err := requiredLabelConflicts(h.project); err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	num, err := issueNumber(issueID)
	if err != nil {
		return protocol.Issue{}, &protocol.PreflightError{Err: err}
	}
	before, err := h.Get(ctx, num)
	if err != nil {
		// Without a readable issue the request binding cannot be verified:
		// fail closed, no mutation.
		return protocol.Issue{}, &protocol.PreflightError{Err: &failure{phase: "remove temporary ignore",
			cause: "cannot verify that issue #" + num + " carries this request's marker: " + errString(err)}}
	}
	if !strings.Contains(before.Body, RequestMarker(requestID)) {
		return before, &protocol.PreflightError{Err: &failure{phase: "remove temporary ignore",
			cause: "issue #" + num + " does not carry this request's marker; refusing to change its labels"}}
	}
	return before, nil
}

// preservedLabelError wraps a zero-write preserve decision in a
// PreflightError so the caller can distinguish "nothing written" from
// "write result unknown". The message always names the preserved label.
func preservedLabelError(issueID, reason string) error {
	return &protocol.PreflightError{Err: &failure{phase: "remove temporary ignore",
		cause: protocol.TemporaryIgnoreLabel + " on issue #" + issueID + " is preserved: " + reason + "; no write was issued"}}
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

func repoOwnerName(repo string) (string, string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", &failure{phase: "remove temporary ignore", cause: "project repo must be owner/name"}
	}
	return owner, name, nil
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
