package github

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

const intakeFixtureToken = "ghp_FIXTURE_INTAKE_TOKEN"
const intakeSecretPayloadMark = "SECRET-INTAKE-PAYLOAD-MARKER"

// intakeLoopbackTLS generates a throwaway CA and a server certificate valid
// for 127.0.0.1 so the loopback tests exercise the production TLS handshake.
func intakeLoopbackTLS(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "clickvibe intake test ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return tls.Certificate{Certificate: [][]byte{serverDER, caDER}, PrivateKey: serverKey}, roots
}

// intakeTLSServer runs an HTTP server over the fixture TLS certificate on
// 127.0.0.1 and returns its base URL. alpn is offered verbatim to the client
// so tests can pin what the transport may negotiate.
func intakeTLSServerWithAlpn(t *testing.T, cert tls.Certificate, alpn []string, handler http.HandlerFunc) *url.URL {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler:           handler,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, NextProtos: alpn},
		ReadHeaderTimeout: 5 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.ServeTLS(listener, "", "")
	}()
	t.Cleanup(func() {
		server.Close()
		<-done
	})
	return &url.URL{Scheme: "https", Host: listener.Addr().String()}
}

func intakeTLSServer(t *testing.T, cert tls.Certificate, handler http.HandlerFunc) *url.URL {
	return intakeTLSServerWithAlpn(t, cert, []string{"http/1.1"}, handler)
}

// intakeTokenGH installs a fake gh that serves exactly one auth token lookup
// with the fixture token and records the invocation in the counter file.
func intakeTokenGH(t *testing.T, counter string) {
	t.Helper()
	countingGH(t, counter, `
[ "$# $1 $2 $3 $4" = '4 auth token --hostname github.com' ] || exit 31
[ "$GH_CONFIG_DIR" = '/cfg/repo' ] && [ -z "$GH_TOKEN$GH_ENTERPRISE_TOKEN$GH_HOST" ] || exit 32
# ApplyEnv merges the ambient NO_PROXY entries, exactly as the gh CLI sees them.
[ "$HTTPS_PROXY" = 'http://proxy.test:8080' ] || exit 33
case ",$NO_PROXY," in *',127.0.0.1,'*|*',localhost,'*|*',ambient.example.test,'*) ;; *) exit 34 ;; esac
printf '%s\n' "`+intakeFixtureToken+`"
`)
	t.Setenv("GH_TOKEN", "ambient-fixture")
	t.Setenv("GH_HOST", "unexpected.example.test")
	t.Setenv("GH_CONFIG_DIR", "/ambient/credential")
	t.Setenv("NO_PROXY", "ambient.example.test")
}

func intakeTestClient(t *testing.T, cert tls.Certificate, roots *x509.CertPool) *Client {
	t.Helper()
	client := New(nil)
	client.Proxy = config.Proxy{URL: "http://proxy.test:8080"}
	client.intakeTLSRoots = roots
	return client
}

func assertBoundedRedactedLine(t *testing.T, message string) {
	t.Helper()
	if strings.ContainsAny(message, "\r\n\t") {
		t.Fatalf("diagnostic kept raw line structure: %q", message)
	}
	if strings.Contains(message, intakeFixtureToken) || strings.Contains(message, intakeSecretPayloadMark) {
		t.Fatalf("diagnostic leaked credential or payload material: %q", message)
	}
	if len([]rune(message)) > 2048 {
		t.Fatalf("diagnostic exceeded a bounded length: %d runes", len([]rune(message)))
	}
}

func TestCreateIntakeIssueSinglePostOverLoopbackTLS(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	counter := filepath.Join(t.TempDir(), "calls")
	intakeTokenGH(t, counter)

	var requests atomic.Int32
	server := intakeTLSServer(t, cert, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/repos/example/repo/issues" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+intakeFixtureToken {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		var payload struct {
			Title  string   `json:"title"`
			Body   string   `json:"body"`
			Labels []string `json:"labels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode payload: %v", err)
		}
		if payload.Title != `@title {owner} = "quoted"` || payload.Body != "line1\n"+intakeSecretPayloadMark ||
			strings.Join(payload.Labels, ",") != "ready" {
			t.Errorf("unexpected payload: %+v", payload)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"number":23,"html_url":"https://github.com/Example/Repo/issues/23","title":"GitHub Title","labels":[{"name":"ready"},{"name":"triage"}]}`)
	})
	client := intakeTestClient(t, cert, roots)
	client.intakeAPIBaseOverride = server.String()
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo", RequiredLabel: "ready"}

	got, err := client.CreateIntakeIssue(t.Context(), repo, `@title {owner} = "quoted"`, "line1\n"+intakeSecretPayloadMark)
	if err != nil {
		t.Fatal(err)
	}
	if got.Number != 23 || got.URL != "https://github.com/Example/Repo/issues/23" ||
		got.Title != "GitHub Title" || strings.Join(got.Labels, ",") != "ready,triage" {
		t.Fatalf("unexpected created issue: %+v", got)
	}
	if requests.Load() != 1 {
		t.Fatalf("server saw %d requests, want exactly one POST", requests.Load())
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("gh calls = %d, want exactly one auth token lookup", calls)
	}
}

func TestCreateIntakeIssueStaysOnHTTP1WhenServerOffersH2(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	counter := filepath.Join(t.TempDir(), "calls")
	intakeTokenGH(t, counter)

	// The server advertises h2 first: the single-shot create must still come
	// in on HTTP/1.1, because Go's HTTP/2 stack replays replayable POSTs on
	// REFUSED_STREAM / qualifying GOAWAY even on a fresh connection.
	var requests atomic.Int32
	server := intakeTLSServerWithAlpn(t, cert, []string{"h2", "http/1.1"}, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.ProtoMajor != 1 {
			t.Errorf("create arrived over %s", r.Proto)
		}
		if r.TLS == nil || r.TLS.NegotiatedProtocol == "h2" {
			t.Errorf("h2 ALPN was negotiated: %q", r.TLS.NegotiatedProtocol)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"number":23,"html_url":"https://github.com/Example/Repo/issues/23","title":"GitHub Title","labels":[]}`)
	})
	client := intakeTestClient(t, cert, roots)
	client.intakeAPIBaseOverride = server.String()
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	if _, err := client.CreateIntakeIssue(t.Context(), repo, "Title", "Body"); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 || callCount(t, counter) != 1 {
		t.Fatalf("requests=%d ghCalls=%d, want exactly one of each", requests.Load(), callCount(t, counter))
	}
}

// TestIntakeHTTP2BaselineReproduction runs the pre-fix configuration (h2
// allowed, GetBody populated) against the same h2-offering server to prove
// the regression test above discriminates: the old transport really did
// negotiate h2, so pinning the protocols is load-bearing.
func TestIntakeHTTP2BaselineReproduction(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	var negotiatedMu sync.Mutex
	negotiated := ""
	server := intakeTLSServerWithAlpn(t, cert, []string{"h2", "http/1.1"}, func(w http.ResponseWriter, r *http.Request) {
		negotiatedMu.Lock()
		negotiated = r.TLS.NegotiatedProtocol
		negotiatedMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	})
	legacy := &http.Transport{
		ForceAttemptHTTP2: true, // the removed baseline configuration
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
	}
	client := &http.Client{Transport: legacy, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		server.String()+"/repos/example/repo/issues", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	negotiatedMu.Lock()
	alpn := negotiated
	negotiatedMu.Unlock()
	if resp.ProtoMajor != 2 || alpn != "h2" {
		t.Fatalf("baseline did not negotiate h2: protoMajor=%d alpn=%q", resp.ProtoMajor, alpn)
	}
}

func TestIntakeHTTPClientPinsHTTP1WithoutReplaySupport(t *testing.T) {
	client := New(nil)
	c, err := client.intakeHTTPClient()
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T", c.Transport)
	}
	if transport.Protocols == nil || !transport.Protocols.HTTP1() ||
		transport.Protocols.HTTP2() || transport.Protocols.UnencryptedHTTP2() {
		t.Fatalf("protocols = %v, want a non-nil HTTP/1.1-only pin", transport.Protocols)
	}
	if !transport.DisableKeepAlives {
		t.Fatal("keep-alives must stay disabled")
	}
	repo := config.Repo{Repo: "example/repo"}
	req, err := intakeCreateRequest(t.Context(), "https://api.github.com", repo, "tok", []byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.GetBody != nil {
		t.Fatal("request still carries GetBody replay support")
	}
	if req.Method != http.MethodPost || req.URL.Path != "/repos/example/repo/issues" {
		t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer tok" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := req.Header.Get("X-GitHub-Api-Version"); got != "2022-11-28" {
		t.Fatalf("X-GitHub-Api-Version = %q", got)
	}
}

func TestCreateIntakeIssueUnsentOnPreSendConnectionFailure(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	counter := filepath.Join(t.TempDir(), "calls")
	intakeTokenGH(t, counter)

	// A port that positively refuses every connection: the listener existed
	// only long enough to reserve the address, so the dial fails before any
	// request byte could be written.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	client := intakeTestClient(t, cert, roots)
	client.intakeAPIBaseOverride = "https://" + refused
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	_, err = client.CreateIntakeIssue(t.Context(), repo, "Title", "Body")
	if err == nil || !errors.Is(err, ErrIntakeIssueUnsent) {
		t.Fatalf("err = %v, want ErrIntakeIssueUnsent for a true pre-send failure", err)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("err lost the refused-connection cause: %v", err)
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "dial" {
		t.Fatalf("err lost the typed dial cause: %v", err)
	}
	assertBoundedRedactedLine(t, err.Error())
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("gh calls = %d, want exactly one auth token lookup", calls)
	}
}

// intakeLostReceiptServer accepts one TLS connection, reads the whole request
// (so the client has completed its write) and drops the connection without a
// response, the exact shape of a lost receipt after a completed send. The
// accepted channel receives one value per served request.
func intakeLostReceiptServer(t *testing.T, cert tls.Certificate) (addr string, accepted chan struct{}) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	accepted = make(chan struct{}, 4)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		accepted <- struct{}{}
		tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if tlsConn.HandshakeContext(context.Background()) != nil {
			conn.Close()
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(tlsConn))
		if err != nil {
			tlsConn.Close()
			return
		}
		_, _ = io.Copy(io.Discard, req.Body) // full request read: the POST is complete
		tlsConn.Close()                      // lost receipt: no response at all
	}()
	return listener.Addr().String(), accepted
}

func TestCreateIntakeIssueLostReceiptAfterFullSendStaysAmbiguous(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	counter := filepath.Join(t.TempDir(), "calls")
	intakeTokenGH(t, counter)

	addr, accepted := intakeLostReceiptServer(t, cert)
	client := intakeTestClient(t, cert, roots)
	client.intakeAPIBaseOverride = "https://" + addr
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	_, err := client.CreateIntakeIssue(t.Context(), repo, "Title", "Body")
	if err == nil {
		t.Fatal("lost receipt must fail, got success")
	}
	if errors.Is(err, ErrIntakeIssueUnsent) {
		t.Fatalf("post-send lost receipt must never carry the unsent sentinel: %v", err)
	}
	if !strings.Contains(err.Error(), "outcome uncertain") {
		t.Fatalf("lost receipt lost the ambiguous classification: %v", err)
	}
	assertBoundedRedactedLine(t, err.Error())
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("gh calls = %d, want one auth token lookup", calls)
	}
	// The channel proves the server completed the request read before the
	// client classified the failure; a second POST would need a second
	// accept, which never happens because the transport never replays.
	select {
	case <-accepted:
	default:
		t.Fatal("server never completed the request read")
	}
	if len(accepted) != 0 {
		t.Fatal("client attempted a replayed connection after the lost receipt")
	}
}

func TestCreateIntakeIssuePreservesBaselineTLSFailureText(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	counter := filepath.Join(t.TempDir(), "calls")
	intakeTokenGH(t, counter)

	// A plain HTTP listener answering the TLS handshake with plaintext
	// produces the transport's own baseline TLS diagnostic text.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 64)
		for {
			if _, err := conn.Read(buf); err != nil {
				break
			}
			break // ClientHello arrived: answer in plaintext, then close
		}
		_, _ = conn.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
		time.Sleep(20 * time.Millisecond)
		conn.Close()
	}()
	t.Cleanup(func() { listener.Close() })

	client := intakeTestClient(t, cert, roots)
	client.intakeAPIBaseOverride = "https://" + listener.Addr().String()
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	_, err = client.CreateIntakeIssue(t.Context(), repo, "Title", "Body")
	if err == nil {
		t.Fatal("plaintext answer to a TLS handshake must fail")
	}
	if errors.Is(err, ErrIntakeIssueUnsent) {
		t.Fatalf("a non-transient TLS handshake failure must never carry the unsent sentinel: %v", err)
	}
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "tls") && !strings.Contains(err.Error(), "HTTP response to HTTPS client") {
		t.Fatalf("baseline TLS failure text was not preserved: %v", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("err lost the typed transport cause: %v", err)
	}
	assertBoundedRedactedLine(t, err.Error())
}

func TestCreateIntakeIssueDoesNotFollowRedirects(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	counter := filepath.Join(t.TempDir(), "calls")
	intakeTokenGH(t, counter)

	var requests atomic.Int32
	server := intakeTLSServer(t, cert, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > 1 {
			t.Error("client followed the redirect with a second request")
			return
		}
		w.Header().Set("Location", "https://github.com/Example/Repo/issues/23")
		w.WriteHeader(http.StatusFound)
	})
	client := intakeTestClient(t, cert, roots)
	client.intakeAPIBaseOverride = server.String()
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	_, err := client.CreateIntakeIssue(t.Context(), repo, "Title", "Body")
	var status *intakeHTTPStatusError
	if err == nil || !errors.As(err, &status) || status.status != http.StatusFound {
		t.Fatalf("err = %v, want a typed HTTP 302 status error", err)
	}
	if errors.Is(err, ErrIntakeIssueUnsent) {
		t.Fatalf("redirect response must never carry the unsent sentinel: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("server saw %d requests, want exactly one", requests.Load())
	}
}

func TestCreateIntakeIssueAuthFailureKeepsRedactedCLIDiagnostic(t *testing.T) {
	_, roots := intakeLoopbackTLS(t)
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `
[ "$1" = 'auth' ] || exit 30
printf 'gh: (HTTP 401)\nAuthorization: Bearer fixtureBearerValue\nghp_FIXTURE_TOKEN_VALUE\n' >&2
exit 1
`)
	t.Setenv("GH_TOKEN", "ambient-fixture")

	var diagnostics atomic.Int32
	client := New(nil)
	client.intakeTLSRoots = roots
	client.OnDiagnostic = func(context.Context, Diagnostic) { diagnostics.Add(1) }
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	_, err := client.CreateIntakeIssue(t.Context(), repo, "Title", "Body")
	if err == nil {
		t.Fatal("auth failure must fail the create")
	}
	var cli *commandError
	if !errors.As(err, &cli) {
		t.Fatalf("err lost the typed CLI cause: %v", err)
	}
	if !strings.Contains(err.Error(), "auth token unavailable") {
		t.Fatalf("err lost the auth phase context: %v", err)
	}
	assertBoundedRedactedLine(t, err.Error())
	if errors.Is(err, ErrIntakeIssueUnsent) {
		t.Fatal("CLI text must never ground the unsent sentinel")
	}
	if diagnostics.Load() != 1 {
		t.Fatalf("egress diagnostics = %d, want the single typed gh failure", diagnostics.Load())
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Fatalf("gh calls = %d, want one failed auth lookup with no fallback", calls)
	}
}

func TestCreateIntakeIssueClassifiesReceipts(t *testing.T) {
	cert, roots := intakeLoopbackTLS(t)
	for _, tc := range []struct {
		name, status, body    string
		wantSentinel          bool
		wantStatus            int
		wantReceiptDiagnostic string
	}{
		{"definitive refusal", "422", `{"message":"Validation Failed"}`, false, 422, ""},
		{"server error", "502", "gateway noise", false, 502, ""},
		{"malformed receipt", "201", "RECEIPT-SECRET-XYZ not json", false, 0, "malformed GitHub receipt"},
		{"wrong identity", "201", `{"number":7,"html_url":"https://github.com/Other/Repo/issues/7","title":"t","labels":[]}`, false, 0, "did not confirm the new intake issue identity"},
		{"missing labels", "201", `{"number":23,"html_url":"https://github.com/example/repo/issues/23","title":"t"}`, false, 0, "omitted the intake issue title or labels"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			intakeTokenGH(t, counter)
			var requests atomic.Int32
			server := intakeTLSServer(t, cert, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(parseIntStatus(t, tc.status))
				fmt.Fprint(w, tc.body)
			})
			client := intakeTestClient(t, cert, roots)
			client.intakeAPIBaseOverride = server.String()
			repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
			_, err := client.CreateIntakeIssue(t.Context(), repo, "Title", "Body")
			if err == nil {
				t.Fatal("expected failure")
			}
			if errors.Is(err, ErrIntakeIssueUnsent) != tc.wantSentinel {
				t.Fatalf("sentinel = %v, want %v: %v", errors.Is(err, ErrIntakeIssueUnsent), tc.wantSentinel, err)
			}
			if tc.wantStatus != 0 {
				var status *intakeHTTPStatusError
				if !errors.As(err, &status) || status.status != tc.wantStatus {
					t.Fatalf("err = %v, want typed HTTP %d", err, tc.wantStatus)
				}
			}
			if tc.wantReceiptDiagnostic != "" && !strings.Contains(err.Error(), tc.wantReceiptDiagnostic) {
				t.Fatalf("err = %v, want %q diagnostic", err, tc.wantReceiptDiagnostic)
			}
			assertBoundedRedactedLine(t, err.Error())
			if strings.Contains(err.Error(), "RECEIPT-SECRET-XYZ") {
				t.Fatal("receipt body echoed into the diagnostic")
			}
			if requests.Load() != 1 || callCount(t, counter) != 1 {
				t.Fatalf("requests=%d ghCalls=%d, want exactly one of each", requests.Load(), callCount(t, counter))
			}
		})
	}
}

func parseIntStatus(t *testing.T, raw string) int {
	t.Helper()
	switch raw {
	case "201":
		return http.StatusCreated
	case "422":
		return http.StatusUnprocessableEntity
	case "502":
		return http.StatusBadGateway
	}
	t.Fatalf("unexpected status fixture %q", raw)
	return 0
}

// fakeTimeoutError models a transport timeout that os.IsTimeout accepts.
type fakeTimeoutError struct{}

func (fakeTimeoutError) Error() string   { return "dial tcp: i/o timeout" }
func (fakeTimeoutError) Timeout() bool   { return true }
func (fakeTimeoutError) Temporary() bool { return true }

func TestIntakeTraceUnsentClassification(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	reset := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}
	deadline := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("dial", context.DeadlineExceeded)}
	tempDNS := &net.DNSError{Err: "i/o timeout", IsTemporary: true, IsTimeout: true}
	notFoundDNS := &net.DNSError{Err: "no such host", IsNotFound: true}
	tlsPermanent := errors.New("tls: first record does not look like a TLS handshake")
	for _, tc := range []struct {
		name    string
		trace   func(*intakeCreateTrace)
		wantOK  bool
		stageOK bool // the reported stage names the observed pre-send phase
	}{
		{"refused dial", func(tr *intakeCreateTrace) { tr.event("connection", refused) }, true, true},
		{"reset dial", func(tr *intakeCreateTrace) { tr.event("connection", reset) }, true, true},
		{"deadline dial", func(tr *intakeCreateTrace) { tr.event("connection", deadline) }, true, true},
		{"timeout dial", func(tr *intakeCreateTrace) { tr.event("connection", fakeTimeoutError{}) }, true, true},
		{"temporary dns", func(tr *intakeCreateTrace) { tr.event("DNS resolve", tempDNS) }, true, true},
		{"nxdomain dns", func(tr *intakeCreateTrace) { tr.event("DNS resolve", notFoundDNS) }, false, false},
		{"permanent tls failure", func(tr *intakeCreateTrace) { tr.event("TLS handshake", tlsPermanent) }, false, false},
		{"failed dial then success", func(tr *intakeCreateTrace) {
			tr.event("connection", refused)
			tr.event("connection", nil)
			tr.event("connection", refused)
		}, true, true},
		{"trailing success", func(tr *intakeCreateTrace) {
			tr.event("connection", refused)
			tr.event("connection", nil)
		}, false, false},
		{"proxy connect window", func(tr *intakeCreateTrace) {
			tr.event("connection", nil)
		}, false, false},
		{"tls success", func(tr *intakeCreateTrace) {
			tr.event("connection", nil)
			tr.event("TLS handshake", nil)
			tr.event("TLS handshake", tlsPermanent)
		}, false, false},
		{"got conn", func(tr *intakeCreateTrace) {
			tr.event("connection", nil)
			tr.event("TLS handshake", nil)
			tr.mark(&tr.gotConn)
		}, false, false},
		{"wrote headers", func(tr *intakeCreateTrace) {
			tr.event("connection", nil)
			tr.event("TLS handshake", nil)
			tr.mark(&tr.gotConn)
			tr.mark(&tr.wroteHeaders)
		}, false, false},
		{"wrote request", func(tr *intakeCreateTrace) {
			tr.mark(&tr.wroteRequest)
		}, false, false},
		{"no events", func(tr *intakeCreateTrace) {}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &intakeCreateTrace{}
			tc.trace(tr)
			cause, stage, ok := tr.unsentCause()
			if ok != tc.wantOK {
				t.Fatalf("unsent = %v (cause=%v stage=%q), want %v", ok, cause, stage, tc.wantOK)
			}
			if ok && tc.stageOK && stage == "" {
				t.Fatal("positive unsent proof lost the observed stage")
			}
		})
	}
}

func TestTransientIntakeConnectionFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"refused", syscall.ECONNREFUSED, true},
		{"wrapped refused", fmt.Errorf("post: %w", &net.OpError{Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), true},
		{"host unreachable", syscall.EHOSTUNREACH, true},
		{"reset", syscall.ECONNRESET, true},
		{"deadline", context.DeadlineExceeded, true},
		{"timeout error", fakeTimeoutError{}, true},
		{"temporary dns", &net.DNSError{Err: "temporary", IsTemporary: true}, true},
		{"timeout dns", &net.DNSError{Err: "timeout", IsTimeout: true}, true},
		{"not found dns", &net.DNSError{Err: "no such host", IsNotFound: true}, false},
		{"tls protocol", errors.New("tls: bad certificate"), false},
		{"canceled", context.Canceled, false},
		{"plain error", errors.New("unexpected failure"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := transientIntakeConnectionFailure(tc.err); got != tc.want {
				t.Fatalf("transient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestIntakeProxyBypassRules(t *testing.T) {
	for _, tc := range []struct {
		name, host, port string
		noProxy          []string
		want             bool
	}{
		{"empty host never bypasses", "", "443", nil, false},
		{"localhost always bypasses", "localhost", "443", nil, true},
		{"whole loopback range", "127.0.0.2", "443", nil, true},
		{"ipv6 loopback", "::1", "443", nil, true},
		{"star bypasses everything", "api.github.com", "443", []string{"*"}, true},
		{"star bypasses loopback port too", "127.0.0.1", "9443", []string{"*"}, true},
		{"cidr contains", "10.1.2.3", "443", []string{"10.0.0.0/8"}, true},
		{"cidr outside", "11.0.0.1", "443", []string{"10.0.0.0/8"}, false},
		{"cidr ipv6", "2001:db8::5", "443", []string{"2001:db8::/32"}, true},
		{"ip entry exact", "192.168.1.1", "443", []string{"192.168.1.1"}, true},
		{"ip entry never suffix-matches", "192.168.1.20", "443", []string{"192.168.1.2"}, false},
		{"ip entry with matching port", "192.168.1.1", "8443", []string{"192.168.1.1:8443"}, true},
		{"ip entry with other port", "192.168.1.1", "443", []string{"192.168.1.1:8443"}, false},
		{"domain matches apex and subdomains", "api.github.com", "443", []string{"github.com"}, true},
		{"domain suffix boundary", "notgithub.com", "443", []string{"github.com"}, false},
		{"leading dot is subdomains only", "github.com", "443", []string{".github.com"}, false},
		{"leading dot matches subdomain", "api.github.com", "443", []string{".github.com"}, true},
		{"star prefix is subdomains only", "github.com", "443", []string{"*.github.com"}, false},
		{"star prefix matches subdomain", "sub.github.com", "443", []string{"*.github.com"}, true},
		{"domain with matching port", "example.com", "8443", []string{"example.com:8443"}, true},
		{"domain with other port", "example.com", "443", []string{"example.com:8443"}, false},
		{"domain never applies to ip host", "10.1.2.3", "443", []string{"10.0.0.0/8:8443"}, false},
		{"ipv6 loopback with explicit port", "::1", "8443", nil, true},
		{"no proxy config", "github.com", "443", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NO_PROXY", "")
			t.Setenv("no_proxy", "")
			if got := intakeProxyBypass(tc.host, tc.port, tc.noProxy); got != tc.want {
				t.Fatalf("bypass(%q, %q, %v) = %v", tc.host, tc.port, tc.noProxy, got)
			}
		})
	}
}

func TestIntakeProxyBypassMergesAmbientEntries(t *testing.T) {
	t.Setenv("NO_PROXY", "ambient.example.test,10.0.0.0/8")
	t.Setenv("no_proxy", "")
	if !intakeProxyBypass("host.ambient.example.test", "443", nil) {
		t.Fatal("ambient NO_PROXY domain entry did not bypass")
	}
	if !intakeProxyBypass("10.9.9.9", "443", nil) {
		t.Fatal("ambient NO_PROXY CIDR entry did not bypass")
	}
	if intakeProxyBypass("github.com", "443", nil) {
		t.Fatal("host outside ambient entries bypassed")
	}
}

func TestIntakeProxySelectorRoutesExternalHosts(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	client := New(nil)
	client.Proxy = config.Proxy{URL: "http://proxy.test:8080", NoProxy: []string{"internal.example.test"}}
	parsed, err := url.Parse(client.Proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	selectProxy := client.intakeProxySelector(parsed)
	req, err := http.NewRequest(http.MethodPost, "https://api.github.com/repos/example/repo/issues", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := selectProxy(req)
	if err != nil || got != parsed {
		t.Fatalf("external host bypassed the configured proxy: %v, %v", got, err)
	}
	loop, err := http.NewRequest(http.MethodPost, "https://127.0.0.1:9/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err = selectProxy(loop); got != nil || err != nil {
		t.Fatalf("loopback did not bypass: %v, %v", got, err)
	}
	loop.URL.Host = "node.internal.example.test:443"
	if got, err = selectProxy(loop); got != nil || err != nil {
		t.Fatalf("no_proxy entry did not bypass: %v, %v", got, err)
	}
}
