package provision

// Fixture metadata tests for Node.js compatibility-line resolution
// (review finding F1): a short declaration resolves to the highest exact
// stable published release for the host platform and never produces a
// bare-name archive token. No network: responses come through the shared
// stub transport. Node.js, Git and gh are the only consented bootstrap
// supply families (#1222); language toolchains are refused by Acquire.

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func nodeMetadataBody() string {
	return `[
  {"version": "v26.13.0", "lts": false, "files": ["linux-x64", "osx-arm64-tar"]},
  {"version": "v22.14.0", "lts": "Jod", "files": ["linux-x64"]},
  {"version": "v22.13.1", "lts": "Jod", "files": []},
  {"version": "v22.12.0", "lts": "Jod", "files": ["osx-arm64-tar"]},
  {"version": "v22.0.0-rc.1", "lts": false, "files": ["linux-x64"]},
  {"version": "v24.4.0", "lts": false, "files": ["linux-x64"]}
]`
}

func TestResolveNodeMetadataCompatibilityLine(t *testing.T) {
	tr := &stubTransport{mode: "ok", body: nodeMetadataBody()}
	stubClient(t, tr)
	got, err := resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if got != "22.14.0" {
		t.Fatalf("Node line 22 resolved to %q, want highest stable 22.14.0 (rc skipped)", got)
	}
	got, err = resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22.14"}, "linux", "amd64")
	if err != nil || got != "22.14.0" {
		t.Fatalf("Node line 22.14 = %q, %v", got, err)
	}
	attempts := tr.attempts.Load()
	got, err = resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}, "linux", "amd64")
	if err != nil || got != "22.14.0" {
		t.Fatalf("Node exact request = %q, %v", got, err)
	}
	if tr.attempts.Load() != attempts {
		t.Fatal("an exact Node token must resolve without fetching metadata")
	}
	_, err = resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "23"}, "linux", "amd64")
	if err == nil || !strings.Contains(err.Error(), "23") || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("unmatched Node line error = %v", err)
	}
	_, err = resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "windows", "amd64")
	if err == nil || !strings.Contains(err.Error(), "windows/amd64") {
		t.Fatalf("unsupported Node platform error = %v", err)
	}
}

func TestOfficialSourceRefusesCompatibilityLine(t *testing.T) {
	// Defense in depth: even if a line reached the pinned source, no
	// bare-name archive can be constructed for Node.js.
	if _, err := officialSource(toolenv.Spec{Tool: toolenv.Node, Version: "22"}); err == nil || !strings.Contains(err.Error(), "exact published release token") {
		t.Errorf("officialSource(node 22) error = %v, want exact-token refusal", err)
	}
	src, err := officialSource(toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"})
	if err != nil {
		t.Fatal(err)
	}
	if got := src.artifactName("22.14.0", "linux", "amd64"); got != "node-v22.14.0-linux-x64.tar.gz" {
		t.Fatalf("Node artifact name = %q", got)
	}
	if got := src.artifactName("22", "linux", "amd64"); got != "" {
		t.Fatalf("bare line must produce no artifact name, got %q", got)
	}
}

// Language toolchains are no provisioned families: Acquire refuses them
// before any cache or network work, naming the host-only repair path.
func TestAcquireRefusesLanguageToolchains(t *testing.T) {
	layout := newToolsLayout(t)
	for _, spec := range []toolenv.Spec{
		{Tool: toolenv.Go, Version: "1.27.4"},
		{Tool: toolenv.JDK, Version: "21"},
		{Tool: toolenv.Python, Version: "3"},
		{Tool: toolenv.Pnpm, Version: "10.34.10"},
	} {
		_, err := Acquire(context.Background(), layout, spec)
		if err == nil || !strings.Contains(err.Error(), "host-only") || !strings.Contains(err.Error(), "toolchain_paths") {
			t.Errorf("Acquire(%+v) error = %v, want the host-only toolchain_paths refusal", spec, err)
		}
	}
}

func TestAcquireResolvesShortNodeLineThroughCacheOrMetadata(t *testing.T) {
	// The reuse path accepts a cached exact release on the same line with
	// no network; the metadata path stores the resolved exact token.
	layout := newToolsLayout(t)
	tr := &stubTransport{mode: "ok", body: nodeMetadataBody()}
	stubClient(t, tr)
	inst, err := Acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "22"})
	if err == nil || !strings.Contains(err.Error(), "not listed") {
		// The fixture metadata resolves 22.14.0, but the SHASUMS listing is
		// the same fixture document, so the acquire must fail at checksum
		// resolution instead of ever downloading or reusing something
		// unverified.
		t.Fatalf("Acquire(node 22) without a real release = %v", err)
	}
	_ = inst
	// Publish a valid exact release on the line manually; Acquire must
	// reuse it without any metadata request.
	root := layout.Path
	dir := toolenv.HostDir(root, toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"})
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.Node, Version: "22.14.0", OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	release := dir
	tr2 := &stubTransport{mode: "ok", body: nodeMetadataBody()}
	stubClient(t, tr2)
	inst, fresh, err := acquire(context.Background(), layout, toolenv.Spec{Tool: toolenv.Node, Version: "22"})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()
	if fresh {
		t.Fatal("a cached exact release on the compatibility line must be reused, not re-fetched")
	}
	if inst.Dir != release {
		t.Fatalf("reused dir %q, want %q", inst.Dir, release)
	}
	if tr2.attempts.Load() != 0 {
		t.Fatal("reuse of a compatible cached release must not fetch metadata")
	}
}

// Review round: the dist index lists the platform artifacts each release
// actually publishes. A newer release on the line that dropped the host
// platform must be skipped in favor of an older release that still
// publishes it; only the exact archive name in the release's files list
// counts.
func TestResolveNodeMetadataRequiresPublishedPlatformArtifact(t *testing.T) {
	tr := &stubTransport{mode: "ok", body: nodeMetadataBody()}
	stubClient(t, tr)
	got, err := resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	// v22.14.0 dropped darwin-arm64; the highest release on the line that
	// still publishes it is v22.12.0.
	if got != "22.12.0" {
		t.Fatalf("Node line 22 on darwin/arm64 resolved to %q, want 22.12.0 (only release still publishing darwin-arm64)", got)
	}
}

// nodejs.org's real dist index spells macOS as "osx" with a "-tar"
// suffix and Linux as a bare "<os>-<arch>" label. A listing style that
// instead spells the full archive name must still count as published.
func TestResolveNodeIndexDarwinArm64LabelAndFullNameTolerance(t *testing.T) {
	body := `[
  {"version": "v22.24.0", "lts": "Jod", "files": ["linux-x64", "osx-x64-tar"]},
  {"version": "v22.23.0", "lts": "Jod", "files": ["darwin-arm64.tar.gz"]}
]`
	tr := &stubTransport{mode: "ok", body: body}
	stubClient(t, tr)
	got, err := resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "darwin", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if got != "22.23.0" {
		t.Fatalf("full archive name tolerance = %q, %v, want 22.23.0", got, err)
	}
	got, err = resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "linux", "amd64")
	if err != nil || got != "22.24.0" {
		t.Fatalf("Node line 22 on linux/amd64 resolved to %q, %v, want 22.24.0", got, err)
	}
	body = `[
  {"version": "v22.24.0", "lts": "Jod", "files": ["linux-x64", "osx-arm64-tar"]}
]`
	tr = &stubTransport{mode: "ok", body: body}
	stubClient(t, tr)
	got, err = resolveNodeVersion(context.Background(), toolenv.Spec{Tool: toolenv.Node, Version: "22"}, "darwin", "arm64")
	if err != nil || got != "22.24.0" {
		t.Fatalf("Node 22 on darwin/arm64 = %q, %v, want 22.24.0 via official osx-arm64-tar label", got, err)
	}
}

// The caller's version constraints (engines.node comparators beside a
// compatibility line) filter both the best candidate and the fallback:
// a lower satisfying release is chosen, and when every release on the
// line is rejected resolution fails asking for an exact version instead
// of naming a release the caller must refuse.
func TestResolveNodeMetadataAppliesCallerVersionConstraints(t *testing.T) {
	tr := &stubTransport{mode: "ok", body: nodeMetadataBody()}
	stubClient(t, tr)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: "22"}

	ctx := WithVersionFilter(context.Background(), func(v string) bool {
		return satisfiesTestConstraint(v, ">=22.13.0")
	})
	got, err := resolveNodeVersion(ctx, spec, "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	// No release on the line publishes the platform and satisfies <
	if got != "22.14.0" {
		t.Fatalf("constrained line 22 resolved to %q, want 22.14.0", got)
	}

	// No linux-amd64 release on the line satisfies <22.14.0 (v22.13.1
	// publishes nothing, v22.12.0 dropped the platform): resolution must
	// fail naming the constraints instead of downloading a rejected
	// release.
	ctx = WithVersionFilter(context.Background(), func(v string) bool {
		return satisfiesTestConstraint(v, "<22.14.0")
	})
	_, err = resolveNodeVersion(ctx, spec, "linux", "amd64")
	if err == nil || !strings.Contains(err.Error(), "constraints") || !strings.Contains(err.Error(), "exact version") {
		t.Fatalf("all-rejected line error = %v, want constraint/exact-version wording", err)
	}
}

func satisfiesTestConstraint(version, constraint string) bool {
	op := ""
	c := constraint
	for _, cand := range []string{">=", "<=", ">", "<", "="} {
		if strings.HasPrefix(c, cand) {
			op = cand
			c = strings.TrimPrefix(c, cand)
			break
		}
	}
	cmp := comparePublishedVersions(version, c)
	switch op {
	case ">=":
		return cmp >= 0
	case "<":
		return cmp < 0
	}
	return false
}
