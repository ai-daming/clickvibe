package procenv

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// mustReal resolves one existing path to its canonical host spelling; the
// trusted-directory result and every overlap comparison are canonical, so
// the tests compare against this form.
func mustReal(t *testing.T, p string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("resolve %s: %v", p, err)
	}
	return filepath.Clean(real)
}

func requireBoundedDiag(t *testing.T, err error, secret string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want an error, got nil")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("diagnostic must be single-line, got %q", msg)
	}
	if len(msg) > 250 {
		t.Fatalf("diagnostic must be bounded, got %d bytes: %q", len(msg), msg)
	}
	if !strings.Contains(msg, "trusted tool dirs") {
		t.Fatalf("diagnostic must name its stage, got %q", msg)
	}
	if secret != "" && strings.Contains(msg, secret) {
		t.Fatalf("diagnostic must not carry the raw host path %q, got %q", secret, msg)
	}
}

func TestTrustedToolDirsEmptyConfiguration(t *testing.T) {
	got, err := TrustedToolDirs(nil, "", nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("TrustedToolDirs(nil) = %v, %v; want empty, nil", got, err)
	}
}

func TestTrustedToolDirsReturnsCanonicalPrecedence(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "realtools")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "othertools")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	writable := filepath.Join(root, "scratch")
	for _, d := range []string{work, writable} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Precedence order is kept, aliases resolve to the canonical real
	// directory, trailing separators are cleaned and duplicates (by
	// canonical location) collapse to the first occurrence.
	got, err := TrustedToolDirs(
		[]string{alias, other, real + string(filepath.Separator), mustReal(t, real)},
		work,
		[]string{writable},
	)
	if err != nil {
		t.Fatalf("TrustedToolDirs: %v", err)
	}
	want := []string{mustReal(t, real), mustReal(t, other)}
	if len(got) != len(want) {
		t.Fatalf("TrustedToolDirs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("TrustedToolDirs[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestTrustedToolDirsRejectsInvalidEntries(t *testing.T) {
	sep := string(os.PathListSeparator)
	cases := []struct {
		name   string
		raw    string
		secret string // must never appear in the diagnostic
	}{
		{"empty entry", "   ", ""},
		{"relative entry", "relative/tool-dir", "relative/tool-dir"},
		{"control character", "/tmp/tool\x01dir", "/tmp/tool\x01dir"},
		{"whole PATH string", "/usr/bin" + sep + "/usr/local/bin", "/usr/bin"},
		{"filesystem root", "/", "/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := TrustedToolDirs([]string{"ok-first"}, "", nil)
			_ = err
			_, err = TrustedToolDirs([]string{tc.raw}, "", nil)
			if err == nil {
				t.Fatalf("TrustedToolDirs(%q) accepted an invalid entry", tc.raw)
			}
			requireBoundedDiag(t, err, tc.secret)
			if !strings.Contains(err.Error(), "dir 0") {
				t.Fatalf("diagnostic must name the entry index, got %q", err.Error())
			}
		})
	}
}

func TestTrustedToolDirsNamesLaterEntryIndex(t *testing.T) {
	root := t.TempDir()
	good := filepath.Join(root, "good")
	if err := os.MkdirAll(good, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := TrustedToolDirs([]string{good, filepath.Join(root, "absent")}, "", nil)
	if err == nil {
		t.Fatalf("TrustedToolDirs accepted a missing directory")
	}
	requireBoundedDiag(t, err, root)
	if !strings.Contains(err.Error(), "dir 1") {
		t.Fatalf("diagnostic must name the failing entry index, got %q", err.Error())
	}
}

func TestTrustedToolDirsRejectsInvalidCanonicalPATH(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "one"+string(os.PathListSeparator)+"two")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "tool-alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	_, err := TrustedToolDirs([]string{alias}, "", nil)
	requireBoundedDiag(t, err, root)
	if !strings.Contains(err.Error(), "PATH separator") {
		t.Fatalf("wrong refusal: %v", err)
	}
}

func TestTrustedToolDirsRejectsSystemConfiguration(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix system configuration path")
	}
	_, err := TrustedToolDirs([]string{"/etc"}, "", nil)
	requireBoundedDiag(t, err, "/etc")
	if !strings.Contains(err.Error(), "broad host directory") {
		t.Fatalf("wrong refusal: %v", err)
	}
}

func TestTrustedToolDirsFailsClosedOnUnusableDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-bit unreadability is a POSIX check")
	}
	root := t.TempDir()
	secret := filepath.Base(root)

	t.Run("missing", func(t *testing.T) {
		_, err := TrustedToolDirs([]string{filepath.Join(root, "absent")}, "", nil)
		if err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("missing dir: err = %v, want a missing cause", err)
		}
		requireBoundedDiag(t, err, secret)
	})

	t.Run("regular file", func(t *testing.T) {
		file := filepath.Join(root, "file")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := TrustedToolDirs([]string{file}, "", nil)
		if err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("file dir: err = %v, want a not-a-directory cause", err)
		}
		requireBoundedDiag(t, err, secret)
	})

	t.Run("unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every directory")
		}
		closed := filepath.Join(root, "closed")
		if err := os.MkdirAll(closed, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(closed, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
		_, err := TrustedToolDirs([]string{closed}, "", nil)
		if err == nil || !strings.Contains(err.Error(), "not readable") {
			t.Fatalf("unreadable dir: err = %v, want a not-readable cause", err)
		}
		requireBoundedDiag(t, err, secret)
	})

	t.Run("dangling alias", func(t *testing.T) {
		dangling := filepath.Join(root, "dangling")
		if err := os.Symlink(filepath.Join(root, "gone"), dangling); err != nil {
			t.Fatal(err)
		}
		_, err := TrustedToolDirs([]string{dangling}, "", nil)
		if err == nil {
			t.Fatalf("dangling alias accepted")
		}
		requireBoundedDiag(t, err, secret)
	})
}

func TestTrustedToolDirsRejectsBroadHomeAndCredentialRoots(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || filepath.Clean(home) == string(filepath.Separator) {
		t.Skipf("no usable home directory: %v", err)
	}
	credentialCauses := []string{
		filepath.Join(home, ".codex"),
		filepath.Join(home, ".claude"),
		filepath.Join(home, ".pi"),
		filepath.Join(home, ".pi", "agent"),
	}
	for _, raw := range credentialCauses {
		_, err := TrustedToolDirs([]string{raw}, "", nil)
		if err == nil || !strings.Contains(err.Error(), "AI CLI credential") {
			t.Fatalf("credential root %q: err = %v, want an AI CLI credential cause", raw, err)
		}
		requireBoundedDiag(t, err, raw)
	}
	// A directory that wholesale contains a credential root is refused too,
	// and so is one nested inside it.
	_, err = TrustedToolDirs([]string{home}, "", nil)
	if err == nil {
		t.Fatalf("home directory accepted as a trusted tool dir")
	}
	requireBoundedDiag(t, err, home)
	_, err = TrustedToolDirs([]string{filepath.Dir(home)}, "", nil)
	if err == nil {
		t.Fatalf("ancestor of home accepted as a trusted tool dir")
	}
	for _, raw := range []string{
		filepath.Join(home, ".config"),
		filepath.Join(home, ".cache"),
		filepath.Join(home, ".local"),
	} {
		if _, err := TrustedToolDirs([]string{raw}, "", nil); err == nil {
			t.Fatalf("broad mixed home directory %q accepted", raw)
		}
	}

	// The CLI's own environment override is the authoritative state root
	// when it is set, wherever it points.
	root := t.TempDir()
	alt := filepath.Join(root, "codex-home")
	if err := os.MkdirAll(alt, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", alt)
	for _, raw := range []string{alt, root /* contains the override root */} {
		_, err := TrustedToolDirs([]string{raw}, "", nil)
		if err == nil || !strings.Contains(err.Error(), "AI CLI credential") {
			t.Fatalf("CODEX_HOME override root %q: err = %v, want an AI CLI credential cause", raw, err)
		}
		requireBoundedDiag(t, err, root)
	}
}

func TestTrustedToolDirsAllowsDedicatedConfiguredDirectories(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "dedicated", "tools")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := TrustedToolDirs([]string{nested}, filepath.Join(root, "work"), []string{filepath.Join(root, "tmp")})
	if err != nil {
		t.Fatalf("dedicated configured dir refused: %v", err)
	}
	if len(got) != 1 || got[0] != mustReal(t, nested) {
		t.Fatalf("TrustedToolDirs = %v, want [%s]", got, mustReal(t, nested))
	}
}

func TestTrustedToolDirsRejectsWorkspaceAndWritableOverlap(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Base(root)
	tools := filepath.Join(root, "tools")
	work := filepath.Join(root, "work")
	scratch := filepath.Join(root, "scratch")
	for _, d := range []string{tools, work, scratch, filepath.Join(tools, "inner")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	workAlias := filepath.Join(root, "work-alias")
	if err := os.Symlink(work, workAlias); err != nil {
		t.Fatal(err)
	}

	t.Run("workspace", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			dir  string
			wt   string
		}{
			{"same directory", tools, tools},
			{"dir contains workspace", tools, filepath.Join(tools, "inner")},
			{"workspace contains dir", tools, root},
			{"canonical alias of workspace", work, workAlias},
		} {
			_, err := TrustedToolDirs([]string{tc.dir}, tc.wt, nil)
			if err == nil || !strings.Contains(err.Error(), "workspace") {
				t.Fatalf("%s: err = %v, want a workspace-overlap cause", tc.name, err)
			}
			requireBoundedDiag(t, err, secret)
		}
	})

	t.Run("writable", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			dir      string
			writable string
		}{
			{"same directory", tools, tools},
			{"writable inside dir", tools, filepath.Join(tools, "inner")},
			{"dir inside writable", root, tools},
		} {
			_, err := TrustedToolDirs([]string{tc.dir}, "", []string{tc.writable})
			if err == nil || !strings.Contains(err.Error(), "writable") {
				t.Fatalf("%s: err = %v, want a writable-overlap cause", tc.name, err)
			}
			requireBoundedDiag(t, err, secret)
		}
	})
}

func TestTrustedToolDirsValidatesWritableEntries(t *testing.T) {
	dirs := []string{t.TempDir()}
	_, err := TrustedToolDirs(dirs, "", []string{"relative/writable"})
	if err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("relative writable: err = %v, want a writable-entry cause", err)
	}
	requireBoundedDiag(t, err, "relative/writable")
	// Empty writable entries carry no location and are skipped.
	if _, err := TrustedToolDirs(dirs, "", []string{"", "  "}); err != nil {
		t.Fatalf("empty writable entries: err = %v", err)
	}
}

func TestTrustedToolDirsFeedsControlledPathAndKeepsAmbient(t *testing.T) {
	root := t.TempDir()
	tools := filepath.Join(root, "tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	trusted, err := TrustedToolDirs([]string{tools}, "", nil)
	if err != nil {
		t.Fatalf("TrustedToolDirs: %v", err)
	}
	// Ordinary ambient behavior: the configured directories lead the
	// controlled PATH, the authorized host PATH entries follow, and nothing
	// outside the configured set gains a broad directory grant.
	composed := ControlledPath(filepath.Join(root, "work"), trusted, []string{"/usr/local/bin", "/usr/bin"})
	if len(composed) < 3 || composed[0] != mustReal(t, tools) {
		t.Fatalf("ControlledPath = %v, want the trusted dirs leading", composed)
	}
	for _, p := range trusted {
		if p != mustReal(t, tools) {
			t.Fatalf("trusted result carries a non-configured entry %q", p)
		}
	}
}

func TestControlledPathDropsWorkspaceDescendantsAndAliases(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	bin := filepath.Join(work, "bin")
	host := filepath.Join(root, "host")
	for _, dir := range []string{bin, host} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(bin, alias); err != nil {
		t.Fatal(err)
	}
	got := ControlledPath(work, nil, []string{bin, alias, "bin", host})
	if len(got) != 1 || got[0] != host {
		t.Fatalf("ControlledPath = %v, want only %q", got, host)
	}
}

func TestDarwinJavaSystemLauncherAllowsGenuineInstallations(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "Contents", "Home", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	java := filepath.Join(bin, "java")
	if err := os.WriteFile(java, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if DarwinJavaSystemLauncher(java) {
		t.Fatalf("genuine installation java at %q reported as the system launcher", java)
	}
}

func TestDarwinJavaSystemLauncherResolvesSymlinksOfGenuineEntries(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "jdk", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	java := filepath.Join(bin, "java")
	if err := os.WriteFile(java, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "java-link")
	if err := os.Symlink(java, link); err != nil {
		t.Fatal(err)
	}
	if DarwinJavaSystemLauncher(link) {
		t.Fatalf("symlinked genuine java at %q reported as the system launcher", link)
	}
}
