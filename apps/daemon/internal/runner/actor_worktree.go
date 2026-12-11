package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

func actorWorktree(target Workspace, actor store.Actor) (Workspace, error) {
	if target.Branch == "" || actor.Role != "worker" || !strings.HasPrefix(actor.ID, "w-") ||
		!subtaskRe.MatchString(actor.ID) || actor.BaseSHA == "" {
		return Workspace{}, errors.New("invalid worker worktree identity")
	}
	dir := filepath.Join(filepath.Dir(target.Dir), issueNumber(target.Branch)+"-sub-"+actor.ID)
	if actor.WorktreePath != dir {
		return Workspace{}, errors.New("worker worktree path does not match its recorded identity")
	}
	return Workspace{Dir: dir, BaseSHA: actor.BaseSHA}, nil
}

// RemoveActorWorktree discards the recorded detached checkout, even if the
// actor failed with dirty files. The Lead checkout and branch remain intact.
func (w *Worktrees) RemoveActorWorktree(ctx context.Context, target Workspace, actor store.Actor) error {
	ws, err := actorWorktree(target, actor)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(ws.Dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := w.sameCache(ctx, target, ws); err != nil {
		return err
	}
	_, err = w.git(ctx, nil, target.Dir, "worktree", "remove", "--force", ws.Dir)
	return err
}

// PeerScope describes another active worker's assigned file boundaries for
// conflict-aware out-of-scope checks.
type PeerScope struct {
	WorkerID    string
	Label       string
	TargetFiles []string
}

func fileMatchesTargets(name string, targets []string) bool {
	if runtime.GOOS == "darwin" {
		name = strings.ToLower(name)
	}
	return slices.ContainsFunc(targets, func(target string) bool {
		if runtime.GOOS == "darwin" {
			target = strings.ToLower(target)
		}
		return name == target || strings.HasPrefix(name, target+"/")
	})
}

func outOfScopeFiles(changed, targetFiles []string) []string {
	if len(targetFiles) == 0 {
		return nil
	}
	var out []string
	for _, name := range changed {
		if !fileMatchesTargets(name, targetFiles) {
			out = append(out, name)
		}
	}
	return out
}

func findPeerScopeConflict(outOfScope []string, peers []PeerScope) (string, PeerScope, bool) {
	for _, name := range outOfScope {
		for _, peer := range peers {
			if len(peer.TargetFiles) == 0 || fileMatchesTargets(name, peer.TargetFiles) {
				return name, peer, true
			}
		}
	}
	return "", PeerScope{}, false
}

// FinalizeActorWorktree records changes from the actor's frozen base and
// commits a successful patch in the detached worktree for the Lead. Edits
// outside the actor's assigned TargetFiles are blocked only when they conflict
// with an active peer worker's TargetFiles; non-conflicting out-of-scope edits
// are committed and returned as advisory outOfScope paths for the Lead.
func (w *Worktrees) FinalizeActorWorktree(ctx context.Context, target Workspace, actor store.Actor, commit bool, activePeers []PeerScope) ([]string, []string, error) {
	ws, err := actorWorktree(target, actor)
	if err != nil {
		return nil, nil, err
	}
	if err := w.sameCache(ctx, target, ws); err != nil {
		return nil, nil, err
	}
	if _, err := w.git(ctx, nil, ws.Dir, "merge-base", "--is-ancestor", ws.BaseSHA, "HEAD"); err != nil {
		return nil, nil, fmt.Errorf("worker HEAD no longer descends from its frozen base: %w", err)
	}
	var names []string
	for _, args := range [][]string{
		{"diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", ws.BaseSHA, "--"},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	} {
		cmd := gitexec.Command(ctx, args...)
		cmd.Dir, cmd.Env = ws.Dir, w.operationEnv(nil)
		out, err := cmd.Output()
		if err != nil {
			return nil, nil, fmt.Errorf("collect worker changed files: %w", err)
		}
		for name := range strings.SplitSeq(string(out), "\x00") {
			if name != "" {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	outOfScope := outOfScopeFiles(names, actor.TargetFiles)
	if !commit {
		return names, outOfScope, nil
	}
	if file, peer, conflict := findPeerScopeConflict(outOfScope, activePeers); conflict {
		peerDesc := peer.WorkerID
		if peer.Label != "" {
			peerDesc = fmt.Sprintf("%s (%s)", peer.WorkerID, peer.Label)
		}
		return names, outOfScope, fmt.Errorf("worker changed %q outside its file assignment, conflicting with active worker %s", file, peerDesc)
	}
	if _, err := w.Commit(ctx, ws); err != nil && !errors.Is(err, ErrNoChanges) {
		return names, outOfScope, err
	}
	return names, outOfScope, nil
}
