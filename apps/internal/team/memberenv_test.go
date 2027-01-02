package team

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

var toolCacheKeys = []string{
	"GOMODCACHE", "npm_config_cache", "npm_config_cache_dir",
	"npm_config_store_dir", "PIP_CACHE_DIR", "PLAYWRIGHT_BROWSERS_PATH",
	"PNPM_CONFIG_CACHE_DIR", "PNPM_CONFIG_STORE_DIR", "YARN_CACHE_FOLDER",
	"YARN_GLOBAL_FOLDER", "GRADLE_USER_HOME", "MAVEN_USER_HOME", "MAVEN_OPTS",
}

func isAllowedMemberEnvKey(k string) bool {
	if k == "TMPDIR" || k == "CV_ARTIFACT_DIR" || k == "GOCACHE" || k == "JAVA_TOOL_OPTIONS" {
		return true
	}
	// Managed identity home entries prepared by procenv.Prepare (#1015).
	switch k {
	case "HOME", "USERPROFILE", "TEMP", "TMP",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME":
		return true
	}
	return false
}

func TestMemberEnvPerMemberWritable(t *testing.T) {
	t.Setenv("MAVEN_OPTS", "")
	for _, inherit := range []string{"", filepath.Join(t.TempDir(), "shared-build-cache")} {
		t.Setenv("GOCACHE", inherit)
		tt := &team{dir: t.TempDir()}
		ids := []string{"lead", "worker-1", "worker-2", "review"}
		seenTmp := map[string]string{}
		seenArt := map[string]string{}
		var sharedCache string
		for _, id := range ids {
			env, err := tt.memberEnv(&member{id: id})
			if err != nil {
				t.Fatalf("memberEnv(%s): %v", id, err)
			}
			tmp := envValue(env, "TMPDIR")
			art := envValue(env, "CV_ARTIFACT_DIR")
			if !filepath.IsAbs(tmp) || !filepath.IsAbs(art) {
				t.Fatalf("%s: TMPDIR=%q CV_ARTIFACT_DIR=%q not absolute", id, tmp, art)
			}
			if !strings.HasPrefix(tmp, tt.dir) || !strings.HasPrefix(art, tt.dir) {
				t.Fatalf("%s: paths escape team dir: %q %q", id, tmp, art)
			}
			if prev, ok := seenTmp[tmp]; ok {
				t.Fatalf("TMPDIR %s shared by %s and %s", tmp, prev, id)
			}
			if prev, ok := seenArt[art]; ok {
				t.Fatalf("CV_ARTIFACT_DIR %s shared by %s and %s", art, prev, id)
			}
			seenTmp[tmp], seenArt[art] = id, id
			if err := os.WriteFile(filepath.Join(tmp, "probe"), []byte(id), 0o644); err != nil {
				t.Fatalf("%s: TMPDIR not writable: %v", id, err)
			}
			if err := os.WriteFile(filepath.Join(art, "evidence.txt"), []byte(id), 0o644); err != nil {
				t.Fatalf("%s: CV_ARTIFACT_DIR not writable: %v", id, err)
			}
			cache := envValue(env, "GOCACHE")
			if cache == "" {
				t.Fatalf("%s: GOCACHE not set", id)
			}
			for _, key := range toolCacheKeys {
				if got := envValue(env, key); got != "" {
					t.Fatalf("%s: %s=%q overrides the tool's HOME default", id, key, got)
				}
			}
			if sharedCache == "" {
				sharedCache = cache
			} else if cache != sharedCache {
				t.Fatalf("GOCACHE differs: %s vs %s", sharedCache, cache)
			}
			if _, err := os.Stat(cache); err != nil {
				t.Fatalf("%s: shared cache missing: %v", id, err)
			}
			home := filepath.Join(tt.dir, "home", id)
			wantJVM := `-Duser.home="` + home + `"`
			if runtime.GOOS == "darwin" {
				// #1217: the managed JVM runtime temp pin travels in the same
				// entry, pointed at this member's private tmp.
				wantJVM += ` -Djava.io.tmpdir="` + tmp + `"`
			}
			if got := envValue(env, "JAVA_TOOL_OPTIONS"); got != wantJVM {
				t.Fatalf("%s: JAVA_TOOL_OPTIONS = %q, want managed %q", id, got, wantJVM)
			}
			if w := writableDirs(env); !slices.Equal(w, []string{home, tmp, art, cache}) {
				t.Fatalf("%s: writableDirs = %v, want only HOME/TMPDIR/ART/GOCACHE", id, w)
			}
			for _, kv := range env {
				k, _, _ := strings.Cut(kv, "=")
				if !isAllowedMemberEnvKey(k) {
					t.Fatalf("%s: unexpected env entry %q", id, kv)
				}
			}
		}
		if inherit != "" && sharedCache != inherit {
			t.Fatalf("cache %q want %q", sharedCache, inherit)
		}
		if err := os.WriteFile(filepath.Join(sharedCache, "probe"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemberEnvDropsAmbientCacheOverrides(t *testing.T) {
	host := t.TempDir()
	t.Setenv("HOME", host)
	t.Setenv("GOCACHE", "")
	for _, key := range toolCacheKeys {
		t.Setenv(key, filepath.Join(host, "cache"))
	}
	cache := filepath.Join(t.TempDir(), "go-build")
	tt := &team{dir: t.TempDir(), cachePath: cache, job: protocol.Job{Project: protocol.Project{Name: "project"}}}
	defer tt.releaseCacheLease()
	env, err := tt.memberEnv(&member{id: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	env = append(procBaseEnv(), env...)
	for _, key := range toolCacheKeys {
		if got := envValue(env, key); got != "" {
			t.Errorf("%s=%q leaked into the managed environment", key, got)
		}
	}
	home := filepath.Join(tt.dir, "home", "worker")
	if got := envValue(env, "XDG_CACHE_HOME"); got != filepath.Join(home, ".cache") {
		t.Errorf("XDG_CACHE_HOME=%q, want cache inside member HOME", got)
	}
	if got := envValue(env, "GOCACHE"); got != cache {
		t.Errorf("GOCACHE=%q, want %q", got, cache)
	}
}

func TestToolCacheFailureFallbacksAndRedaction(t *testing.T) {
	t.Setenv("GOCACHE", "")
	t.Setenv("MAVEN_OPTS", "")

	cases := []struct {
		name  string
		setup func(t *testing.T) (repo, dir, cfgCache string)
	}{
		{
			name: "foreign unmarked tools dir",
			setup: func(t *testing.T) (string, string, string) {
				base := t.TempDir()
				tools := filepath.Join(base, "tools")
				if err := os.MkdirAll(tools, 0o700); err != nil {
					t.Fatal(err)
				}
				return "", t.TempDir(), filepath.Join(base, "go-build")
			},
		},
		{
			name: "tools dir overlaps repo",
			setup: func(t *testing.T) (string, string, string) {
				repo := t.TempDir()
				return repo, t.TempDir(), filepath.Join(repo, "cache", "go-build")
			},
		},
		{
			name: "symlinked project cache root",
			setup: func(t *testing.T) (string, string, string) {
				base := t.TempDir()
				cfgCache := filepath.Join(base, "go-build")
				tools := gocache.ToolsLayout(cfgCache)
				if err := tools.Ensure(); err != nil {
					t.Fatal(err)
				}
				outside := t.TempDir()
				if err := os.Symlink(outside, filepath.Join(tools.Path, "home-cache")); err != nil {
					t.Fatal(err)
				}
				return "", t.TempDir(), cfgCache
			},
		},
		{
			name: "contended lease",
			setup: func(t *testing.T) (string, string, string) {
				base := t.TempDir()
				cfgCache := filepath.Join(base, "go-build")
				tools := gocache.ToolsLayout(cfgCache)
				if err := tools.Ensure(); err != nil {
					t.Fatal(err)
				}
				f, err := os.OpenFile(filepath.Join(tools.Path, gocache.LeaseName), os.O_RDWR|os.O_CREATE, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				if err := tryLockTestFileExclusive(f); err != nil {
					f.Close()
					t.Fatal(err)
				}
				t.Cleanup(func() {
					f.Close()
				})
				return "", t.TempDir(), cfgCache
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, dir, cfgCache := tc.setup(t)
			toolsRoot := gocache.ToolCacheRoot(cfgCache)
			sink := &memSink{repo: repo}
			tt := &team{dir: dir, repo: repo, cachePath: cfgCache, sink: sink, job: protocol.Job{Project: protocol.Project{Name: "project"}}}
			defer tt.releaseCacheLease()
			for i := 0; i < 2; i++ {
				env, err := tt.memberEnv(&member{id: "worker-1"})
				if err != nil {
					t.Fatal(err)
				}
				home := filepath.Join(dir, "home", "worker-1")
				if got := envValue(env, "HOME"); got != home {
					t.Fatalf("fallback HOME = %q, want %q", got, home)
				}
				if err := os.WriteFile(filepath.Join(home, "private"), nil, 0o600); err != nil {
					t.Fatalf("fallback HOME is unusable: %v", err)
				}
				// The launch stage attempts the project HOME overlay on the
				// same member environment; both stages of the same team report
				// the refused fallback and share the one deduplicated note.
				s := &toolSession{team: tt, me: &member{id: "worker-1"}}
				_, closeHome, err := s.prepareMemberHome(context.Background(), env)
				if err != nil {
					t.Fatalf("prepareMemberHome: %v", err)
				}
				closeHome()
			}
			sink.mu.Lock()
			defer sink.mu.Unlock()
			var notes int
			for _, ev := range sink.events {
				if ev.Kind == "note" && strings.Contains(ev.Text, "project HOME ") {
					notes++
					if strings.Contains(ev.Text, toolsRoot) || strings.Contains(ev.Text, "\n") {
						t.Fatalf("note leaked tools path: %q", ev.Text)
					}
				}
			}
			if notes != 1 {
				t.Fatalf("expected 1 deduplicated note, got %d", notes)
			}
		})
	}
}

func TestMemberEnvFailureDiagnosis(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tt := &team{dir: blocker}
	_, err := tt.memberEnv(&member{id: "worker-7"})
	if err == nil {
		t.Fatal("expected error when team dir is not a directory")
	}
	if !strings.Contains(err.Error(), "member worker-7") {
		t.Fatalf("error missing member id: %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(blocker, "home", "worker-7")) {
		t.Fatalf("error missing failing path: %v", err)
	}
	t.Setenv("GOCACHE", filepath.Join(blocker, "token=abcd12345\nhello"))
	tt = &team{dir: root}
	_, err = tt.memberEnv(&member{id: "worker"})
	if err == nil || strings.Contains(err.Error(), "abcd12345") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("unclean error: %v", err)
	}
	// An unusable default cache may fall back to a private directory.
	t.Setenv("GOCACHE", "")
	t.Setenv("XDG_CACHE_HOME", blocker)
	t.Setenv("HOME", blocker)
	tt = &team{dir: root}
	env, err := tt.memberEnv(&member{id: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envValue(env, "GOCACHE"), "probe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
}

// Ambient host JVM option strings are never adopted, carried over or
// extended: the managed JAVA_TOOL_OPTIONS user.home pin is purely managed,
// and ambient JAVA_TOOL_OPTIONS/_JAVA_OPTIONS never reach the composed
// managed child environment (procBaseEnv allowlist), because either could
// override or extend the managed -Duser.home with host configuration
// (#1015).
func TestMemberEnvAmbientJVMOptionsNeverCarried(t *testing.T) {
	t.Setenv("GOCACHE", "")
	t.Setenv("MAVEN_OPTS", "")
	t.Setenv("JAVA_TOOL_OPTIONS", "-Duser.home=/host/jvm -Xmx64m")
	t.Setenv("_JAVA_OPTIONS", "-Duser.home=/host/jvm-opts")
	cfgCache := filepath.Join(t.TempDir(), "go-build")
	tt := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer tt.releaseCacheLease()
	env, err := tt.memberEnv(&member{id: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(tt.dir, "home", "lead")
	wantJVM := `-Duser.home="` + home + `"`
	if runtime.GOOS == "darwin" {
		wantJVM += ` -Djava.io.tmpdir="` + envValue(env, "TMPDIR") + `"`
	}
	if got := envValue(env, "JAVA_TOOL_OPTIONS"); got != wantJVM {
		t.Fatalf("JAVA_TOOL_OPTIONS must be purely managed, got %q want %q", got, wantJVM)
	}
	composed := append(procBaseEnv(), env...)
	for _, kv := range composed {
		if k, _, _ := strings.Cut(kv, "="); k == "_JAVA_OPTIONS" {
			t.Fatalf("ambient _JAVA_OPTIONS reached the managed child: %q", kv)
		}
	}
}
