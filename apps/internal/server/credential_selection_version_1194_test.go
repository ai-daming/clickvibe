package server

// Issue #1194 bounded compatibility follow-up: the bootstrap must advertise
// the credential-selection archive version so new nodes keep the selection
// evidence flowing by default, and an old node's bootstrap payload — without
// the field — still decodes, keeping the selection evidence off its wire.
import (
	"net/http"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestCredentialSelectionBootstrapVersion1194(t *testing.T) {
	t.Parallel()
	_, h := credentialEnv(t, credentialIntakeTkn)
	for _, bearer := range []string{credentialRunnerToken, credentialIntakeTkn} {
		w := credentialReq(t, h, "GET", p.CredentialBootstrapPath, "", bearer, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("bootstrap %s: %d %s", bearer, w.Code, w.Body.String())
		}
		var out p.CredentialBootstrap
		credentialDecode(t, w, &out)
		if out.SelectionArchiveVersion != p.CredentialSelectionArchiveVersion {
			t.Fatalf("bootstrap selection version: %d want %d", out.SelectionArchiveVersion, p.CredentialSelectionArchiveVersion)
		}
	}
}
