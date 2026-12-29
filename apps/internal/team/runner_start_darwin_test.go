package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMacRunnerStart(t *testing.T) {
	dir := t.TempDir()
	tools := t.TempDir()
	link := filepath.Join(tools, "example")
	if err := os.Symlink("/bin/echo", link); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(tools, "private")
	if err := os.WriteFile(secret, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{{"git", "--version"}, {link, "ok"}, {"/bin/cat", secret}} {
		t.Run(filepath.Base(argv[0]), func(t *testing.T) {
			cmd, _, err := sandboxCommand(t.Context(), argv, dir, nil, []string{"PATH=/usr/bin:/bin", "HOME=" + dir}, false)
			if err != nil {
				t.Fatal(err)
			}
			out, err := cmd.CombinedOutput()
			if argv[1] == secret {
				if err == nil || !strings.Contains(string(out), "Operation not permitted") {
					t.Fatalf("private read: %v %s", err, out)
				}
				return
			}
			if err != nil || len(out) == 0 {
				t.Fatalf("%v %s", err, out)
			}
		})
	}
}

func TestMacRunnerBareSource(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	bare := filepath.Join(t.TempDir(), "claim.git")
	stage2Git(t, "", "clone", "--bare", "--", repo, bare)
	tm := &team{repo: bare, dir: t.TempDir()}
	wt, err := tm.verifyWorktree(t.Context(), headSHA(t, repo))
	if err != nil {
		t.Fatal(err)
	}
	defer forgetClone(wt)
	if _, err := privateGit(t.Context(), wt, "", "status", "--porcelain"); err != nil {
		t.Fatal(err)
	}
}

func TestMacRunnerModelCompanions(t *testing.T) {
	root := realPath(t, t.TempDir())
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "codex")
	helper := filepath.Join(bin, "codex-code-mode-host")
	writeExecutableFile(t, exe)
	writeExecutableFile(t, helper)
	writeExecutableFile(t, filepath.Join(bin, "other"))
	for _, model := range []bool{false, true} {
		grants, err := sandboxLaunchReadGrants([]string{exe}, root, nil, model)
		want := []string{exe}
		if model {
			want = append(want, helper)
		}
		if err != nil || strings.Join(grants, ":") != strings.Join(want, ":") {
			t.Fatalf("model %t: %v %v", model, grants, err)
		}
	}
}

func TestMacRunnerPiRelease(t *testing.T) {
	root := realPath(t, t.TempDir())
	exe := filepath.Join(root, "bin", "pi")
	install := filepath.Join(root, "install")
	release := filepath.Join(install, "releases", "1.2.3")
	if err := os.MkdirAll(release, 0700); err != nil {
		t.Fatal(err)
	}
	pointer := filepath.Join(install, "current-version")
	if err := os.WriteFile(pointer, []byte("1.2.3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := piRuntimeReads(exe, nil); len(got) != 2 || got[0] != pointer || got[1] != release {
		t.Fatal(got)
	}
	if err := os.WriteFile(pointer, []byte("../../"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := piRuntimeReads(exe, nil); len(got) != 0 {
		t.Fatal(got)
	}
	if err := os.Symlink(root, filepath.Join(install, "releases", "other")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pointer, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := piRuntimeReads(exe, nil); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestMacRunnerIntegrateHead(t *testing.T) {
	repo := initRepoIn(t, t.TempDir())
	base := headSHA(t, repo)
	bare := filepath.Join(t.TempDir(), "claim.git")
	stage2Git(t, "", "clone", "--bare", "--", repo, bare)
	for _, candidate := range []string{"", stage2Commit(t, repo, "later", "a")} {
		var commits []string
		want := base
		if candidate != "" {
			stage2Git(t, bare, "fetch", repo, candidate)
			commits = []string{candidate}
			want = candidate
		}
		got, err := integrate(t.Context(), bare, t.TempDir(), base, commits)
		if err != nil || got != want {
			t.Fatalf("integrate got %q want %q: %v", got, want, err)
		}
	}
}
