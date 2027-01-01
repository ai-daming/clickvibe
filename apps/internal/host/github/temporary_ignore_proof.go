// Proof-carrying temporary-ignore create of the GitHub host, running
// parallel to the plain TemporaryIgnoreHost create in temporary_ignore.go.
//
// The proof is minted ONLY from the response of the create write itself:
// the GraphQL createIssue mutation returns the created issue with the
// labels that single write attached, including the immutable,
// repository-global node id of each label and of the issue. Those node ids
// are the same values the GraphQL API exposes on the issue's current
// labels and on every historical LabeledEvent/UnlabeledEvent (verified
// live: the create receipt, the issue read and the timeline event all
// reported the same LA_… label id; renames keep the id, deleting and
// recreating a label mints a new id). A proof therefore binds a later
// removal to the exact issue and label object this host attached in its
// own create write — never to a time window, a name or a guess. See
// protocol.TemporaryIgnoreProofHost, and temporary_ignore_removal.go for
// the guarded removal that consumes the proof.
package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// temporaryIgnoreProofMaxLen bounds the opaque credential the Server
// persists; real node ids are far shorter, so anything longer is refused
// rather than stored or trusted.
const temporaryIgnoreProofMaxLen = 512

// labelProof is the bounded opaque credential. It binds BOTH objects the
// create write produced — the issue node and the temporary label node —
// so a stored proof can never be spent on a different issue, and the
// history verification can confirm that every fact it reads comes from
// exactly that issue. A zero issue or label node id makes it unusable:
// without the create response's own node ids there is no ownership proof
// and nothing is ever written.
type labelProof struct {
	IssueNodeID string `json:"issue_node_id"`
	Name        string `json:"name"`
	NodeID      string `json:"node_id"`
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
	if p.NodeID == "" || p.IssueNodeID == "" ||
		len(p.NodeID) > temporaryIgnoreProofMaxLen || len(p.IssueNodeID) > temporaryIgnoreProofMaxLen ||
		!strings.EqualFold(p.Name, protocol.TemporaryIgnoreLabel) {
		return labelProof{}, false
	}
	return p, true
}

// proofFromReceipt mints the proof strictly from the created issue in the
// create write's own response. A response without a usable node id for
// the issue or the temporary label yields an empty (unusable) proof —
// never a fabricated one.
func proofFromReceipt(created *ghCreatedIssue) string {
	if created == nil || created.ID == "" || created.Labels == nil {
		return ""
	}
	for _, l := range created.Labels.Nodes {
		if strings.EqualFold(l.Name, protocol.TemporaryIgnoreLabel) && l.ID != "" {
			proof, err := json.Marshal(labelProof{
				IssueNodeID: created.ID,
				Name:        l.Name,
				NodeID:      l.ID,
			})
			if err != nil || len(proof) > temporaryIgnoreProofMaxLen {
				return ""
			}
			return string(proof)
		}
	}
	return ""
}

// temporaryIgnoreCreatePreflight resolves, before any write, everything
// the create write needs and verifies the caller's write capability with
// the same gh identity:
//
//   - the repository node id (the GraphQL createIssue input key);
//   - the node id of every label the write will attach — a label the
//     caller cannot resolve by name here would be silently dropped by a
//     non-atomic create, so an unresolvable label refuses the operation
//     (zero creation) instead of creating a claimable issue;
//   - viewerPermission, the permission of THIS token's identity (not the
//     repo role of any other credential): attaching labels to a new issue
//     needs push, i.e. WRITE, MAINTAIN or ADMIN. Anything weaker refuses
//     before creation.
//
// Nothing is created when this fails: the error is a PreflightError the
// caller may report and retry after fixing.
func (h *Host) temporaryIgnoreCreatePreflight(ctx context.Context, requestID string) (string, []string, error) {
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
				Ign json.RawMessage `json:"ign"`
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
	// Only an authorized desk create can provision an explicitly absent
	// label. An omitted field or unreadable repository never authorizes it.
	if repo.ID == "" {
		return "", nil, &protocol.PreflightError{Err: fmt.Errorf("missing repository ID")}
	}
	if string(repo.Ign) == "null" && requestID != "" && protocol.DeskWriteGateOf(ctx) != nil &&
		(h.project.RequiredLabel == "" || (repo.Req != nil && repo.Req.ID != "")) {
		if err := protocol.DeskWriteRefusal(ctx, protocol.DeskWriteCreate, requestID); err != nil {
			return "", nil, err
		}
		_, writeErr := h.gh(ctx, "provision temporary-ignore label", "api", "-X", "POST", "repos/"+h.project.Repo+"/labels", "-f", "name="+protocol.TemporaryIgnoreLabel, "-f", "color=ededed")
		// Reconcile even on a lost response or concurrent label creation.
		id, labels, err := h.temporaryIgnoreCreatePreflight(ctx, "")
		if err != nil && writeErr != nil {
			return "", nil, &protocol.PreflightError{Err: fmt.Errorf("could not confirm %s: %w", protocol.TemporaryIgnoreLabel, writeErr)}
		}
		return id, labels, err
	}
	var ign struct{ ID string }
	if json.Unmarshal(repo.Ign, &ign) != nil || ign.ID == "" {
		return "", nil, &protocol.PreflightError{Err: &failure{phase: "verify temporary-ignore create capability",
			cause: "the label " + protocol.TemporaryIgnoreLabel + " does not exist in the repository; creating an issue without it would leave the issue claimable, so nothing was created"}}
	}
	labelIDs := []string{ign.ID}
	if h.project.RequiredLabel != "" {
		if repo.Req == nil || repo.Req.ID == "" {
			return "", nil, &protocol.PreflightError{Err: &failure{phase: "verify temporary-ignore create capability",
				cause: "the project's required label " + h.project.RequiredLabel + " does not exist in the repository, so the protected create was refused before any write"}}
		}
		labelIDs = append(labelIDs, repo.Req.ID)
	}
	return repo.ID, labelIDs, nil
}

// CreateWithTemporaryIgnoreProof behaves like CreateWithTemporaryIgnore
// but additionally returns the bounded opaque proof credential minted
// from the original create write's own response. The proof is empty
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

	repoID, labelIDs, perr := h.temporaryIgnoreCreatePreflight(ctx, requestID)
	if perr != nil {
		return protocol.Issue{}, "", perr
	}
	ids := make([]string, 0, len(labelIDs))
	for _, id := range labelIDs {
		ids = append(ids, strconvQuote(id))
	}
	// Desk write-time authorization checkpoint (#955): the preflight has
	// resolved repo and label ids — everything the one createIssue
	// mutation needs — so the external write is the very next step; a
	// refusal is a zero-write outcome.
	if err := protocol.DeskWriteRefusal(ctx, protocol.DeskWriteCreate, requestID); err != nil {
		return protocol.Issue{}, "", err
	}
	mutation := fmt.Sprintf(
		`mutation($repo:ID!,$title:String!,$body:String!){createIssue(input:{repositoryId:$repo,title:$title,body:$body,labelIds:[%s]}){issue{id number labels(first:100){pageInfo{hasNextPage} nodes{id name}}}}}`,
		strings.Join(ids, ","))
	out, werr := h.gh(ctx, "create issue",
		"api", "graphql", "-f", "query="+mutation,
		"-f", "repo="+repoID, "-f", "title="+title, "-f", "body="+fullBody)

	if werr == nil {
		created, perr := parseCreateIssueResponse(out)
		switch {
		case perr == nil:
			// Known write: the proof comes only from this response.
			num := fmt.Sprintf("%d", created.Number)
			fresh, gerr := h.Get(ctx, num)
			if gerr != nil {
				// The identity is confirmed by the create receipt even though
				// the fresh read failed; the caller keeps the issue and
				// reconciles.
				return protocol.Issue{ID: num}, proofFromReceipt(created), gerr
			}
			issue, verr := h.verifyProtectedCreate(fresh, marker)
			return issue, proofFromReceipt(created), verr
		case created != nil && created.Number > 0:
			// The write created a trustworthy issue number, but its label
			// facts are missing or truncated: protection cannot be judged
			// and no proof can be minted. Keep the known number for the
			// caller — recovery must not depend on the marker search alone.
			return protocol.Issue{ID: fmt.Sprintf("%d", created.Number)}, "",
				&failure{phase: "create issue",
					cause: fmt.Sprintf("issue #%d was created but the create response's label facts are incomplete; whether %s was attached is unknown and no ownership proof exists", created.Number, protocol.TemporaryIgnoreLabel)}
		}
		// Unusable receipt without a trusted number: reconcile below.
		werr = perr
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

// ghCreatedIssue is the raw created-issue node in the mutation response.
// The label pagination is strict: a missing or null hasNextPage must
// never be read as "the list is complete".
type ghCreatedIssue struct {
	ID     string `json:"id"`
	Number int    `json:"number"`
	Labels *struct {
		PageInfo ghPageInfo    `json:"pageInfo"`
		Nodes    []ghLabelNode `json:"nodes"`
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
	Number int
	Labels []ghLabelNode
}

// parseCreateIssueResponse extracts the created issue, or nil with an
// error when the receipt is unusable. Two shapes are distinguished:
//
//   - createIssue:null with GraphQL errors: the whole mutation was
//     rejected and, verified live, no issue was created — the caller
//     reconciles by search;
//   - an issue with a trustworthy number but missing or truncated label
//     facts: returned WITH its number (created != nil) so the known
//     identity survives, while the label facts stay unknown.
func parseCreateIssueResponse(out string) (*ghCreatedIssue, error) {
	var wire ghCreateIssueWire
	if err := json.Unmarshal([]byte(out), &wire); err != nil {
		return nil, &failure{phase: "create issue", cause: "create response was not parsable"}
	}
	if wire.Data.CreateIssue == nil || wire.Data.CreateIssue.Issue == nil {
		// createIssue:null — the whole mutation was rejected and, verified
		// live, no issue was created.
		return nil, &failure{phase: "create issue", cause: "the create mutation was rejected"}
	}
	created := wire.Data.CreateIssue.Issue
	if created.Number <= 0 || created.ID == "" {
		return nil, &failure{phase: "create issue", cause: "create response is missing the created issue identity"}
	}
	if created.Labels == nil || !created.Labels.PageInfo.valid() || created.Labels.Nodes == nil {
		// The issue identity is trustworthy, its label facts are not.
		return created, &failure{phase: "create issue", cause: "create response is missing or truncates the created labels"}
	}
	return created, nil
}
