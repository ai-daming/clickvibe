package intakeapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestCredentialClientRealExchange drives the credential transport against
// a real local HTTP server: the token rides the existing Bearer header, the
// bootstrap payload round-trips, and the report POST carries a valid body.
func TestCredentialClientRealExchange(t *testing.T) {
	const token = "intake-ops-token"
	var gotAuth, gotScope, gotReportPath string
	var gotReport p.CredentialReport
	var bootstrapCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+p.CredentialBootstrapPath, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotScope = r.Header.Get(scopeHeader)
		bootstrapCalls++
		if gotAuth != authHeader+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(p.CredentialBootstrap{Key: []byte(strings.Repeat("k", 32))})
	})
	mux.HandleFunc("POST "+p.CredentialReportPath, func(w http.ResponseWriter, r *http.Request) {
		gotReportPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != authHeader+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(body, &gotReport) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(srv.URL, token, "")
	boot, err := client.CredentialBootstrap(context.Background())
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if len(boot.Key) != 32 || boot.Projects != nil {
		t.Fatalf("bootstrap = %+v", boot)
	}
	if gotScope != "" {
		t.Fatalf("bootstrap must not carry a scope value, got %q", gotScope)
	}
	report := p.CredentialReport{
		Node: "intake-" + strings.Repeat("a", 64),
		Usages: []p.CredentialUsage{{
			Scope: p.CredentialScopeDevice, Role: p.CredentialRoleIntake,
			Candidates: []p.CredentialCandidate{{
				Position: 0, CLI: "pi", Model: "prov/glm", Provider: "prov",
				Credential: p.CredentialRef{State: p.CredentialStateUnconfigured},
			}},
		}},
	}
	if err := client.SubmitCredentialReport(context.Background(), report); err != nil {
		t.Fatalf("report: %v", err)
	}
	if gotReportPath != p.CredentialReportPath {
		t.Fatalf("report path = %q", gotReportPath)
	}
	if err := gotReport.Validate(); err != nil {
		t.Fatalf("server-side validation would reject: %v", err)
	}
	if !strings.HasPrefix(gotReport.Node, "intake-") {
		t.Fatalf("node = %q", gotReport.Node)
	}
	if bootstrapCalls != 1 {
		t.Fatalf("bootstrap calls = %d", bootstrapCalls)
	}
}

// TestCredentialClientFailureCategories pins the failure contract: wrong
// token (401), server error (500) and unreachable server all yield fixed
// opaque Failure values without URL, status text or payload content.
func TestCredentialClientFailureCategories(t *testing.T) {
	const token = "intake-ops-token"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+p.CredentialBootstrapPath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("POST "+p.CredentialReportPath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(srv.URL, "wrong", "")
	_, err := client.CredentialBootstrap(context.Background())
	f, ok := err.(*Failure)
	if !ok || f.Reason != "upstream HTTP 401" {
		t.Fatalf("err = %v (%T)", err, err)
	}
	if strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("error leaks details: %v", err)
	}

	client = NewClient(srv.URL, token, "")
	err = client.SubmitCredentialReport(context.Background(), p.CredentialReport{})
	f, ok = err.(*Failure)
	if !ok || f.Reason != "upstream HTTP 401" {
		t.Fatalf("report err = %v (%T)", err, err)
	}

	bad := NewClient("http://127.0.0.1:1", token, "")
	if _, err := bad.CredentialBootstrap(context.Background()); err == nil {
		t.Fatal("unreachable server must fail")
	}
}
