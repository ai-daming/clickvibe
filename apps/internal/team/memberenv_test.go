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

func TestMemberEnvPerMemberWritable(t *testing.T) {
	t.Setenv("GOCACHE", "")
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
			if k != "TMPDIR" && k != "CV_ARTIFACT_DIR" && k != "GOCACHE" {
				t.Fatalf("%s: unexpected env entry %q", id, kv)
			}
		}
	}
}

func TestMemberEnvInheritedGocache(t *testing.T) {
	inherit := filepath.Join(t.TempDir(), "shared-build-cache")
	t.Setenv("GOCACHE", inherit)
	tt := &team{dir: t.TempDir()}
	env, err := tt.memberEnv(&member{id: "w"})
	if err != nil {
		t.Fatalf("memberEnv: %v", err)
	}
	if got := envValue(env, "GOCACHE"); got != inherit {
		t.Fatalf("GOCACHE = %q, want inherited %q carried into env for the writable sandbox", got, inherit)
	}
	if err := os.WriteFile(filepath.Join(inherit, "probe"), []byte("w"), 0o600); err != nil {
		t.Fatalf("inherited cache dir not writable: %v", err)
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
}

func TestWritableArgvCodexWorkspaceWrite(t *testing.T) {
	env := []string{"TMPDIR=/tmp/t/w", "CV_ARTIFACT_DIR=/tmp/t/art/w", "GOCACHE=/tmp/t/gocache"}
	argv := []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "workspace-write", "-"}
	want := []string{"codex", "exec", "--add-dir", "/tmp/t/w", "--add-dir", "/tmp/t/art/w", "--add-dir", "/tmp/t/gocache",
		"--skip-git-repo-check", "--sandbox", "workspace-write", "-"}
	if got := writableArgv(argv, env); !slices.Equal(got, want) {
		t.Fatalf("writableArgv = %v, want %v", got, want)
	}
}

func TestWritableArgvReadOnlyNotEscalated(t *testing.T) {
	env := []string{"TMPDIR=/tmp/t/w", "CV_ARTIFACT_DIR=/tmp/t/art/w", "GOCACHE=/tmp/t/gocache"}
	ro := []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}
	if got := writableArgv(ro, env); !slices.Equal(got, ro) {
		t.Fatalf("read-only codex escalated to %v", got)
	}
	pi := []string{"pi", "--tools", "read", "-p"}
	if got := writableArgv(pi, env); !slices.Equal(got, pi) {
		t.Fatalf("non-codex argv changed to %v", got)
	}
}

func TestMemberEnvPiArgs(t *testing.T) {
	dir := t.TempDir()
	cmd := filepath.Join(dir, "pi")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\ntest \"$1\" = -e && test -s \"$2\" && test -w \"$CV_ARTIFACT_DIR\" && test -w \"$TMPDIR\" && printf '%s' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	tm := &team{dir: dir}
	wt := t.TempDir()
	m := &member{id: "dev", role: "worker", wt: wt, argv: []string{cmd, "--tools", "read,bash", "-p"}}
	s := newSession(t.Context(), tm, m, true)
	_, res, err := s.run(wt, "")
	if err != nil || !strings.Contains(res, "cv_talk") {
		t.Fatalf("Pi command %q dropped extension or writable env: %v", res, err)
	}
}

func TestMemberEnvInaccessibleDefaultCache(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "notdir")
	if err := os.WriteFile(f, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", "")
	t.Setenv("XDG_CACHE_HOME", f)
	t.Setenv("HOME", f)
	tt := &team{dir: root}
	env, err := tt.memberEnv(&member{id: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(envValue(env, "GOCACHE"), "probe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
}
func TestMemberEnvCleanError(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "notdir")
	if err := os.WriteFile(f, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", filepath.Join(f, "token=abcd12345\nhello"))
	tt := &team{dir: root}
	_, err := tt.memberEnv(&member{id: "worker"})
	if err == nil || strings.Contains(err.Error(), "abcd12345") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("unclean error: %v", err)
	}
}
