package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
)

// The board-read observation endpoints are connector routes mounted under
// the parent server's console login gate. These tests exercise the real
// server+connector stack (not the connector's mock Desk) for the auth
// contract and the corrupt-archive failure path that only the real archive
// can produce. The optional in-site login (#995) is enabled here so the
// gating assertions keep their force.
func boardReadHTTPEnv(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	s, _, _, _ := setup(t, false)
	s.EnableConsoleLogin()
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	h := s.Handler("exec-secret", "admin", "pw", ui)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, boardReadsDir(s.root)
}

func TestBoardReadConnectorRoutesRequireConsoleAuth(t *testing.T) {
	t.Parallel()
	srv, _ := boardReadHTTPEnv(t)
	client := srv.Client()
	for _, path := range []string{"/api/board-reads", "/api/board-reads/export"} {
		// No credentials and wrong credentials both hit the console login
		// gate before the connector runs, without ever challenging Basic.
		for _, creds := range [][2]string{{"", ""}, {"admin", "wrong"}, {"who", "pw"}} {
			req, err := http.NewRequest("GET", srv.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if creds[0] != "" {
				req.SetBasicAuth(creds[0], creds[1])
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s creds %v: status %d, want 401", path, creds, res.StatusCode)
			}
			if strings.Contains(res.Header.Get("WWW-Authenticate"), "Basic") {
				t.Fatalf("%s: unexpected Basic challenge", path)
			}
		}

		// The agent execution token is not a console credential: Bearer
		// auth must be rejected the same way, never elevated to the
		// observation endpoints.
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer exec-secret")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: execution token accepted, status %d", path, res.StatusCode)
		}

		// Valid console credentials serve the endpoint; the empty archive
		// stays an empty result on both routes.
		req, _ = http.NewRequest("GET", srv.URL+path, nil)
		req.SetBasicAuth("admin", "pw")
		res, err = client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		bodyB, _ := io.ReadAll(res.Body)
		res.Body.Close()
		body := strings.Builder{}
		body.Write(bodyB)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: admin status %d body %s", path, res.StatusCode, body.String())
		}
	}
}

func TestBoardReadConnectorRoutesCorruptArchive(t *testing.T) {
	t.Parallel()
	srv, dir := boardReadHTTPEnv(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	client := srv.Client()
	for _, path := range []string{"/api/board-reads", "/api/board-reads/export?limit=5"} {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.SetBasicAuth("admin", "pw")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		rawB, _ := io.ReadAll(res.Body)
		res.Body.Close()
		raw := strings.Builder{}
		raw.Write(rawB)
		if res.StatusCode != http.StatusInternalServerError {
			t.Fatalf("%s: corrupt archive status %d body %s", path, res.StatusCode, raw.String())
		}
		if strings.Contains(raw.String(), "broken") || strings.Contains(raw.String(), string(filepath.Separator)) {
			t.Fatalf("%s: failure response must be redacted: %s", path, raw.String())
		}
		if path != "/api/board-reads" && !strings.Contains(res.Header.Get("Content-Type"), "application/json") {
			// The export must fail before committing download headers:
			// a JSON error, never a truncated "complete" NDJSON body.
			t.Fatalf("%s: failed export content type %q", path, res.Header.Get("Content-Type"))
		}
	}
}
