package intakeagent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

type leadKey struct{}

type leadTurn struct {
	mu         sync.Mutex
	req        Request
	p          *PiAgent
	snap       string
	sha        string
	nativeID   string
	history    string
	issues     []IssueRef
	inspectErr error
}

func leadFrom(ctx context.Context) *leadTurn {
	l, _ := ctx.Value(leadKey{}).(*leadTurn)
	return l
}

func leadRepository(ctx context.Context) (string, string) {
	if l := leadFrom(ctx); l != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.sha != "" {
			return l.snap, l.sha
		}
	}
	return "", ""
}

var leadLocks sync.Map

func (p *PiAgent) prepareLead(ctx context.Context, req Request) (context.Context, string, func(), error) {
	if p.cacheDir == "" {
		return ctx, "", nil, errors.New("lead cache unavailable")
	}
	// Rebuild from the authoritative conversation when the model route or access changes.
	identity, err := json.Marshal([]any{req.ConversationID, canonicalRepo(req.Repo), req.BaseBranch,
		p.model, p.conn, p.passEnv, req.GHConfigDir, req.RequesterOpenID,
		req.LoadOpenIssues != nil, req.LoadMaterials != nil})
	if err != nil {
		return ctx, "", nil, errors.New("lead identity unavailable")
	}
	key := fmt.Sprintf("%x", sha256.Sum256(identity))
	dir, err := filepath.Abs(filepath.Join(p.cacheDir, "lead", key))
	if err != nil {
		return ctx, "", nil, errors.New("lead path unavailable")
	}
	lock, _ := leadLocks.LoadOrStore(dir, make(chan struct{}, 1))
	ch := lock.(chan struct{})
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return ctx, "", nil, ctx.Err()
	}
	snap := filepath.Join(dir, "repo")
	l := &leadTurn{req: req, p: p, snap: snap}
	cleanup := sync.OnceFunc(func() {
		l.mu.Lock()
		if l.sha != "" {
			l.cacheCheckout()
		}
		l.snap = ""
		l.sha = ""
		l.mu.Unlock()
		_ = os.RemoveAll(snap)
		<-ch
	})
	if err := os.RemoveAll(snap); err != nil {
		cleanup()
		return ctx, "", nil, errors.New("lead workspace unavailable")
	}
	if err := os.MkdirAll(snap, 0700); err != nil {
		cleanup()
		return ctx, "", nil, errors.New("lead workspace unavailable")
	}
	if err := os.WriteFile(guardPath(snap), []byte(scopeGuardSource), 0600); err != nil {
		cleanup()
		return ctx, "", nil, errors.New("lead workspace guard unavailable")
	}
	return context.WithValue(ctx, leadKey{}, l), snap, cleanup, nil
}

func (l *leadTurn) inspect(ctx context.Context) (string, error) {
	if l.sha == "" {
		_, cleanup, err := l.p.prepareBranch(ctx, l.req.Repo, l.req.BaseBranch, l.req.GHConfigDir, l.req.explicitBranch)
		if err != nil {
			if entries, readErr := os.ReadDir(l.snap); readErr == nil {
				for _, entry := range entries {
					_ = os.RemoveAll(filepath.Join(l.snap, entry.Name()))
				}
			}
			return "", err
		}
		defer cleanup()
	}
	return "本地仓库已就绪，可在当前目录只读核实，基线 " + l.sha + "\n最近提交（仅作事实参考）\n" + l.history, nil
}

func (l *leadTurn) cacheCheckout() {
	dir := filepath.Dir(l.snap)
	cache := filepath.Join(dir, "tree")
	marker := filepath.Join(dir, "tree.commit")
	_ = os.Remove(marker)
	_ = os.RemoveAll(cache)
	if err := os.Rename(l.snap, cache); err != nil {
		return
	}
	_ = os.WriteFile(marker, []byte(l.sha), 0600)
}

func (l *leadTurn) restoreCheckout(sha string) bool {
	dir := filepath.Dir(l.snap)
	cache := filepath.Join(dir, "tree")
	marker := filepath.Join(dir, "tree.commit")
	data, err := os.ReadFile(marker)
	_ = os.Remove(marker)
	if err != nil || string(data) != sha {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "index")); err != nil {
		return false
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if err := os.Rename(filepath.Join(cache, name), filepath.Join(l.snap, name)); err != nil {
			if snapEntries, readErr := os.ReadDir(l.snap); readErr == nil {
				for _, snapEntry := range snapEntries {
					_ = os.RemoveAll(filepath.Join(l.snap, snapEntry.Name()))
				}
			}
			return false
		}
	}
	return true
}
