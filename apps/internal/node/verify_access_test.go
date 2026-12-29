package node

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const verifyToken = "secret-runner-token"

func verifyHandler(t *testing.T, code int, body string, seenAuth *string, moved *bool) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/verify", func(w http.ResponseWriter, r *http.Request) {
		if seenAuth != nil {
			*seenAuth = r.Header.Get("Authorization")
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		if moved != nil {
			*moved = true
		}
		_, _ = w.Write([]byte("leaked"))
	})
	return mux
}

func TestVerifyServerReadyWithCounts(t *testing.T) {
	seen := ""
	srv := httptest.NewServer(verifyHandler(t, 200, `{"projects":2,"issues":3}`, &seen, nil))
	defer srv.Close()
	view, err := VerifyServer(context.Background(), srv.URL, verifyToken)
	if err != nil {
		t.Fatal(err)
	}
	if view.Projects != 2 || view.Issues == nil || *view.Issues != 3 {
		t.Fatalf("got %+v", view)
	}
	if seen != "Bearer "+verifyToken {
		t.Fatalf("token did not travel as the single Bearer header: %q", seen)
	}
}

func TestVerifyServerOmittedIssueCountStaysUnknown(t *testing.T) {
	srv := httptest.NewServer(verifyHandler(t, 200, `{"projects":1}`, nil, nil))
	defer srv.Close()
	view, err := VerifyServer(context.Background(), srv.URL, verifyToken)
	if err != nil {
		t.Fatal(err)
	}
	if view.Issues != nil {
		t.Fatalf("omitted count must stay unknown, got %d", *view.Issues)
	}
}

func TestVerifyServerRejectsBadIdentity(t *testing.T) {
	srv := httptest.NewServer(verifyHandler(t, 401, "execution authentication required", nil, nil))
	defer srv.Close()
	_, err := VerifyServer(context.Background(), srv.URL, "wrong")
	if err == nil || !strings.Contains(err.Error(), ErrVerifyUnauthorized.Error()) {
		t.Fatalf("want unauthorized, got %v", err)
	}
}

func TestVerifyServerLegacyBuildStaysUnsupported(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusMovedPermanently} {
		srv := httptest.NewServer(verifyHandler(t, code, "", nil, nil))
		_, err := VerifyServer(context.Background(), srv.URL, verifyToken)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), ErrVerifyUnsupported.Error()) {
			t.Fatalf("code %d: want unsupported, got %v", code, err)
		}
	}
}

func TestVerifyServerNeverFollowsRedirect(t *testing.T) {
	moved := false
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/verify", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/moved", http.StatusFound)
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		moved = true
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if _, err := VerifyServer(context.Background(), srv.URL, verifyToken); err == nil || !strings.Contains(err.Error(), ErrVerifyUnsupported.Error()) {
		t.Fatalf("want unsupported for a redirect answer, got %v", err)
	}
	if moved {
		t.Fatal("the credential-bearing request must never follow a redirect")
	}
}

func TestVerifyServerUnreachableKeepsTypedCause(t *testing.T) {
	srv := httptest.NewServer(http.NewServeMux())
	url := srv.URL
	srv.Close()
	_, err := VerifyServer(context.Background(), url, verifyToken)
	if err == nil || !strings.Contains(err.Error(), ErrVerifyUnreachable.Error()) {
		t.Fatalf("want unreachable, got %v", err)
	}
	if strings.Contains(err.Error(), verifyToken) {
		t.Fatal("the token must never appear in a failure message")
	}
}

func TestVerifyServerTypedInputErrors(t *testing.T) {
	if _, err := VerifyServer(context.Background(), "", verifyToken); err == nil || !strings.Contains(err.Error(), ErrVerifyUnreachable.Error()) {
		t.Fatalf("empty address: got %v", err)
	}
	srv := httptest.NewServer(verifyHandler(t, 200, `{}`, nil, nil))
	defer srv.Close()
	if _, err := VerifyServer(context.Background(), srv.URL, ""); err == nil || !strings.Contains(err.Error(), ErrVerifyUnauthorized.Error()) {
		t.Fatalf("empty token: got %v", err)
	}
}

func TestVerifyServerHonoursCallerDeadline(t *testing.T) {
	srv := httptest.NewServer(verifyHandler(t, 200, `{}`, nil, nil))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := VerifyServer(ctx, srv.URL, verifyToken); err == nil || !strings.Contains(err.Error(), ErrVerifyUnreachable.Error()) {
		t.Fatalf("cancelled context must stay unreachable, got %v", err)
	}
}

var _ = p.VerifyAccess{}
