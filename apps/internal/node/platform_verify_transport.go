package node

// Platform-verify transport (#828): the claim poll and the receipt post on
// the existing authenticated execution channel. The claim key of the
// original Team's issue claim is never attached to these requests; this
// side authenticates with the execution Bearer token, its runner identity
// and — for the receipt — the short-lived verification lease.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyPostLimit bounds one platform-verify response body.
const verifyPostLimit = 1 << 20

// claimPlatformVerify polls for one matching verification request. A 204
// answers (nil, nil); a returned claim is validated before use.
func (c *Client) claimPlatformVerify(ctx context.Context) (*p.PlatformVerifyClaim, error) {
	poll := p.PlatformVerifyClaimPoll{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}
	var claim p.PlatformVerifyClaim
	found, err := c.verifyPost(ctx, p.PlatformVerifyClaimPath, nil, poll, &claim)
	if err != nil || !found {
		return nil, err
	}
	if err := claim.Validate(); err != nil {
		return nil, fmt.Errorf("platform verify: invalid claim: %w", err)
	}
	return &claim, nil
}

// postPlatformVerifyReceipt answers the lease with the execution receipt and
// returns the Server's acknowledgement. Transport failures retry inside the
// lease window; a stale or conflicting ack is reported, never acted on.
func (c *Client) postPlatformVerifyReceipt(ctx context.Context, claim *p.PlatformVerifyClaim, receipt p.PlatformVerifyReceipt) (string, error) {
	header := map[string]string{p.PlatformVerifyLeaseHeader: claim.Lease}
	until := claim.LeaseUntil
	if time.Until(until) <= 0 {
		until = time.Now().Add(time.Second)
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	var ack p.PlatformVerifyReceiptAck
	for {
		found, err := c.verifyPost(ctx, p.PlatformVerifyReceiptPath, header, receipt, &ack)
		if err == nil {
			if !found {
				return "", errors.New("platform verify: receipt answered without an acknowledgement")
			}
			if err := ack.Validate(); err != nil {
				return "", fmt.Errorf("platform verify: invalid receipt acknowledgement: %w", err)
			}
			return ack.Outcome, nil
		}
		// Only an ambiguous transport failure inside the lease window may
		// retry: the Server deduplicates an exact replay as duplicate.
		if ctx.Err() != nil || !canRetry("platform-verify/receipt", err) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// verifyPost is the platform-verify transport: one POST on the existing
// authenticated execution channel with the Bearer token, optional extra
// headers (the verification lease), and the runner identity headers. The
// original Team's claim key is never attached. 204 reports false; 200 decodes
// out; anything else is a bounded, redacted server failure.
func (c *Client) verifyPost(ctx context.Context, op string, extra map[string]string, in, out any) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, e := json.Marshal(in)
	if e != nil {
		return false, e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, c.server+"/api/v1/exec/"+op, bytes.NewReader(data))
	if e != nil {
		return false, e
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	if c.runnerID != "" {
		req.Header.Set("X-ClickVibe-Runner-ID", c.runnerID)
		req.Header.Set("X-ClickVibe-Runner-Name", c.runnerName)
	}
	resp, e := c.http.Do(req)
	if e != nil {
		return false, e
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return false, nil
	case http.StatusConflict:
		return false, ErrRevoked
	case http.StatusOK:
		b, e := io.ReadAll(io.LimitReader(resp.Body, verifyPostLimit+1))
		if e != nil {
			return false, e
		}
		if len(b) > verifyPostLimit {
			return false, errors.New("platform verify: response exceeds 1 MiB")
		}
		if out != nil {
			return true, json.Unmarshal(b, out)
		}
		return true, nil
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, &serverFailure{
			msg:       fmt.Sprintf("HTTP %d: %s", resp.StatusCode, b),
			status:    resp.StatusCode,
			transient: false,
		}
	}
}
