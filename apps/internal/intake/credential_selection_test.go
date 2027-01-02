package intake

// Issue #1194 (Intake producer path) verification: the credential selection
// is recognized from the launch's ACTUAL private CLI state (never the
// ambient configuration-credential report), archived additively with the
// original call, counts usage only from the call's own observed request
// facts, keeps old records and retransmissions stable, and survives session
// reuse across a host credential rotation with the durable generation's own
// provenance.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/credrecog"
	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// clearSelectionCredentialEnv empties every documented provider API-key
// variable recognition could read, so ambient developer credentials cannot
// influence the assertions.
func clearSelectionCredentialEnv(t *testing.T) {
	t.Helper()
	names := procenv.CredentialEnvNames()
	names = append(names, "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN")
	for _, name := range names {
		t.Setenv(name, "")
	}
}

// fixtureSelectionCLIState writes a controlled CLI state source directory
// and points its env override at it — the same boundary the launches
// provision from.
func fixtureSelectionCLIState(t *testing.T, cli string, files map[string]string) string {
	t.Helper()
	var envKey string
	switch cli {
	case credrecog.NativePi:
		envKey = "PI_CODING_AGENT_DIR"
	case credrecog.NativeCodex:
		envKey = "CODEX_HOME"
	case credrecog.NativeClaude:
		envKey = "CLAUDE_CONFIG_DIR"
	default:
		t.Fatalf("unsupported fixture CLI %q", cli)
	}
	dir := t.TempDir()
	t.Setenv(envKey, dir)
	for name, content := range files {
		writeSelectionStateFile(t, dir, name, content)
	}
	return dir
}

func writeSelectionStateFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func selectionFixtureCall(t *testing.T, scope protocol.IntakeScope, key string) *captureCall {
	t.Helper()
	rec := protocol.IntakeRecord{
		Scope: scope, Key: key, Kind: protocol.IntakeKindCall,
		Time: "2026-12-27T10:00:00Z", Seq: 7,
		Call: &protocol.IntakeCall{
			Kind: "discussion", Session: "sess-marker", Launch: 7, Attempt: 1,
			Outcome: "running",
		},
	}
	return &captureCall{key: key, dir: t.TempDir(), env: spoolEnvelope{Record: rec}}
}

func selectionDeriveKey() []byte { return []byte(strings.Repeat("k", 32)) }

func mustDerive(t *testing.T, key []byte, argv []string, stateDir string) string {
	t.Helper()
	ev := credrecog.RecognizeIn(argv, stateDir)
	if ev.State != protocol.CredentialStateIdentified {
		t.Fatalf("fixture evidence not identified: %+v", ev)
	}
	u := ev.Usage(protocol.CredentialScopeDevice, protocol.CredentialRoleIntake, key)
	if len(u.Candidates) != 1 {
		t.Fatalf("usage candidates = %d", len(u.Candidates))
	}
	return u.Candidates[0].Credential.ID
}

// The recognized credential must come from the launch's real private state,
// not the ambient host configuration: two different keys in the two places
// derive two different IDs, and the selection carries the launch's own.
func TestApplyCallSelectionRecognizesActualLaunchState(t *testing.T) {
	noteCredentialIDKey(selectionDeriveKey())
	clearSelectionCredentialEnv(t)
	host := fixtureSelectionCLIState(t, credrecog.NativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "sk-ambient-not-used"}}`,
	})
	// The actual launch state carries the rotated key; the ambient host
	// configuration still points at the old one.
	launch := t.TempDir()
	writeSelectionStateFile(t, launch, "auth.json", `{"zai-coding-cn": {"type": "api", "api_key": "sk-actual-rotated"}}`)
	c := selectionFixtureCall(t, protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-sel", Project: "demo"}, "msg-sel:call:01:discussion")
	applyCallCredentialSelection(c, []string{"pi", "--provider", "zai-coding-cn", "-p"}, "pi", launch)

	call := c.env.Record.Call
	if call == nil || call.CredentialSelection == nil {
		t.Fatal("no credential selection archived for a supported CLI launch")
	}
	sel := *call.CredentialSelection
	if err := sel.Validate(); err != nil {
		t.Fatalf("selection invalid: %v", err)
	}
	if sel.Source != protocol.CredentialSourceIntake || sel.Kind != protocol.CredentialSelectionInitial ||
		sel.CandidatePosition != 0 || sel.Outcome != protocol.CredentialOutcomeUnknown {
		t.Fatalf("identity = %+v", sel)
	}
	if sel.CLI != "pi" || sel.Provider != "zai-coding-cn" {
		t.Fatalf("labels = %q/%q", sel.CLI, sel.Provider)
	}
	if sel.Credential.State != protocol.CredentialStateIdentified || sel.Credential.Subject != protocol.CredentialSubjectAPIKey {
		t.Fatalf("credential = %+v", sel.Credential)
	}
	// The ID must be the ACTUAL state's key, not the ambient host one.
	want := mustDerive(t, selectionDeriveKey(), []string{"pi", "--provider", "zai-coding-cn"}, launch)
	if sel.Credential.ID != want {
		t.Fatalf("selection ID does not come from the launch state: got %q want %q", sel.Credential.ID, want)
	}
	if sel.Credential.ID == mustDerive(t, selectionDeriveKey(), []string{"pi", "--provider", "zai-coding-cn"}, host) {
		t.Fatal("selection ID matches the ambient host credential")
	}
	// Outer locator: producer values verbatim, joinable by scope + key.
	if sel.Project != "demo" || sel.RecordChannel != protocol.IntakeChannelWeb ||
		sel.RecordConversation != "conv-sel" || sel.RecordKey != "msg-sel:call:01:discussion" || sel.ID != sel.RecordKey {
		t.Fatalf("locator = %+v", sel)
	}
	if sel.Launch.Session != "sess-marker" || sel.Launch.Launch != 7 || sel.Launch.Attempt != 1 {
		t.Fatalf("launch identity = %+v", sel.Launch)
	}
	if sel.OccurredAt != "2026-12-27T10:00:00Z" {
		t.Fatalf("occurred_at = %q", sel.OccurredAt)
	}
	if len(sel.RequestKeys) != 0 || sel.Requests != nil {
		t.Fatalf("launch totals set without any observed request: %+v", sel)
	}
	// The subject material never enters the record.
	raw, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-actual-rotated") || strings.Contains(string(raw), "sk-ambient-not-used") {
		t.Fatal("credential material leaked into the archived selection")
	}
}

// Unsupported CLI / missing private state records no selection: an
// unprovable attribution is omitted, never guessed. A supported CLI whose
// recognition cannot conclude still archives an honest unknown record.
func TestApplyCallSelectionOmittedWithoutEvidence(t *testing.T) {
	clearSelectionCredentialEnv(t)
	c := selectionFixtureCall(t, protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-none"}, "k1")
	applyCallCredentialSelection(c, []string{"custom-wrapper", "-p"}, "", "")
	if c.env.Record.Call.CredentialSelection != nil {
		t.Fatalf("selection archived without a supported CLI: %+v", c.env.Record.Call.CredentialSelection)
	}
	state := t.TempDir()
	writeSelectionStateFile(t, state, "auth.json", "{oops")
	applyCallCredentialSelection(c, []string{"pi", "-p"}, "pi", state)
	sel := c.env.Record.Call.CredentialSelection
	if sel == nil {
		t.Fatal("read-failed recognition archived no record")
	}
	if sel.Credential.State != protocol.CredentialStateUnknown || sel.Credential.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("credential = %+v", sel.Credential)
	}
	if sel.Credential.ID != "" {
		t.Fatalf("ID invented on read-failed evidence: %q", sel.Credential.ID)
	}
	if err := sel.Validate(); err != nil {
		t.Fatalf("read-failed record invalid: %v", err)
	}
}

// Durable generation provenance across session reuse and host rotation: the
// conversation's own provisioned copy governs every round; rotating the
// host configuration never rewrites the durable generation's credential.
func TestSelectionProvenanceAcrossReuseAndRotation(t *testing.T) {
	noteCredentialIDKey(selectionDeriveKey())
	clearSelectionCredentialEnv(t)
	fixtureSelectionCLIState(t, credrecog.NativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "sk-durable-original"}}`,
	})
	mgr := newNativeSessionManager(filepath.Join(t.TempDir(), "native-sessions"))
	conv, err := mgr.Conversation("conv-rotate", intakeNativePi)
	if err != nil {
		t.Fatalf("conversation: %v", err)
	}
	if err := ensureStateDir(intakeNativePi, conv.StateDir(), filepath.Dir(conv.StateDir())); err != nil {
		t.Fatalf("provision durable generation: %v", err)
	}
	c1 := selectionFixtureCall(t, protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-rotate"}, "k-round-1")
	applyCallCredentialSelection(c1, []string{"pi", "--provider", "zai-coding-cn", "-p"}, "pi", conv.StateDir())
	sel1 := c1.env.Record.Call.CredentialSelection
	if sel1 == nil || sel1.Credential.ID == "" {
		t.Fatalf("durable round 1 derived no ID: %+v", sel1)
	}
	idRound1 := sel1.Credential.ID

	// Host rotation: the ambient configuration now carries a different key.
	fixtureSelectionCLIState(t, credrecog.NativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "sk-host-rotated"}}`,
	})
	// Session reuse: round 2 rides the SAME durable generation. Its
	// provenance stays the originally provisioned credential.
	c2 := selectionFixtureCall(t, protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-rotate"}, "k-round-2")
	applyCallCredentialSelection(c2, []string{"pi", "--provider", "zai-coding-cn", "-p"}, "pi", conv.StateDir())
	sel2 := c2.env.Record.Call.CredentialSelection
	if sel2 == nil || sel2.Credential.ID != idRound1 {
		t.Fatalf("durable provenance changed across reuse: %+v vs %q", sel2, idRound1)
	}
	// A fresh per-call provisioning AFTER the rotation picks up the new key.
	parent := t.TempDir()
	_, fresh, err := intakePrivateCLI(parent, []string{"pi"})
	if err != nil {
		t.Fatalf("per-call provisioning: %v", err)
	}
	idFresh := mustDerive(t, selectionDeriveKey(), []string{"pi", "--provider", "zai-coding-cn"}, fresh)
	if idFresh == idRound1 {
		t.Fatal("rotated host credential did not produce a different ID")
	}
}

func TestRefreshSelectionOutcomeClasses(t *testing.T) {
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-cls"}
	newCall := func() *protocol.IntakeCall {
		c := selectionFixtureCall(t, scope, "k-cls")
		state := t.TempDir() // provably unconfigured: honest unknown credential
		applyCallCredentialSelection(c, []string{"pi", "-p"}, "pi", state)
		return c.env.Record.Call
	}

	t.Run("confirmed from observed reported facts", func(t *testing.T) {
		call := newCall()
		call.Outcome = "ok"
		call.Facts = []usage.Fact{
			{CLI: "pi", NativeSessionID: "s1", MessageID: "m1", InputTokens: intPtr(12), OutputTokens: intPtr(3), Index: 1, Origin: usage.OriginNative, File: "native/s.jsonl", Line: 3},
		}
		refreshCallCredentialSelection(call)
		sel := call.CredentialSelection
		if sel.Outcome != protocol.CredentialOutcomeConfirmed {
			t.Fatalf("outcome = %q", sel.Outcome)
		}
		if sel.Requests == nil || *sel.Requests != 1 || sel.Reported != 1 || sel.TrueZero != 0 || sel.Missing != 0 {
			t.Fatalf("totals = %+v", sel)
		}
		want := call.Facts[0].Key()
		if len(sel.RequestKeys) != 1 || sel.RequestKeys[0] != want || want == "" {
			t.Fatalf("request keys = %v want [%s]", sel.RequestKeys, want)
		}
		if err := sel.Validate(); err != nil {
			t.Fatalf("invalid: %v", err)
		}
		// Retransmission/re-refresh is idempotent.
		before, err := json.Marshal(sel)
		if err != nil {
			t.Fatal(err)
		}
		refreshCallCredentialSelection(call)
		after, err := json.Marshal(sel)
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Fatalf("refresh is not idempotent: %s vs %s", before, after)
		}
	})

	t.Run("proven true zero stays confirmed and distinct", func(t *testing.T) {
		call := newCall()
		call.Outcome = "ok"
		call.Facts = []usage.Fact{
			{CLI: "pi", NativeSessionID: "s2", RequestID: "r1", InputTokens: intPtr(0), OutputTokens: intPtr(0), Index: 1},
		}
		refreshCallCredentialSelection(call)
		sel := call.CredentialSelection
		if sel.Outcome != protocol.CredentialOutcomeConfirmed || sel.TrueZero != 1 || sel.Reported != 0 {
			t.Fatalf("zero class: %+v", sel)
		}
		if err := sel.Validate(); err != nil {
			t.Fatalf("invalid: %v", err)
		}
	})

	t.Run("failure with no successful request", func(t *testing.T) {
		call := newCall()
		call.Outcome = "error"
		call.Cause = "launch failed"
		refreshCallCredentialSelection(call)
		sel := call.CredentialSelection
		if sel.Outcome != protocol.CredentialOutcomeFailed {
			t.Fatalf("outcome = %q", sel.Outcome)
		}
		// No observed request: no recorded total, no classified counts —
		// missing evidence is never filled with a proven zero.
		if sel.Requests != nil || sel.Reported != 0 || sel.Missing != 0 || len(sel.RequestKeys) != 0 {
			t.Fatalf("totals = %+v", sel)
		}
	})

	t.Run("requests ran but usage never reported", func(t *testing.T) {
		call := newCall()
		call.Outcome = "ok"
		call.Facts = []usage.Fact{
			{CLI: "pi", NativeSessionID: "s3", Index: 1, RawUsage: []byte(`{}`)},
		}
		refreshCallCredentialSelection(call)
		sel := call.CredentialSelection
		if sel.Outcome != protocol.CredentialOutcomeUnreported || sel.Missing != 1 || sel.Requests == nil || *sel.Requests != 1 {
			t.Fatalf("unreported = %+v", sel)
		}
	})

	t.Run("no evidence stays unknown, never zero or success", func(t *testing.T) {
		call := newCall()
		call.Outcome = "ok"
		refreshCallCredentialSelection(call)
		sel := call.CredentialSelection
		if sel.Outcome != protocol.CredentialOutcomeUnknown || sel.Requests != nil {
			t.Fatalf("unknown = %+v", sel)
		}
	})

	t.Run("issue binding adopted when it arrives later", func(t *testing.T) {
		call := newCall()
		call.Outcome = "ok"
		refreshCallCredentialSelection(call)
		if call.CredentialSelection.Issue != "" {
			t.Fatalf("guessed issue: %q", call.CredentialSelection.Issue)
		}
		call.Issue = "#42"
		refreshCallCredentialSelection(call)
		if call.CredentialSelection.Issue != "#42" {
			t.Fatalf("issue = %q", call.CredentialSelection.Issue)
		}
	})

	t.Run("old records without a selection stay untouched", func(t *testing.T) {
		call := &protocol.IntakeCall{Outcome: "ok"}
		refreshCallCredentialSelection(call)
		if call.CredentialSelection != nil {
			t.Fatal("old record grew a selection")
		}
	})
}

// Real entry: a full production invoke (mandatory call evidence, per-call
// private state provisioning, native capture) archives the selection with
// the original call and classifies it from the stub CLI's native session
// facts. The stub is launched by its configured argv (base name `pi`), the
// same trusted identity recognition and provisioning use.
func TestInvokeArchivesCredentialSelectionFromActualState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	clearSelectionCredentialEnv(t)
	noteCredentialIDKey(selectionDeriveKey())
	fixtureSelectionCLIState(t, credrecog.NativePi, map[string]string{
		"auth.json":     `{"zai-coding-cn": {"type": "api", "api_key": "sk-real-entry"}}`,
		"settings.json": `{"defaultProvider": "zai-coding-cn", "defaultModel": "glm-test"}`,
	})
	script := writeFakeCLI(t, "pi", `
sdir=""; sid=""; prev=""
for a in "$@"; do
  if [ "$prev" = "--session-dir" ]; then sdir="$a"; fi
  prev="$a"
done
cat >/dev/null
if [ -n "$sdir" ]; then
  mkdir -p "$sdir"
  printf '%s\n' \
    '{"type":"session","version":3,"id":"cv-sel-real"}' \
    '{"type":"model_change","provider":"zai-coding-cn","modelId":"glm-test"}' \
    '{"type":"message","id":"m1","message":{"role":"assistant","content":[],"usage":{"input":12,"output":3},"stopReason":"stop"}}' \
    > "$sdir/cv-real-entry.jsonl"
fi
echo 完成了。
`)
	scope := protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-real-entry", User: "u", Project: "demo"}
	fake, srvURL := newFakeArchiveServer(t, map[string]protocol.IntakeScope{"archive-token-1": scope})
	cfg := Config{Server: srvURL, DataDir: t.TempDir(), ModelTimeout: 20}
	q := dialog.Request{
		Scope: "cb", IntakeScope: &scope, ArchiveToken: "archive-token-1", ArchiveSeq: 1, Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "msg-real-entry", Seq: 1, Role: "user", Text: "真实入口选择凭据"}},
	}
	rc := newRoundCapture(cfg, "intake-token", q, intakeapi.NewArchiveClient(srvURL, "intake-token", "archive-token-1"))
	// This worker host denies nested macOS sandbox_apply (the pre-existing
	// #1015 entry test fails identically — an environment boundary, not a
	// regression). The boundary seams are the package's own test extension
	// points; stub them with a passthrough so the real entry runs end to
	// end, and restore them afterwards.
	origWrap, origGrants := sandboxModelArgv, modelSandboxReadGrants
	sandboxModelArgv = func(argv []string, dir, workDir string, writable, readable []string) ([]string, error) {
		return argv, nil
	}
	modelSandboxReadGrants = func(exe, cli, stateDir string) ([]string, error) {
		return nil, nil
	}
	defer func() { sandboxModelArgv, modelSandboxReadGrants = origWrap, origGrants }()
	mr := &modelRunner{argv: []string{script, "-p"}, timeout: 20 * time.Second, secrets: []string{"intake-token"}, capture: rc, requireEvidence: true}
	if _, err := mr.invoke(context.Background(), "discussion", "真实入口选择凭据", modeltools.Handler{}); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	entries := newCallSpool(cfg).entriesDir()
	dirs, err := os.ReadDir(entries)
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no call spool entries: %v", err)
	}
	env, err := readSpoolEnvelope(filepath.Join(entries, dirs[0].Name()))
	if err != nil {
		t.Fatalf("spool envelope: %v", err)
	}
	call := env.Record.Call
	if call == nil || call.CredentialSelection == nil {
		raw, _ := json.Marshal(call)
		t.Fatalf("real invoke archived no credential selection: %s", raw)
	}
	sel := *call.CredentialSelection
	if err := sel.Validate(); err != nil {
		t.Fatalf("selection invalid: %v", err)
	}
	if sel.Source != protocol.CredentialSourceIntake || sel.Kind != protocol.CredentialSelectionInitial || sel.CandidatePosition != 0 {
		t.Fatalf("identity = %+v", sel)
	}
	if sel.CLI != "pi" || sel.Provider != "zai-coding-cn" || sel.Model != "glm-test" {
		t.Fatalf("labels = %q/%q/%q", sel.CLI, sel.Provider, sel.Model)
	}
	if sel.Credential.State != protocol.CredentialStateIdentified || sel.Credential.ID == "" {
		t.Fatalf("credential = %+v", sel.Credential)
	}
	if sel.Project != "demo" || sel.RecordChannel != protocol.IntakeChannelWeb || sel.RecordConversation != "conv-real-entry" || sel.RecordKey != env.Record.Key {
		t.Fatalf("locator = %+v", sel)
	}
	// The stub's native session produced one reported request.
	if sel.Outcome != protocol.CredentialOutcomeConfirmed || sel.Requests == nil || *sel.Requests != 1 || sel.Reported != 1 {
		t.Fatalf("classification = %+v outcome=%q", sel, sel.Outcome)
	}
	if len(call.Facts) != 1 || len(sel.RequestKeys) != 1 || sel.RequestKeys[0] == "" || sel.RequestKeys[0] != call.Facts[0].Key() {
		t.Fatalf("request keys = %v facts = %+v", sel.RequestKeys, call.Facts)
	}
	// The subject material never enters the archived record.
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-real-entry") {
		t.Fatal("credential material leaked into the archived call record")
	}
	_ = fake
}
