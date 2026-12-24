package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The launch path records the launcher's own platform at launch time
// (#824): planNativeCapture runs in the process that is about to exec the
// CLI, so its GOOS/GOARCH are the only directly known fact about where the
// CLI actually ran.
func TestPlanNativeCaptureRecordsLaunchPlatform(t *testing.T) {
	t.Parallel()
	plan := planNativeCapture([]string{"pi", "-p", "hi"}, t.TempDir())
	if plan.HostOS != runtime.GOOS || plan.HostArch != runtime.GOARCH {
		t.Fatalf("launch platform = %s/%s, want the launching process's own %s/%s",
			plan.HostOS, plan.HostArch, runtime.GOOS, runtime.GOARCH)
	}
}

func spoolEvidenceBytes(t *testing.T, sp string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(sp, filepath.FromSlash(nativeEvidenceName)))
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	return raw
}

// The archived evidence carries the launch-time platform as its own JSON
// fields, beside the CLI's version and session identity, and carries the
// values recorded at launch — never the reading machine's.
func TestNativeEvidenceArchivesLaunchPlatform(t *testing.T) {
	t.Parallel()
	plan := planNativeCapture([]string{"pi", "-p", "hi"}, t.TempDir())
	plan.HostOS, plan.HostArch = "linux", "amd64" // recorded at launch on the launcher
	sp := t.TempDir()
	ev, err := spoolNativeCapture(sp, plan, []byte("raw stdout line\n"))
	if err != nil && !strings.Contains(err.Error(), nativeGapExpectedMissing) {
		t.Fatalf("spoolNativeCapture: %v", err)
	}
	if ev.LaunchHostOS != "linux" || ev.LaunchHostArch != "amd64" {
		t.Fatalf("evidence launch platform = %q/%q, want linux/amd64", ev.LaunchHostOS, ev.LaunchHostArch)
	}
	var doc map[string]any
	if err := json.Unmarshal(spoolEvidenceBytes(t, sp), &doc); err != nil {
		t.Fatalf("decode evidence: %v", err)
	}
	if doc["launch_host_os"] != "linux" || doc["launch_host_arch"] != "amd64" {
		t.Fatalf("archived evidence launch platform = %v/%v, want linux/amd64",
			doc["launch_host_os"], doc["launch_host_arch"])
	}
	// The platform fact is the archive's own launch record, a separate key
	// from the CLI's self-reported version and session identity.
	if _, ok := doc["cli"]; !ok || doc["cli"] != "pi" {
		t.Fatalf("evidence must keep its own cli record alongside the platform: %v", doc)
	}
}

// A remote payload or CLI self-description can never set the launch
// platform: only the launch-time plan value lands there.
func TestNativeEvidenceLaunchPlatformNotFromPayload(t *testing.T) {
	t.Parallel()
	plan := nativeCapturePlan{
		CLI:      nativeCLIPi,
		HostOS:   "linux",
		HostArch: "amd64",
		Launch:   LaunchIdent{Session: "s", Launch: 1},
	}
	ev := buildNativeEvidence(plan, nil, []byte(`{"type":"event","os":"darwin","model":"m"}`), nil)
	if ev.LaunchHostOS != "linux" || ev.LaunchHostArch != "amd64" {
		t.Fatalf("launch platform = %q/%q, want the launch record linux/amd64",
			ev.LaunchHostOS, ev.LaunchHostArch)
	}
}

// The recovery path builds its plan without host facts: a salvaged spool
// stays without a launch platform instead of recording the recovering
// machine's — an unknown stays unknown.
func TestNativeEvidenceRecoveryLeavesLaunchPlatformAbsent(t *testing.T) {
	t.Parallel()
	plan := nativeCapturePlan{
		CLI:         nativeCLIPi,
		StateDir:    t.TempDir(),
		Roots:       nativeJournalRoots(nativeCLIPi),
		Persistence: true,
		Launch:      LaunchIdent{Session: "s", Launch: 1},
	}
	sp := t.TempDir()
	_, err := spoolNativeCapture(sp, plan, nil)
	if err != nil && !strings.Contains(err.Error(), nativeGapExpectedMissing) {
		t.Fatalf("spoolNativeCapture: %v", err)
	}
	raw := spoolEvidenceBytes(t, sp)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode evidence: %v", err)
	}
	for _, key := range []string{"launch_host_os", "launch_host_arch"} {
		if _, ok := doc[key]; ok {
			t.Fatalf("recovery-salvaged evidence must not carry %s; got %s", key, raw)
		}
	}
}

// Legacy archives without the new fields decode cleanly and keep the
// platform unknown; re-marshalling does not invent a value.
func TestNativeEvidenceLegacyArchiveKeepsPlatformUnknown(t *testing.T) {
	t.Parallel()
	legacy := `{"cli":"pi","cli_version":"1.2.3","native_session_id":"sess-old"}`
	var ev nativeEvidence
	if err := json.Unmarshal([]byte(legacy), &ev); err != nil {
		t.Fatalf("decode legacy evidence: %v", err)
	}
	if ev.LaunchHostOS != "" || ev.LaunchHostArch != "" {
		t.Fatalf("legacy evidence platform = %q/%q, want empty (unknown)",
			ev.LaunchHostOS, ev.LaunchHostArch)
	}
	out, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(out), "launch_host") {
		t.Fatalf("legacy evidence re-marshal must not invent a platform: %s", out)
	}
}
