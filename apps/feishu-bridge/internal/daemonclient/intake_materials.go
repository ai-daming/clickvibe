package daemonclient

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Intake-material endpoints and bounds mirroring the daemon contract. The
// daemon rejects anything beyond these before touching storage, so the
// client refuses them before any request is sent.
const (
	intakeMaterialsPath = "/api/v1/intake-materials"
	// maxIntakeMaterialBytes matches the daemon's per-material payload cap.
	maxIntakeMaterialBytes = 50 << 20
	// maxIntakeMaterialName matches the daemon's display-name cap.
	maxIntakeMaterialName = 255
)

// MaterialView mirrors the daemon's intake material view. Original bytes
// never travel back: a view is metadata only.
type MaterialView struct {
	ID          string `json:"id"`
	IntakeID    string `json:"intake_id,omitempty"`
	Name        string `json:"name"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	State       string `json:"state"`
}

func (view MaterialView) verifiedReplay(name, contentType string, data []byte) (MaterialView, error) {
	if view.ID == "" || view.SHA256 != "" && (view.Name != name || view.ContentType != contentType || view.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data))) {
		return MaterialView{}, fmt.Errorf("%w: 已登记的附件与本次文件不一致", ErrInvalidArgument)
	}
	return view, nil
}

// originQuery renders the trusted origin triple the daemon requires on every
// intake-material request so operations are scoped to one connector +
// conversation + verified requester.
func (o *IntakeOrigin) originQuery() url.Values {
	return url.Values{
		"connector":    {o.Connector},
		"conversation": {o.Conversation},
		"requester":    {o.Requester},
	}
}

// validateMaterialOrigin refuses an incomplete origin triple before any
// request: every material operation is scoped by connector, conversation and
// verified requester.
func validateMaterialOrigin(origin *IntakeOrigin) error {
	if origin == nil || strings.TrimSpace(origin.Connector) == "" ||
		strings.TrimSpace(origin.Conversation) == "" || strings.TrimSpace(origin.Requester) == "" {
		return fmt.Errorf("%w: material origin must carry connector, conversation and requester", ErrInvalidArgument)
	}
	return nil
}

// validateMaterialUpload enforces the client-side contract on a material
// upload before any request is sent.
func validateMaterialUpload(operation, name, contentType string, data []byte) error {
	if strings.TrimSpace(operation) == "" {
		return fmt.Errorf("%w: material operation id is empty", ErrInvalidArgument)
	}
	if name == "" || len(name) > maxIntakeMaterialName {
		return fmt.Errorf("%w: material name %q must be 1..%d bytes", ErrInvalidArgument, name, maxIntakeMaterialName)
	}
	if len(contentType) > 127 {
		return fmt.Errorf("%w: material content type exceeds 127 bytes", ErrInvalidArgument)
	}
	if len(data) == 0 || len(data) > maxIntakeMaterialBytes {
		return fmt.Errorf("%w: material payload must be 1..%d bytes", ErrInvalidArgument, maxIntakeMaterialBytes)
	}
	return nil
}

// UploadIntakeMaterial uploads one original-bytes material for a not-yet-
// created intake session on repo. It first verifies the stable operation by
// id: a known operation replays its recorded material and never re-sends
// bytes; only a verified 404 performs exactly one raw-bytes POST carrying
// Bearer auth, the Idempotency-Key operation and the origin triple. Any other lookup outcome is an
// unknown state: it surfaces as an error and never leads to a blind write.
// The upload never follows redirects.
func (c *Client) UploadIntakeMaterial(ctx context.Context, origin *IntakeOrigin, repo, operation, name, contentType string, data []byte) (MaterialView, error) {
	if err := validateMaterialOrigin(origin); err != nil {
		return MaterialView{}, err
	}
	if !validRepoKey(repo) {
		return MaterialView{}, fmt.Errorf("%w: material repo %q must be owner/repo", ErrInvalidArgument, repo)
	}
	if err := validateMaterialUpload(operation, name, contentType, data); err != nil {
		return MaterialView{}, err
	}
	q := origin.originQuery()
	q.Set("operation_id", operation)
	q.Set("repo", repo)
	var known MaterialView
	err := c.doJSON(ctx, http.MethodGet, intakeMaterialsPath+"?"+q.Encode(), nil, &known)
	if err == nil {
		return known.verifiedReplay(name, contentType, data)
	}
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		return MaterialView{}, err
	}
	up := origin.originQuery()
	up.Set("name", name)
	up.Set("repo", repo)
	var view MaterialView
	if err := c.doMutationRaw(ctx, http.MethodPost, intakeMaterialsPath+"?"+up.Encode(), contentType, data, &view, operation); err != nil {
		return MaterialView{}, err
	}
	return view, nil
}

// UploadSessionMaterial uploads one original-bytes material into an existing
// intake session under the session's own origin (the original requester,
// never the caller-side actor). Same verify-then-single-write discipline as
// UploadIntakeMaterial; session uploads take no create_key.
func (c *Client) UploadSessionMaterial(ctx context.Context, id string, origin *IntakeOrigin, operation, name, contentType string, data []byte) (MaterialView, error) {
	if strings.TrimSpace(id) == "" {
		return MaterialView{}, fmt.Errorf("%w: material session id is empty", ErrInvalidArgument)
	}
	if err := validateMaterialOrigin(origin); err != nil {
		return MaterialView{}, err
	}
	if err := validateMaterialUpload(operation, name, contentType, data); err != nil {
		return MaterialView{}, err
	}
	base := intakesPath + "/" + url.PathEscape(id) + "/materials"
	q := origin.originQuery()
	q.Set("operation_id", operation)
	var known MaterialView
	err := c.doJSON(ctx, http.MethodGet, base+"?"+q.Encode(), nil, &known)
	if err == nil {
		return known.verifiedReplay(name, contentType, data)
	}
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		return MaterialView{}, err
	}
	up := origin.originQuery()
	up.Set("name", name)
	var view MaterialView
	if err := c.doMutationRaw(ctx, http.MethodPost, base+"?"+up.Encode(), contentType, data, &view, operation); err != nil {
		return MaterialView{}, err
	}
	return view, nil
}

// ListIntakeMaterials lists one session's materials scoped to the session's
// origin triple. A missing list decodes as empty.
func (c *Client) ListIntakeMaterials(ctx context.Context, id string, origin *IntakeOrigin) ([]MaterialView, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: material session id is empty", ErrInvalidArgument)
	}
	if err := validateMaterialOrigin(origin); err != nil {
		return nil, err
	}
	path := intakesPath + "/" + url.PathEscape(id) + "/materials?" + origin.originQuery().Encode()
	var envelope struct {
		Materials []MaterialView `json:"materials"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &envelope); err != nil {
		return nil, err
	}
	if envelope.Materials == nil {
		envelope.Materials = []MaterialView{}
	}
	return envelope.Materials, nil
}

// ReadIntakeMaterialContent reads at most maxBytes of one session material's
// original bytes, scoped to the session's origin triple. Bounds are enforced
// before any request (0 or above the protocol cap is refused) and again on
// the response, so a misbehaving daemon can never buffer an unbounded body.
// Daemon failures surface as bounded, secret-redacted *Error values.
func (c *Client) ReadIntakeMaterialContent(ctx context.Context, id string, origin *IntakeOrigin, materialID string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: material session id is empty", ErrInvalidArgument)
	}
	if err := validateMaterialOrigin(origin); err != nil {
		return nil, err
	}
	if strings.TrimSpace(materialID) == "" {
		return nil, fmt.Errorf("%w: material id is empty", ErrInvalidArgument)
	}
	if maxBytes <= 0 || maxBytes > maxIntakeMaterialBytes {
		return nil, fmt.Errorf("%w: material read bound %d must be 1..%d bytes", ErrInvalidArgument, maxBytes, maxIntakeMaterialBytes)
	}
	path := intakesPath + "/" + url.PathEscape(id) + "/materials/" + url.PathEscape(materialID) +
		"/content?" + origin.originQuery().Encode()
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultJSONTimeout)
		defer cancel()
	}
	resp, err := c.send(false, ctx, http.MethodGet, path, "", nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("daemonclient: read material content: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.decodeErrorResponse(resp.StatusCode, body)
	}
	if len(body) > int(maxBytes) {
		return nil, fmt.Errorf("daemonclient: material content exceeds %d bytes", maxBytes)
	}
	return body, nil
}
