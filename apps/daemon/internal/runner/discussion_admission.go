package runner

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Continue the topic exactly once, before the first execution turn. After that
// the actor owns its session, including retries, resets and daemon takeovers.
func (c *TaskController) continueDiscussion(rt *controllerActor) error {
	if c.config.DiscussionRoot == "" || c.config.LeadIssueUnavailable || c.task.State != store.Running ||
		rt.latest != nil || rt.actor.SessionID != "" || c.task.LeadSessionID != "" || len(c.task.DeliveryHistory) != 0 {
		return nil
	}
	repo := c.config.Repo
	ref, err := c.config.Store.DiscussionLead(c.ctx, repo.Repo, c.task.IssueKey)
	if err != nil {
		return fmt.Errorf("read bound discussion: %w", err)
	}
	if ref == nil {
		return nil
	}
	role := repo.Roles.Lead
	if !strings.EqualFold(ref.Repo, repo.Repo) || ref.Branch != repo.BaseBranch {
		return errors.New("discussion repository or target branch changed")
	}
	if ref.Backend != role.Backend || ref.Model != role.Model || ref.Provider != role.Provider ||
		ref.Fingerprint != leadsession.Fingerprint(role, repo.ModelConnections) {
		return errors.New("discussion model route changed")
	}
	if key, err := hex.DecodeString(ref.Key); err != nil || len(key) != 32 || ref.ID == "" {
		return errors.New("invalid native discussion reference")
	}
	src := filepath.Join(c.config.DiscussionRoot, ref.Key)
	actor := rt.actor
	switch role.Backend {
	case config.BackendPi:
		err = adoptDiscussionPi(src, actor.SessionDir, actor.WorktreePath, ref.ID)
	case config.BackendClaude, config.BackendCodex:
		err = adoptDiscussionNative(role.Backend, src, actor.SessionDir, actor.WorktreePath, ref.ID)
	default:
		return errors.New("unsupported native discussion backend")
	}
	if err != nil {
		return err
	}
	// The source route has just been verified. Pin it in the execution
	// directory so all subsequent turns use the normal resume checks.
	cfg := c.sessionConfig(rt)
	if err := c.bindSessionRoute(rt, &cfg); err != nil {
		return err
	}
	actor.SessionID = ref.ID
	var task store.Task
	err = c.config.Store.Change(c.ctx, func(tx *store.Tx) error {
		var err error
		task, err = tx.Task(actor.TaskID)
		if err != nil {
			return err
		}
		if task.State != store.Running || task.LeadSessionID != "" {
			return store.ErrConflict
		}
		current, err := tx.Actor(actor.TaskID, actor.ID)
		if err != nil {
			return err
		}
		if current.SessionID != "" || current.State != store.ActorIdle {
			return store.ErrConflict
		}
		if err := tx.SaveActor(&actor); err != nil {
			return err
		}
		task.LeadSessionID = ref.ID
		return tx.SaveTask(&task)
	})
	if err != nil {
		return err
	}
	rt.actor = actor
	c.task = task
	intro := "The requester has confirmed this discussion and the issue is bound. Continue as the same Lead in the task worktree. The discussion tools are finished. Delegate the agreed implementation now, using the findings already in this session."
	if ref.BaseSHA != "" && ref.BaseSHA != c.config.Workspace.BaseSHA {
		intro += " The base advanced since discussion. Check only changes relevant to the agreed scope before dispatch."
	}
	c.config.LeadPrompt = intro + "\n\n" + c.config.LeadPrompt
	if c.config.DispatchPrompt != "" {
		c.config.DispatchPrompt = intro + "\n\n" + c.config.DispatchPrompt
	}
	return nil
}
