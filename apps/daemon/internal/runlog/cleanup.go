package runlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// RemoveTaskRunLogs removes indexed NDJSON files one at a time. Missing
// files count as already removed, so an interrupted cleanup can retry.
func RemoveTaskRunLogs(root string, task store.Task, runs []store.Run) error {
	if root == "" {
		return errors.New("runlog: missing log root")
	}
	dir, err := issueLogDir(task)
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	scope, err := os.OpenRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer scope.Close()
	for _, parent := range []string{filepath.Dir(dir), dir} {
		info, err := scope.Lstat(parent)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("runlog: expected log directory %q", parent)
		}
	}
	var result error
	for _, run := range runs {
		if run.LogPath == "" {
			continue
		}
		name := rawLogName(run)
		path := filepath.Join(dir, name)
		if run.TaskID != task.ID || filepath.Base(name) != name || run.LogPath != filepath.Join(root, path) {
			result = errors.Join(result, fmt.Errorf("runlog: invalid raw log path for run %d", run.ID))
			continue
		}
		info, err := scope.Lstat(path)
		if err == nil {
			if !info.Mode().IsRegular() {
				result = errors.Join(result, fmt.Errorf("runlog: expected a regular file for %q", path))
				continue
			}
			err = scope.Remove(path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}
