package intake

import (
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func TestWebQuoteBrowserFlow(t *testing.T) {
	for _, offer := range []bool{false, true} {
		name := "direct"
		if offer {
			name = "confirm"
		}
		t.Run(name, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			sess, err := s.Start(t.Context(), "web:1", "case", Create{Repo: "acme/app", Input: Input{Kind: "message", ID: "question", Text: "留言板上这个编号是什么？"}})
			if err != nil {
				t.Fatal(err)
			}
			resp := intakeagent.Result{Reply: "标签来自 Lead 的派工，改留言板的显示逻辑。"}
			if offer {
				resp.Intent = intakeagent.IntentSupplement
				resp.ScopeRestatement = "认证名、当前标签和编号依次取第一个。"
			}
			a := &recoveryAgent{results: []intakeagent.Result{{Reply: "这是 worker 的编号，可以先显示任务标签。"}, resp, {Intent: intakeagent.IntentComplete, Draft: summaryDraft()}}}
			g := &recoveryGitHub{}
			runRecoveryWorker(t, s, g, a)
			if _, err = s.Add(t.Context(), "web:1", sess.ID, Input{Kind: "message", ID: "followup", Text: "谁起的？改在哪里？"}); err != nil {
				t.Fatal(err)
			}
			runRecoveryWorker(t, s, g, a)
			v, err := s.Get(t.Context(), "web:1", sess.ID)
			if err != nil || len(v.Messages) != 4 || g.posts != 0 {
				t.Fatalf("read: %v count=%d posts=%d", err, len(v.Messages), g.posts)
			}
			id := v.Messages[3].ID
			_, err = s.Add(t.Context(), "web:1", sess.ID, Input{Kind: "message", ID: "owner", ParentMessageID: id, Text: "没错，就这样，先改成这样我看看"})
			if err != nil {
				t.Fatal(err)
			}
			_, r := loadIntakeRecord(t, db, sess.ID)
			allowed, _ := discussionActions(r, false)
			if !hasAction(allowed, name) {
				t.Fatalf("quoted current %s, allowed only %v", id, allowed)
			}
			stale := r
			stale.Messages = slices.Clone(r.Messages)
			stale.Messages[len(stale.Messages)-1].ParentMessageID = v.Messages[1].ID
			if a, _ := discussionActions(stale, false); hasAction(a, name) {
				t.Fatalf("stale quote allowed %v", a)
			}
			other := r
			other.Origin = deepCopyOrigin(r.Origin)
			other.Origin.Connector = "feishu"
			if a, _ := discussionActions(other, false); hasAction(a, name) {
				t.Fatalf("feishu quote allowed %v", a)
			}
			runRecoveryWorker(t, s, g, a)
			runRecoveryWorker(t, s, g, a)
			_, r = loadIntakeRecord(t, db, sess.ID)
			if r.Status != statusCompleted || g.posts != 1 {
				t.Fatalf("state=%s error=%s posts=%d", r.Status, r.Error, g.posts)
			}
		})
	}
}
