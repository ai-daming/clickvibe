package toolenv

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestToolFamilies(t *testing.T) {
	// Values are shared with checkenv Fact.Tool names and the reclaim
	// top-level directory names.
	want := map[Tool]string{
		Go:     "go",
		Node:   "node",
		JDK:    "jdk",
		Python: "python",
		Pnpm:   "pnpm",
	}
	for tool, name := range want {
		if string(tool) != name || !tool.Valid() {
			t.Errorf("tool %q: valid=%v, want name %q", tool, tool.Valid(), name)
		}
	}
	// npm ships inside the Node.js distribution and is not a tool family.
	for _, unsupported := range []Tool{"npm", "npx", "yarn", "rust", "", "Python"} {
		if unsupported.Valid() {
			t.Errorf("Tool(%q).Valid() = true, want false", unsupported)
		}
	}
}

func TestSpecValidRejectsUnsafeVersions(t *testing.T) {
	valid := []Spec{
		{Tool: Go, Version: "1.22.5"},
		{Tool: Node, Version: "v20.18.0"},
		{Tool: Go, Version: "1.22.5+auto"},
		{Tool: JDK, Version: "21"},
		{Tool: JDK, Version: "21.0.5+11"},
		{Tool: Python, Version: "3"},
		{Tool: Python, Version: "3.12.7"},
		{Tool: Pnpm, Version: "10.34.10"},
	}
	for _, s := range valid {
		if !s.Valid() {
			t.Errorf("%+v.Valid() = false, want true", s)
		}
	}
	badVersions := []string{
		"", "../etc", "a/b", "a\\b", "https://evil.example/go.tar.gz",
		"file:/tmp", "a b", "a:b", "-flag", ".", "..", "a..b", "x\x01y",
	}
	for _, tool := range []Tool{Go, Node, JDK, Python, Pnpm} {
		for _, v := range badVersions {
			if (Spec{Tool: tool, Version: v}).Valid() {
				t.Errorf("Spec{%s, %q}.Valid() = true, want false", tool, v)
			}
		}
	}
	if (Spec{Tool: "npm", Version: "10.0.0"}).Valid() {
		t.Error("npm is not a managed tool family; it ships with Node.js")
	}
	for _, tool := range []Tool{Git, GH} {
		if !(Spec{Tool: tool, Version: "1.2.3"}).Valid() {
			t.Errorf("managed client tool %q must be valid", tool)
		}
	}
}

func TestDirLayout(t *testing.T) {
	cases := []struct {
		spec         Spec
		goos, goarch string
		want         string
	}{
		{Spec{Tool: Node, Version: "20.18.0"}, "linux", "amd64", filepath.Join("toolchain", "node", "linux-amd64", "20.18.0")},
		{Spec{Tool: Go, Version: "1.27.4"}, "darwin", "arm64", filepath.Join("toolchain", "go", "darwin-arm64", "1.27.4")},
		{Spec{Tool: JDK, Version: "21.0.5+11"}, "linux", "amd64", filepath.Join("toolchain", "jdk", "linux-amd64", "21.0.5+11")},
		{Spec{Tool: Python, Version: "3.12.7"}, "darwin", "arm64", filepath.Join("toolchain", "python", "darwin-arm64", "3.12.7")},
		{Spec{Tool: Pnpm, Version: "10.34.10"}, "linux", "amd64", filepath.Join("toolchain", "pnpm", "linux-amd64", "10.34.10")},
	}
	for _, c := range cases {
		got := Dir("/cache/tools", c.spec, c.goos, c.goarch)
		if want := filepath.Join("/cache/tools", c.want); got != want {
			t.Errorf("Dir(%+v) = %s, want %s", c.spec, got, want)
		}
		if got, want := BinDir(got), filepath.Join("/cache/tools", c.want, "bin"); got != want {
			t.Errorf("BinDir(%+v) = %s, want %s", c.spec, got, want)
		}
	}
	s := Spec{Tool: Node, Version: "20.18.0"}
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

func TestSatisfies(t *testing.T) {
	cases := []struct {
		requested, published string
		want                 bool
	}{
		// Compatibility lines and exact releases.
		{"21", "21.0.5", true},
		{"21.0", "21.0.5", true},
		{"21.0.5", "21.0.5", true},
		{"3", "3.12.7", true},
		{"3.12", "3.12.7", true},
		{"10.34.10", "10.34.10", true},
		{"1.27", "1.27.4", true},
		{"v26.13.0", "26.13.0", true},
		{"26.13.0", "v26.13.0", true},
		// Build metadata is ignored; JDK releases commonly carry it.
		{"21", "21.0.5+11", true},
		{"21.0.5", "21.0.5+11", true},
		{"21.0.5+11", "21.0.5+12", true},
		// Mismatching, longer, non-numeric and pre-release versions never
		// satisfy a line or exact request.
		{"21", "121.0.0", false},
		{"21.1", "21.0.5", false},
		{"21.0.5", "21.0", false},
		{"21.0.5.1", "21.0.5", false},
		{"10.34.10", "10.34.100", false},
		{"10.34.10", "10.34.1", false},
		{"3", "3.13.0rc1", false},
		{"3.13.0rc1", "3.13.0", false},
		{"3.13.0-rc1", "3.13.0", false},
		{"21.", "21.0.5", false},
		{"21", "21..5", false},
		{"", "21.0.5", false},
		{"21", "", false},
		{"abc", "21.0.5", false},
	}
	for _, c := range cases {
		if got := Satisfies(c.requested, c.published); got != c.want {
			t.Errorf("Satisfies(%q, %q) = %v, want %v", c.requested, c.published, got, c.want)
		}
	}
}

// TestPublishedReleaseReusesCompatibleRequest pins the shared reuse
// composition: a release is stored and validated under its exact published
// version, while a compatibility-line request checks reuse with Satisfies.
func TestPublishedReleaseReusesCompatibleRequest(t *testing.T) {
	root := t.TempDir()
	exact := Spec{Tool: JDK, Version: "21.0.5+11"}
	dir := HostDir(root, exact)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Tool: JDK, Version: exact.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}
	if err := WriteManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	if !Satisfies("21", m.Version) {
		t.Fatalf("Satisfies(21, %s) = false, want true", m.Version)
	}
	if err := Validate(dir, Spec{Tool: m.Tool, Version: m.Version}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("Validate exact published release: %v", err)
	}
	// The requested compatibility line is not the published identity: it
	// must never be validated as the stored version.
	if err := Validate(dir, Spec{Tool: JDK, Version: "21"}, runtime.GOOS, runtime.GOARCH); !errors.Is(err, ErrMismatch) {
		t.Errorf("Validate compatibility line err = %v, want ErrMismatch", err)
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
