package connector

// #599: the console's long-term keep action rides the shared POST
// contract — authenticated, same-site, application/json — and delegates
// to the desk's PinArtifact. Every artifact state answers distinctly:
// success 200 {"ok":true}, an unknown digest 404, an expired one 410, a
// damaged archive 500, and a missing credential 401 — each with one
// bounded reason.

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestArtifactPinRoute(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	srv := newTestServer(t, func(d *mockDesk) {}, "")
	c := newClient(t, srv)

	// Success: JSON body {}, basic auth, 200 {"ok":true}.
	res, raw := c.do("POST", "/api/logs/artifact/pin?project=demo&issue=i1&digest="+digest, "application/json", "{}", "alice")
	if res.StatusCode != 200 {
		t.Fatalf("pin: status %d body %s", res.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out["ok"] != true {
		t.Fatalf("pin: body %s err %v", raw, err)
	}

	// Unknown digest: 404 with a JSON reason.
	res, raw = c.do("POST", "/api/logs/artifact/pin?project=demo&issue=i1&digest=zz", "application/json", "{}", "alice")
	if res.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), "error") {
		t.Fatalf("bad digest: status %d body %s", res.StatusCode, raw)
	}

	// Gone: 410 with a JSON reason.
	srv2 := newTestServer(t, func(d *mockDesk) { d.pinErr = protocol.ErrArtifactGone }, "")
	c2 := newClient(t, srv2)
	res, raw = c2.do("POST", "/api/logs/artifact/pin?project=demo&issue=i1&digest="+digest, "application/json", "{}", "alice")
	if res.StatusCode != http.StatusGone || !strings.Contains(string(raw), "error") {
		t.Fatalf("gone: status %d body %s", res.StatusCode, raw)
	}

	// Corrupt: 500 with a JSON reason.
	srv3 := newTestServer(t, func(d *mockDesk) { d.pinErr = protocol.ErrArtifactCorrupt }, "")
	c3 := newClient(t, srv3)
	res, raw = c3.do("POST", "/api/logs/artifact/pin?project=demo&issue=i1&digest="+digest, "application/json", "{}", "alice")
	if res.StatusCode != http.StatusInternalServerError || !strings.Contains(string(raw), "error") {
		t.Fatalf("corrupt: status %d body %s", res.StatusCode, raw)
	}

	// Not-exist from the desk: 404.
	srv4 := newTestServer(t, func(d *mockDesk) { d.pinErr = os.ErrNotExist }, "")
	c4 := newClient(t, srv4)
	res, raw = c4.do("POST", "/api/logs/artifact/pin?project=demo&issue=i1&digest="+digest, "application/json", "{}", "alice")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("missing: status %d body %s", res.StatusCode, raw)
	}

	// The JSON content-type contract: a form post is refused 415.
	res, _ = c.do("POST", "/api/logs/artifact/pin?project=demo&issue=i1&digest="+digest, "application/x-www-form-urlencoded", "a=1", "alice")
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form pin: status %d", res.StatusCode)
	}

	// Unauthenticated access is refused by the parent Server's BasicAuth
	// before the connector is reached; that 401 is covered end to end by
	// the server package's TestArtifactPinRouteAuth.
}
