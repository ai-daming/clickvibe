//go:build workbench

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The Web workbench against a real Server, real Intake discussion and a
// temporary local Git repository. From apps after npm ci in web:
// go test -tags workbench ./integration -run '^TestWorkbenchReplies$' -count=1 -v
//
// Covered scenarios (#953), each asserted from the browser flow in
// ../web/live/workbench.live.tsx plus the repository facts below:
//  1. a plain follow-up reaches only the conversation's assistant
//     (/api/conversations/talk) and never becomes an issue comment;
//  2. an explicit ticket note (工单详情留言) is delivered to the repository
//     issue comments while a pending todo stays untouched;
//  3. an explicit answer clears only the todo it names, leaving the earlier
//     note and status intact;
//  4. a lost response is reconciled: the retry reuses the same request id
//     and lands exactly one effect.
func TestWorkbenchReplies(t *testing.T) {
	t.Run("normal", func(t *testing.T) { workbenchReplies(t, false) })
	t.Run("responseLost", func(t *testing.T) { workbenchReplies(t, true) })
}

const (
	answerPaused  = "导出 CSV"
	noteText      = "记录：日志导出需要脱敏"
	answerLive    = "每页五十条"
	plainFollowUp = "追问：脱敏规则如何配置？"
)

func workbenchReplies(t *testing.T, lost bool) {
	ctx := t.Context()
	pr := repo(t)
	desk, _ := open(t, pr, t.TempDir())
	mux := http.NewServeMux()
	mux.Handle("/", draftConsole(t, desk, true))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	runtime := t.TempDir()
	var mu sync.Mutex
	var live *node.Client
	var issue string
	advance := func(step string) error {
		// Both holds are live Lead questions on one claim (#876): the claim
		// stays retained while the question waits, and the replacement ask
		// carries a new request id. A needs_input finish after an open ask
		// re-queues instead of holding (observed on this candidate), so the
		// paused-finish path is not used here.
		if live == nil {
			j, err := desk.Claim(ctx)
			if err != nil || j.Claim == "" {
				return fmt.Errorf("%s: no claim: %v", step, err)
			}
			issue = j.Issue.ID
			live = node.NewClient(srv.URL, "exec", j.Claim, runtime)
		}
		if err := live.Log(ctx, p.Event{Agent: "team", Role: "system", Kind: "start", ID: "team." + step}); err != nil {
			return err
		}
		switch step {
		case "pause":
			if err := live.Comment(ctx, p.Comment{RequestID: "hold-question", Role: "lead", NeedsInput: true, Text: "需要哪种格式？"}); err != nil {
				return err
			}
		case "ask":
			if err := live.Comment(ctx, p.Comment{RequestID: "live-question", Role: "lead", NeedsInput: true, Text: "每页多少条？"}); err != nil {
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
		if it.Status != "running" || it.QuestionID == "" {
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
	if err != nil || len(received) < 2 || received[len(received)-1].Text != answerLive {
		t.Fatalf("original claim did not receive live reply: %+v, %v", received, err)
	}
	if !slices.ContainsFunc(received, func(c p.Comment) bool { return c.Text == noteText }) {
		t.Fatalf("explicit note missing from the live claim's comments: %+v", received)
	}
	var answers []string
	for _, c := range cs {
		if c.Role == "user" {
			answers = append(answers, c.Text)
		}
	}
	// Exactly the pause answer, the explicit note and the live answer —
	// the plain follow-up must not appear anywhere in the repository.
	want := []string{answerPaused, noteText, answerLive}
	if !slices.Equal(answers, want) {
		t.Fatalf("user comments: %q, want %q", answers, want)
	}
	t.Logf("running, question cleared, plain follow-up absent from repo, user comments: %q", answers)
}
