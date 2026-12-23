//go:build workbench

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// From apps after npm ci in web:
// go test -tags workbench ./integration -run '^TestWorkbenchReplies$' -count=1 -v
func TestWorkbenchReplies(t *testing.T) {
	t.Run("normal", func(t *testing.T) { workbenchReplies(t, false) })
	t.Run("responseLost", func(t *testing.T) { workbenchReplies(t, true) })
}

func workbenchReplies(t *testing.T, lost bool) {
	ctx := t.Context()
	pr := repo(t)
	desk, _ := open(t, pr, t.TempDir())
	mux := http.NewServeMux()
	mux.Handle("/", draftConsole(t, desk))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	runtime := t.TempDir()
	var mu sync.Mutex
	var live *node.Client
	var issue string
	advance := func(step string) error {
		j, err := desk.Claim(ctx)
		if err != nil || j.Claim == "" {
			return fmt.Errorf("%s: no claim: %v", step, err)
		}
		cli := node.NewClient(srv.URL, "exec", j.Claim, runtime)
		if err := cli.Log(ctx, p.Event{Agent: "team", Role: "system", Kind: "start", ID: "team.start"}); err != nil {
			return err
		}
		switch step {
		case "pause":
			issue = j.Issue.ID
			if err := desk.Finish(ctx, j.Claim, p.Result{Status: "needs_input", Summary: "需要哪种格式？"}); err != nil {
				return err
			}
		case "ask":
			if issue == "" || j.Issue.ID != issue {
				return fmt.Errorf("reclaimed different issue %q", j.Issue.ID)
			}
			live = cli
			if err := cli.Comment(ctx, p.Comment{RequestID: "live-question", Role: "lead", NeedsInput: true, Text: "每页多少条？"}); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected step %q", step)
		}
		it, cs, err := desk.Discussion(ctx, pr.Name, issue)
		if err != nil {
			return err
		}
		t.Logf("%s: status=%s question=%q comments=%d", step, it.Status, it.QuestionID, len(cs))
		if step == "pause" && it.Status != "needs_input" || step == "ask" && (it.Status != "running" || it.QuestionID != "live-question") {
			return fmt.Errorf("bad precondition: %s %s", it.Status, it.QuestionID)
		}
		return nil
	}
	mux.HandleFunc("POST /fixture/{step}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if err := advance(r.PathValue("step")); err != nil {
			http.Error(w, err.Error(), 500)
		}
	})
	changes := git(t, ".", "status", "--porcelain", "--untracked-files=normal")
	if changes == "" {
		changes = "clean"
	}
	t.Logf("App source %s (%s), jsdom + real local Git/Server/Intake, scripted draft and Team protocol", git(t, ".", "rev-parse", "HEAD"), changes)
	cmd := exec.CommandContext(ctx, "npm", "test", "--", "--config", "live/vitest.config.ts")
	cmd.Dir = "../web"
	cmd.Env = append(os.Environ(), "WORKBENCH_SERVER="+srv.URL, fmt.Sprintf("WORKBENCH_LOSS=%t", lost))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if live == nil {
		t.Fatal("live question not reached")
	}
	it, cs, err := desk.Discussion(ctx, pr.Name, issue)
	if err != nil || it.Status != "running" || it.QuestionID != "" {
		t.Fatalf("after reply: status=%s question=%q err=%v", it.Status, it.QuestionID, err)
	}
	received, err := live.Comments(ctx)
	if err != nil || len(received) == 0 || received[len(received)-1].Text != "每页五十条" {
		t.Fatalf("original claim did not receive live reply: %+v, %v", received, err)
	}
	var answers []string
	for _, c := range cs {
		if c.Role == "user" {
			answers = append(answers, c.Text)
		}
	}
	if len(answers) != 2 || answers[0] != "导出 CSV" || answers[1] != "每页五十条" {
		t.Fatalf("user comments: %q", answers)
	}
	t.Logf("running, question cleared, original claim valid, user comments: %q", answers)
}
