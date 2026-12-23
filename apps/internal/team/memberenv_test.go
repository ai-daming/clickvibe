package team

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
	"npm_config_store_dir", "PIP_CACHE_DIR", "PNPM_CONFIG_CACHE_DIR",
	"PNPM_CONFIG_STORE_DIR", "YARN_CACHE_FOLDER", "YARN_GLOBAL_FOLDER",
	"GRADLE_USER_HOME", "MAVEN_USER_HOME", "MAVEN_OPTS",
}

func TestMemberEnvPerMemberWritable(t *testing.T) {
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
			for _, kv := range env {
				k, _, _ := strings.Cut(kv, "=")
				if k != "TMPDIR" && k != "CV_ARTIFACT_DIR" && k != "GOCACHE" && !slices.Contains(toolCacheKeys, k) {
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
	if !strings.Contains(err.Error(), filepath.Join(blocker, "tmp", "worker-7")) {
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
