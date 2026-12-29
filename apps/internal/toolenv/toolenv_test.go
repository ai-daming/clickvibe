package toolenv

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSpecValidRejectsUnsafeVersions(t *testing.T) {
	tool := Go
	cases := []struct {
		version string
		want    bool
	}{
		{"1.22.5", true},
		{"v20.18.0", true},
		{"1.22.5+auto", true},
		{"", false},
		{"../etc", false},
		{"a/b", false},
		{"a\\b", false},
		{"https://evil.example/go.tar.gz", false},
		{"file:/tmp", false},
		{"a b", false},
		{"a:b", false},
		{"-flag", false},
		{".", false},
		{"..", false},
		{"a..b", false},
		{"x\x01y", false},
	}
	for _, c := range cases {
		got := (Spec{Tool: tool, Version: c.version}).Valid()
		if got != c.want {
			t.Errorf("Spec{go, %q}.Valid() = %v, want %v", c.version, got, c.want)
		}
	}
	if (Spec{Tool: "python", Version: "3.12"}).Valid() {
		t.Error("unsupported tool must be invalid")
	}
	for _, tool := range []Tool{Git, GH} {
		if !(Spec{Tool: tool, Version: "1.2.3"}).Valid() {
			t.Errorf("managed client tool %q must be valid", tool)
		}
	}
}

func TestDirLayout(t *testing.T) {
	s := Spec{Tool: Node, Version: "20.18.0"}
	if got, want := Dir("/cache/tools", s, "linux", "amd64"), filepath.Join("/cache/tools", "toolchain", "node", "linux-amd64", "20.18.0"); got != want {
		t.Errorf("Dir = %s, want %s", got, want)
	}
	if got, want := BinDir(Dir("/c", s, "linux", "amd64")), filepath.Join("/c", "toolchain", "node", "linux-amd64", "20.18.0", "bin"); got != want {
		t.Errorf("BinDir = %s, want %s", got, want)
	}
	if got, want := HostDir("/c", s), Dir("/c", s, runtime.GOOS, runtime.GOARCH); got != want {
		t.Errorf("HostDir = %s, want %s", got, want)
	}
}

func TestManifestRoundTripAndValidate(t *testing.T) {
	root := t.TempDir()
	s := Spec{Tool: Go, Version: "1.22.5"}
	dir := HostDir(root, s)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Tool: s.Tool, Version: s.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}
	if err := WriteManifest(dir, m); err != nil {
		t.Fatalf("WriteManifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "."+ManifestName+".tmp")); !os.IsNotExist(err) {
		t.Errorf("temp manifest left behind: %v", err)
	}
	got, err := ReadManifest(dir)
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if got != m {
		t.Errorf("round trip = %+v, want %+v", got, m)
	}
	if err := Validate(dir, s, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Errorf("Validate matching spec: %v", err)
	}
	if err := Validate(dir, Spec{Tool: Go, Version: "1.21.0"}, runtime.GOOS, runtime.GOARCH); !errors.Is(err, ErrMismatch) {
		t.Errorf("Validate wrong version err = %v, want ErrMismatch", err)
	}
	if err := Validate(dir, s, "plan9", runtime.GOARCH); !errors.Is(err, ErrMismatch) {
		t.Errorf("Validate wrong os err = %v, want ErrMismatch", err)
	}
	// Missing manifest is not a published release.
	empty := HostDir(root, Spec{Tool: Node, Version: "20.18.0"})
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(empty); err == nil {
		t.Error("ReadManifest on directory without manifest must fail")
	}
	// Manifest tool contradicting the directory layout is rejected.
	bad := HostDir(root, Spec{Tool: Node, Version: "22.0.0"})
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(bad, Manifest{Tool: Go, Version: "22.0.0", OS: runtime.GOOS, Arch: runtime.GOARCH}); err == nil {
		t.Error("WriteManifest with wrong tool in path must fail")
	}
}

func TestPublishStaged(t *testing.T) {
	root := t.TempDir()
	s := Spec{Tool: Go, Version: "1.22.5"}
	dir := HostDir(root, s)

	staged := filepath.Join(t.TempDir(), "staged")
	if err := os.MkdirAll(filepath.Join(staged, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "bin", "go"), []byte("launcher"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PublishStaged(staged, dir); err != nil {
		t.Fatalf("PublishStaged: %v", err)
	}
	if _, err := os.Lstat(staged); !os.IsNotExist(err) {
		t.Errorf("staged dir must move into place: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(BinDir(dir), "go")); err != nil || string(data) != "launcher" {
		t.Errorf("published content missing: %v", err)
	}

	// A second publisher staging the same release finds it already published.
	staged2 := filepath.Join(t.TempDir(), "staged")
	if err := os.MkdirAll(staged2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PublishStaged(staged2, dir); !errors.Is(err, ErrAlreadyPublished) {
		t.Errorf("second publish err = %v, want ErrAlreadyPublished", err)
	}
	if _, err := os.Lstat(staged2); err != nil {
		t.Errorf("second staged dir must be left for the caller to remove: %v", err)
	}
	// Identical path guard.
	if err := PublishStaged(dir, dir); err == nil {
		t.Error("staged == release must be rejected")
	}
}
