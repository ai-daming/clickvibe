package node

// Read-only Server verification for the join path (#1026). The joining
// Runner already holds the shared CV_SERVER_TOKEN; this probe proves the
// existing Server is reachable, that the token's identity is accepted, and
// what the execution surface's authorization scope currently covers
// (project and issue counts). It sends no claim, no heartbeat and no
// Runner identification, changes nothing on either side, and never follows
// a redirect that could carry the credential elsewhere.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Typed verification outcomes. Causes stay wrapped underneath so callers
// can show a bounded, redacted diagnostic without re-classifying wording.
var (
	// ErrVerifyUnreachable means the request never completed: the Server is
	// down, the address is wrong or the network path is broken.
	ErrVerifyUnreachable = errors.New("existing Server is not reachable")
	// ErrVerifyUnauthorized means the Server answered but rejected the
	// presented execution token identity (401/403).
	ErrVerifyUnauthorized = errors.New("existing Server rejected the CV_SERVER_TOKEN identity")
	// ErrVerifyUnsupported means the Server answered but does not offer the
	// read-only verification endpoint (older build): reachability is proven,
	// identity and authorization stay unknown.
	// ErrVerifyUnsupported means the Server answered but the answer is not
	// the read-only verification answer: the endpoint is missing (older
	// build) or the reply has a different shape. Reachability is proven,
	// identity and authorization stay unknown.
	ErrVerifyUnsupported = errors.New("existing Server build offers no read-only verification endpoint")
	// ErrVerifyInterrupted means the check was cancelled or timed out before
	// the Server answered: reachability, identity and authorization stay
	// unknown, and this is never reported as the Server being unreachable.
	ErrVerifyInterrupted = errors.New("the existing Server check was interrupted")
)

// verifyAccessTimeout bounds one probe when the caller's context carries no
// deadline; a caller deadline always wins.
const verifyAccessTimeout = 15 * time.Second

// verifyAccessMaxReply bounds the verify answer; the endpoint returns two
// integers, so anything larger is not this endpoint.
const verifyAccessMaxReply = 64 << 10

// VerifyServer probes the existing Server's read-only verification endpoint.
// The token travels only in the Authorization header of the single request;
// redirects are never followed (the response body of a redirect status is
// not this endpoint's answer), so the credential cannot leak to another
// host. The returned counts are best-effort scope facts.
func VerifyServer(ctx context.Context, serverURL, token string) (p.VerifyAccess, error) {
	if strings.TrimSpace(serverURL) == "" {
		return p.VerifyAccess{}, fmt.Errorf("%w: no server address is configured", ErrVerifyUnreachable)
	}
	if strings.TrimSpace(token) == "" {
		return p.VerifyAccess{}, fmt.Errorf("%w: no CV_SERVER_TOKEN is set", ErrVerifyUnauthorized)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, verifyAccessTimeout)
		defer cancel()
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(serverURL, "/")+"/api/v1/exec/"+p.ExecVerifyPath, nil)
	if e != nil {
		return p.VerifyAccess{}, fmt.Errorf("%w: invalid server address", ErrVerifyUnreachable)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// Never follow a redirect: the execution token must not be replayed
	// against another host, and this endpoint has no redirect semantics.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := client.Do(req)
	if e != nil {
		if ctx.Err() != nil {
			return p.VerifyAccess{}, fmt.Errorf("%w: %v", ErrVerifyInterrupted, ctx.Err())
		}
		return p.VerifyAccess{}, fmt.Errorf("%w: %v", ErrVerifyUnreachable, e)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return p.VerifyAccess{}, ErrVerifyUnauthorized
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed ||
		(resp.StatusCode >= 300 && resp.StatusCode < 400):
		return p.VerifyAccess{}, ErrVerifyUnsupported
	default:
		return p.VerifyAccess{}, fmt.Errorf("existing Server verify failed with HTTP %d", resp.StatusCode)
	}
	// The answer must carry the endpoint's own shape: an unrelated 200 with
	// an empty or different JSON body never proves identity.
	var reply struct {
		Projects *int `json:"projects"`
		Issues   *int `json:"issues"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, verifyAccessMaxReply))
	if e := dec.Decode(&reply); e != nil {
		if ctx.Err() != nil {
			return p.VerifyAccess{}, fmt.Errorf("%w: %v", ErrVerifyInterrupted, ctx.Err())
		}
		return p.VerifyAccess{}, fmt.Errorf("existing Server verify answer is not readable")
	}
	if reply.Projects == nil {
		return p.VerifyAccess{}, ErrVerifyUnsupported
	}
	return p.VerifyAccess{Projects: *reply.Projects, Issues: reply.Issues}, nil
}
