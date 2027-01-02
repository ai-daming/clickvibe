package team

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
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
	if k == "TMPDIR" || k == "CV_ARTIFACT_DIR" || k == "GOCACHE" || k == "MAVEN_OPTS" || k == "JAVA_TOOL_OPTIONS" {
		return true
	}
	// Managed identity home entries prepared by procenv.Prepare (#1015).
	switch k {
	case "HOME", "USERPROFILE", "TEMP", "TMP",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME":
		return true
	}
	return isToolCacheEnvKey(k)
}

func TestMemberEnvPerMemberWritable(t *testing.T) {
	for _, spec := range gocache.ToolCacheSpecs {
		t.Setenv(spec.Env, "")
	}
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
			// Every toolchain's writable cache is pinned inside this
			// member's private TMPDIR, so the task's reclamation removes
			// it without touching personal or shared caches (#805).
			for _, key := range toolCacheKeys {
				v := envValue(env, key)
				if key != "MAVEN_OPTS" && !strings.HasPrefix(v, tmp+string(filepath.Separator)) {
					t.Fatalf("%s: %s=%q not under member TMPDIR %s", id, key, v, tmp)
				}
			}
			if maven := envValue(env, "MAVEN_OPTS"); !strings.Contains(maven, "-Dmaven.repo.local="+filepath.Join(tmp, "maven-repo")) {
				t.Fatalf("%s: MAVEN_OPTS=%q does not redirect the local repo", id, maven)
			}
			if home := envValue(env, "MAVEN_USER_HOME"); !strings.HasPrefix(home, tmp+string(filepath.Separator)) {
				t.Fatalf("%s: MAVEN_USER_HOME=%q not under member TMPDIR", id, home)
			}
			if sharedCache == "" {
				sharedCache = cache
			} else if cache != sharedCache {
				t.Fatalf("GOCACHE differs: %s vs %s", sharedCache, cache)
			}
			if _, err := os.Stat(cache); err != nil {
				t.Fatalf("%s: shared cache missing: %v", id, err)
			}
			// Without a managed Runner cachePath, tool caches stay private under TMPDIR.
			for _, spec := range gocache.ToolCacheSpecs {
				got := envValue(env, spec.Env)
				want := filepath.Join(tmp, spec.Subdir)
				if got != want {
					t.Fatalf("%s: %s = %q, want %q", id, spec.Env, got, want)
				}
			}
			if got := envValue(env, "MAVEN_OPTS"); got != "-Dmaven.repo.local="+filepath.Join(tmp, gocache.MavenRepoSubdir) {
				t.Fatalf("%s: MAVEN_OPTS = %q", id, got)
			}
			// writableDirs skips fallback tool caches already inside TMPDIR;
			// the managed identity home joins the task-private writable set.
			// The JVM user.home pin targets the same managed home, so no
			// extra writable directory is needed.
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
				if !isAllowedMemberEnvKey(k) || !slices.Contains(toolCacheKeys, k) && k != "TMPDIR" && k != "CV_ARTIFACT_DIR" && k != "GOCACHE" && k != "HOME" && k != "USERPROFILE" && k != "TEMP" && k != "TMP" && k != "JAVA_TOOL_OPTIONS" && !strings.HasPrefix(k, "XDG_") {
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

// Ambient host cache variables present but not forwarded to the managed
// child: every managed entry must still be emitted explicitly so the child
// uses the managed directory instead of tool defaults derived from its
// managed home (#1015). The host paths themselves are never adopted.
func TestMemberEnvSharedToolCacheAndAmbientHostCache(t *testing.T) {
	t.Setenv("GOCACHE", "")
	for _, spec := range gocache.ToolCacheSpecs {
		t.Setenv(spec.Env, "")
	}
	t.Setenv("MAVEN_OPTS", "")
	// Host-owned GOMODCACHE and PLAYWRIGHT_BROWSERS_PATH stay untouched:
	// the managed child env points elsewhere and never adopts them.
	userGoMod := filepath.Join(t.TempDir(), "user-gomod")
	userPW := filepath.Join(t.TempDir(), "user-pw")
	t.Setenv("GOMODCACHE", userGoMod)
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", userPW)

	base := t.TempDir()
	cfgCache := filepath.Join(base, "go-build")
	toolsRoot := gocache.ToolCacheRoot(cfgCache)
	tt := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer tt.releaseCacheLease()

	env1, err := tt.memberEnv(&member{id: "lead"})
	if err != nil {
		t.Fatal(err)
	}
	env2, err := tt.memberEnv(&member{id: "worker-1"})
	if err != nil {
		t.Fatal(err)
	}
	// Ambient entries present on the host must not leak into the managed
	// child env, and must never be granted writable in the sandbox.
	for _, k := range []string{"GOMODCACHE", "PLAYWRIGHT_BROWSERS_PATH"} {
		if v := envValue(env1, k); v == userGoMod || v == userPW || !strings.HasPrefix(v, toolsRoot+string(filepath.Separator)) {
			t.Fatalf("%s must resolve to the managed cache %s, got %q", k, toolsRoot, v)
		}
	}
	// Every regenerable download shares the managed sibling tools root across members.
	for _, k := range []string{"GOMODCACHE", "PLAYWRIGHT_BROWSERS_PATH", "npm_config_cache", "PIP_CACHE_DIR", "npm_config_cache_dir", "PNPM_CONFIG_CACHE_DIR", "YARN_GLOBAL_FOLDER"} {
		v1, v2 := envValue(env1, k), envValue(env2, k)
		if v1 == "" || v1 != v2 || !strings.HasPrefix(v1, toolsRoot+string(filepath.Separator)) {
			t.Fatalf("%s not shared under %s: v1=%q v2=%q", k, toolsRoot, v1, v2)
		}
		if _, err := os.Stat(v1); err != nil {
			t.Fatalf("%s dir missing: %v", k, err)
		}
	}
	// Identity-scoped tool homes (Gradle, Maven user homes) never share:
	// each member resolves its own task-private path under its TMPDIR, so
	// one member's init scripts, tool config or credentials can never
	// change another member's execution (#1015).
	tmp1 := envValue(env1, "TMPDIR")
	tmp2 := envValue(env2, "TMPDIR")
	for _, k := range []string{"GRADLE_USER_HOME", "MAVEN_USER_HOME"} {
		v1, v2 := envValue(env1, k), envValue(env2, k)
		if v1 == "" || v2 == "" || v1 == v2 {
			t.Fatalf("%s must stay identity-scoped: v1=%q v2=%q", k, v1, v2)
		}
		for i, v := range [][]string{{v1, tmp1}, {v2, tmp2}} {
			v, tmp := v[0], v[1]
			if !strings.HasPrefix(v, tmp+string(filepath.Separator)) {
				t.Fatalf("%s member %d path %q not under its TMPDIR %q", k, i+1, v, tmp)
			}
			if strings.HasPrefix(v, toolsRoot+string(filepath.Separator)) {
				t.Fatalf("%s member %d path %q leaked into the shared root", k, i+1, v)
			}
		}
	}
	w := writableDirs(env1)
	// The Maven local repository never shares: the install phase writes
	// project-built JAR/POM artifacts into it next to the downloads, so
	// each member keeps its own task-private repository under its TMPDIR
	// even with the shared root active (#1015).
	repo1 := envValue(env1, "MAVEN_OPTS")
	repo2 := envValue(env2, "MAVEN_OPTS")
	wantRepo1 := "-Dmaven.repo.local=" + filepath.Join(tmp1, gocache.MavenRepoSubdir)
	wantRepo2 := "-Dmaven.repo.local=" + filepath.Join(tmp2, gocache.MavenRepoSubdir)
	if repo1 != wantRepo1 || repo2 != wantRepo2 {
		t.Fatalf("MAVEN_OPTS = %q / %q, want %q / %q", repo1, repo2, wantRepo1, wantRepo2)
	}
	if strings.Contains(repo1, toolsRoot) || strings.Contains(repo2, toolsRoot) {
		t.Fatalf("MAVEN_OPTS leaked into the shared root: %q %q", repo1, repo2)
	}
	for _, want := range []string{
		filepath.Join(toolsRoot, "npm"),
		filepath.Join(toolsRoot, "pip"),
		filepath.Join(toolsRoot, "pnpm-cache"),
	} {
		if !slices.Contains(w, want) {
			t.Fatalf("writableDirs missing %s: %v", want, w)
		}
	}
	for _, forbidden := range []string{userGoMod, userPW} {
		if slices.Contains(w, forbidden) {
			t.Fatalf("writableDirs must not grant the ambient host path %s", forbidden)
		}
	}
	// Ensure pnpm-cache is deduplicated.
	count := 0
	for _, d := range w {
		if d == filepath.Join(toolsRoot, "pnpm-cache") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("pnpm-cache appeared %d times in writableDirs, want 1", count)
	}
	// Ambient MAVEN_OPTS is never reintroduced into the managed child env:
	// arbitrary JVM options such as -Duser.home would direct builds to host
	// configuration; the managed repo redirect is always explicit (#1015).
	t.Setenv("MAVEN_OPTS", "-Duser.home=/opt/maven-user")
	envMaven, err := tt.memberEnv(&member{id: "worker-2"})
	if err != nil {
		t.Fatal(err)
	}
	if got := envValue(envMaven, "MAVEN_OPTS"); got != "-Dmaven.repo.local="+filepath.Join(envValue(envMaven, "TMPDIR"), gocache.MavenRepoSubdir) {
		t.Fatalf("MAVEN_OPTS must be purely managed and task-private, got %q", got)
	}
	// An ambient -Dmaven.repo.local= is overridden by the managed repo too:
	// the child never receives it, so leaving it in place would strand
	// Maven on tool defaults instead of a managed directory.
	t.Setenv("MAVEN_OPTS", "-Dmaven.repo.local=/custom/m2-repo")
	envMavenUser, err := tt.memberEnv(&member{id: "worker-3"})
	if err != nil {
		t.Fatal(err)
	}
	if got := envValue(envMavenUser, "MAVEN_OPTS"); got != "-Dmaven.repo.local="+filepath.Join(envValue(envMavenUser, "TMPDIR"), gocache.MavenRepoSubdir) {
		t.Fatalf("MAVEN_OPTS must override the ambient repo with the task-private one, got %q", got)
	}
	if w := writableDirs(envMavenUser); slices.Contains(w, "/custom/m2-repo") {
		t.Fatal("writableDirs must not grant the ambient repo path /custom/m2-repo")
	}
	t.Setenv("MAVEN_OPTS", "")

	// Marker and shared lease must be held while team runs.
	if _, err := os.Stat(filepath.Join(toolsRoot, gocache.ToolsMarker)); err != nil {
		t.Fatalf("missing tools marker: %v", err)
	}
	if tt.toolCacheLease == nil {
		t.Fatal("expected shared tool cache lease")
	}
	probe, err := os.OpenFile(filepath.Join(toolsRoot, gocache.LeaseName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := tryLockTestFileExclusive(probe); err == nil {
		probe.Close()
		t.Fatal("live team must hold shared tool cache lease")
	}
	probe.Close()
	tt.releaseCacheLease()
	probe2, err := os.OpenFile(filepath.Join(toolsRoot, gocache.LeaseName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe2.Close()
	if err := tryLockTestFileExclusive(probe2); err != nil {
		t.Fatalf("releaseCacheLease must release tool cache lease: %v", err)
	}
}

func TestToolCacheFailureFallbacksAndRedaction(t *testing.T) {
	t.Setenv("GOCACHE", "")
	for _, spec := range gocache.ToolCacheSpecs {
		t.Setenv(spec.Env, "")
	}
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
			name: "symlinked tool subdir",
			setup: func(t *testing.T) (string, string, string) {
				base := t.TempDir()
				cfgCache := filepath.Join(base, "go-build")
				tools := gocache.ToolsLayout(cfgCache)
				if err := tools.Ensure(); err != nil {
					t.Fatal(err)
				}
				outside := t.TempDir()
				if err := os.Symlink(outside, filepath.Join(tools.Path, "npm")); err != nil {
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
			tt := &team{dir: dir, repo: repo, cachePath: cfgCache, sink: sink}
			defer tt.releaseCacheLease()
			for i := 0; i < 2; i++ {
				env, err := tt.memberEnv(&member{id: "worker-1"})
				if err != nil {
					t.Fatal(err)
				}
				tmp := envValue(env, "TMPDIR")
				if got := envValue(env, "npm_config_cache"); got != filepath.Join(tmp, "npm") {
					t.Fatalf("expected fallback under TMPDIR, got %q", got)
				}
				if got := envValue(env, "PLAYWRIGHT_BROWSERS_PATH"); got != filepath.Join(tmp, "playwright") {
					t.Fatalf("expected playwright fallback under TMPDIR, got %q", got)
				}
			}
			if tt.toolCacheLease != nil {
				t.Fatal("failed tool cache must release/clear its lease")
			}
			if tt.toolCacheIssue == "" || strings.Contains(tt.toolCacheIssue, toolsRoot) || strings.Contains(tt.toolCacheIssue, "\n") {
				t.Fatalf("bad redacted toolCacheIssue: %q", tt.toolCacheIssue)
			}
			sink.mu.Lock()
			defer sink.mu.Unlock()
			var notes int
			for _, ev := range sink.events {
				if ev.Kind == "note" && strings.Contains(ev.Text, "managed shared tool cache unavailable") {
					notes++
					if strings.Contains(ev.Text, toolsRoot) {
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
	for _, spec := range gocache.ToolCacheSpecs {
		t.Setenv(spec.Env, "")
	}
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
