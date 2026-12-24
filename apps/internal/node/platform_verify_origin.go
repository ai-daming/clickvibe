package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Origin-Team optional platform-verify interface (#828). These methods are
// the Client side of the cross-platform verification contract: they never
// run on the idle Runner claim path and never touch node.go's ordinary
// execution flow. An older Server answering 404 surfaces as
// ErrPlatformVerifyUnsupported so a caller can disable the capability
// without touching ordinary delivery.
var ErrPlatformVerifyUnsupported = errors.New("platform verify: not supported by this Server")

// platformVerifyBindPoll is the bounded polling interval while waiting for
// an in-flight progress save to reach its confirmed version.
const platformVerifyBindPoll = 200 * time.Millisecond

func platformVerifyUnsupported(err error) bool {
	var sf *serverFailure
	return errors.As(err, &sf) && sf.status == http.StatusNotFound
}

// platformVerifyDefinitive reports an error whose outcome is known and a
// query cannot reclassify: the Server answered with an HTTP status, revoked
// the claim, or the caller cancelled. Everything else that escapes send (a
// broken transport after the body may have been written, an undecodable
// body) leaves the write's outcome unknown.
func platformVerifyDefinitive(err error) bool {
	if errors.Is(err, ErrRevoked) || errors.Is(err, errLeaseExpired) || errors.Is(err, context.Canceled) {
		return true
	}
	var sf *serverFailure
	return errors.As(err, &sf)
}

// PlatformVerifyBinding pins the exact confirmed uploaded progress of this
// claim into a wire binding for one Job. head and base are the candidate
// head and baseline the Team expects to verify. Because SaveProgress runs
// ahead of the caller and confirms asynchronously, an unconfirmed save is a
// wait window, not a failure: the call polls the last Server-confirmed
// snapshot until it matches the expectation or the context ends, and a
// timeout names the expected and actual facts instead of guessing. A binding
// that can never match (a different requirement version, issue or claim)
// fails immediately with the underlying reason.
func (c *Client) PlatformVerifyBinding(ctx context.Context, job p.Job, head, base string) (p.PlatformVerifyBinding, error) {
	if !p.GitOID(head) || !p.GitOID(base) {
		return p.PlatformVerifyBinding{}, errors.New("platform verify: expected head and base must be full Git OIDs")
	}
	for {
		c.progressMu.Lock()
		configured, saved := c.progressConfigured, c.progressSaved
		c.progressMu.Unlock()
		if !configured {
			return p.PlatformVerifyBinding{}, errors.New("platform verify: claim progress is not configured")
		}
		if saved != nil {
			snap := *saved
			snap.Expect = ""
			binding, err := p.PlatformVerifyBindingFor(job, snap)
			if err != nil {
				// The confirmed progress can never satisfy this Job; waiting
				// would only hide a requirement, issue or claim mismatch.
				return p.PlatformVerifyBinding{}, fmt.Errorf("platform verify: confirmed progress does not match this job: %w", err)
			}
			if binding.Head == head && binding.Base == base {
				return binding, nil
			}
		}
		if err := ctx.Err(); err != nil {
			return p.PlatformVerifyBinding{}, fmt.Errorf(
				"platform verify: no confirmed progress matches expected head %s base %s within the wait window: %w", head, base, err)
		}
		timer := time.NewTimer(platformVerifyBindPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return p.PlatformVerifyBinding{}, fmt.Errorf(
				"platform verify: no confirmed progress matches expected head %s base %s within the wait window: %w", head, base, ctx.Err())
		case <-timer.C:
		}
	}
}

// RequestPlatformVerify posts one bounded cross-platform verification
// request under the original claim. RequestID is the idempotency key, so a
// transport failure whose outcome is unknown is reconciled by querying the
// same request before reporting failure: the request may have landed and a
// matching Runner may already be executing it. A definitive rejection
// (including an older Server's 404) is returned as-is, wrapped as
// ErrPlatformVerifyUnsupported for the 404 case.
func (c *Client) RequestPlatformVerify(ctx context.Context, req p.PlatformVerifyRequest) (p.PlatformVerifyStatus, error) {
	if err := req.Validate(); err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	var status p.PlatformVerifyStatus
	err := c.post(ctx, p.PlatformVerifyRequestPath, req, &status)
	if err == nil {
		return status, nil
	}
	if platformVerifyUnsupported(err) {
		return p.PlatformVerifyStatus{}, fmt.Errorf("%w: request", ErrPlatformVerifyUnsupported)
	}
	if !platformVerifyDefinitive(err) {
		if reconciled, qerr := c.queryForUnknownResult(ctx, req.RequestID); qerr == nil {
			return reconciled, nil
		}
	}
	return p.PlatformVerifyStatus{}, err
}

// QueryPlatformVerify reads the current status of one earlier request under
// the original claim. The status carries the binding, receipt evidence and
// explicit untested items; Applicable=false marks results the current
// candidate, baseline, requirement or claim no longer covers.
func (c *Client) QueryPlatformVerify(ctx context.Context, q p.PlatformVerifyQuery) (p.PlatformVerifyStatus, error) {
	if err := q.Validate(); err != nil {
		return p.PlatformVerifyStatus{}, err
	}
	var status p.PlatformVerifyStatus
	err := c.post(ctx, p.PlatformVerifyQueryPath, q, &status)
	if err == nil {
		return status, nil
	}
	if platformVerifyUnsupported(err) {
		return p.PlatformVerifyStatus{}, fmt.Errorf("%w: query", ErrPlatformVerifyUnsupported)
	}
	return p.PlatformVerifyStatus{}, err
}

// queryForUnknownResult asks the Server for the request's outcome with a
// fresh bounded deadline: the caller's context may already be spent by the
// ambiguous write even though the request landed.
func (c *Client) queryForUnknownResult(parent context.Context, requestID string) (p.PlatformVerifyStatus, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	return c.QueryPlatformVerify(ctx, p.PlatformVerifyQuery{RequestID: requestID})
}
