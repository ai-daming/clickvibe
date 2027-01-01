package connector

// #1117: the uncertain delivery notice is emitted through the ordinary
// issue-message route, not the approval-notice route. This exercises the
// real Server connected to the real Feishu connector fixture: the bound
// issue topic receives the human verification notice with its issue entry
// and stage/cause, proving the ordinary subscriber accepts that comment
// shape. The live Feishu provider is not exercised here.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

type uncertainJointHost struct {
	*jointHost
}

// Merge acknowledges the call but leaves the remote truth unmerged, the
// uncertain receipt shape the notice reports.
func (h *uncertainJointHost) Merge(context.Context, protocol.PR) error { return nil }

func TestUncertain1117FeishuOrdinaryRouteDeliversIssueEntry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jointGit(t, dir, "init", "-b", "main")
	jointGit(t, dir, "commit", "--allow-empty", "-m", "base")
	base := jointGit(t, dir, "rev-parse", "HEAD")
	pr := protocol.Project{Name: "demo", Kind: "local", Path: dir, Base: "main"}
	h := &uncertainJointHost{jointHost: &jointHost{
		issues: []protocol.Issue{{ID: "7", Title: "修复交付通知", Body: "让交付结果通知到达飞书话题"}},
		base:   base,
	}}
	s, err := server.New(t.TempDir(), []protocol.Project{pr}, map[string]protocol.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeFeishu("secret-1117")
	conn, err := New(s, Config{DataDir: t.TempDir(), Feishu: FeishuConfig{
		AppID: "app", AppSecret: f.secret, VerificationToken: "token", BaseURL: f.server(t).URL,
		Project: "demo", AllowedUsers: []string{"uid"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	e := conn.eng
	e.mu.Lock()
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root1", "uid"), "grp", "root1")
	c.IssueID = "7"
	// #1142: the notice targets the issue's dedicated auto topic.
	c.Auto = true
	if err := e.st.save(); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()

	j, r := jointClaimReady(t, s, pr)
	if err := s.Finish(t.Context(), j.Claim, r); err == nil || !strings.Contains(err.Error(), "merge not confirmed") {
		t.Fatalf("the unconfirmed merge must surface: %v", err)
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case rep := <-f.replies:
			if rep.kind == "interactive" || !strings.Contains(rep.text, "交付结果需要人工核对") {
				continue
			}
			if rep.rootID != "root1" {
				t.Fatalf("the notice did not route to the issue topic: %+v", rep)
			}
			for _, want := range []string{"#7", "merge", "merge not confirmed", "Web Console"} {
				if !strings.Contains(rep.text, want) {
					t.Fatalf("the Feishu notice lost %q: %q", want, rep.text)
				}
			}
			// Let the serialized deferred notifications and the finish line
			// settle before TempDir cleanup runs.
			time.Sleep(700 * time.Millisecond)
			return
		case <-deadline:
			t.Fatal("no uncertain delivery notice reached the Feishu issue topic")
		}
	}
}
