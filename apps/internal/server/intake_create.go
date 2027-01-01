package server

import (
	"context"
	"errors"
	"fmt"
	"os"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// CreateIntakeIssue bridges the single-issue callback to the same protected
// Host workflow as a proposal group. The connector already persisted the
// authorized draft before dispatch. Its stable request ID also identifies
// this one-item series across retries and process restarts.
func (s *Server) CreateIntakeIssue(ctx context.Context, project, title, body, id string) (p.Issue, error) {
	// Honor pre-upgrade ordinary request receipts without starting a new
	// protected write for an earlier, potentially already landed request.
	rc, err := deskRequestReceipt(s.root, project, id)
	if err == nil && !rc.TemporaryIgnore {
		return s.Create(ctx, project, title, body, id)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return p.Issue{}, err
	}
	scope := p.DeskScope{Project: project, SeriesKey: "intake-" + hash(project, id), Closure: hash(project, id, title, body)}
	item := p.DeskItemIntent{Key: "single", Kind: p.DeskItemNew, Title: title, Body: body, RequestID: id}
	if _, err := s.DeskSubmit(ctx, p.DeskSubmitRequest{Scope: scope, Revision: 1, Items: []p.DeskItemIntent{item}}); err != nil {
		return p.Issue{}, err
	}
	prepared, err := s.DeskPrepare(ctx, scope, 1)
	if err != nil {
		return p.Issue{}, err
	}
	if len(prepared.Conflicts) > 0 || len(prepared.Items) != 1 || prepared.Items[0].IssueID == "" {
		return p.Issue{}, fmt.Errorf("issue creation not confirmed")
	}
	issueID := prepared.Items[0].IssueID
	if prepared.Items[0].State != p.DeskItemReleased {
		result, err := s.DeskRelease(ctx, p.DeskReleaseRequest{Scope: scope, Revision: 1, Keys: []string{item.Key}, Associations: map[string]string{item.Key: issueID}})
		if err != nil {
			return p.Issue{}, err
		}
		if len(result.Items) != 1 || result.Items[0].State != p.DeskItemReleased {
			return p.Issue{}, fmt.Errorf("issue #%s release not confirmed", issueID)
		}
	}
	return s.hosts[project].Get(ctx, issueID)
}
