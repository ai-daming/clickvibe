package intake

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

type nativeFlowGitHub struct {
	createGitHub
	lists int
}

func (g *nativeFlowGitHub) ListIntakeIssues(context.Context, config.Repo) ([]github.IntakeIssue, error) {
	g.lists++
	return []github.IntakeIssue{{Number: 19, Title: "其他需求"}}, nil
}

// Exercise the actual worker, Pi event reader, git snapshot, draft renderer,
// duplicate check and persisted write journal. Only Pi and GitHub are fakes.
func TestNativeIntakeConversationThroughCreate(t *testing.T) {
	cache, src, bin := t.TempDir(), t.TempDir(), t.TempDir()
	bare := filepath.Join(cache, "acme__app", "repo.git")
	for _, args := range [][]string{
		{"init", "-q", "-b", "dev", src},
		{"-C", src, "-c", "user.name=fixture", "-c", "user.email=test@example.test", "commit", "-qm", "fixture", "--allow-empty"},
		{"clone", "--bare", "-q", src, bare},
	} {
		if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	// Select the event exclusively from the actual tool set offered by Go.
	const script = `#!/bin/sh
prompt=$(cat)
case "$CLICKVIBE_INTAKE_TOOLS/$prompt" in
 *'"name":"resume"'*'4. [当前批次] [需求提出人]'*) tool=resume; args='{}';;
 *create_issue*'3. [当前批次] [需求提出人]'*) search=$(curl -fsS -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_issues","arguments":{}}}' "$CLICKVIBE_LEAD_RPC") || exit 1; case "$search" in *19*) ;; *) exit 1;; esac; tool=create_issue; args='{"title":"留言板改用任务标签","problem_evidence":"未起名时只显示编号","non_goals":"不改起名审批","acceptance_criteria":"没有标签时保留编号","duplicate_issue":0}';;
 *propose_scope*) tool=propose_scope; args='{"scope":"认证名字、任务标签、编号依次回退"}';;
 *) exit 1;;
esac
printf '{"type":"tool_execution_end","toolName":"%s","isError":false,"result":{"details":{"args":%s}}}\n' "$tool" "$args"
printf '%s\n' '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"已了解。"}]}}'
`
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		name, owner string
		interrupted bool
	}{{"Feishu", "", false}, {"Web", "web:1", false}, {"FeishuRecovery", "", true}} {
		t.Run(tc.name, func(t *testing.T) {
			owner := tc.owner
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			gh := &nativeFlowGitHub{}
			agent := intakeagent.NewPiAgent(intakeagent.PiOptions{WorkCacheDir: cache, Timeout: 15 * time.Second})
			opts := WorkerOptions{Agent: agent, GitHub: gh}
			in := Create{Repo: "acme/app", Input: Input{Kind: "message", ID: "first", Text: "留言板上已起名就用名字，没起名就用任务标签"}}
			if owner == "" {
				in.Origin = &Origin{Connector: "feishu:bot", Conversation: "room/root", Requester: "owner"}
			}
			sess, err := s.Start(t.Context(), owner, "replay", in)
			if err != nil {
				t.Fatal(err)
			}
			s.runDue(t.Context(), opts)
			_, r := loadIntakeRecord(t, db, sess.ID)
			if r.Status != statusAwaitingConfirmation || gh.lists != 0 || gh.posts != 0 {
				t.Fatal("proposal", r.Status, r.Error)
			}
			reply := Input{ID: "yes", Kind: "message", Text: "没错，就这样，先改成这样我看看"}
			if owner == "" {
				if _, err := s.Add(t.Context(), "", sess.ID, Input{ID: "receipt", Kind: "delivered", Actor: "owner", DeliveryID: r.DeliveryID, DeliveredMessageID: "anchor", SentAt: r.OfferAt}); err != nil {
					t.Fatal(err)
				}
				reply.Actor, reply.SentAt, reply.ParentMessageID = "owner", r.OfferAt+1, "anchor"
			}
			for i := 0; i < 2; i++ {
				if _, err := s.Add(t.Context(), owner, sess.ID, reply); err != nil {
					t.Fatal(err)
				}
			}
			if tc.interrupted {
				row, _ := loadIntakeRecord(t, db, sess.ID)
				if err := s.failRead(t.Context(), row, "需求澄清", errors.New("output is not exactly one JSON object"), false); err != nil {
					t.Fatal(err)
				}
				s = New(db, testResolve)
				again := Input{Kind: "message", ID: "again", Actor: "owner", Text: "继续处理", SentAt: reply.SentAt + 1}
				if _, err := s.Add(t.Context(), owner, sess.ID, again); err != nil {
					t.Fatal(err)
				}
				s.runDue(t.Context(), opts)
				_, r = loadIntakeRecord(t, db, sess.ID)
				if r.Pending != pendingDiscussion || r.ApprovedID != "" || r.UnanalyzedInputs != 1 || gh.posts != 0 {
					t.Fatalf("recovery must retry the original discussion: %s %s %s %v", r.Status, r.Pending, r.Error, r.ApprovedID)
				}
				if _, err := s.Add(t.Context(), owner, sess.ID, again); err != nil {
					t.Fatal(err)
				}
			}
			s.runDue(t.Context(), opts)
			_, r = loadIntakeRecord(t, db, sess.ID)
			if r.ApprovedID != "yes" || r.Pending != pendingSummary || len(r.Messages) != 3 || gh.posts != 0 {
				t.Fatalf("decision %s %s %s %v", r.Status, r.Pending, r.Error, r.ApprovedID)
			}
			s.runDue(t.Context(), opts)
			s.runDue(t.Context(), opts)
			_, r = loadIntakeRecord(t, db, sess.ID)
			if r.Status != statusCompleted || gh.posts != 1 || gh.lists != 1 || !strings.Contains(gh.postBodies[0], "没有标签时保留编号") || !strings.Contains(gh.postBodies[0], "## Goal\n\n认证名字、任务标签、编号依次回退") || !strings.Contains(gh.postBodies[0], "## Acceptance Criteria") {
				t.Fatalf("create: %s %s lists=%d posts=%d", r.Status, r.Error, gh.lists, gh.posts)
			}
		})
	}
}
