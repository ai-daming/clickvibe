package team

import (
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// The managed layouts Issue #1023's preparation produces on one install
// root, exactly as the entry's tool hooks report them:
//
//	<Root>/tools/node-v26.13.0...          #1019 provisioned Node release
//	<Root>/managed/model-cli/pi            #1023 npm-prefix model CLI payload
//	<Root>/managed/gh/v2.108.0/bin         #1023 verified gh release bin dir
//
// On macOS the sandbox denies every read by default, so each of these
// payloads must arrive at the boundary as an explicit read grant derived
// from the execprep Selection, and nothing else — never a PATH directory.
func TestToolReadGrants1023ManagedLayoutsStayConfined(t *testing.T) {
	root := t.TempDir()
	nodeRelease := root + "/tools/node-v26.13.0-darwin-arm64"
	cliPayload := root + "/managed/model-cli/pi"
	ghBin := root + "/managed/gh/v2.108.0/bin"
	ambientPathDir := "/opt/homebrew/bin" // never granted for any of them

	grants := func(sels []execprep.Selection) []string {
		return toolReadGrants(withToolReadGrants(t.Context(), sels))
	}

	// Managed selections contribute exactly their release directories.
	got := grants([]execprep.Selection{
		{Tool: toolenv.Node, Source: execprep.SourceManaged, Version: "26.13.0", Release: nodeRelease, Entry: nodeRelease + "/bin/node"},
		{Tool: "model-cli", Source: execprep.SourceManaged, Version: "1.12.0", Release: cliPayload, Entry: cliPayload + "/bin/pi"},
		{Tool: "hosting-tool", Source: execprep.SourceManaged, Version: "2.108.0", Release: ghBin, Entry: ghBin + "/gh"},
	})
	want := []string{nodeRelease, cliPayload, ghBin}
	if !slices.Equal(got, want) {
		t.Fatalf("toolReadGrants = %v, want exactly the three #1023 managed payload dirs %v", got, want)
	}
	if slices.Contains(got, ambientPathDir) {
		t.Fatalf("ambient PATH directory leaked into the read grants: %v", got)
	}

	// A selection resolved from the ambient PATH without a managed release
	// contributes only its exact entry file — the bare minimum that lets
	// the entry itself exec under default-deny. This is the confinement
	// rule the boundary relies on; no PATH directory is ever derived.
	host := root + "/host-model-cli/bin/pi"
	got = grants([]execprep.Selection{
		{Tool: "model-cli", Source: execprep.SourceHost, Entry: host},
	})
	if !slices.Equal(got, []string{host}) {
		t.Fatalf("host selection grants = %v, want only the entry file %s", got, host)
	}
	if slices.Contains(got, root+"/host-model-cli/bin") {
		t.Fatalf("host PATH directory leaked into the read grants: %v", got)
	}
}
