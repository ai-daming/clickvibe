package toolenv

// Live verification of the managed npm payload recognition against the
// real published package layouts (Issue #1023). Skipped unless
// CV_PAYLOAD_LIVE=1: it downloads the three pinned official packages from
// registry.npmjs.org with the host's npm into an isolated prefix (isolated
// HOME and cache), records the actual hoisted dependency footprint, writes
// the initializer's completion record with the pin values and requires
// ModelCLIPayloadDir to grant exactly that tree — including the platform
// binaries Codex and Claude install as sibling packages and the dozens of
// transitive packages Pi hoists. No product code runs; this is the
// evidence that the whole-node_modules grant matches reality.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func TestLiveModelCLIPayloadRealLayout(t *testing.T) {
	if os.Getenv("CV_PAYLOAD_LIVE") != "1" {
		t.Skip("live npm layout verification needs CV_PAYLOAD_LIVE=1 (network)")
	}
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Fatalf("host npm: %v", err)
	}
	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	for cli, pin := range ModelCLIPins {
		t.Run(cli, func(t *testing.T) {
			prefix := filepath.Join(base, "prefix-"+cli)
			ctx, cancel := contextWithTimeout(5 * time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, npm, "install", "-g", "--prefix", prefix,
				"--no-save", "--no-audit", "--no-fund",
				"--registry=https://registry.npmjs.org/", "--strict-ssl=true",
				pin.PackageSpec())
			cmd.Env = append(os.Environ(), "HOME="+home)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("npm install %s: %v\n%s", pin.PackageSpec(), err, out)
			}
			if err := WriteModelCLIMarker(prefix, ModelCLIMarker{
				Tool: "model-cli", Name: cli, Package: pin.Package, Version: pin.Version, Integrity: pin.Integrity,
			}); err != nil {
				t.Fatal(err)
			}
			// The real npm launcher shim layout, as the initializer
			// publishes it.
			shim := filepath.Join(ModelCLIPrefixBinDir(prefix, "linux"), cli)
			got := ModelCLIPayloadDir(cli, shim)
			want := ModelCLINodeModulesDir(prefix, "linux")
			if got != want {
				t.Fatalf("payload grant = %q, want the real node_modules %q", got, want)
			}
			entries, err := os.ReadDir(want)
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Logf("real footprint of %s (%d top-level node_modules entries): %s",
				pin.PackageSpec(), len(entries), strings.Join(names, " "))
		})
	}
}
