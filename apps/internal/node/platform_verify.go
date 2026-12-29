package node

// Runner-side cross-platform verification (#828). An idle Runner with a free
// slot polls the Server's platform-verify/claim route with its own real
// runtime.GOOS/GOARCH, receives a short-lived verification lease for one
// pending request that matches its platform and authorization, fetches the
// pinned candidate through the existing Git Smart HTTP channel at the exact
// Head SHA using the lease, runs only the requested acceptance commands in an
// isolated attempt workspace, and posts one receipt carrying the real
// execution facts. The raw claim key never appears on this wire: the
// original Team is authenticated by the Server out of band, and this Runner
// authenticates with the execution Bearer token plus the verification lease.
//
// Failure behaviour: a candidate-fetch or validation failure posts an
// all-untested receipt with a bounded, redacted cause instead of waiting out
// the lease; commands that do not start inside the lease window are marked
// untested with an explicit gap; a started command killed by its bound is
// failed with its bounded output as cause. An interrupted Runner leaves no
// receipt — the lease expires, the Server returns the request to pending and
// the next attempt re-runs it in a fresh attempt workspace. A late or
// duplicate receipt can only ever be answered stale or duplicate by the
// Server, so it never overwrites the current conclusion; this side posts at
// most once per attempt and keeps no retry beyond the lease window.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// verifyDirName keeps every attempt workspace under one runtime-root
	// directory the ordinary claim sweep never touches (foreign names are
	// never swept); each attempt cleans up its own directory.
	verifyDirName = "platform-verify"

	// verifyPollInterval is the idle claim poll cadence. The Server answers
	// 204 when nothing matches, so an idle Runner pays one small POST.
	verifyPollInterval = 15 * time.Second
)

// platformVerifyLoop runs beside the ordinary claim loop while the Runner
// serves. It polls only when a team slot is free, so a loaded Runner stays
// an ordinary claimer; one verification runs at a time.
func platformVerifyLoop(ctx context.Context, cfg Config, client *Client, logger *slog.Logger, active *atomic.Int64) {
	ticker := time.NewTicker(verifyPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if int(active.Load()) >= cfg.Capacity {
			continue
		}
		claim, err := client.claimPlatformVerify(ctx)
		if err != nil {
			// The Server keeps 409 reserved for a genuine revocation of this
			// runner's execution authorization, so the poll stops beside the
			// ordinary claim loop instead of hammering a revoked channel.
			if errors.Is(err, ErrRevoked) {
				return
			}
			if ctx.Err() == nil {
				// An older Server answers 404 for the new operation; the
				// poll disables itself once instead of warning every cycle,
				// and ordinary claiming is never affected.
				var sf *serverFailure
				if errors.As(err, &sf) && sf.status == http.StatusNotFound {
					logger.Info("platform verify unavailable on this server; poll disabled")
					return
				}
				logger.Warn("platform verify claim failed", "err", client.localFailure(err))
			}
			continue
		}
		if claim == nil {
			continue
		}
		logger.Info("platform verify claimed",
			"request", claim.Request.RequestID,
			"attempt", claim.Attempt,
			"issue", claim.Request.Binding.Issue,
			"session", p.RunSession(claim.Request.Binding.OriginSession))
		outcome, err := client.runPlatformVerify(ctx, cfg, claim)
		if err != nil {
			logger.Warn("platform verify failed", "request", claim.Request.RequestID, "err", client.localFailure(err))
			continue
		}
		logger.Info("platform verify receipted", "request", claim.Request.RequestID, "ack", outcome)
	}
}

// runPlatformVerify executes one claimed verification inside its own
// attempt workspace and posts the receipt. The workspace is removed on
// return; an interrupted Runner's leftovers are reclaimed by the next
// attempt for the same request, and the expired lease makes any interrupted
// state inert on the Server.
func (c *Client) runPlatformVerify(ctx context.Context, cfg Config, claim *p.PlatformVerifyClaim) (string, error) {
	req := claim.Request
	dir := filepath.Join(cfg.Runtime, verifyDirName, req.RequestID+"-"+strconv.Itoa(claim.Attempt))
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("platform verify: clear attempt workspace: %s", redact(cfg.Runtime, err))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("platform verify: create attempt workspace: %s", redact(cfg.Runtime, err))
	}
	// Every attempt cleans up after itself; an interrupted attempt's
	// leftovers are cleared by the next attempt for the same request, and
	// the expired lease keeps them inert on the Server meanwhile.
	defer os.RemoveAll(dir)
	// The managed shared tool cache travels with the attempt context, so
	// the acceptance commands' managed toolchain preparation resolves the
	// same cache as the runner's trim and the team flow (#1021).
	ctx = withCacheContext(ctx, cfg)
	receipt := c.executePlatformVerify(ctx, dir, claim)
	if err := receipt.ValidateFor(req, claim.Attempt); err != nil {
		return "", fmt.Errorf("platform verify: built receipt does not answer the request: %w", err)
	}
	return c.postPlatformVerifyReceipt(ctx, claim, *receipt)
}
