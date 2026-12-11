package runner

import (
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

//go:embed pi_inference.mjs
var piInferenceLauncher string

// piFallbackPlan carries the Worker's optional backup route into the managed
// launcher: the provider-qualified primary reference, the provider-qualified
// backup model, and the daemon-owned cooldown file shared with detached Pi
// processes. An empty plan keeps the legacy single-model behavior.
type piFallbackPlan struct {
	primary  string
	fallback string
	cooldown string
	ttl      time.Duration
}

// The bundled CLI and unbundled CLI share the same implementation, but only
// the latter exposes the provider fetch boundary to this launcher.
func piRuntime(path string, args []string, fallback piFallbackPlan) (string, []string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, errors.New("Pi executable layout could not be resolved")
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
		return "", nil, errors.New("managed retries require the Pi 1.7.0 Node package and its bundled pi executable")
	}
	for _, module := range []string{"main.js", "cli/setup.js", "core/agent-session.js", "core/model-runtime.js", "core/settings-manager.js", "core/virtual-models.js"} {
		if info, err := os.Stat(filepath.Join(dist, module)); err != nil || !info.Mode().IsRegular() {
			return "", nil, errors.New("Pi 1.7.0 runtime modules are unavailable")
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return "", nil, errors.New("Node executable is unavailable for managed retries")
	}
	if fallback.fallback != "" {
		// Without a concrete primary there is no route to arm; the launcher
		// keeps the untouched single-model behavior.
		if fallback.primary == "" {
			fallback = piFallbackPlan{}
		} else {
			args = append(args, "--cv-fallback="+fallback.fallback)
			if fallback.cooldown != "" {
				args = append(args, "--cv-cooldown="+fallback.cooldown, "--cv-cooldown-ttl="+strconv.FormatInt(fallback.ttl.Milliseconds(), 10))
			}
		}
	}
	return node, append([]string{"--input-type=module", "--eval", piInferenceLauncher, "--", dist}, args...), nil
}
