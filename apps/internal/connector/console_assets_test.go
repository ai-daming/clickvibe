package connector

import (
	"net/http"
	"strings"
	"testing"
)

// The console page is split into embedded assets by responsibility. The
// served page must reference them so the loading mechanism is real, and the
// assets must carry the console's cache and sniffing contract.
func TestConsoleAssetsServed(t *testing.T) {
	srv := newTestServer(t, nil, "")
	c := newClient(t, srv)
	for _, tc := range []struct{ path, ct string }{
		{"/console.css", "text/css"},
		{"/console.js", "text/javascript"},
		{"/collaboration.js", "text/javascript"},
	} {
		res, body := c.do("GET", tc.path, "", "", "")
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", tc.path, res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, tc.ct) {
			t.Fatalf("%s: content type %q, want %s", tc.path, ct, tc.ct)
		}
		if res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: the console hot-upgrades, assets must not be cached", tc.path)
		}
		if res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: missing nosniff", tc.path)
		}
		if len(body) == 0 {
			t.Fatalf("%s: empty asset", tc.path)
		}
	}
	// Assets are only reachable by GET; a write verb must not touch them.
	res, _ := c.do("POST", "/console.js", "application/json", "{}", "")
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("console assets must refuse non-GET, got %d", res.StatusCode)
	}

	_, html := c.do("GET", "/", "", "", "")
	for _, ref := range []string{`/console.css`, `/console.js`, `/collaboration.js`} {
		if !strings.Contains(string(html), ref) {
			t.Fatalf("served page must reference %s so the split is real", ref)
		}
	}
	// The discussion flow, the detail container and the logs jump entry keep
	// their IDs: the real-browser acceptance drives these selectors.
	for _, id := range []string{"discussion-form", "discussion-messages", "discussion-send",
		"item-detail", "logs-project", "logs-issue", "logs-collab"} {
		if !strings.Contains(string(html), `id="`+id+`"`) {
			t.Fatalf(`served page must keep id="%s"`, id)
		}
	}
}

// The collaboration view is read-only by contract: it fetches one GET path
// through the shared api() helper (which only sends a write when handed a
// body, which the module never passes), and renders exclusively through DOM
// text nodes — no HTML built from strings.
func TestCollaborationViewReadOnly(t *testing.T) {
	srv := newTestServer(t, nil, "")
	_, js := newClient(t, srv).do("GET", "/collaboration.js", "", "", "")
	s := string(js)
	if !strings.Contains(s, "/api/logs/collaboration") {
		t.Fatal("collaboration view must query /api/logs/collaboration")
	}
	for _, forbidden := range []string{"POST", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("collaboration view must never write or build HTML from strings: contains %q", forbidden)
		}
	}
}
