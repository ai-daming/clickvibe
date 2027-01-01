package node

// Issue #1193: the Runner's credential-identification reporting transport.
// The Runner fetches the derived credential-ID key (and its project/identity
// model projections) over the node-authenticated operations channel
// (GET protocol.CredentialBootstrapPath) and posts its redacted
// configuration-credential report (POST protocol.CredentialReportPath),
// both authenticated with the existing Bearer CV_SERVER_TOKEN and the
// Runner identity headers the Server already attributes claims and
// heartbeats with. No extra header, no scope negotiation: the Server
// attributes the report to the Runner the header names.
//
// Failure rules follow the package contract: fixed opaque error categories,
// never carrying URLs, status text or payload content. The bootstrap
// payload is node-authentication material and is kept in memory only — it
// is never logged or serialized anywhere but to the caller.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// credentialReportBodyLimit bounds every response read on this channel.
const credentialReportBodyLimit = 1 << 20

// opsRequest builds one node-authenticated request on the operations
// channel: the same identity headers the claim and heartbeat routes carry.
func (c *Client) opsRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.runnerID != "" {
		req.Header.Set("X-ClickVibe-Runner-ID", c.runnerID)
		req.Header.Set("X-ClickVibe-Runner-Name", c.runnerName)
	}
	return req, nil
}

// CredentialBootstrap fetches the derived credential-ID key plus this
// Runner's per-project identity/role/model projections. The returned
// payload is secret-adjacent material: callers must keep it in memory only.
func (c *Client) CredentialBootstrap(ctx context.Context) (p.CredentialBootstrap, error) {
	req, err := c.opsRequest(ctx, http.MethodGet, p.CredentialBootstrapPath, nil)
	if err != nil {
		return p.CredentialBootstrap{}, err
	}
	return decodeCredentialOps[p.CredentialBootstrap](c, ctx, req, "model-credentials/bootstrap")
}

// SubmitCredentialReport posts the redacted configuration-credential
// report. A 200 with any (even empty) body is success; anything else is a
// fixed opaque failure.
func (c *Client) SubmitCredentialReport(ctx context.Context, report p.CredentialReport) error {
	raw, err := json.Marshal(report)
	if err != nil {
		return err
	}
	req, err := c.opsRequest(ctx, http.MethodPost, p.CredentialReportPath, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	_, err = decodeCredentialOps[json.RawMessage](c, ctx, req, "model-credentials/report")
	return err
}

// decodeCredentialOps performs one bounded operations-channel exchange and
// decodes the response. A non-200 answer is a fixed opaque failure naming
// only the operation.
func decodeCredentialOps[T any](c *Client, ctx context.Context, req *http.Request, op string) (T, error) {
	var out T
	resp, err := c.http.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, credentialReportBodyLimit))
	if err != nil {
		return out, err
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("%s: %w", op, errors.New("node authentication or request rejected"))
	}
	if len(data) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, &credentialOpsDecode{op: op}
	}
	return out, nil
}

// credentialOpsDecode is a fixed opaque decode failure: it never carries
// payload content.
type credentialOpsDecode struct{ op string }

func (e *credentialOpsDecode) Error() string { return e.op + ": invalid upstream JSON" }
