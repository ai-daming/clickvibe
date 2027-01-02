package node

// Issue #1194 mixed-version follow-up: a Runner rolled back to a release
// without the selection extension must never enumerate a private pending
// entry as ordinary input. The legacy fixture reproduces the pre-change
// queue filter verbatim — the exact pendingEntry of fa193342
// apps/internal/node/artifact_transfer.go, the filter its drain, evidence
// checklist and claim reaping all share — and the rejection fixture answers
// with the pre-change Server's exact 400 diagnostics, so the downgrade
// decision is proven against the real old reader shapes, not assumptions.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// legacyPendingEntry is the verbatim pre-change queue filter (commit
// fa193342, apps/internal/node/artifact_transfer.go, pendingEntry): a
// "pending-" name ending in ".json" or ".artifact". It is what a
// rolled-back Runner's drain enumerates and submits as ordinary input.
func legacyPendingEntry(name string) bool {
	return strings.HasPrefix(name, "pending-") && (strings.HasSuffix(name, ".json") || strings.HasSuffix(name, pendingArtifactSuffix))
}

func Test1194PrivatePendingEntryIsInvisibleToLegacyScanner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	selection := `{"credential_selection":{"id":"sel-rollback"}}`
	dead := NewClient("http://127.0.0.1:1", "token", testClaimKey, dir)
	if _, err := dead.ArchiveArtifact(t.Context(), p.Event{Kind: p.OriginalKind, ID: "sel-ev-rb", Private: true}, strings.NewReader(selection), ""); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var private string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), privatePendingSuffix) {
			continue
		}
		private = e.Name()
		if !e.IsDir() {
			t.Fatalf("private entry %q is not a managed publish directory", private)
		}
	}
	if private == "" {
		t.Fatal("no private-named pending entry was spooled")
	}
	// The legacy filter never enumerates it: a rolled-back Runner's drain
	// cannot submit its bytes to the ordinary ingress, where an old Server
	// would publish them to ordinary readers. Its ordinary-kind event.json
	// is exactly why the name exclusion is the only thing standing between
	// the bytes and the old Server.
	if legacyPendingEntry(private) {
		t.Fatalf("the legacy queue filter enumerates the private entry %q", private)
	}
	var ev p.Event
	if err := json.Unmarshal(mustReadT(t, filepath.Join(dir, private, "event.json")), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Kind != p.OriginalKind {
		t.Fatalf("stored event kind = %s, want the ordinary original kind", ev.Kind)
	}
	if _, err := os.Stat(filepath.Join(dir, private, artifactPrivate)); err != nil {
		t.Fatalf("the durable private transport marker is missing: %v", err)
	}
	// This Runner's filter still enumerates the entry, so recovery and the
	// private ingress keep working after rollback recovery.
	if !pendingEntry(private) || !pendingPublish(private) {
		t.Fatalf("pendingEntry=%v pendingPublish=%v, want both true", pendingEntry(private), pendingPublish(private))
	}
	// A control: the legacy filter still enumerates ordinary entries, so
	// the exclusion is specific to the private bytes.
	if !legacyPendingEntry("pending-00000000000000000001-x.artifact") || !legacyPendingEntry("pending-00000000000000000002.json") {
		t.Fatal("the legacy fixture no longer matches ordinary entries")
	}
}

func mustReadT(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func Test1194Unrelated400NeverDowngradesOrDiscards(t *testing.T) {
	t.Parallel()
	selection := `{"credential_selection":{"id":"sel-400"}}`
	for _, tc := range []struct {
		name, body string
	}{
		// The same old handler's other pre-write diagnostic: a malformed
		// identity, not an unknown kind.
		{"identity diagnostic", "invalid artifact event identity\n"},
		// An arbitrary malformed-request body: no capability fact in it.
		{"arbitrary diagnostic", "bad request\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			spoolPrivateSelection(t, dir, selection)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					http.Error(w, strings.TrimRight(tc.body, "\n"), http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()
			c := NewClient(srv.URL, "token", testClaimKey, dir)
			if err := c.flush(t.Context()); err == nil {
				t.Fatal("an unanswered private upload must keep the flush failing, not silently drop")
			}
			// An unrelated 400 is not a peer capability fact: the private
			// ingress stays the negotiated default.
			if !c.selectionPeerCapable() {
				t.Fatal("an unrelated 400 must not downgrade the peer capability")
			}
			// The retained evidence is not discarded either: the private
			// entry stays durably pending for a real recovery (the pass
			// stops at the failure, so the ordinary event behind it may
			// still be queued too).
			left, err := pendingAll(dir)
			if err != nil {
				t.Fatal(err)
			}
			var kept bool
			for _, path := range left {
				if strings.HasSuffix(filepath.Base(path), privatePendingSuffix) {
					kept = true
				}
			}
			if !kept {
				t.Fatalf("pending = %v, want the retained private entry", left)
			}
		})
	}
}
