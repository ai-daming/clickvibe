package team

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
)

func (t *team) projectHome(home string) (*gocache.ProjectHome, error) {
	if t.cachePath == "" || t.job.Project.Name == "" {
		return nil, nil
	}
	return gocache.PrepareProjectHome(t.cachePath, t.job.Project.Name, home, t.repo, t.dir)
}

func (t *team) seedMemberHome(home string) error {
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	info, err := os.Lstat(home)
	if err == nil {
		if !info.IsDir() {
			return errors.New("managed HOME is not a directory")
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if runtime.GOOS != "linux" {
		snapshot, err := t.projectHome(home)
		if snapshot != nil {
			snapshot.Close()
			return nil
		}
		if err != nil {
			t.homeCacheNote(context.Background(), err)
		}
	}
	return os.MkdirAll(home, 0o700)
}

type checkHome struct {
	context context.Context
	env     []string
	promote func()
	close   func()
}

func (t *team) startCheckHome(ctx context.Context) (checkHome, error) {
	if err := os.MkdirAll(t.dir, 0o700); err != nil {
		return checkHome{}, fmt.Errorf("prepare private check HOME: %s", t.checkDiagnostic(err.Error()))
	}
	scratch, err := os.MkdirTemp(t.dir, "check-home-")
	if err != nil {
		return checkHome{}, fmt.Errorf("prepare private check HOME: %s", t.checkDiagnostic(err.Error()))
	}
	home := filepath.Join(scratch, "home")
	ctx, promote, release, err := t.prepareCheckHome(ctx, home)
	if err != nil {
		_ = os.RemoveAll(scratch)
		return checkHome{}, err
	}
	closeHome := func() {
		release()
		_ = os.RemoveAll(scratch)
	}
	env, err := t.prepareHomeEnv("@checks", home, filepath.Join(scratch, "tmp"), filepath.Join(t.dir, "artifacts", "@checks"))
	if err != nil {
		closeHome()
		return checkHome{}, err
	}
	return checkHome{context: ctx, env: env, promote: promote, close: closeHome}, nil
}

func (t *team) homeCacheNote(ctx context.Context, err error) {
	if err == nil || t.sink == nil {
		return
	}
	// Per-reason dedup under an independent lock: seedMemberHome calls this
	// while holding cacheMu, so the note bookkeeping must never take that
	// lock, and the same refused project HOME fallback (memberEnv seeding
	// and the launch-time overlay both report) logs once per team.
	t.homeNoteMu.Lock()
	if t.homeNotes == nil {
		t.homeNotes = map[string]bool{}
	}
	reason := err.Error()
	fresh := !t.homeNotes[reason]
	t.homeNotes[reason] = true
	t.homeNoteMu.Unlock()
	if fresh {
		_ = t.logf(ctx, "system", "system", "note", "lead", reason)
	}
}

func taskEnvValue(env []string, key string) string {
	for _, kv := range env {
		if value, ok := strings.CutPrefix(kv, key+"="); ok {
			return value
		}
	}
	return ""
}
