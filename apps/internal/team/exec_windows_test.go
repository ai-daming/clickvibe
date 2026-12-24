//go:build windows

package team

// Windows-specific adaptation tests for #858 stage 1: environment names are
// case-insensitive on Windows, so the credential filters and the shared
// scrub must compare normalized (upper-case) names while the values travel
// unchanged; newCommand must keep its Dir/Env/WaitDelay contract over
// winproc.CommandContext; and the sandbox must still fail explicitly rather
// than silently dropping isolation.

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// Windows treats environment names case-insensitively: a lower-case or
// mixed-case credential variable must be filtered exactly like its
// upper-case spelling, and the ordinary build controls must stay.
func TestCheckCredentialEnvWindowsCaseInsensitive(t *testing.T) {
	removed := []string{
		"cv_pipeline_token", "ClickVibe_Admin_Password",
		"git_askpass", "GIT_ssh_COMMAND", "Git_Config_Value_0",
		"feishu_app_secret", "github_actions", "GITHUB_run_number",
	}
	kept := []string{
		"git_config_nosystem", "GIT_terminal_prompt", "Git_Editor", "git_pager",
	}
	for _, k := range removed {
		if !checkCredentialEnv(k) {
			t.Errorf("checkCredentialEnv(%q) = false, want removed on Windows", k)
		}
	}
	for _, k := range kept {
		if checkCredentialEnv(k) {
			t.Errorf("checkCredentialEnv(%q) = true, want kept on Windows", k)
		}
	}
}

// scrubEnv must drop CV_* and CLICKVIBE_* entries whatever their name case,
// keep an ordinary variable untouched, and never alter any value.
func TestScrubEnvWindowsFiltersMixedCaseCredentialNames(t *testing.T) {
	t.Setenv("cv_windows_stage_secret", "s3cr3t-value-42")
	t.Setenv("ClickVibe_Steer", "1")
	t.Setenv("TEAM_WINDOWS_PLAIN", "plain-ok-value")
	env := scrubEnv()
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		switch name {
		case "cv_windows_stage_secret", "CV_WINDOWS_STAGE_SECRET",
			"ClickVibe_Steer", "CLICKVIBE_STEER":
			t.Errorf("scrubEnv kept credential variable %q", name)
		case "TEAM_WINDOWS_PLAIN":
			if value != "plain-ok-value" {
				t.Errorf("scrubEnv changed the value of an ordinary variable")
			}
		}
	}
	found := false
	for _, kv := range env {
		if kv == "TEAM_WINDOWS_PLAIN=plain-ok-value" {
			found = true
		}
	}
	if !found {
		t.Errorf("scrubEnv dropped the ordinary variable TEAM_WINDOWS_PLAIN")
	}
}

// redactConfiguredEnvValues must replace a mixed-case CV_* value anywhere in
// the string, and keep non-credential prose intact.
func TestRedactConfiguredEnvValuesWindowsMixedCase(t *testing.T) {
	t.Setenv("cv_windows_stage_secret", "Sup3rSecret-Value!")
	if got := redactConfiguredEnvValues("before Sup3rSecret-Value! after"); got != "before [redacted] after" {
		t.Errorf("mixed-case CV_ value not redacted: got %q", got)
	}
	if got := redactConfiguredEnvValues("plain prose stays"); got != "plain prose stays" {
		t.Errorf("plain prose must travel unchanged, got %q", got)
	}
}

// archiveControlEnv keeps its known controls case-insensitively on Windows
// and still treats genuine credential values as secrets.
func TestArchiveControlEnvWindows(t *testing.T) {
	t.Setenv("GIT_CONFIG_KEY_0", "http.followRedirects")
	if !archiveControlEnv("git_config_value_0") {
		t.Errorf("archiveControlEnv(git_config_value_0) = false, want control kept on Windows")
	}
	t.Setenv("GIT_CONFIG_KEY_1", "credential.helper")
	if archiveControlEnv("GIT_CONFIG_VALUE_1") {
		t.Errorf("archiveControlEnv for credential.helper config must be false")
	}
	if !archiveControlEnv("github_actions") {
		t.Errorf("archiveControlEnv(github_actions) = false, want true on Windows")
	}
}

// newCommand over winproc.CommandContext must keep the shared contract:
// Dir, Env and WaitDelay, plus working bidirectional stdio with the helper.
func TestNewCommandWindowsDuplexAndEnv(t *testing.T) {
	if os.Getenv("TEAM_WINDOWS_DUPLEX_HELPER") == "1" {
		runWindowsDuplexHelper()
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// The mixed-case secret is set in this process before newCommand runs, so
	// scrubEnv inside newCommand must drop it case-insensitively; this test
	// never touches cmd.Env directly.
	t.Setenv("cv_windows_stage_secret", "must-not-pass-999")
	cmd := newCommand(ctx, []string{
		exe, "-test.run=^TestNewCommandWindowsDuplexAndEnv$", "--",
	}, dir, []string{
		"TEAM_WINDOWS_DUPLEX_HELPER=1",
		"TEAM_WINDOWS_HELPER_MARKER=marker-value-777",
		"TEAM_WINDOWS_HELPER_DIR=" + dir,
	})
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	payload := []byte("duplex-ping-bytes-4321")
	if _, err := stdin.Write(payload); err != nil {
		t.Fatalf("stdin write: %v", err)
	}
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v; output: %q", err, out.String())
	}
	result := out.String()
	if !strings.Contains(result, "marker=marker-value-777") {
		t.Errorf("helper did not see TEAM_WINDOWS_HELPER_MARKER; output %q", result)
	}
	if strings.Contains(result, "must-not-pass-999") {
		t.Errorf("the CV_ credential value reached the helper environment")
	}
	if !strings.Contains(result, "cvempty=1") {
		t.Errorf("CV_WINDOWS_STAGE_SECRET must be absent in the helper environment")
	}
	if !strings.Contains(result, "dir=ok") {
		t.Errorf("helper must run in the real request directory %q; output %q", dir, result)
	}
	if !strings.Contains(result, string(payload)) {
		t.Errorf("stdin payload was not echoed back; output %q", result)
	}
	if cmd.WaitDelay != 2*time.Second {
		t.Errorf("cmd.WaitDelay = %v, want 2s", cmd.WaitDelay)
	}
}

// runWindowsDuplexHelper echoes the marker facts, verifies it runs in the
// requested directory and echoes the stdin payload back on stdout. It never
// prints the raw environment.
func runWindowsDuplexHelper() {
	if os.Getenv("CV_WINDOWS_STAGE_SECRET") == "" {
		os.Stdout.WriteString("cvempty=1\n")
	}
	os.Stdout.WriteString("marker=" + os.Getenv("TEAM_WINDOWS_HELPER_MARKER") + "\n")
	if wd, err := os.Getwd(); err == nil && wd == os.Getenv("TEAM_WINDOWS_HELPER_DIR") {
		os.Stdout.WriteString("dir=ok\n")
	} else {
		os.Stdout.WriteString("dir=mismatch\n")
	}
	data, _ := io.ReadAll(os.Stdin)
	os.Stdout.Write(data)
}

// The shared sandboxArgv entry must keep failing explicitly on Windows:
// isolation is never silently dropped, and no real model is started here.
// The Windows isolated launches go through sandboxCommand instead, whose own
// positive and negative paths are pinned by the TestWindowsMXC tests; until
// an entry is wired to it, this refusal stays the only answer of the old
// wrapper-based entry.
func TestSandboxArgvStillFailsOnWindows(t *testing.T) {
	_, err := sandboxArgv([]string{"git", "status"}, t.TempDir(), nil)
	if err == nil {
		t.Fatal("sandboxArgv must fail explicitly on Windows, got nil error")
	}
	if !strings.Contains(err.Error(), "sandbox unsupported") {
		t.Errorf("sandboxArgv error must state sandbox unsupported, got %v", err)
	}
}
