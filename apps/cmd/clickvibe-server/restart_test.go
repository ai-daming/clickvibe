package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

func TestRunHTTPRestart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	started := make(chan struct{})
	releaseCh := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseCh) })
	defer release()
	result := make(chan int, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-releaseCh:
				w.WriteHeader(http.StatusCreated)
			case <-r.Context().Done():
				t.Error("active write canceled")
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 2)
	res := make(chan error, 1)
	go func() { res <- runHTTP(ctx, srv, ln, done) }()

	client := &http.Client{Timeout: 5 * time.Second}
	base := "http://" + ln.Addr().String()
	go func() {
		resp, err := client.Post(base+"/api/v1/exec/result", "", nil)
		if err != nil {
			result <- 0
			return
		}
		resp.Body.Close()
		result <- resp.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never started")
	}
	cancel()
	done <- nil // simulate socket exit notification

	deadline := time.Now().Add(time.Second)
	for {
		resp, err := client.Post(base+"/", "", nil)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatalf("poll failed: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		hdr := resp.Header.Get("X-ClickVibe-Restart")
		code := resp.StatusCode
		resp.Body.Close()
		if code == http.StatusServiceUnavailable && hdr == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no 503: status=%d", code)
		}
		time.Sleep(10 * time.Millisecond)
	}
	count := calls.Load()
	for _, p := range []string{"/api/v1/exec/claim", "/api/v1/exec/result", "/api/v1/exec/comment"} {
		resp, err := client.Post(base+p, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		hdr := resp.Header.Get("X-ClickVibe-Restart")
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || hdr != "1" {
			t.Fatalf("%s status=%d hdr=%q", p, resp.StatusCode, hdr)
		}
	}
	if calls.Load() != count {
		t.Fatal("calls changed during drain")
	}
	resp, err := client.Post(base+"/api/v1/exec/tick", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tick status=%d", resp.StatusCode)
	}
	if calls.Load() != count+1 {
		t.Fatalf("tick dispatched %d times", calls.Load()-count)
	}
	select {
	case err := <-res:
		t.Fatalf("runHTTP returned early: %v", err)
	default:
	}
	release()
	if code := <-result; code != http.StatusCreated {
		t.Fatalf("in-flight result status=%d", code)
	}
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("runHTTP err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runHTTP did not return")
	}
}

func TestRunHTTPSocketFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{}
	done := make(chan error, 2)
	sent := errors.New("socket boom")
	done <- sent
	res := make(chan error, 1)
	go func() { res <- runHTTP(context.Background(), srv, ln, done) }()
	select {
	case err := <-res:
		if !errors.Is(err, sent) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
	}
	if c, derr := net.DialTimeout("tcp", ln.Addr().String(), time.Second); derr == nil {
		c.Close()
		t.Fatal("listener still open")
	}
}

// TestRunHTTPDrainEndsStreams pins the shutdown contract on the real
// route: when drain begins, runHTTP must end a live SSE progress stream
// promptly — a slow or pinned stream can never hold the drain for its
// write deadline — and ordinary requests keep the existing drain
// behaviour (covered by TestRunHTTPRestart).
func TestRunHTTPDrainEndsStreams(t *testing.T) {
	root := t.TempDir()
	pr := protocol.Project{Name: "demo", Kind: "local", Path: root, Base: "main"}
	// Any non-nil host passes: a stream that only re-polls never opens one.
	s, err := server.New(root, []protocol.Project{pr}, map[string]protocol.Host{"demo": struct{ protocol.Host }{}}, false)
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler("secret", "admin", "pass",
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- runHTTP(ctx, srv, ln, make(chan error, 2)) }()

	reqCtx, reqCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer reqCancel()
	req, err := http.NewRequestWithContext(reqCtx, "GET",
		"http://"+ln.Addr().String()+"/api/events/stream?project=demo&issue=opaque", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "pass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream headers wrong: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	br := bufio.NewReader(resp.Body)
	head, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(head, "data: ") || !strings.Contains(head, `"update"`) {
		t.Fatalf("the first frame must bridge with an update: %q %v", head, err)
	}

	cancel() // SIGTERM: drain begins — the stream must end now, not time out
	end := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, br)
		end <- err
	}()
	select {
	case err := <-end:
		if err != nil {
			t.Fatalf("stream closed uncleanly: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain must end a live stream promptly")
	}
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("runHTTP: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runHTTP waited on a pinned stream instead of cancelling it")
	}
}
