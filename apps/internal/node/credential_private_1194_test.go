package node

// Issue #1194 wave A, transport side: the producer's Private hint becomes
// a durable pending-entry marker and the private ingress kind on the wire
// — the kind an old Server validates strictly and rejects with 400 before
// staging any byte — while the logged event JSON carries no trace of it.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func Test1194PrivateIngressWireKind(t *testing.T) {
	t.Parallel()
	var putKinds []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/artifact", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			putKinds = append(putKinds, r.URL.Query().Get("kind"))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewClient(srv.URL, "token", "claim-1194", t.TempDir())
	body := `{"version":1,"kind":"launch"}`
	if _, err := c.ArchiveArtifact(t.Context(), p.Event{Kind: p.OriginalKind, ID: "priv-1", Private: true}, strings.NewReader(body), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ArchiveArtifact(t.Context(), p.Event{Kind: p.OriginalKind, ID: "plain-1"}, strings.NewReader(body+"plain"), ""); err != nil {
		t.Fatal(err)
	}
	if len(putKinds) != 2 || putKinds[0] != p.OriginalPrivateKind || putKinds[1] != p.OriginalKind {
		t.Fatalf("wire kinds: %v", putKinds)
	}
}
