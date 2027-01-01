package github

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var _ protocol.IssueDependencyHost = (*Host)(nil)

var nativeRepo = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_-]*/[a-zA-Z0-9_.-]+$`)

// SyncIssueDependencies only adds missing authorized edges. Existing edges
// (even closed blockers) are facts. Never delete a concurrent human edit.
func (h *Host) SyncIssueDependencies(ctx context.Context, id string, want []string, requestID string, add bool) error {
	num, err := issueNumber(id)
	if err != nil {
		return err
	}
	have, err := h.readBlockers(ctx, num, true)
	if err != nil {
		return err
	}
	missing := map[string]bool{}
	for _, ref := range want {
		missing[strings.ToLower(ref)] = true
	}
	for _, ref := range have {
		if !missing[strings.ToLower(ref)] {
			return fmt.Errorf("unexpected native blocker on #%s", num)
		}
		delete(missing, strings.ToLower(ref))
	}
	if !add && len(missing) > 0 {
		return fmt.Errorf("native blockers on #%s not confirmed", num)
	}
	for ref := range missing {
		repo, n, ok := strings.Cut(ref, "#")
		if !ok || !nativeRepo.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") {
			return fmt.Errorf("invalid native dependency repository")
		}
		n, err = issueNumber(n)
		if err != nil {
			return err
		}
		if strings.EqualFold(repo, h.project.Repo) && n == num {
			return fmt.Errorf("issue cannot block itself")
		}
		raw, err := h.gh(ctx, "resolve prerequisite", "api", "repos/"+repo+"/issues/"+n)
		if err != nil {
			return err
		}
		var target struct {
			ID     int64
			Number int
			Pull   json.RawMessage `json:"pull_request"`
		}
		if json.Unmarshal([]byte(raw), &target) != nil || target.ID <= 0 || strconv.Itoa(target.Number) != n || target.Pull != nil {
			return fmt.Errorf("invalid prerequisite issue #%s", n)
		}
		if err := protocol.DeskWriteRefusal(ctx, protocol.DeskWriteDependency, requestID); err != nil {
			return err
		}
		_, writeErr := h.gh(ctx, "add native blocker", "api", "-X", "POST", "repos/"+h.project.Repo+"/issues/"+num+"/dependencies/blocked_by", "-F", fmt.Sprintf("issue_id=%d", target.ID))
		// A lost response may have applied. Never replay without fresh facts.
		fresh, readErr := h.readBlockers(ctx, num, true)
		if readErr != nil {
			return fmt.Errorf("confirm native blocker on #%s: %w", num, readErr)
		}
		found := false
		for _, v := range fresh {
			if strings.EqualFold(ref, v) {
				found = true
				break
			}
		}
		if !found {
			if writeErr != nil {
				return fmt.Errorf("native blocker not confirmed on #%s: %w", num, writeErr)
			}
			return fmt.Errorf("native blocker on #%s not confirmed", num)
		}
	}
	return nil
}
