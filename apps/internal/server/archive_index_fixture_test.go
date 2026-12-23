package server

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var acc639Seed struct {
	once  sync.Once
	state *acc639History
	root  fstest.MapFS
	repos map[string]fstest.MapFS
}

// Build the mixed history through real claims, delivery and archive sweeping
// once. Give each scenario its own writable archive, index and repositories.
func acc639Mixed(t *testing.T) *acc639History {
	t.Helper()
	acc639Seed.once.Do(func() {
		h := acc639BuildMixed(t)
		acc639CloseFixture(h.s)
		acc639Seed.root = acc639CaptureTree(t, h.root)
		acc639Seed.repos = make(map[string]fstest.MapFS, len(h.s.projects))
		for name, project := range h.s.projects {
			acc639Seed.repos[name] = acc639CaptureTree(t, project.Path)
		}
		acc639Seed.state = h
	})
	h := acc639Seed.state
	if h == nil {
		t.Fatal("mixed archive fixture initialization failed")
	}
	root := t.TempDir()
	acc639RestoreTree(t, root, acc639Seed.root)
	projects := make([]p.Project, 0, len(h.s.projects))
	hosts := make(map[string]p.Host, len(h.fixtures))
	for name, project := range h.s.projects {
		project.Path = t.TempDir()
		acc639RestoreTree(t, project.Path, acc639Seed.repos[name])
		projects = append(projects, project)
		f := h.fixtures[name]
		hosts[name] = &fixture{
			issues: slices.Clone(f.issues), base: f.base, pr: f.pr,
			prOwner: f.prOwner, prs: maps.Clone(f.prs),
		}
	}
	s, err := New(root, projects, hosts, true)
	if err != nil {
		t.Fatal(err)
	}
	s.now = h.s.now
	t.Cleanup(func() { acc639CloseFixture(s) })
	return &acc639History{s: s, root: root, claims: maps.Clone(h.claims)}
}

func acc639CloseFixture(s *Server) {
	s.indexMu.Lock()
	s.dropLogIndexLocked()
	s.indexMu.Unlock()
	tierServers.Delete(filepath.Clean(s.root))
}

func acc639CaptureTree(t *testing.T, dir string) fstest.MapFS {
	t.Helper()
	tree := os.DirFS(dir)
	snapshot := fstest.MapFS{}
	err := fs.WalkDir(tree, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == "." {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		file := &fstest.MapFile{Mode: info.Mode(), ModTime: info.ModTime()}
		if !entry.IsDir() {
			file.Data, err = fs.ReadFile(tree, path)
			if err != nil {
				return err
			}
		}
		snapshot[path] = file
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func acc639RestoreTree(t *testing.T, dir string, snapshot fstest.MapFS) {
	t.Helper()
	if err := os.CopyFS(dir, snapshot); err != nil {
		t.Fatal(err)
	}
	// The index validates archive source files by size and modification time.
	for path, file := range snapshot {
		if file.Mode.IsRegular() {
			if err := os.Chtimes(filepath.Join(dir, path), time.Time{}, file.ModTime); err != nil {
				t.Fatal(err)
			}
		}
	}
}
