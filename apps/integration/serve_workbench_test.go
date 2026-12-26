//go:build workbench

package integration

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestWorkbenchServe hosts the same real Server / Intake / temporary Git
// fixture as TestWorkbenchReplies, but keeps it running so a real browser
// can drive the built Web Console entry (apps/web/embed/dist). Run it while
// a browser acceptance script is active:
//
//	WORKBENCH_SERVE_ADDR=127.0.0.1:18081 go test -tags workbench ./integration -run '^TestWorkbenchServe$' -count=1 -v
//
// The test blocks until the go test process is stopped (the acceptance
// runner bounds it with a timeout) or the environment variable is unset.
// The Team side stays idle: the browser acceptance script starts the
// questions itself through POST /fixture/{step}, exactly like the jsdom
// run's Go fixture.
func TestWorkbenchServe(t *testing.T) {
	addr := os.Getenv("WORKBENCH_SERVE_ADDR")
	if addr == "" {
		t.Skip("WORKBENCH_SERVE_ADDR not set")
	}
	ctx := t.Context()
	pr := repo(t)
	desk, _ := open(t, pr, t.TempDir())
	mux := http.NewServeMux()
	mux.Handle("/", draftConsole(t, desk, true))
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	t.Logf("workbench fixture serving on http://%s", l.Addr())
	if host, _, e := net.SplitHostPort(addr); e != nil {
		t.Fatalf("WORKBENCH_SERVE_ADDR must be a loopback address, got %q", addr)
	} else if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Fatalf("WORKBENCH_SERVE_ADDR must be a loopback address, got %q", addr)
	}
	runtime := t.TempDir()
	var mu sync.Mutex
	var live *node.Client
	advance := func(step string) error {
		mu.Lock()
		defer mu.Unlock()
		// Same live-question holds as the jsdom run (#876): one claim,
		// replacement asks with fresh request ids.
		if live == nil {
			j, e := desk.Claim(ctx)
			if e != nil {
				return e
			}
			if j.Claim == "" {
				return errors.New("claim is empty")
			}
			live = node.NewClient(srv.URL, "exec", j.Claim, runtime)
		}
		if err := live.Log(ctx, p.Event{Agent: "team", Role: "system", Kind: "start", ID: "team." + step}); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		ask := map[string]p.Comment{
			"pause": {RequestID: "hold-question", Role: "lead", NeedsInput: true, Text: "需要哪种格式？"},
			"ask":   {RequestID: "live-question", Role: "lead", NeedsInput: true, Text: "每页多少条？"},
		}[step]
		if ask.RequestID == "" {
			return nil
		}
		return live.Comment(ctx, ask)
	}
	mux.HandleFunc("POST /fixture/{step}", func(w http.ResponseWriter, r *http.Request) {
		if err := advance(r.PathValue("step")); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})
	<-ctx.Done()
}
