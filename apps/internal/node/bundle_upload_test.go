package node

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Regression for hosted CI failure #667: the Server rejects a revoked claim
// at the top of the bundle endpoint, before reading the streamed multipart
// body, and then closes the connection. Plain streaming could hit a broken
// pipe before the Runner processed the 409, masking ErrRevoked behind a
// transport error ("bundle delivery: ... write: broken pipe").
//
// With Expect: 100-continue the transport holds the body until the Server
// reads it, so the early 409 always arrives first: uploadBundle must return
// the lease-expired signal (mapped to ErrRevoked by submitGit) with no bundle
// bytes ever crossing the wire.
func TestUploadBundleEarlyRejectionDeliversRevocationNotBrokenPipe(t *testing.T) {
	type verdict struct {
		expect    string
		bodyBytes int
	}
	done := make(chan verdict, 1)
	// Raw listener so the test can answer before any body byte is consumed,
	// mirroring the Server's stale-claim rejection, and count the bytes the
	// Runner actually put on the wire.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	srvURL := "http://" + l.Addr().String()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				req, err := http.ReadRequest(r)
				if err != nil {
					return
				}
				defer req.Body.Close()
				// Reject without reading the body, like Server.execGitBundle
				// for a stale claim, after measuring what already arrived.
				v := verdict{expect: req.Header.Get("Expect"), bodyBytes: r.Buffered()}
				conn.SetReadDeadline(time.Time{})
				conn.Write([]byte("HTTP/1.1 409 Conflict\r\n" +
					"X-ClickVibe-Lease-Expired: 1\r\n" +
					"Content-Type: text/plain; charset=utf-8\r\n" +
					"Connection: close\r\nContent-Length: 28\r\n\r\n" +
					"execution claim is not active\r\n"))
				done <- v
			}()
		}
	}()

	dir := t.TempDir()
	// 8MB: far past the Server's post-handler drain limit, so a fix that keeps
	// streaming the body races the early close instead of avoiding it.
	bundle := filepath.Join(dir, "candidate.bundle")
	if err := os.WriteFile(bundle, []byte(strings.Repeat("x", 8<<20)), 0600); err != nil {
		t.Fatal(err)
	}
	c := NewClient(srvURL, "token", "claim", dir)
	_, err = c.uploadBundle(context.Background(), p.Result{Status: "ready", Head: strings.Repeat("a", 40)}, bundle)
	if !errors.Is(err, errLeaseExpired) {
		t.Fatalf("revoked upload must surface the lease-expired 409, got: %v", err)
	}
	select {
	case v := <-done:
		if v.expect != "100-continue" {
			t.Fatalf("bundle upload must advertise Expect: 100-continue so the Server's early 409 wins the race, got %q", v.expect)
		}
		if v.bodyBytes != 0 {
			t.Fatalf("revoked upload streamed %d bundle byte(s) before the 409", v.bodyBytes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Server never answered the bundle request")
	}
}
