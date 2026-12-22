package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// Re-exec the test binary as the real Team child launched by node.Serve.
func TestMain(m *testing.M) {
	if len(os.Args) != 4 || os.Args[1] != "team" || os.Args[2] != "-config" {
		os.Exit(m.Run())
	}
	var cfg node.Config
	b, err := os.ReadFile(os.Args[3])
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		panic(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	err = node.Child(ctx, cfg, "secret", os.Stdin, runTeam(cfg))
	cancel()
	if err != nil {
		os.WriteFile(filepath.Join(cfg.Runtime, "error"), []byte(err.Error()), 0o600)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(cfg.Runtime, "done"), nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// Only the model work is scripted. The child, locks, HTTP and GitSocial are real.
func runTeam(cfg node.Config) node.RunTeam {
	return func(ctx context.Context, _ p.Job, _ p.Models, _ string, sink p.Sink, _ ...team.RunOption) (p.Result, error) {
		pid := strconv.Itoa(os.Getpid())
		if err := sink.Comment(ctx, p.Comment{RequestID: "upgrade-question", Role: "lead", Text: "question"}); err != nil {
			return p.Result{}, err
		}
		if err := sink.Log(ctx, p.Event{ID: "team-start", Agent: "team", Role: "system", Kind: "start", Text: pid}); err != nil {
			return p.Result{}, err
		}
		if err := os.WriteFile(filepath.Join(cfg.Runtime, "ready"), nil, 0o600); err != nil {
			return p.Result{}, err
		}
		if err := waitFile(ctx, cfg.Runtime, "continue"); err != nil {
			return p.Result{}, err
		}
		// While the Server is still down, the surviving Team must durably
		// queue the artifact. The first log after reconnect drains it.
		artifacts, ok := sink.(p.ArtifactSink)
		if !ok {
			return p.Result{}, errors.New("missing artifact transport")
		}
		if _, err := artifacts.ArchiveArtifact(ctx, p.Event{ID: "upgrade-artifact", Kind: "artifact", Agent: "worker", Role: "worker", Text: "acceptance/report.txt"}, strings.NewReader("prepared while offline"), ""); err != nil {
			return p.Result{}, err
		}
		// The client alone must carry this single read across the outage.
		tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			ConnectDone: func(_, _ string, err error) {
				if err != nil {
					os.WriteFile(filepath.Join(cfg.Runtime, "refused"), nil, 0o600)
				}
			},
		})
		cs, err := sink.Comments(tctx)
		if err != nil {
			return p.Result{}, err
		}
		if len(cs) != 1 || cs[0].Text != "question" {
			return p.Result{}, fmt.Errorf("comments not preserved: %d", len(cs))
		}
		if err := sink.Log(ctx, p.Event{ID: "team-worker", Agent: "worker", Role: "worker", Kind: "running", Text: pid}); err != nil {
			return p.Result{}, err
		}
		if _, err := sink.Board(ctx, p.BoardRequest{Op: "post", ID: "msg", Agent: "worker", Role: "worker", Text: "alive"}); err != nil {
			return p.Result{}, err
		}
		return p.Result{Status: "no_changes", Summary: "done", FeedbackDigest: p.FeedbackDigest(p.Transcript(cs))}, nil
	}
}

// waitFile polls for a runtime marker, failing early on the child's error file.
func waitFile(ctx context.Context, runtime, name string) error {
	marker, errPath := filepath.Join(runtime, name), filepath.Join(runtime, "error")
	for ctx.Err() == nil {
		if b, err := os.ReadFile(errPath); err == nil {
			return fmt.Errorf("child failed: %s", b)
		}
		if _, err := os.Stat(marker); err == nil {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("waiting for %s: %w", marker, ctx.Err())
}

func TestHotUpgrade(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	pr := repo(t)
	runtime, archive := t.TempDir(), t.TempDir()
	desk, _ := open(t, pr, archive)

	serve := func(addr string, desk *server.Server) (*http.Server, string) {
		ln, err := net.Listen("tcp", addr)
		must(err)
		hs := &http.Server{Handler: desk.Handler("secret", "admin", "test", http.NotFoundHandler())}
		go hs.Serve(ln)
		t.Cleanup(func() { hs.Close() })
		return hs, ln.Addr().String()
	}

	item, err := desk.Create(ctx, pr.Name, "title", "body", "request")
	must(err)
	hs, addr := serve("127.0.0.1:0", desk)

	cfg := node.Config{
		Server: "http://" + addr, Runtime: runtime, Capacity: 1, PollSeconds: 1,
		Models: p.Models{Lead: []string{"lead"}, Reviewer: []string{"review"}, Worker: []string{"worker"}},
	}
	path := filepath.Join(runtime, "runner.json")
	b, err := json.Marshal(cfg)
	must(err)
	must(os.WriteFile(path, b, 0o600))

	startRunner := func() func() {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- node.Serve(runCtx, cfg, "secret", path, false, nil) }()
		return func() {
			stop()
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
	}

	// First runner: start, wait for live child, then stop before server restart.
	stopRunner := startRunner()
	readyErr := waitFile(ctx, runtime, "ready")
	stopRunner()
	must(readyErr)

	// The surviving Team still occupies the only slot.
	if err := node.Serve(ctx, cfg, "secret", path, true, nil); err == nil || err.Error() != "no free team slot" {
		t.Fatalf("slot check: %v", err)
	}

	stopReplacement := startRunner()
	defer stopReplacement()
	must(hs.Close())
	must(os.WriteFile(filepath.Join(runtime, "continue"), nil, 0o600))
	// The child must observe a real connection-refused dial before recovery.
	must(waitFile(ctx, runtime, "refused"))

	// Hot upgrade: fresh desk over the same archive, bound to the same addr.
	desk, h := open(t, pr, archive)
	serve(addr, desk)

	must(waitFile(ctx, runtime, "done"))

	it, err := desk.Item(ctx, pr.Name, item.ID)
	must(err)
	if it.Status != "needs_input" || it.Detail != "no_changes: done" {
		t.Fatalf("item after recovery: %q %q", it.Status, it.Detail)
	}
	logs, err := desk.Logs(ctx, pr.Name, item.ID)
	if err != nil || len(logs) != 6 ||
		logs[0].Agent != "runner" || logs[0].Kind != "start" ||
		logs[1].Agent != "team" || logs[1].Kind != "start" || logs[1].Text == "" ||
		logs[2].Agent != "worker" || logs[2].Kind != "artifact" || logs[2].Text != "acceptance/report.txt" || logs[2].ArtifactStatus != "online" ||
		logs[3].Agent != "worker" || logs[3].Kind != "running" || logs[3].Text != logs[1].Text ||
		logs[4].Agent != "runner" || logs[4].Kind != "decision" ||
		logs[5].Kind != p.TeamDiagnosticKind || logs[5].Session != logs[4].Session ||
		!strings.Contains(logs[5].Text, "team finished no_changes") {
		t.Fatalf("logs: %+v err=%v", logs, err)
	}
	comments, err := h.Comments(ctx, item.ID)
	if err != nil || len(comments) != 1 || comments[0].Text != "question" {
		t.Fatalf("comments: %+v err=%v", comments, err)
	}
	posts, err := desk.Posts(ctx, "")
	if err != nil || len(posts) != 1 || posts[0].Text != "alive" {
		t.Fatalf("posts: %+v err=%v", posts, err)
	}
	origins, err := os.ReadDir(filepath.Join(archive, "origins"))
	if err != nil || len(origins) != 1 {
		t.Fatalf("origins: %d err=%v", len(origins), err)
	}
}
