package provision

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// archiveOf builds a tar.gz body from a header/CONTENT table.
func archiveOf(t *testing.T, entries ...any) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		switch v := e.(type) {
		case *tar.Header:
			if err := tw.WriteHeader(v); err != nil {
				t.Fatal(err)
			}
		case string:
			if _, err := tw.Write([]byte(v)); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unexpected archive element %T", e)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// toAny widens a header slice for archiveOf.
func toAny(hs []*tar.Header) []any {
	out := make([]any, len(hs))
	for i, h := range hs {
		out[i] = h
	}
	return out
}

func TestExtractRejectsEscapingEntries(t *testing.T) {
	dst := t.TempDir()
	cases := []struct {
		name    string
		headers []*tar.Header
		want    string // expected error fragment
	}{
		{
			name:    "absolute path",
			headers: []*tar.Header{{Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644}},
			want:    "no distribution directory prefix",
		},
		{
			name:    "parent traversal",
			headers: []*tar.Header{{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644}},
			want:    "no distribution directory prefix",
		},
		{
			name:    "absolute symlink",
			headers: []*tar.Header{{Name: "go/ok", Typeflag: tar.TypeReg, Mode: 0o644}, {Name: "go/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
			want:    "absolute symlink",
		},
		{
			name:    "escaping symlink",
			headers: []*tar.Header{{Name: "go/ok", Typeflag: tar.TypeReg, Mode: 0o644}, {Name: "go/link", Typeflag: tar.TypeSymlink, Linkname: "../../../outside"}},
			want:    "leaving the distribution directory",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "a.tar.gz")
			if err := os.WriteFile(archive, archiveOf(t, append(toAny(tc.headers), "")...), 0o644); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(filepath.Dir(dst), "outside")
			t.Cleanup(func() { _ = os.RemoveAll(outside) })
			err := extractArchive(archive, dst, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("extract must refuse with %q, got %v", tc.want, err)
			}
		})
	}
}

func TestExtractAcceptsInnerSymlink(t *testing.T) {
	dst := t.TempDir()
	archive := filepath.Join(t.TempDir(), "a.tar.gz")
	body := archiveOf(t,
		&tar.Header{Name: "go/real.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3},
		"abc",
		&tar.Header{Name: "go/link.txt", Typeflag: tar.TypeSymlink, Linkname: "real.txt"},
		"",
	)
	if err := os.WriteFile(archive, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := extractArchive(archive, dst, false); err != nil {
		t.Fatal(err)
	}
	// The link resolves inside dst and the published tree keeps it.
	link := filepath.Join(dst, "link.txt")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("inner relative symlink must be preserved: %v", err)
	}
}

func TestExtractSymlinkCreatesMissingParents(t *testing.T) {
	// The python-build-standalone install_only tarball carries no directory
	// entries at all and lists the bin/ symlinks (idle3, 2to3, pydoc3, ...)
	// ahead of their regular-file targets, so the link's parent directory
	// does not exist when the symlink entry arrives. Extraction must create
	// it like it does for regular files, otherwise symlinkat fails with
	// ENOENT and every Python provision fails (Issue: macOS Python empty-cache
	// baseline failure, bin/idle3 unpack symlinkat ENOENT).
	dst := t.TempDir()
	archive := filepath.Join(t.TempDir(), "a.tar.gz")
	body := archiveOf(t,
		// No directory entries anywhere: exactly the real archive's shape.
		&tar.Header{Name: "python/bin/idle3", Typeflag: tar.TypeSymlink, Linkname: "idle3.12"},
		&tar.Header{Name: "python/bin/idle3.12", Typeflag: tar.TypeReg, Mode: 0o755, Size: 3},
		"run",
		"",
	)
	if err := os.WriteFile(archive, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := extractArchive(archive, dst, false); err != nil {
		t.Fatalf("extract archive whose symlink entry arrives before its parent exists: %v", err)
	}
	link := filepath.Join(dst, "bin", "idle3")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink in a not-yet-existing parent directory must be extracted: %v", err)
	}
	target, err := os.Readlink(link)
	if err != nil || target != "idle3.12" {
		t.Fatalf("symlink target must be preserved, got %q: %v", target, err)
	}
}

func TestTightenModesReadOnly(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "release")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// Entry dirs are read-only but the release dir itself stays 0755 so
	// reclaim can still unlink the whole tree.
	t.Cleanup(func() {
		_ = os.Chmod(root, 0o700)
		_ = os.Chmod(filepath.Join(root, "bin"), 0o700)
	})
	dir := filepath.Join(root, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "tool.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "data.txt")
	if err := os.WriteFile(data, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tightenModes(root); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want os.FileMode
	}{{dir, 0o555}, {script, 0o555}, {data, 0o444}} {
		fi, err := os.Stat(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != tc.want {
			t.Fatalf("%s mode is %o, want %o", tc.path, got, tc.want)
		}
	}
}

func TestVerifySumMismatch(t *testing.T) {
	p := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(p, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("payload"))
	good := hex.EncodeToString(sum[:])
	if err := verifySum(p, good, "fixture"); err != nil {
		t.Fatalf("matching checksum must pass: %v", err)
	}
	err := verifySum(p, strings.Repeat("a", 64), "fixture")
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("mismatch must be named: %v", err)
	}
	if err := verifySum(p, "zz", "fixture"); err == nil || !strings.Contains(err.Error(), "not a sha256") {
		t.Fatalf("malformed official checksum must be refused: %v", err)
	}
}

func TestShasumsEntry(t *testing.T) {
	sum64 := strings.Repeat("ab", 32)
	body := sum64 + "  node-v22.14.0-linux-x64.tar.gz\n" + strings.Repeat("cd", 32) + "  node-v22.14.0-linux-x64.tar.xz\n"
	if sum, ok := shasumsEntry(body, "node-v22.14.0-linux-x64.tar.gz"); !ok || sum != sum64 {
		t.Fatalf("shasums entry lookup failed: %q %v", sum, ok)
	}
	if _, ok := shasumsEntry(body, "node-v22.14.0-linux-x64.tar.gz.missing"); ok {
		t.Fatal("missing artifact must not resolve")
	}
}

func TestFetchLimitedRefusesNonOfficialSources(t *testing.T) {
	// Plain http and non-official hosts are refused before any network
	// request leaves the process.
	if _, err := fetchLimited(context.Background(), "http://nodejs.org/dist/x", nodeHosts, 100); err == nil || !strings.Contains(err.Error(), "refusing non-official") {
		t.Fatalf("http source must be refused: %v", err)
	}
	if _, err := fetchLimited(context.Background(), "https://mirror.example.com/node.tar.gz", nodeHosts, 100); err == nil || !strings.Contains(err.Error(), "refusing non-official") {
		t.Fatalf("non-official host must be refused: %v", err)
	}
	// A running https-less server is unreachable by policy, proving the
	// check happens before dialling.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request must never reach a non-official server")
		fmt.Fprint(w, "evil")
	}))
	defer srv.Close()
	allowed := map[string]bool{"go.dev": true, "dl.google.com": true}
	if _, err := fetchLimited(context.Background(), srv.URL+"/x", allowed, 100); err == nil {
		t.Fatal("non-official dynamic source must be refused without dialling")
	}
}

func TestNodeArtifactAndURLNaming(t *testing.T) {
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}
	src, err := officialSource(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := src.artifactName("22.14.0", "linux", "amd64"); got != "node-v22.14.0-linux-x64.tar.gz" {
		t.Fatalf("node artifact name %q", got)
	}
	if got := src.artifactURL("node-v22.14.0-linux-x64.tar.gz"); got != "https://nodejs.org/dist/v22.14.0/node-v22.14.0-linux-x64.tar.gz" {
		t.Fatalf("node artifact url %q", got)
	}
	if src.artifactName("22.14.0", "linux", "386") != "" {
		t.Fatal("unsupported architectures must name no artifact")
	}
}

func TestExtractRequiresSingleWrapperDirectory(t *testing.T) {
	cases := []struct {
		name    string
		headers []*tar.Header
		want    string
	}{
		{
			name:    "second wrapper directory",
			headers: []*tar.Header{{Name: "go/ok", Typeflag: tar.TypeReg, Mode: 0o644}, {Name: "node-v22/bad", Typeflag: tar.TypeReg, Mode: 0o644}},
			want:    `is outside the distribution directory "go"`,
		},
		{
			name:    "root-level entry after the wrapper",
			headers: []*tar.Header{{Name: "go/ok", Typeflag: tar.TypeReg, Mode: 0o644}, {Name: "loose.txt", Typeflag: tar.TypeReg, Mode: 0o644}},
			want:    `is outside the distribution directory "go"`,
		},
		{
			name:    "textual prefix sibling",
			headers: []*tar.Header{{Name: "go/ok", Typeflag: tar.TypeReg, Mode: 0o644}, {Name: "good/bad", Typeflag: tar.TypeReg, Mode: 0o644}},
			want:    `is outside the distribution directory "go"`,
		},
		{
			name:    "first entry without any directory",
			headers: []*tar.Header{{Name: "loose", Typeflag: tar.TypeReg, Mode: 0o644}},
			want:    "no distribution directory prefix",
		},
		{
			name:    "wrapper itself is a traversal",
			headers: []*tar.Header{{Name: "../evil/x", Typeflag: tar.TypeReg, Mode: 0o644}},
			want:    "no distribution directory prefix",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "a.tar.gz")
			if err := os.WriteFile(archive, archiveOf(t, append(toAny(tc.headers), "")...), 0o644); err != nil {
				t.Fatal(err)
			}
			dst := t.TempDir()
			err := extractArchive(archive, dst, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("extract must refuse with %q, got %v", tc.want, err)
			}
			// The offending entry itself must never land in the staged
			// tree; earlier entries may exist because prepare discards the
			// whole staged tree on any extraction failure.
			if _, err := os.Lstat(filepath.Join(dst, "bad")); err == nil {
				t.Fatal("the refused entry must not be written into the staged tree")
			}
			if _, err := os.Lstat(filepath.Join(dst, "loose.txt")); err == nil {
				t.Fatal("a refused root-level entry must not be written into the staged tree")
			}
		})
	}
}

func TestExtractStripsWrapperAndKeepsInnerLayout(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "a.tar.gz")
	body := archiveOf(t,
		&tar.Header{Name: "go/", Typeflag: tar.TypeDir},
		&tar.Header{Name: "go/bin", Typeflag: tar.TypeDir},
		&tar.Header{Name: "go/bin/go", Typeflag: tar.TypeReg, Mode: 0o755, Size: 4},
		"#!/x",
		&tar.Header{Name: "go/VERSION", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2},
		"go",
		&tar.Header{Name: "go/bin/gofmt", Typeflag: tar.TypeSymlink, Linkname: "go"},
		"",
	)
	if err := os.WriteFile(archive, body, 0o644); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := extractArchive(archive, dst, false); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"bin/go", "VERSION", "bin/gofmt"} {
		if _, err := os.Lstat(filepath.Join(dst, p)); err != nil {
			t.Fatalf("entry %s must be extracted at the stripped path: %v", p, err)
		}
	}
	if fi, err := os.Lstat(filepath.Join(dst, "bin/gofmt")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("legal internal symlink must be preserved as a link: %v %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "go")); err == nil {
		t.Fatal("the wrapper directory itself must not be recreated inside dst")
	}
}
