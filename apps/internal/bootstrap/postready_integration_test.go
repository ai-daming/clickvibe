// Integrated default-entry verification for Issue #1028: the shipped
// EntryAuthorization + EntryPostReady compositions run through Flow.Run
// against a real local Git repository, the real importEntry preview and
// registration, and launchEntry starting the prebuilt-service stand-in
// from the test binary. It covers the fresh first import, re-entry that
// recognizes the imported project and running instance without a second
// confirmation or a second start, and re-entry after a clean stop that
// restarts the same configuration. The same default-command wiring is
// exercised at the command boundary in cmd/clickvibe-init tests.
package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

func integrationHooks(t *testing.T) Hooks {
	t.Helper()
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on PATH in this environment")
	}
	gitDir := filepath.Dir(exe)
	hooks := Hooks{}
	for _, comp := range OrderedComponents {
		comp := comp
		hooks[comp] = Hook{Check: func(context.Context, Request) CheckResult {
			r := CheckResult{Status: StatusReady, Detail: string(comp)}
			if comp == CompGit {
				r.Resolved = gitDir
			}
			return r
		}}
	}
	return hooks
}

func runDefaultEntry(t *testing.T, root, input string) (*Flow, []CheckResult, string) {
	t.Helper()
	var out bytes.Buffer
	f := &Flow{
		Term:      NewTerminal(strings.NewReader(input), &out),
		Hooks:     integrationHooks(t),
		Auth:      EntryAuthorization(),
		PostReady: EntryPostReady(),
		CWD:       root,
	}
	results, err := f.Run(context.Background())
	if err != nil {
		t.Fatalf("default entry run: %v\n%s", err, out.String())
	}
	return f, results, out.String()
}

func TestDefaultEntryImportsLaunchesAndRecovers(t *testing.T) {
	shortenLaunchWaits(t)
	h := newLaunchTestHarness(t, "server-ok")
	h.install("clickvibe-server")
	stopHelpers(t, h)
	h.writeServerConfig()
	repo := localRepo(t)
	project := filepath.Base(repo)
	countFile := filepath.Join(h.root, "server.count")
	h.helperEnv(t, map[string]string{
		"CV_HELPER_COUNT":   countFile,
		"CV_HELPER_PROJECT": project,
	})
	choices := Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal}
	if err := SaveChoices(h.root, choices); err != nil {
		t.Fatal(err)
	}

	// Fresh first import: verified repository, preview, explicit adoption,
	// registration and launch of the selected Server.
	f, results, out := runDefaultEntry(t, h.root, "\n\n"+repo+"\n\n\ny\n")
	if got := Summarize(results); got != RecoveryReady {
		t.Fatalf("components = %s\n%s", got, out)
	}
	if got := SummarizeAuth(f.AuthResults); got != RecoveryReady {
		t.Fatalf("authorization = %s: %+v\n%s", got, f.AuthResults, out)
	}
	if got := SummarizePostReady(f.PostReadyResults); got != RecoveryReady {
		t.Fatalf("post-ready = %s: %+v\n%s", got, f.PostReadyResults, out)
	}
	for _, want := range []string{
		"First repository import preview", "target branch:", "history scope:", "approval rules:",
		"project: " + project, "console: " + h.serverURL(), "not unattended",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("default output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Start the selected services") {
		t.Fatalf("manual startup command printed after launch:\n%s", out)
	}
	if len(f.PostReadyResults) != 2 ||
		f.PostReadyResults[0].Status != StatusReady || f.PostReadyResults[0].Project != project ||
		f.PostReadyResults[1].Status != StatusReady || f.PostReadyResults[1].ConsoleURL == "" {
		t.Fatalf("PostReadyResults = %+v", f.PostReadyResults)
	}
	cfg, err := servercfg.Load(filepath.Join(h.root, "server.json"))
	if err != nil {
		t.Fatalf("registered server.json does not validate: %v", err)
	}
	if len(cfg.Projects) != 1 || cfg.Projects[0].Name != project || cfg.Projects[0].Path != repo || cfg.Projects[0].Base == "" {
		t.Fatalf("registered project = %+v", cfg.Projects)
	}
	if ok, err := probeHealthz(context.Background(), h.serverURL()); !ok || err != nil {
		t.Fatalf("launched Server not reachable: ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(countFile); err != nil {
		t.Fatalf("launched Server never recorded a real start: %v", err)
	}
	serverBefore, err := os.ReadFile(filepath.Join(h.root, "server.json"))
	if err != nil {
		t.Fatal(err)
	}

	// Re-entry with the running instance: recognizes the imported project
	// and running Server without a second confirmation or a second start.
	if err := os.Remove(countFile); err != nil {
		t.Fatal(err)
	}
	f2, _, out2 := runDefaultEntry(t, h.root, "\n\n\n")
	if got := SummarizePostReady(f2.PostReadyResults); got != RecoveryReady {
		t.Fatalf("re-entry post-ready = %s: %+v\n%s", got, f2.PostReadyResults, out2)
	}
	if !strings.Contains(out2, "already configured as project "+project) {
		t.Fatalf("re-entry did not recognize the existing project:\n%s", out2)
	}
	if strings.Contains(out2, "First repository import preview") || strings.Contains(out2, "Adopt this project") {
		t.Fatalf("re-entry asked for a second import confirmation:\n%s", out2)
	}
	if _, err := os.Stat(countFile); !os.IsNotExist(err) {
		t.Fatalf("re-entry started a second Server instance (err=%v):\n%s", err, out2)
	}
	serverAfter, err := os.ReadFile(filepath.Join(h.root, "server.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(serverBefore, serverAfter) {
		t.Fatalf("re-entry rewrote server.json:\nbefore:\n%s\nafter:\n%s", serverBefore, serverAfter)
	}

	// Clean stop (as after a machine restart): the same configuration
	// restarts the service without re-importing or asking again.
	if err := os.WriteFile(filepath.Join(h.root, "helper.done"), []byte("stop"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		reachable, probeErr := probeHealthz(context.Background(), h.serverURL())
		if !reachable && probeErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stand-in Server did not stop: reachable=%v err=%v", reachable, probeErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := os.Remove(filepath.Join(h.root, "helper.done")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	f3, _, out3 := runDefaultEntry(t, h.root, "\n\n\n")
	if got := SummarizePostReady(f3.PostReadyResults); got != RecoveryReady {
		t.Fatalf("restart post-ready = %s: %+v\n%s", got, f3.PostReadyResults, out3)
	}
	if _, err := os.Stat(countFile); err != nil {
		t.Fatalf("restart did not start the selected Server again: %v\n%s", err, out3)
	}
	if ok, err := probeHealthz(context.Background(), h.serverURL()); !ok || err != nil {
		t.Fatalf("restarted Server not reachable: ok=%v err=%v\n%s", ok, err, out3)
	}
	serverRestarted, err := os.ReadFile(filepath.Join(h.root, "server.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(serverBefore, serverRestarted) {
		t.Fatalf("restart changed server.json:\nbefore:\n%s\nafter:\n%s", serverBefore, serverRestarted)
	}
	_ = json.Valid(serverRestarted)
}
