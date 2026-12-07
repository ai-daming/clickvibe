package runner

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

//go:embed pi_inference.mjs
var piInferenceLauncher string

// The bundled CLI and unbundled CLI share the same implementation, but only
// the latter exposes the provider fetch boundary to this launcher.
func piRuntime(path string, args []string) (string, []string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, fmt.Errorf("resolve Pi executable: %w", err)
	}
	bundle := filepath.Dir(resolved)
	dist := filepath.Dir(bundle)
	var pkg struct {
		Name    string
		Version string
	}
	manifest, err := os.ReadFile(filepath.Join(filepath.Dir(dist), "package.json"))
	if filepath.Base(resolved) != "cli.js" || filepath.Base(bundle) != "bundle" ||
		err != nil || json.Unmarshal(manifest, &pkg) != nil ||
		pkg.Name != "@earendil-works/pi-coding-agent" || pkg.Version != "1.7.0" {
		return "", nil, fmt.Errorf("Pi inference retry requires the Pi 1.7.0 Node package and its bundled pi executable")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return "", nil, fmt.Errorf("find Node for Pi inference retry: %w", err)
	}
	return node, append([]string{"--input-type=module", "--eval", piInferenceLauncher, "--", dist}, args...), nil
}
