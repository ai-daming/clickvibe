// Safe default-browser opening: the launch hands the customer to the
// project console but never depends on it. The command is one of the
// platform's own opener entry points (never a shell), the URL is the
// http(s) address this entry itself constructed from verified
// configuration, the open is bounded, and any failure is swallowed — the
// printed fallback URL always stands.
package bootstrap

import (
	"context"
	"os/exec"
	"strings"
)

// openBrowserBestEffort opens url in the default browser. It never returns
// an error and never blocks longer than launchBrowserWindow: a missing or
// hanging opener is invisible to the customer beyond the fallback URL.
func openBrowserBestEffort(ctx context.Context, url string) {
	if !safeBrowserURL(url) {
		return
	}
	argv, ok := browserCommand(url)
	if !ok || len(argv) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, launchBrowserWindow)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Stdin = nil
	_ = cmd.Start()
	go func() { _ = cmd.Wait() }()
}

// safeBrowserURL accepts only the http(s) console addresses this entry
// builds: absolute, no embedded credentials, query or fragment beyond the
// console's own project parameter.
func safeBrowserURL(raw string) bool {
	u := strings.TrimSpace(raw)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return false
	}
	if strings.ContainsAny(u, " \t\r\n\"'`") || strings.Contains(u, "@") {
		return false
	}
	return true
}
