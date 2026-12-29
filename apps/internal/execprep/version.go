package execprep

// Host toolchain version probing and compatibility for managed Go and
// Node.js entries.

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// probeTimeout bounds the host toolchain version probe.
const probeTimeout = 10 * time.Second

// normalizeVersion normalizes a probed version for comparison: leading
// "go"/"v" markers are stripped, so "1.27.5", "go1.27.5" and
// "v22.14.0"/"22.14.0" compare by their version cores.
func normalizeVersion(tool toolenv.Tool, version string) string {
	v := strings.TrimSpace(version)
	if tool == toolenv.Go {
		v = strings.TrimPrefix(v, "go version go")
		v = strings.TrimPrefix(v, "go")
	}
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, " \t"); i >= 0 {
		v = v[:i]
	}
	return v
}

// parseStableVersion accepts exactly the stable three-part numeric form
// Go and Node.js print for releases. Pre-release or development markers do
// not parse and are never treated as a compatible default host release.
func parseStableVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, part := range parts {
		if part == "" {
			return out, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return out, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// DefaultCompatible reports whether a stable host release may be reused
// for the requested target version: same major version and not lower than
// the target, matching the approved default compatibility rule. A next
// major version or a pre-release is not assumed compatible.
func DefaultCompatible(host, target string) bool {
	h, ok := parseStableVersion(normalizeVersion(toolenv.Go, host))
	if !ok {
		return false
	}
	w, ok := parseStableVersion(normalizeVersion(toolenv.Node, target))
	if !ok {
		return false
	}
	if h[0] != w[0] {
		return false
	}
	for i := 0; i < 3; i++ {
		if h[i] != w[i] {
			return h[i] > w[i]
		}
	}
	return true
}

// ProbeVersion probes a host binary's reported version with a bounded
// timeout bound to the caller's context. An empty string means the probe
// failed: the host version could not be verified as compatible.
func ProbeVersion(ctx context.Context, path, bin string, tool toolenv.Tool) string {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	arg := "version"
	env := os.Environ()
	if bin == "node" {
		arg = "--version"
	} else {
		// The Go probe must never trigger an implicit toolchain download
		// from the caller's cwd, go env file or workspace.
		overrides := []string{"GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GO111MODULE=off"}
		env = append(overrideEnv(env, overrides), overrides...)
	}
	cmd := exec.CommandContext(pctx, path, arg)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return normalizeVersion(tool, strings.TrimSpace(string(out)))
}
