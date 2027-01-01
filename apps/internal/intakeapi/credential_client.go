package intakeapi

// Issue #1193: the Intake's independent credential-identification reporting
// transport. The Intake fetches the derived credential-ID key over the
// node-authenticated operations channel (GET protocol.CredentialBootstrapPath)
// and posts its redacted configuration-credential report (POST
// protocol.CredentialReportPath), both authenticated with the existing
// Bearer CV_INTAKE_TOKEN. No scope header value, no extra header and no
// instance header exist: the Server attributes the report to its fixed
// logical `intake` source from the authentication category alone.
//
// Failure rules follow the package contract: errors are fixed opaque
// categories (Failure), never carrying URLs, status text or any payload
// content. The bootstrap payload is node-authentication material and is
// never logged or serialized anywhere but to the caller in memory.

import (
	"context"
	"encoding/json"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// CredentialBootstrap fetches the derived credential-ID key (and, for
// completeness, the bootstrap payload's project projections; an Intake node
// receives none). The returned payload is secret-adjacent material: callers
// must keep it in memory only.
func (c *Client) CredentialBootstrap(ctx context.Context) (p.CredentialBootstrap, error) {
	var out p.CredentialBootstrap
	data, err := c.do(ctx, "GET", p.CredentialBootstrapPath, "", nil)
	if err != nil {
		return p.CredentialBootstrap{}, err
	}
	if json.Unmarshal(data, &out) != nil {
		return p.CredentialBootstrap{}, &Failure{Operation: "model-credentials/bootstrap", Reason: "invalid upstream JSON"}
	}
	return out, nil
}

// SubmitCredentialReport posts the redacted configuration-credential
// report. A 200 with any (even empty) body is success; anything else is a
// fixed opaque failure.
func (c *Client) SubmitCredentialReport(ctx context.Context, report p.CredentialReport) error {
	data, err := c.do(ctx, "POST", p.CredentialReportPath, "", report)
	if err != nil {
		return err
	}
	_ = data
	return nil
}
