package installdocs

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// version is a deliberately non-v1.37.0 tag: the blocks under test target a
// publisher package whose release includes clickvibe-init.
const version = "v1.40.0"

var roles = []string{"server", "runner", "intake", "backup", "init"}

// docBlock extracts the consolidated Linux/macOS release-install bash block
// from a docs file, identified by its roles line, and retargets it at the
// fixture's release tag.
func docBlock(t *testing.T, file string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", file))
	if err != nil {
		t.Fatalf("read docs/%s: %v", file, err)
	}
	re := regexp.MustCompile("(?s)```bash\n(.*?)```")
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		if strings.Contains(m[1], "roles='server runner intake backup init'") {
			return strings.Replace(m[1], "version=v1.38.0", "version="+version, 1)
		}
	}
	t.Fatalf("no release-install bash block found in docs/%s", file)
	return ""
}

// shims provides the commands the docs block relies on that are not portable
// across the development hosts (sha256sum, GNU install) using openssl and cp.
func shims(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("sha256sum", `#!/bin/sh
for f in "$@"; do openssl dgst -sha256 -r "$f" | sed 's/ \*/  /'; done
`)
	write("install", `#!/bin/sh
mode=755
if [ "$1" = "-m" ]; then mode=$2; shift 2; fi
src=$1; dest=$2
mkdir -p "${dest%/*}" || exit 1
cp "$src" "$dest" || exit 1
chmod "$mode" "$dest" || exit 1
`)
	return dir
}

// setupPackage builds a fake download directory with one asset per role and a
// matching SHA256SUMS manifest. Entries in corrupt map to replacement content
// written after the manifest is generated; a missing entry means the file is
// not downloaded at all.
func setupPackage(t *testing.T, corrupt map[string]string, missing map[string]bool) (home, download string) {
	t.Helper()
	root := t.TempDir()
	home = filepath.Join(root, "home")
	download = filepath.Join(root, "download")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(download, 0o755); err != nil {
		t.Fatal(err)
	}
	var manifest strings.Builder
	for _, role := range roles {
		name := "clickvibe-" + role + "-" + version + "-linux-amd64"
		if missing[role] {
			continue
		}
		body := "binary of " + role + "\n"
		if err := os.WriteFile(filepath.Join(download, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		manifest.WriteString(hex.EncodeToString(sum[:]) + "  " + name + "\n")
	}
	if err := os.WriteFile(filepath.Join(download, "SHA256SUMS"), []byte(manifest.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	for role, body := range corrupt {
		name := "clickvibe-" + role + "-" + version + "-linux-amd64"
		if err := os.WriteFile(filepath.Join(download, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", shims(t)+":"+os.Getenv("PATH"))
	t.Chdir(download)
	return home, download
}

func runBlock(t *testing.T, block string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", "-c", block)
	out, err := cmd.CombinedOutput()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("run block: %v", err)
	}
	return code, string(out)
}

func assetBody(role string) string { return "binary of " + role + "\n" }

func TestInstallBlockInstallsAllFivePrograms(t *testing.T) {
	for _, file := range []string{"install.md", "install.zh-CN.md"} {
		t.Run(file, func(t *testing.T) {
			block := docBlock(t, file)
			home, _ := setupPackage(t, nil, nil)
			if code, out := runBlock(t, block); code != 0 {
				t.Fatalf("block exit %d, output:\n%s", code, out)
			}
			for _, role := range roles {
				dest := filepath.Join(home, "cv-demo", "bin", "clickvibe-"+role)
				got, err := os.ReadFile(dest)
				if err != nil {
					t.Fatalf("read %s: %v", dest, err)
				}
				if string(got) != assetBody(role) {
					t.Fatalf("%s: got %q, want %q", dest, got, assetBody(role))
				}
				info, err := os.Stat(dest)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm()&0o111 == 0 {
					t.Fatalf("%s: not executable: %v", dest, info.Mode())
				}
			}
		})
	}
}

func TestInstallBlockFailuresWriteNothing(t *testing.T) {
	cases := []struct {
		name    string
		corrupt map[string]string
		missing map[string]bool
		wantErr string
	}{
		{name: "missing init download", missing: map[string]bool{"init": true}, wantErr: "missing download: clickvibe-init-" + version + "-linux-amd64"},
		{name: "bad init checksum", corrupt: map[string]string{"init": "tampered\n"}, wantErr: "checksum mismatch: clickvibe-init-" + version + "-linux-amd64"},
	}
	for _, file := range []string{"install.md", "install.zh-CN.md"} {
		for _, tc := range cases {
			t.Run(file+"/"+tc.name, func(t *testing.T) {
				block := docBlock(t, file)
				home, _ := setupPackage(t, tc.corrupt, tc.missing)
				code, out := runBlock(t, block)
				if code == 0 {
					t.Fatalf("block succeeded, want failure; output:\n%s", out)
				}
				if !strings.Contains(out, tc.wantErr) {
					t.Fatalf("output %q does not contain %q", out, tc.wantErr)
				}
				if _, err := os.Stat(filepath.Join(home, "cv-demo", "bin")); !os.IsNotExist(err) {
					t.Fatalf("bin directory created despite failed preflight: %v", err)
				}
			})
		}
	}
}

func TestInstallBlockRefusesExistingDestination(t *testing.T) {
	for _, file := range []string{"install.md", "install.zh-CN.md"} {
		t.Run(file, func(t *testing.T) {
			block := docBlock(t, file)
			home, _ := setupPackage(t, nil, nil)
			bin := filepath.Join(home, "cv-demo", "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			keep := filepath.Join(bin, "clickvibe-server")
			if err := os.WriteFile(keep, []byte("keep\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			code, out := runBlock(t, block)
			if code == 0 {
				t.Fatalf("block succeeded over an existing destination, want refusal; output:\n%s", out)
			}
			got, err := os.ReadFile(keep)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != "keep\n" {
				t.Fatalf("existing destination overwritten: %q", got)
			}
			if _, err := os.Stat(filepath.Join(bin, "clickvibe-init")); !os.IsNotExist(err) {
				t.Fatalf("init installed despite refusal: %v", err)
			}
		})
	}
}
