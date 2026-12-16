package daemonclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Intake endpoint paths (relative to the daemon base URL).
const (
	intakesPath       = "/api/v1/intakes"
	intakePendingPath = "/api/v1/intakes/pending"
)

// IntakeOrigin identifies the trusted channel adapter that owns an intake
// session: which bot, which conversation scope, and which verified platform
// requester started it.
type IntakeOrigin struct {
	Connector    string `json:"connector"`
	Conversation string `json:"conversation,omitempty"`
	Requester    string `json:"requester,omitempty"`
}

// IntakeAttachment is an attachment uploaded with an intake input. The
// daemon accepts decoded bytes up to a bounded per-request cap and never
// echoes attachment bytes back in responses.
type IntakeAttachment struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	ContentType string `json:"content_type,omitempty"`
	DataBase64  string `json:"data_base64,omitempty"`
	// DeliveryState records the transport outcome of an artifact receipt
	// ("failed", "unknown" or "delivered"); DeliveredMessageID carries the
	// platform message id and is required only for "delivered". Both ride
	// only on artifact_receipt inputs; ordinary payloads omit them.
	DeliveryState      string `json:"delivery_state,omitempty"`
	DeliveredMessageID string `json:"delivered_message_id,omitempty"`
}

// IntakeInput is one operation on an intake session. ID is the caller's
// stable operation or platform-message ID and doubles as the mutation
// idempotency key. Kind is one of message, confirm, pause, cancel, resume,
// reuse, new, delivered, bound, binding_conflict.
type IntakeInput struct {
	ID          string             `json:"id"`
	Kind        string             `json:"kind"`
	Actor       string             `json:"actor,omitempty"`
	Text        string             `json:"text,omitempty"`
	Revision    int64              `json:"revision,omitempty"`
	DeliveryID  string             `json:"delivery_id,omitempty"`
	SentAt      int64              `json:"sent_at,omitempty"` // Unix ms, optional
	Attachments []IntakeAttachment `json:"attachments,omitempty"`
	// ArtifactID names the intake material an artifact_receipt input
	// reports about; DeliveryState is its transport outcome. Optional;
	// payloads without an artifact receipt omit both.
	ArtifactID    string `json:"artifact_id,omitempty"`
	DeliveryState string `json:"delivery_state,omitempty"`
	// CreateOnly marks a confirm that only creates the Issue without
	// starting execution. Optional; ordinary inputs omit it.
	CreateOnly     bool `json:"create_only,omitempty"`
	MentionsOthers bool `json:"mentions_others,omitempty"`
	// ParentMessageID carries the Feishu reply/quote target of the source
	// message as platform-side quote evidence. An ordinary thread reply
	// answers the routed topic root itself, so senders normalize that case to
	// empty: only a distinct quote target travels, and the topic root is
	// never mistaken for a quote of an earlier message. Optional; payloads
	// from senders without this evidence simply omit the key.
	ParentMessageID string `json:"parent_message_id,omitempty"`
	// DeliveredMessageID carries the actual Feishu message id a delivered
	// prompt received on the platform. It rides only on a verified
	// "delivered" input and gives the Daemon a stable association clue for
	// later bounded read-only reconciliation. Optional; old payloads omit it.
	DeliveredMessageID string `json:"delivered_message_id,omitempty"`
}

// IntakeMessage is one message in a session transcript. Role is "user" or
// "assistant"; response messages never carry attachment bytes.
type IntakeMessage struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	Text string `json:"text,omitempty"`
	// Attachments mirror the material ids bound to this message; response
	// messages never carry attachment bytes.
	Attachments []IntakeAttachment `json:"attachments,omitempty"`
}

// IntakeSession mirrors the daemon's intake session snapshot. Fields with no
// data may be omitted by the daemon; callers must default missing arrays to
// empty and render the server-provided status.
type IntakeSession struct {
	ID          string          `json:"id"`
	Repo        string          `json:"repo"`
	Revision    int64           `json:"revision"`
	Status      string          `json:"status"`
	Origin      *IntakeOrigin   `json:"origin,omitempty"`
	Messages    []IntakeMessage `json:"messages,omitempty"`
	Actions     []string        `json:"actions,omitempty"`
	DeliveryID  string          `json:"delivery_id,omitempty"`
	IssueKey    string          `json:"issue_key,omitempty"`
	IssueURL    string          `json:"issue_url,omitempty"`
	IssueReused bool            `json:"issue_reused,omitempty"`
	Error       string          `json:"error,omitempty"`
	// Spec negotiation fields (requirement-spec phase). CreateOnly marks a
	// session that only collects and never self-creates an Issue.
	SpecStatus    string `json:"spec_status,omitempty"`
	SpecSummary   string `json:"spec_summary,omitempty"`
	SpecQuestion  string `json:"spec_question,omitempty"`
	CreateOnly    bool   `json:"create_only,omitempty"`
	SpecRevision  int64  `json:"spec_revision,omitempty"`
	ScopeRevision int64  `json:"scope_revision,omitempty"`
}

// CreateIntake starts a new intake session for repo on behalf of origin,
// submitting input as the first operation. input.ID is the idempotency key.
func (c *Client) CreateIntake(ctx context.Context, repo string, origin *IntakeOrigin, input IntakeInput) (IntakeSession, error) {
	if !validRepoKey(repo) {
		return IntakeSession{}, fmt.Errorf("%w: create intake repo %q must be owner/repo", ErrInvalidArgument, repo)
	}
	if err := validateIntakeInput(input); err != nil {
		return IntakeSession{}, err
	}
	payload, err := json.Marshal(struct {
		Repo   string        `json:"repo"`
		Origin *IntakeOrigin `json:"origin,omitempty"`
		Input  IntakeInput   `json:"input"`
	}{Repo: repo, Origin: origin, Input: input})
	if err != nil {
		return IntakeSession{}, fmt.Errorf("daemonclient: encode create intake: %w", err)
	}
	var session IntakeSession
	if err := c.doMutationJSON(ctx, http.MethodPost, intakesPath, payload, &session, input.ID); err != nil {
		return IntakeSession{}, err
	}
	return session, nil
}

// SubmitIntake applies input (kind message/confirm/pause/cancel/resume/
// reuse/new/delivered/bound/binding_conflict/approve_issue_edit/
// artifact_receipt) to session id. input.ID is the idempotency key.
func (c *Client) SubmitIntake(ctx context.Context, id string, input IntakeInput) (IntakeSession, error) {
	if strings.TrimSpace(id) == "" {
		return IntakeSession{}, fmt.Errorf("%w: submit intake id is empty", ErrInvalidArgument)
	}
	if err := validateIntakeInput(input); err != nil {
		return IntakeSession{}, err
	}
	payload, err := json.Marshal(stripArtifactReceiptDelivery(input))
	if err != nil {
		return IntakeSession{}, fmt.Errorf("daemonclient: encode intake input: %w", err)
	}
	var session IntakeSession
	path := intakesPath + "/" + url.PathEscape(id) + "/inputs"
	if err := c.doMutationJSON(ctx, http.MethodPost, path, payload, &session, input.ID); err != nil {
		return IntakeSession{}, err
	}
	return session, nil
}

// Intakes lists intake sessions scoped to this client's credentials. With a
// non-empty connector only sessions originating from that connector are
// returned; conversation narrows further (exact match); active restricts to
// non-terminal sessions plus completed-but-unbound ones.
func (c *Client) Intakes(ctx context.Context, connector, conversation string, active bool) ([]IntakeSession, error) {
	q := url.Values{}
	if connector != "" {
		q.Set("connector", connector)
	}
	if conversation != "" {
		q.Set("conversation", conversation)
	}
	if active {
		q.Set("active", "true")
	}
	path := intakesPath
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var envelope struct {
		Intakes []IntakeSession `json:"intakes"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &envelope); err != nil {
		return nil, err
	}
	if envelope.Intakes == nil {
		envelope.Intakes = []IntakeSession{}
	}
	return envelope.Intakes, nil
}

// IntakePending reports whether an unbound issue with issueKey (form
// "owner/repo#N") still has a relevant in-flight or unrecorded-result intake
// session. Only invoke before attaching a new external topic to an unbound
// issue.
func (c *Client) IntakePending(ctx context.Context, repo, issueKey string) (bool, error) {
	if !validRepoKey(repo) {
		return false, fmt.Errorf("%w: intake pending repo %q must be owner/repo", ErrInvalidArgument, repo)
	}
	if strings.TrimSpace(issueKey) == "" {
		return false, fmt.Errorf("%w: intake pending issue key is empty", ErrInvalidArgument)
	}
	q := url.Values{"repo": {repo}, "issue_key": {issueKey}}
	var envelope struct {
		Pending bool `json:"pending"`
	}
	path := intakePendingPath + "?" + q.Encode()
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &envelope); err != nil {
		return false, err
	}
	return envelope.Pending, nil
}

// GetIntake fetches one intake session by id.
func (c *Client) GetIntake(ctx context.Context, id string) (IntakeSession, error) {
	if strings.TrimSpace(id) == "" {
		return IntakeSession{}, fmt.Errorf("%w: get intake id is empty", ErrInvalidArgument)
	}
	var session IntakeSession
	path := intakesPath + "/" + url.PathEscape(id)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &session); err != nil {
		return IntakeSession{}, err
	}
	return session, nil
}

// stripArtifactReceiptDelivery removes the delivered message id from
// artifact receipts whose transport outcome is failed or unknown: only a
// verified delivery carries a platform message id, so a failure receipt
// never claims one (issue #506).
func stripArtifactReceiptDelivery(input IntakeInput) IntakeInput {
	if input.Kind == "artifact_receipt" && input.DeliveryState != "delivered" {
		input.DeliveredMessageID = ""
	}
	return input
}

// validateIntakeInput enforces the client-side contract on an intake input
// before any request is sent.
func validateIntakeInput(input IntakeInput) error {
	if strings.TrimSpace(input.ID) == "" {
		return fmt.Errorf("%w: intake input id is empty", ErrInvalidArgument)
	}
	switch input.Kind {
	case "message", "confirm", "pause", "cancel", "resume", "reuse", "new", "delivered", "bound", "binding_conflict",
		"approve_issue_edit", "artifact_receipt":
	default:
		return fmt.Errorf("%w: intake input kind %q", ErrInvalidArgument, input.Kind)
	}
	if input.Revision < 0 || input.SentAt < 0 {
		return fmt.Errorf("%w: intake input %q has negative revision or sent_at", ErrInvalidArgument, input.ID)
	}
	if input.Kind == "approve_issue_edit" && input.Revision <= 0 {
		return fmt.Errorf("%w: intake input %q approve_issue_edit requires a positive revision", ErrInvalidArgument, input.ID)
	}
	if input.Kind == "artifact_receipt" {
		if strings.TrimSpace(input.ArtifactID) == "" {
			return fmt.Errorf("%w: intake input %q artifact_receipt requires an artifact id", ErrInvalidArgument, input.ID)
		}
		switch input.DeliveryState {
		case "failed", "unknown":
		case "delivered":
			if strings.TrimSpace(input.DeliveredMessageID) == "" {
				return fmt.Errorf("%w: intake input %q delivered artifact_receipt requires a delivered message id", ErrInvalidArgument, input.ID)
			}
		default:
			return fmt.Errorf("%w: intake input %q artifact_receipt delivery state %q", ErrInvalidArgument, input.ID, input.DeliveryState)
		}
	}
	return nil
}
