package intakeapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Private intake archive callbacks (#641). Intake uses these over the same
// authenticated callback channel as the round operations. Write
// authentication uses the connector-persisted archive token header
// (X-Intake-Archive) so a pending local spool can be handed off after an
// Intake or Server restart without waiting for a new user message; clients
// without that token fall back to an active round X-Intake-Scope binding.
// The Server resolves and enforces the authoritative conversation scope on
// every write; these endpoints never expose a cross-conversation read.

const archiveHeader = "X-Intake-Archive"

// NewArchiveClient returns a token-bound client that writes archived call
// evidence using the Connector's persisted archive token. An empty
// archiveToken is valid when the caller supplies archiveToken per call or
// uses an active-scope client.
func NewArchiveClient(server, token, archiveToken string) *Client {
	c := NewClient(server, token, "")
	c.archiveToken = archiveToken
	return c
}

// Archive submits one private record (a model call or other fact). The
// call is idempotent per record key on the Server: re-sending the same
// record after a partial handoff is a no-op, and a changed record for an
// already archived key conflicts without rewriting the original.
func (c *Client) Archive(ctx context.Context, rec p.IntakeRecord) error {
	path := Prefix + "archive"
	body, err := json.Marshal(rec)
	if err != nil {
		return errFailed
	}
	if len(body) > ArchiveBodyLimit {
		// #1194: enforce the archive body bound at the caller. A record
		// above it would draw the endpoint's uniform decode-failure 400 —
		// the same answer as the old-peer strict-decode rejection — so it
		// must fail locally, keeping the original error and the spooled
		// evidence, instead of masquerading as an unsupported peer.
		return errFailed
	}
	req, err := c.archiveRequest(ctx, http.MethodPost, path, "", bytes.NewReader(body), "application/json")
	if err != nil {
		return requestFailure(path, err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return requestFailure(path, err)
	}
	defer resp.Body.Close()
	// The acknowledgement has no required body; drain a bounded amount so
	// connection reuse works without buffering arbitrary data.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &Failure{"archive", fmt.Sprintf("upstream HTTP %d", resp.StatusCode)}
	}
	return nil
}

// ArchiveAttachment stores one original byte sequence (for example an
// allowlisted native session file) under its conversation and key. The
// Server computes the digest and size from the bytes and returns the
// attachment record; the caller puts that digest into the referring call
// record only after this succeeds.
func (c *Client) ArchiveAttachment(ctx context.Context, key string, meta p.IntakeAttachmentMeta, r io.Reader) (p.IntakeAttachment, error) {
	var out p.IntakeAttachment
	if key == "" || r == nil {
		return out, p.ErrIntakeRecord
	}
	path := Prefix + "archive/attachment"
	q := url.Values{}
	q.Set("key", key)
	if meta.Name != "" {
		q.Set("name", meta.Name)
	}
	if meta.ContentType != "" {
		q.Set("content_type", meta.ContentType)
	}
	req, err := c.archiveRequest(ctx, http.MethodPost, path, q.Encode(), r, "application/octet-stream")
	if err != nil {
		return out, requestFailure(path, err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return out, requestFailure(path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return out, requestFailure(path, err)
	}
	if len(data) > maxBody {
		return out, &Failure{"archive/attachment", "upstream response too large"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, &Failure{"archive/attachment", fmt.Sprintf("upstream HTTP %d", resp.StatusCode)}
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, &Failure{"archive/attachment", "invalid upstream JSON"}
	}
	if !p.ValidIntakeDigest(out.Digest) || out.Size < 0 {
		return out, &Failure{"archive/attachment", "invalid attachment receipt"}
	}
	return out, nil
}

// ArchiveRecords reads back this conversation's private archive records via
// the persisted archive token, narrowed by one record kind and, when
// fromSeq > 0, bounded to the current turn (#949): only records with
// Seq >= fromSeq come back, so a round reads the history and evidence of
// its own turn (the triggering dialog.Request ArchiveSeq base) without
// pulling earlier turns. limit and after page through the turn; the Server
// caps the page size, so callers treat a full page as "maybe more". It is
// useful to the Intake process when verifying a handoff or recovering
// cross-turn context; normal discussion rounds never depend on it.
func (c *Client) ArchiveRecords(ctx context.Context, kind string, fromSeq int64, limit int, after string) ([]p.IntakeRecord, error) {
	q := url.Values{}
	if kind != "" {
		q.Set("kind", kind)
	}
	if fromSeq > 0 {
		q.Set("from_seq", fmt.Sprintf("%d", fromSeq))
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	if after != "" {
		q.Set("after", after)
	}
	path := Prefix + "archive/records"
	req, err := c.archiveRequest(ctx, http.MethodGet, path, q.Encode(), nil, "")
	if err != nil {
		return nil, requestFailure(path, err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, requestFailure(path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, requestFailure(path, err)
	}
	if len(data) > maxBody {
		return nil, &Failure{"archive/records", "upstream response too large"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &Failure{"archive/records", fmt.Sprintf("upstream HTTP %d", resp.StatusCode)}
	}
	var out struct {
		Records *[]p.IntakeRecord `json:"records"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Records == nil {
		return nil, &Failure{"archive/records", "invalid upstream JSON"}
	}
	return *out.Records, nil
}

// ArchiveAttachmentBytes reads back one archived attachment or native
// session original by digest inside the authenticated conversation scope.
func (c *Client) ArchiveAttachmentBytes(ctx context.Context, digest string) ([]byte, error) {
	if !p.ValidIntakeDigest(digest) {
		return nil, p.ErrIntakeScope
	}
	path := Prefix + "archive/attachment"
	q := url.Values{}
	q.Set("digest", digest)
	req, err := c.archiveRequest(ctx, http.MethodGet, path, q.Encode(), nil, "")
	if err != nil {
		return nil, requestFailure(path, err)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, requestFailure(path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, requestFailure(path, err)
	}
	if len(data) > maxBody {
		return nil, &Failure{"archive/attachment", "upstream response too large"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &Failure{"archive/attachment", fmt.Sprintf("upstream HTTP %d", resp.StatusCode)}
	}
	return data, nil
}

// archiveRequest builds one archive callback request. Write authentication
// prefers the persisted archive token; without one, an active round scope is
// carried as X-Intake-Scope exactly like the other callback calls.
func (c *Client) archiveRequest(ctx context.Context, method, path, query string, body io.Reader, contentType string) (*http.Request, error) {
	full := c.base + path
	if query != "" {
		full += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, method, full, body)
	if err != nil {
		return nil, errors.New("archive request invalid")
	}
	req.Header.Set("Authorization", authHeader+c.token)
	switch {
	case c.archiveToken != "":
		req.Header.Set(archiveHeader, c.archiveToken)
	case c.scope != "":
		req.Header.Set(scopeHeader, c.scope)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if strings.HasPrefix(path, Prefix+"archive/") && method == http.MethodGet {
		req.Header.Set("Accept", "application/json")
	}
	return req, nil
}
