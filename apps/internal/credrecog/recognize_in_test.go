package credrecog

// Issue #1194: RecognizeIn recognizes the credential actually in effect for
// one real launch or call against ITS OWN private CLI state directory — the
// post-provisioning copy — instead of the ambient host source. The evidence
// rules stay exactly Recognize's; only the source boundary moves.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRecognizeInReadsTheGivenStateDirNotTheAmbientSource(t *testing.T) {
	const key = "sk-fixture-recognize-in"
	clearCredentialEnv(t)

	// The ambient source (PrivateCLISourceDir) holds a DIFFERENT credential
	// than the launch's own state dir: recognition must report the state
	// dir's credential, never the ambient one.
	ambient := fixtureCLIState(t, NativeCodex, map[string]string{
		"auth.json": `{"OPENAI_API_KEY": "sk-ambient-not-the-launch"}`,
	})
	launchDir := t.TempDir()
	writeFile := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(launchDir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(launchDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("auth.json", `{"OPENAI_API_KEY": "`+key+`"}`)
	_ = ambient // ambient exists; RecognizeIn must not read it

	ev := RecognizeIn([]string{"codex", "exec", "-m", "gpt-5"}, launchDir)
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.CLI != NativeCodex || ev.Model != "gpt-5" {
		t.Fatalf("launch state recognition = %+v", ev)
	}
	ref := ev.Ref(protocol.DeriveCredentialIDKey([]byte("ops-channel-derived-key-material-0123456789")))
	if ref.State != protocol.CredentialStateIdentified || ref.ID == "" {
		t.Fatalf("ref = %+v", ref)
	}
	if err := ref.Validate(); err != nil {
		t.Fatalf("ref validate: %v", err)
	}
}

func TestRecognizeInConservativeConclusions(t *testing.T) {
	clearCredentialEnv(t)
	// A state dir whose credential sources are provably absent is
	// unconfigured, not unknown-by-guess.
	empty := fixtureCLIState(t, NativeCodex, nil)
	if ev := RecognizeIn([]string{"codex", "exec"}, empty); ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("empty state dir state = %q", ev.State)
	}
	// A corrupt auth.json stays read-failed.
	corrupt := fixtureCLIState(t, NativeCodex, map[string]string{"auth.json": "{oops"})
	if ev := RecognizeIn([]string{"codex", "exec"}, corrupt); ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("corrupt state = %+v", ev)
	}
	// An empty dir argument means no recognition ran: read-failed, never a
	// fallback to the ambient source.
	if ev := RecognizeIn([]string{"codex", "exec"}, ""); ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("empty dir arg = %+v", ev)
	}
	// A relative dir argument is not a launch state boundary.
	if ev := RecognizeIn([]string{"codex", "exec"}, "sessions/g1"); ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("relative dir arg = %+v", ev)
	}
	// An unsupported CLI stays unsupported.
	if ev := RecognizeIn([]string{"other-cli", "run"}, t.TempDir()); ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnsupported {
		t.Fatalf("unsupported CLI = %+v", ev)
	}
}
