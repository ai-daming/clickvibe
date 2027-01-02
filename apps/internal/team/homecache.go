package team

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	snapshot, err := t.projectHome(home)
	if snapshot != nil {
		snapshot.Close()
		return nil
	}
	if err != nil {
		t.homeCacheNote(context.Background(), err)
	}
	return os.MkdirAll(home, 0o700)
}

func (t *team) startCheckHome(ctx context.Context) (env []string, promote, closeHome func(), err error) {
	if err := os.MkdirAll(t.dir, 0o700); err != nil {
		return nil, nil, nil, fmt.Errorf("prepare private check HOME: %s", t.checkDiagnostic(err.Error()))
	}
	scratch, err := os.MkdirTemp(t.dir, "check-home-")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("prepare private check HOME: %s", t.checkDiagnostic(err.Error()))
	}
	home := filepath.Join(scratch, "home")
	snapshot, err := t.projectHome(home)
	if err != nil {
		t.homeCacheNote(ctx, err)
	}
	closeHome = func() {
		if snapshot != nil {
			snapshot.Close()
		}
		_ = os.RemoveAll(scratch)
	}
	env, err = t.prepareHomeEnv("@checks", home, filepath.Join(scratch, "tmp"), filepath.Join(t.dir, "artifacts", "@checks"))
	if err != nil {
		closeHome()
		return nil, nil, nil, err
	}
	if snapshot != nil {
		promote = func() {
			if err := snapshot.Promote(); err != nil {
				t.homeCacheNote(ctx, err)
			}
		}
	}
	return env, promote, closeHome, nil
}

func (t *team) homeCacheNote(ctx context.Context, err error) {
	if t.sink != nil {
		_ = t.logf(ctx, "system", "system", "note", "lead", err.Error())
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
