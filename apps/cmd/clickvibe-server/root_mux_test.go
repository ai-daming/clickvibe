package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
)

// TestRootMuxGuardRegression drives the production outer wiring (rootMux) on
// a real TCP listener: illegal console paths must be answered by the guard's
// first-response 404 — no Location, never a 30x ServeMux cleaning redirect,
// and never index.html — while service namespaces and legal page paths keep
// their dispatch (issue #1134 binary-entry gap).
func TestRootMuxGuardRegression(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "inner:"+r.URL.Path)
	})
	intake := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "intake")
	})
	h := rootMux(inner, intake)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	base := "http://" + ln.Addr().String()

	// ErrUseLastResponse exposes the first response without following any
	// redirect, so the assertion sees exactly what the wire carried.
	client := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	illegal := []string{
		"/app/../projects/demo",
		"/projects//demo", "/projects/./demo",
		"/projects/demo/%2e%2e/chats", "/projects/%2e%2e/chats",
		"/projects/demo/chats/%00", "/projects/de%00mo/chats",
		"//projects/demo", "/projects/demo/chats/c1/extra/../..",
	}
	for _, path := range illegal {
		t.Run("illegal "+path, func(t *testing.T) {
			resp, err := client.Get(base + path)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", resp.StatusCode)
			}
			if loc := resp.Header.Get("Location"); loc != "" {
				t.Fatalf("Location = %q, want none", loc)
			}
			if strings.Contains(string(body), "inner:") {
				t.Fatalf("body reached the inner dispatch: %q", body)
			}
		})
	}

	legal := []string{
		"/", "/projects/demo", "/projects/demo/workbench", "/projects/demo/chats/c1",
		"/projects/de%20mo/chats/c%2F1", "/system/overview",
		"/assets/app.js", "/api/v1/projects",
	}
	for _, path := range legal {
		t.Run("legal "+path, func(t *testing.T) {
			resp, err := client.Get(base + path)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200 (inner dispatch)", resp.StatusCode)
			}
			if !strings.HasPrefix(string(body), "inner:") {
				t.Fatalf("body did not reach the console handler: %q", body)
			}
		})
	}

	t.Run("intake registry keeps its prefix", func(t *testing.T) {
		resp, err := client.Get(base + intakeapi.Prefix + "records")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusTeapot {
			t.Fatalf("status = %d, want intake dispatch", resp.StatusCode)
		}
	})
}

// TestRootMuxWithoutIntake pins the wiring when no Intake endpoint is
// configured: the /api/v1/intake/ prefix must still fall through to the
// console handler rather than being registered on its own.
func TestRootMuxWithoutIntake(t *testing.T) {
	h := rootMux(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "inner:"+r.URL.Path)
	}), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, intakeapi.Prefix+"records", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "inner:"+intakeapi.Prefix+"records" {
		t.Fatalf("intake prefix misrouted without a registry: %d %q", rec.Code, rec.Body.String())
	}
}

// TestRootMuxWithNilTypedRegistry pins the production shape of the wiring:
// main passes channels.Registry as an http.Handler interface even when the
// *intakeapi.Registry inside it is nil (Intake not configured), so the typed
// nil must not register the Intake prefix over the console handler.
func TestRootMuxWithNilTypedRegistry(t *testing.T) {
	var reg *intakeapi.Registry // nil, production type
	var intake http.Handler = reg
	if intake == nil {
		t.Fatal("precondition: nil registry must arrive as a non-nil interface")
	}
	h := rootMux(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "inner:"+r.URL.Path)
	}), intake)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, intakeapi.Prefix+"records", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "inner:"+intakeapi.Prefix+"records" {
		t.Fatalf("nil typed registry misrouted the intake prefix: %d %q", rec.Code, rec.Body.String())
	}
}
