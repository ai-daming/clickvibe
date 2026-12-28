package intake

// Configuration checkpoint tests for the durable native CLI state
// generations (#998): the durable conversation state directory must carry
// exactly the same config/auth allowlist the per-call capture installs
// (dummy fixture credentials), must be available at first use and after a
// process restart, must never include ambient session roots or unlisted
// files, and a provisioning failure must fail closed without publishing a
// usable generation.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fixtureHome builds a dummy host config tree for one CLI: allowlisted
// entries with fixture credential/config content, plus one unlisted file
// and the CLI's ambient session root — the latter two must never be
// provisioned into a durable generation.
func fixtureHome(t *testing.T, cli string) string {
	t.Helper()
	home := t.TempDir()
	write := func(rel, body string) {
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var ambientRoot string
	switch cli {
	case intakeNativeCodex:
		write(".codex/auth.json", `{"dummy":"codex-cred"}`)
		write(".codex/config.toml", "model = \"fixture\"\n")
		write(".codex/skills/fixture.md", "# fixture skill")
		write(".codex/notes.txt", "unlisted")
		ambientRoot = ".codex/sessions"
	case intakeNativeClaude:
		write(".claude/settings.json", `{"dummy":"claude-settings"}`)
		write(".claude/.credentials.json", `{"dummy":"claude-cred"}`)
		write(".claude/skills/fixture.md", "# fixture skill")
		write(".claude/notes.txt", "unlisted")
		ambientRoot = ".claude/projects"
	case intakeNativePi:
		write(".pi/agent/auth.json", `{"dummy":"pi-cred"}`)
		write(".pi/agent/models.json", `{"dummy":"pi-models"}`)
		write(".pi/agent/skills/fixture.md", "# fixture skill")
		write(".pi/agent/notes.txt", "unlisted")
		ambientRoot = ".pi/agent/sessions"
	default:
		t.Fatalf("unexpected cli %q", cli)
	}
	write(filepath.Join(ambientRoot, "ambient-session.jsonl"), "{\"ambient\":true}")
	write(filepath.Join(ambientRoot, "nested", "ambient-2.jsonl"), "{\"ambient\":true}")
	return home
}

func TestNativeStateProvisionAllowlist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX HOME resolution and symlinks")
	}
	for _, cli := range []string{intakeNativeCodex, intakeNativeClaude, intakeNativePi} {
		t.Run(cli, func(t *testing.T) {
			t.Setenv("HOME", fixtureHome(t, cli))
			mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "sessions"))
			conv, err := mgr.Conversation("conv-998", cli)
			if err != nil {
				t.Fatalf("conversation: %v", err)
			}
			state := conv.StateDir()
			read := func(rel, want string) {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join(state, rel))
				if err != nil {
					t.Fatalf("read %s: %v", rel, err)
				}
				if string(raw) != want {
					t.Fatalf("%s = %q, want %q", rel, raw, want)
				}
			}
			absent := func(rel string) {
				t.Helper()
				if _, err := os.Lstat(filepath.Join(state, rel)); err == nil {
					t.Fatalf("%s must not be provisioned into a durable generation", rel)
				} else if !os.IsNotExist(err) {
					t.Fatalf("lstat %s: %v", rel, err)
				}
			}
			switch cli {
			case intakeNativeCodex:
				read("auth.json", `{"dummy":"codex-cred"}`)
				read("config.toml", "model = \"fixture\"\n")
				read("skills/fixture.md", "# fixture skill")
				absent("notes.txt")
				absent("sessions")
			case intakeNativeClaude:
				read("settings.json", `{"dummy":"claude-settings"}`)
				read(".credentials.json", `{"dummy":"claude-cred"}`)
				read("skills/fixture.md", "# fixture skill")
				absent("notes.txt")
				absent("projects")
			case intakeNativePi:
				read("auth.json", `{"dummy":"pi-cred"}`)
				read("models.json", `{"dummy":"pi-models"}`)
				read("skills/fixture.md", "# fixture skill")
				absent("notes.txt")
				absent("sessions")
			}
		})
	}
}

func TestNativeStateProvisionSurvivesRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX HOME resolution and symlinks")
	}
	t.Setenv("HOME", fixtureHome(t, intakeNativeClaude))
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	conv, err := mgr.Conversation("conv-998", intakeNativeClaude)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	state := conv.StateDir()
	// Simulate one recorded round: a native session file written by the CLI
	// and the identity persisted from the round's own output.
	proj := filepath.Join(state, "projects", "work")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "S1.jsonl"), []byte("{\"session\":\"S1\"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conv.recordOutput(`{"session_id":"S1"}`); err != nil {
		t.Fatalf("record output: %v", err)
	}
	// Restart: a fresh manager over the same durable base, as after a
	// process restart.
	reloaded := newNativeSessionManager(base)
	again, err := reloaded.Conversation("conv-998", intakeNativeClaude)
	if err != nil {
		t.Fatalf("restarted conversation: %v", err)
	}
	if got := again.SessionID(); got != "S1" {
		t.Fatalf("session id after restart = %q, want S1", got)
	}
	if again.StateDir() != state {
		t.Fatalf("state dir changed across restart: %q != %q", again.StateDir(), state)
	}
	for _, rel := range []string{"settings.json", ".credentials.json", filepath.Join("projects", "work", "S1.jsonl")} {
		if _, err := os.Stat(filepath.Join(state, rel)); err != nil {
			t.Fatalf("durable %s unavailable after restart: %v", rel, err)
		}
	}
	// A restart must not re-provision over the existing generation: the
	// recorded session file stays untouched and the stage parent holds no
	// leftover staging generation.
	entries, err := os.ReadDir(filepath.Dir(state))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if len(e.Name()) > 4 && e.Name()[:4] == "gen-" {
			t.Fatalf("leftover staging generation %q after restart", e.Name())
		}
	}
}

func TestNativeStateProvisionFailureFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("failure fixture relies on POSIX file permissions")
	}
	home := fixtureHome(t, intakeNativePi)
	// Make the one Pi entry that is copied (not symlinked) unreadable so
	// provisioning fails after staging has begun.
	if err := os.Chmod(filepath.Join(home, ".pi", "agent", "auth.json"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	if _, err := mgr.Conversation("conv-998", intakeNativePi); err == nil {
		t.Fatal("provisioning failure must fail the conversation, not publish a usable generation")
	}
	// No usable generation is published: the state directory path does not
	// exist and no staging generation is left behind.
	root := filepath.Join(base, sessionKey("conv-998"))
	if _, err := os.Stat(filepath.Join(root, nativeSessionDirPrefix+intakeNativePi)); !os.IsNotExist(err) {
		t.Fatalf("unprovisioned state directory must stay unpublished, err=%v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if len(e.Name()) > 4 && e.Name()[:4] == "gen-" {
			t.Fatalf("failed provisioning left staging generation %q behind", e.Name())
		}
	}
	// A retry over the same base fails the same way (nothing half-provisioned
	// becomes usable on a later attempt).
	if _, err := mgr.Conversation("conv-998", intakeNativePi); err == nil {
		t.Fatal("retry after provisioning failure must still fail closed")
	}
}

// Regression for the cached CLI switch (#998 supersede of the configuration
// checkpoint): a recorded Claude session switches to Pi. While the Pi
// config is broken, both switch attempts must fail closed, the cached
// conversation must keep the original Claude identity and state directory,
// and the durable meta file must still record Claude. After the config is
// fixed, the switch must succeed (provisioned Pi state, rebuild marker,
// persisted new identity).
func TestNativeCLISwitchFailureKeepsOldIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("failure fixture relies on POSIX file permissions")
	}
	piHome := fixtureHome(t, intakeNativePi)
	t.Setenv("HOME", fixtureHome(t, intakeNativeClaude))
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	conv, err := mgr.Conversation("conv-998", intakeNativeClaude)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	// One recorded Claude round: session file plus persisted identity.
	proj := filepath.Join(conv.StateDir(), "projects", "work")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "S1.jsonl"), []byte("{\"session\":\"S1\"}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conv.recordOutput(`{"session_id":"S1"}`); err != nil {
		t.Fatal(err)
	}

	// Break the Pi config so the switch provisioning fails.
	if err := os.Chmod(filepath.Join(piHome, ".pi", "agent", "auth.json"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", piHome)
	oldState, oldID := conv.StateDir(), conv.SessionID()
	for attempt := 0; attempt < 2; attempt++ {
		again, err := mgr.Conversation("conv-998", intakeNativePi)
		if err == nil {
			t.Fatalf("attempt %d: switch with broken Pi config must fail closed", attempt+1)
		}
		if again != nil {
			t.Fatalf("attempt %d: failed switch must not return a conversation", attempt+1)
		}
		// Original identity survives: cached CLI, state dir, session id.
		if conv.StateDir() != oldState || conv.SessionID() != oldID {
			t.Fatalf("attempt %d: cached identity mutated by failed switch (state %q, id %q)", attempt+1, conv.StateDir(), conv.SessionID())
		}
	}
	// The durable meta file still records the old CLI and session id.
	raw, err := os.ReadFile(filepath.Join(base, sessionKey("conv-998"), sessionMetaName))
	if err != nil {
		t.Fatal(err)
	}
	var meta sessionMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.CLI != intakeNativeClaude || meta.SessionID != "S1" {
		t.Fatalf("meta after failed switch = %+v, want Claude/S1", meta)
	}
	// No unprovisioned Pi directory and no leftover staging.
	root := filepath.Join(base, sessionKey("conv-998"))
	if _, err := os.Stat(filepath.Join(root, nativeSessionDirPrefix+intakeNativePi)); !os.IsNotExist(err) {
		t.Fatalf("failed switch must not publish a Pi state dir, err=%v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if len(e.Name()) > 4 && e.Name()[:4] == "gen-" {
			t.Fatalf("failed switch left staging generation %q", e.Name())
		}
	}

	// Fix the config: the switch must now succeed, and the eventual proven
	// rebuild path gets a provisioned Pi generation.
	if err := os.Chmod(filepath.Join(piHome, ".pi", "agent", "auth.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	switched, err := mgr.Conversation("conv-998", intakeNativePi)
	if err != nil {
		t.Fatalf("switch after config fix: %v", err)
	}
	if switched.StateDir() == oldState {
		t.Fatal("switched conversation must use the Pi state dir")
	}
	for _, rel := range []string{"auth.json", "models.json"} {
		if _, err := os.Stat(filepath.Join(switched.StateDir(), rel)); err != nil {
			t.Fatalf("Pi state not provisioned after switch: %v", err)
		}
	}
	if switched.Rebuilt() == "" {
		t.Fatal("CLI switch must mark the rebuild reason")
	}
	if _, err := os.Stat(filepath.Join(oldState, "projects", "work", "S1.jsonl")); err != nil {
		t.Fatalf("original Claude state bytes must survive the switch: %v", err)
	}
	raw, err = os.ReadFile(filepath.Join(root, sessionMetaName))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.CLI != intakeNativePi {
		t.Fatalf("meta after successful switch = %+v, want Pi", meta)
	}
}

// A cached same-CLI conversation whose state directory was externally lost
// must receive provisioning again (fail closed on failure), not return a
// cached unprovisioned directory.
func TestNativeCachedStateLossReprovisions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX HOME resolution")
	}
	t.Setenv("HOME", fixtureHome(t, intakeNativePi))
	base := filepath.Join(t.TempDir(), "sessions")
	mgr := newNativeSessionManager(base)
	conv, err := mgr.Conversation("conv-998", intakeNativePi)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	state := conv.StateDir()
	if err := os.RemoveAll(state); err != nil {
		t.Fatal(err)
	}
	again, err := mgr.Conversation("conv-998", intakeNativePi)
	if err != nil {
		t.Fatalf("re-provision after external loss: %v", err)
	}
	if again.StateDir() != state {
		t.Fatalf("state dir changed: %q != %q", again.StateDir(), state)
	}
	for _, rel := range []string{"auth.json", "models.json"} {
		if _, err := os.Stat(filepath.Join(state, rel)); err != nil {
			t.Fatalf("state re-provisioned after external loss: %v", err)
		}
	}
}
