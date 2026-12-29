//go:build darwin

package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
)

// Issue #1023 follow-up: pin what the macOS default-deny boundary grants
// for the entry's exact managed CLI and Node paths. A managed selection's
// release directory becomes a recursive read subpath, so the npm-prefix
// model CLI payload and the provisioned Node release load and exec inside
// the sandbox. An npm model CLI wired as a host entry file instead would
// get only its launcher shim granted: the first read of the package payload
// under <Root>/managed/model-cli/<name> fails with operation not permitted.
// The confinement stays unchanged either way — no PATH directory is ever
// granted, nothing becomes writable.
func TestSandbox1023ManagedToolPayloadsAreReadable(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "projects", "demo")
	nodeRelease := filepath.Join(root, "tools", "node-v26.13.0-darwin-arm64")
	cliPayload := filepath.Join(root, "managed", "model-cli", "pi")
	shim := filepath.Join(cliPayload, "bin", "pi")
	for _, d := range []string{work, nodeRelease, cliPayload, filepath.Dir(shim)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(shim, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	grants := toolReadGrants(withToolReadGrants(t.Context(), []execprep.Selection{
		{Tool: "node", Release: nodeRelease, Entry: filepath.Join(nodeRelease, "bin", "node")},
		{Tool: "model-cli", Release: cliPayload, Entry: shim},
	}))

	params, profile := sandboxProfileHomeParams("", work, []string{work}, grants, nil)
	if !strings.Contains(profile, `(allow default) (deny file-read*)`) {
		t.Fatalf("profile is not default-deny for reads: %q", profile)
	}
	joined := strings.Join(params, "\n")
	for _, want := range []string{nodeRelease, cliPayload} {
		if !strings.Contains(joined, want) {
			t.Fatalf("#1023 managed payload %s is not a read grant: params %v", want, params)
		}
	}
	for _, p := range params {
		if strings.HasPrefix(p, "W") && strings.Contains(p, "managed") {
			t.Fatalf("managed payload leaked into the writable set: %s", p)
		}
	}

	// The failure mode an entry-file-only npm wiring would produce: the
	// payload directory is absent from the grants, so node reading the CLI
	// package fails under default-deny. Documented so the tool-preparation
	// wave keeps publishing the payload as the selection's Release.
	entryOnly := []string{shim}
	_, profileEntryOnly := sandboxProfileHomeParams("", work, []string{work}, entryOnly, nil)
	if strings.Contains(profileEntryOnly, cliPayload) {
		t.Fatalf("entry-file-only wiring unexpectedly grants the payload: %q", profileEntryOnly)
	}
}
