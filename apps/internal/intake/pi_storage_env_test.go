package intake

// Pi storage checkpoint tests (#998): the app-controlled private Pi
// directory and explicit session store must win over every ambient selector
// and pre-existing setting for ordinary, durable and isolated calls. Startup
// admission rejects a configured `--agent-dir` (both forms, covered in
// config_admission_test.go), an ambient `PI_CODING_AGENT_SESSION_DIR` is
// stripped before exec, copied settings.json never carries a `sessionDir`
// setting, and every Pi launch receives an explicit `--session-dir` inside
// its own private state directory. The real Pi filename shape
// `<timestamp>_<id>.jsonl` is recognized exactly by both resume selection
// and failure classification.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// fixturePISettings writes a host Pi settings.json carrying a sessionDir
// override plus an unrelated setting that must survive the copy.
func fixturePISettings(t *testing.T, dir, body string) string {
	t.Helper()
	agent := filepath.Join(dir, ".pi", "agent")
	if err := os.MkdirAll(agent, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(agent, "settings.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPIPrivateStateSettingsLoseSessionDir(t *testing.T) {
	src := filepath.Join(fixturePISettings(t, t.TempDir(), `{"sessionDir":"/ambient/sessions","defaultModel":"glm-test"}`), ".pi", "agent")
	names, ok := privateCLIStateNamesFor(intakeNativePi)
	if !ok {
		t.Fatal("Pi not in private state manifest")
	}
	dest := t.TempDir()
	if err := installPrivateCLIState(intakeNativePi, names, src, dest); err != nil {
		t.Fatalf("install: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dest, "settings.json"))
	if err != nil {
		t.Fatalf("read copied settings: %v", err)
	}
	if strings.Contains(string(raw), "sessionDir") {
		t.Fatalf("copied Pi settings still carries sessionDir: %s", raw)
	}
	if !strings.Contains(string(raw), "glm-test") {
		t.Fatalf("copied Pi settings lost unrelated settings: %s", raw)
	}
}

func TestPIPrivateStateMalformedSettingsCopiedUnchanged(t *testing.T) {
	src := filepath.Join(fixturePISettings(t, t.TempDir(), `{not json`), ".pi", "agent")
	names, _ := privateCLIStateNamesFor(intakeNativePi)
	dest := t.TempDir()
	if err := installPrivateCLIState(intakeNativePi, names, src, dest); err != nil {
		t.Fatalf("install: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dest, "settings.json"))
	if err != nil {
		t.Fatalf("read copied settings: %v", err)
	}
	if string(raw) != `{not json` {
		t.Fatalf("malformed Pi settings were rewritten: %q", raw)
	}
}

// piEnvFakeBody records the storage environment and argv the CLI actually
// sees, verifies the copied settings lost sessionDir while keeping other
// settings, and writes its session file under the explicit --session-dir
// using Pi's real timestamp-prefixed filename shape.
const piEnvFakeBody = `printf '%s|%s|%s\n' "$PI_CODING_AGENT_DIR" "$PI_CODING_AGENT_SESSION_DIR" "$*" > "$PI_ENV_OUT"
grep -q sessionDir "$PI_CODING_AGENT_DIR/settings.json" && exit 31
grep -q glm-test "$PI_CODING_AGENT_DIR/settings.json" || exit 32
sdir=""; sid=""; prev=""
for a in "$@"; do
  if [ "$prev" = "--session-dir" ]; then sdir="$a"; fi
  if [ "$prev" = "--session-id" ]; then sid="$a"; fi
  prev="$a"
done
[ -n "$sdir" ] || exit 33
mkdir -p "$sdir"
[ -n "$sid" ] || sid="isolated"
f="$sdir/2026-12-27T22-59-10-246Z_$sid.jsonl"
if [ ! -f "$f" ]; then printf '{"type":"session","id":"%s"}\n' "$sid" > "$f"; fi
printf 'turn\n' >> "$f"
cat >/dev/null
echo ok
`

type piEnvRecord struct {
	agentDir, ambientSessionDir, argv string
}

func parsePIEnvRecord(t *testing.T, path string) piEnvRecord {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	lines := strings.SplitN(string(raw), "\n", 2)
	parts := strings.SplitN(lines[0], "|", 3)
	if len(parts) != 3 {
		t.Fatalf("unexpected env record %q", raw)
	}
	return piEnvRecord{agentDir: parts[0], ambientSessionDir: parts[1], argv: parts[2]}
}

func argvFlagValue(argv, flag string) string {
	fields := strings.Fields(argv)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == flag {
			return fields[i+1]
		}
	}
	return ""
}

// TestPIStorageWinsOverAmbientSelectors drives isolated and durable Pi calls
// through the real per-call path with an ambient PI_CODING_AGENT_SESSION_DIR
// and a host settings.json carrying sessionDir. Both must see the
// app-controlled private agent dir, no ambient session-dir env, copied
// settings without sessionDir, and an explicit --session-dir inside their
// own private state directory — so a durable call can be confirmed from its
// real timestamp-prefixed session file and an isolated call never reuses the
// durable store.
func TestPIStorageWinsOverAmbientSelectors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "/ambient/sessions")
	home := fixturePISettings(t, t.TempDir(), `{"sessionDir":"/ambient/sessions","defaultModel":"glm-test"}`)
	t.Setenv("HOME", home)
	script := writeFakeCLI(t, "pi", piEnvFakeBody)

	// Isolated call (not riding the durable session), even when the runner
	// has a session wired: it must stay one-shot in its own private store.
	mgr := newNativeSessionManager(t.TempDir())
	conv, err := mgr.Conversation("conv-pi-storage", "pi")
	if err != nil {
		t.Fatal(err)
	}
	isoOut := filepath.Join(t.TempDir(), "isolated.txt")
	t.Setenv("PI_ENV_OUT", isoOut)
	m := &modelRunner{argv: []string{script, "-p"}, timeout: 10 * time.Second, session: conv}
	if _, err := m.invoke(context.Background(), "work_intent", "fixture prompt", modeltools.Handler{}); err != nil {
		t.Fatalf("isolated invoke: %v", err)
	}
	iso := parsePIEnvRecord(t, isoOut)
	if iso.ambientSessionDir != "" {
		t.Fatalf("isolated call: ambient PI_CODING_AGENT_SESSION_DIR leaked: %q", iso.ambientSessionDir)
	}
	if !filepath.IsAbs(iso.agentDir) || strings.Contains(iso.agentDir, home) {
		t.Fatalf("isolated call: agent dir is not a private absolute dir: %q", iso.agentDir)
	}
	if iso.agentDir == conv.StateDir() {
		t.Fatal("isolated call must not reuse the durable conversation state directory")
	}
	if got := argvFlagValue(iso.argv, "--session-dir"); got != filepath.Join(iso.agentDir, "sessions") {
		t.Fatalf("isolated call: --session-dir = %q, want %q (argv=%q)", got, filepath.Join(iso.agentDir, "sessions"), iso.argv)
	}
	if strings.Contains(iso.argv, "--session-id ") {
		t.Fatalf("isolated call unexpectedly carried durable session id: %q", iso.argv)
	}

	// Durable call: explicit private session store, real timestamp-prefixed
	// state file confirmed as established.
	durOut := filepath.Join(t.TempDir(), "durable.txt")
	t.Setenv("PI_ENV_OUT", durOut)
	m.argv = []string{script, "-p"}
	if _, err := m.invoke(context.Background(), "discuss", "fixture prompt", modeltools.Handler{}); err != nil {
		t.Fatalf("durable invoke: %v", err)
	}
	dur := parsePIEnvRecord(t, durOut)
	if dur.ambientSessionDir != "" {
		t.Fatalf("durable call: ambient PI_CODING_AGENT_SESSION_DIR leaked: %q", dur.ambientSessionDir)
	}
	if dur.agentDir != conv.StateDir() {
		t.Fatalf("durable call: agent dir = %q, want durable state %q", dur.agentDir, conv.StateDir())
	}
	if got := argvFlagValue(dur.argv, "--session-dir"); got != filepath.Join(conv.StateDir(), "sessions") {
		t.Fatalf("durable call: --session-dir = %q, want %q", got, filepath.Join(conv.StateDir(), "sessions"))
	}
	if got := argvFlagValue(dur.argv, "--session-id"); got != conv.SessionID() {
		t.Fatalf("durable call: --session-id = %q, want %q", got, conv.SessionID())
	}
	conv.mu.Lock()
	established := conv.established
	conv.mu.Unlock()
	if !established {
		t.Fatal("durable Pi round must be confirmed from its real timestamp-prefixed state file")
	}
	if stateFileForCLI("pi", conv.StateDir(), conv.SessionID()) == "" {
		t.Fatal("real timestamp-prefixed Pi state file was not recognized")
	}
}

// TestPIPiTimestampStateLookupAndClassification covers the real Pi filename
// shape for both lookup (resume selection) and failure classification,
// keeps uncertain I/O distinct from proven absence, and ignores similar but
// non-exact IDs or malformed timestamp prefixes.
func TestPIPiTimestampStateLookupAndClassification(t *testing.T) {
	m, mgr := newTestManager(t)
	q := nativeTestRequest(true)
	conv, err := mgr.Conversation(sessionScopeKey(q), "pi")
	if err != nil {
		t.Fatal(err)
	}
	id := conv.SessionID()
	sess := filepath.Join(conv.StateDir(), "sessions")
	if err := os.MkdirAll(sess, 0o700); err != nil {
		t.Fatal(err)
	}
	// Decoys: similar ID and invalid timestamp prefix must never match.
	for _, name := range []string{
		"2026-12-27T22-59-10-246Z_" + id + "x.jsonl",
		"not-a-timestamp_" + id + ".jsonl",
		id[:len(id)-1] + ".jsonl",
	} {
		if err := os.WriteFile(filepath.Join(sess, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := stateFileForCLI("pi", conv.StateDir(), id); got != "" {
		t.Fatalf("decoy files matched Pi session lookup: %q", got)
	}

	realPath := filepath.Join(sess, "2026-12-27T22-59-10-246Z_"+id+".jsonl")
	if err := os.WriteFile(realPath, []byte(`{"type":"session","id":"`+id+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := stateFileForCLI("pi", conv.StateDir(), id); got != realPath {
		t.Fatalf("stateFileForCLI = %q, want %q", got, realPath)
	}
	if got, proven := provenStateFile("pi", conv.StateDir(), id); !proven || got != realPath {
		t.Fatalf("provenStateFile = (%q,%v), want (%q,true)", got, proven, realPath)
	}
	if err := conv.confirmEstablished(); err != nil {
		t.Fatalf("confirm real timestamp-prefixed state: %v", err)
	}
	if lf := conv.checkState(); lf != nil {
		t.Fatalf("established state must pass pre-spawn check: %+v", lf)
	}
	// Present state: corrupt wording is corrupt/rebuildable; other wording is
	// a non-rebuildable resume failure.
	if lf := conv.classifyRunError(errors.New("x"), "failed to parse session file"); lf == nil || lf.Kind != lifecycleStateCorrupt || !lf.Rebuildable() {
		t.Fatalf("corrupt classification = %+v, want corrupt/rebuildable", lf)
	}
	if lf := conv.classifyRunError(errors.New("x"), "request failed: upstream 500"); lf == nil || lf.Kind != lifecycleResumeFailed || lf.Rebuildable() {
		t.Fatalf("upstream classification = %+v, want non-rebuildable resume failure", lf)
	}

	// Resume selection through the production entry recognizes the same file.
	if err := conv.NoteSeen(10); err != nil {
		t.Fatal(err)
	}
	m.session = nil
	_, plan, release, err := m.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatalf("beginDiscussionSession: %v", err)
	}
	if plan.Transport != dialog.HistoryTransportNative || plan.Identity == nil || plan.Identity.SessionID != id {
		release()
		t.Fatalf("real Pi filename did not resume committed session: transport=%s plan=%+v", plan.Transport, plan.Identity)
	}
	release()

	// Proven absence with a real filename is missing/rebuildable.
	if err := os.Remove(realPath); err != nil {
		t.Fatal(err)
	}
	if lf := conv.classifyRunError(errors.New("x"), "no such session"); lf == nil || lf.Kind != lifecycleStateMissing || !lf.Rebuildable() {
		t.Fatalf("missing classification = %+v, want missing/rebuildable", lf)
	}

	// Uncertain walk I/O stays unproven, never proven absent.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(sess, 0o000); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(sess, 0o700) //nolint:errcheck
		if _, proven := provenStateFile("pi", conv.StateDir(), id); proven {
			t.Fatal("unreadable Pi sessions root must not prove absence")
		}
		if lf := conv.classifyRunError(errors.New("x"), "anything"); lf == nil || lf.Kind != lifecycleResumeFailed || lf.Rebuildable() {
			t.Fatalf("uncertain classification = %+v, want non-rebuildable resume failure", lf)
		}
	}
}
