package provision

// Metadata parsing tests for compatibility-line resolution. The official
// HTTP response bodies are deterministic fixtures served through the
// existing newHTTPClient seam; no network is used.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func jdkMetadataBody() string {
	return `[
  {
    "release_name": "jdk-21.0.13.1+2",
    "version_data": {"openjdk_version": "21.0.13.1+2-LTS", "major": 21},
    "binaries": [{
      "architecture": "x64", "image_type": "jdk", "os": "linux",
      "package": {
        "name": "OpenJDK21U-jdk_x64_linux_hotspot_21.0.13.1_2.tar.gz",
        "link": "https://github.com/adoptium/temurin21-binaries/releases/download/jdk-21.0.13.1%2B2/OpenJDK21U-jdk_x64_linux_hotspot_21.0.13.1_2.tar.gz",
        "checksum": "` + strings.Repeat("a", 64) + `"
      }
    }]
  },
  {
    "release_name": "jdk-21.0.5+11",
    "version_data": {"openjdk_version": "21.0.5+11-LTS", "major": 21},
    "binaries": [{
      "architecture": "x64", "image_type": "jdk", "os": "linux",
      "package": {
        "name": "OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz",
        "link": "https://github.com/adoptium/temurin21-binaries/releases/download/jdk-21.0.5%2B11/OpenJDK21U-jdk_x64_linux_hotspot_21.0.5_11.tar.gz",
        "checksum": "` + strings.Repeat("b", 64) + `"
      }
    }]
  }
]`
}

func TestResolveJDKMetadataCompatibilityAndExact(t *testing.T) {
	tr := &stubTransport{mode: "ok", body: jdkMetadataBody()}
	stubClient(t, tr)
	got, err := resolveJDKVersion(context.Background(), toolenv.Spec{Tool: toolenv.JDK, Version: "21"}, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if got != "21.0.13.1+2" {
		t.Fatalf("JDK line 21 resolved to %q, want highest 21.0.13.1+2", got)
	}
	got, err = resolveJDKVersion(context.Background(), toolenv.Spec{Tool: toolenv.JDK, Version: "21.0.5+11"}, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if got != "21.0.5+11" {
		t.Fatalf("JDK exact request resolved to %q, want 21.0.5+11", got)
	}
	// A request with no matching published release names the tool, host
	// platform, request and a recovery condition.
	_, err = resolveJDKVersion(context.Background(), toolenv.Spec{Tool: toolenv.JDK, Version: "21.9"}, "linux", "amd64")
	if err == nil {
		t.Fatal("unmatched JDK request must fail")
	}
	for _, want := range []string{"jdk", "21.9", "linux/amd64", "21", "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unmatched JDK error %q does not name %q", err, want)
		}
	}
	// Unsupported platforms refuse before any network request.
	attempts := tr.attempts.Load()
	_, err = resolveJDKVersion(context.Background(), toolenv.Spec{Tool: toolenv.JDK, Version: "21"}, "windows", "amd64")
	if err == nil || !strings.Contains(err.Error(), "windows/amd64") || !strings.Contains(err.Error(), "Eclipse Temurin") {
		t.Fatalf("unsupported JDK platform error = %v", err)
	}
	if tr.attempts.Load() != attempts {
		t.Fatal("unsupported platform must not fetch metadata")
	}
}

func TestResolvePythonMetadataCompatibilityAndExact(t *testing.T) {
	body := `{
  "tag_name": "20261215",
  "assets": [
    {"name": "cpython-3.11.18+20261215-x86_64-unknown-linux-gnu-install_only.tar.gz"},
    {"name": "cpython-3.12.16+20261215-x86_64-unknown-linux-gnu-install_only.tar.gz"},
    {"name": "cpython-3.13.0rc1+20261215-x86_64-unknown-linux-gnu-install_only.tar.gz"},
    {"name": "cpython-3.12.16+20261215-aarch64-unknown-linux-gnu-install_only.tar.gz"},
    {"name": "cpython-3.12.16+20261215-x86_64-unknown-linux-gnu-install_only_stripped.tar.gz"}
  ]
}`
	tr := &stubTransport{mode: "ok", body: body}
	stubClient(t, tr)
	got, err := resolvePythonVersion(context.Background(), toolenv.Spec{Tool: toolenv.Python, Version: "3"}, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if got != "3.12.16+20261215" {
		t.Fatalf("Python line 3 resolved to %q, want stable 3.12.16+20261215 (pre-release skipped)", got)
	}
	got, err = resolvePythonVersion(context.Background(), toolenv.Spec{Tool: toolenv.Python, Version: "3.11"}, "linux", "amd64")
	if err != nil || got != "3.11.18+20261215" {
		t.Fatalf("Python line 3.11 resolved to %q, err %v", got, err)
	}
	got, err = resolvePythonVersion(context.Background(), toolenv.Spec{Tool: toolenv.Python, Version: "3.12.16"}, "linux", "amd64")
	if err != nil || got != "3.12.16+20261215" {
		t.Fatalf("Python exact 3.12.16 resolved to %q, err %v", got, err)
	}
	// Only a pre-release asset exists for 3.13 in this metadata: never
	// satisfied, explicit failure naming the request and platform.
	_, err = resolvePythonVersion(context.Background(), toolenv.Spec{Tool: toolenv.Python, Version: "3.13"}, "linux", "amd64")
	if err == nil {
		t.Fatal("pre-release-only Python line must not resolve")
	}
	for _, want := range []string{"python", "3.13", "linux/amd64", "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unmatched Python error %q does not name %q", err, want)
		}
	}
	attempts := tr.attempts.Load()
	_, err = resolvePythonVersion(context.Background(), toolenv.Spec{Tool: toolenv.Python, Version: "3"}, "windows", "amd64")
	if err == nil || !strings.Contains(err.Error(), "windows/amd64") || !strings.Contains(err.Error(), "python-build-standalone") {
		t.Fatalf("unsupported Python platform error = %v", err)
	}
	if tr.attempts.Load() != attempts {
		t.Fatal("unsupported platform must not fetch metadata")
	}
}

func TestFindCompatibleReleaseChoosesDeterministically(t *testing.T) {
	layout := newToolsLayout(t)
	parent := filepath.Join(layout.Path, "toolchain", "jdk", "linux-amd64")
	if err := verifyRealDirPath(layout.Path, parent); err != nil {
		t.Fatal(err)
	}
	write := func(version, manifestVersion string) {
		t.Helper()
		dir := toolenv.Dir(layout.Path, toolenv.Spec{Tool: toolenv.JDK, Version: version}, "linux", "amd64")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.JDK, Version: manifestVersion, OS: "linux", Arch: "amd64"}); err != nil {
			t.Fatal(err)
		}
	}
	write("21.0.13.1+2", "21.0.13.1+2")
	write("21.0.5+11", "21.0.5+11")
	// A directory whose manifest does not match its name is never reused.
	write("21.0.9+1", "9.9.9")

	got, ok, err := findCompatibleRelease(context.Background(), parent, toolenv.Spec{Tool: toolenv.JDK, Version: "21"}, "linux", "amd64")
	if err != nil || !ok || got != "21.0.13.1+2" {
		t.Fatalf("line 21 chose %q ok=%v err=%v, want 21.0.13.1+2", got, ok, err)
	}
	// Exact spelling wins when several builds satisfy the request.
	got, ok, err = findCompatibleRelease(context.Background(), parent, toolenv.Spec{Tool: toolenv.JDK, Version: "21.0.5+11"}, "linux", "amd64")
	if err != nil || !ok || got != "21.0.5+11" {
		t.Fatalf("exact 21.0.5+11 chose %q ok=%v err=%v", got, ok, err)
	}
	// A different platform has no candidate.
	_, ok, err = findCompatibleRelease(context.Background(), parent, toolenv.Spec{Tool: toolenv.JDK, Version: "21"}, "darwin", "arm64")
	if err != nil || ok {
		t.Fatalf("wrong host platform must not reuse: ok=%v err=%v", ok, err)
	}
}

// A caller version filter must constrain cache reuse: a published release
// violating the declared constraints is skipped in favor of a lower
// satisfying release (minimal reuse without running a violating version),
// and when no cached release satisfies, nothing is reused so Acquire
// falls through to resolution.
func TestFindCompatibleReleaseAppliesCallerVersionFilter(t *testing.T) {
	layout := newToolsLayout(t)
	parent := filepath.Join(layout.Path, "toolchain", "node", "linux-amd64")
	if err := verifyRealDirPath(layout.Path, parent); err != nil {
		t.Fatal(err)
	}
	write := func(version string) {
		t.Helper()
		dir := toolenv.Dir(layout.Path, toolenv.Spec{Tool: toolenv.Node, Version: version}, "linux", "amd64")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.Node, Version: version, OS: "linux", Arch: "amd64"}); err != nil {
			t.Fatal(err)
		}
	}
	write("22.24.0")
	write("22.14.0")
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "22"}

	ctx := WithVersionFilter(context.Background(), func(v string) bool {
		// engines.node "<22.15.0": the highest cached 22.24.0 violates it.
		return strings.Compare(v, "22.15.0") < 0
	})
	got, ok, err := findCompatibleRelease(ctx, parent, spec, "linux", "amd64")
	if err != nil || !ok || got != "22.14.0" {
		t.Fatalf("filtered reuse chose %q ok=%v err=%v, want 22.14.0", got, ok, err)
	}

	ctx = WithVersionFilter(context.Background(), func(v string) bool {
		return strings.Compare(v, "22.30.0") >= 0
	})
	got, ok, err = findCompatibleRelease(ctx, parent, spec, "linux", "amd64")
	if err != nil || ok {
		t.Fatalf("no cached release satisfies the filter: chose %q ok=%v err=%v", got, ok, err)
	}
}
