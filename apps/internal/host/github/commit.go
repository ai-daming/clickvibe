package github

import (
	"context"
	"errors"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// FetchCommit imports only the observed object. It never moves a branch or
// writes the shared FETCH_HEAD while other issues are being dispatched.
func (h *Host) FetchCommit(ctx context.Context, sha string) error {
	if !protocol.GitOID(sha) {
		return errors.New("invalid PR head")
	}
	_, err := h.git(ctx, "fetch PR head", "fetch", "--no-tags", "--no-write-fetch-head", "origin", sha)
	return err
}
