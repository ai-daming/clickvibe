package server

import (
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #999 三连场景的服务端状态机证据：明确的选项答复（绑定 question_id）
// 只结束它对应的那条待办；同一 Server 上另一条待办（另一工单/项目上的
// 未决问题）全程不变。转交评论与询价不携带 question_id，在本线之上由
// connector 入口线证明它们不产生任何答复操作。
func TestOptionAnswerClearsOnlyItsOwnTodo(t *testing.T) {
	t.Parallel()
	// Two independent projects, one running team each, so both todos are
	// live at the same time on one Server.
	dA, dB := testRepo(t), testRepo(t)
	pa := p.Project{Name: "demo", Kind: "local", Path: dA, Base: "main"}
	pb := p.Project{Name: "demo2", Kind: "local", Path: dB, Base: "main"}
	fA := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	fB := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	s, err := New(t.TempDir(), []p.Project{pa, pb}, map[string]p.Host{"demo": fA, "demo2": fB}, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.indexMu.Lock()
		defer s.indexMu.Unlock()
		s.dropLogIndexLocked()
	})
	ctx := t.Context()
	ja, _ := ready(t, s)
	if err := s.started(ja.Claim); err != nil {
		t.Fatal(err)
	}
	jb, err := s.Claim(ctx)
	if err != nil || jb.Claim == "" || jb.Project.Name != pb.Name {
		t.Fatalf("second todo claim: %+v %v", jb, err)
	}
	if err := s.started(jb.Claim); err != nil {
		t.Fatal(err)
	}
	ask := func(j p.Job, qid string) error {
		return s.leadComment(ctx, j.Claim, p.Comment{RequestID: qid, Role: "lead",
			Text: "选哪个方案？", NeedsInput: true, Options: []string{"方案 A", "方案 B"}})
	}
	if err := ask(ja, "q-ab"); err != nil {
		t.Fatal(err)
	}
	if err := ask(jb, "q-cd"); err != nil {
		t.Fatal(err)
	}
	live := func(name, issue, want string) {
		t.Helper()
		it, e := s.Item(ctx, name, issue)
		if e != nil || it.QuestionID != want {
			t.Fatalf("%s/%s live question = %q, want %q (%v)", name, issue, it.QuestionID, want, e)
		}
	}
	live(pa.Name, ja.Issue.ID, "q-ab")
	live(pb.Name, jb.Issue.ID, "q-cd")

	// The explicit option answer B clears exactly its own todo.
	if err := s.Act(ctx, p.Action{Action: "reply", Project: pa.Name, Issue: ja.Issue.ID,
		Text: "方案 B", RequestID: "ans-b", QuestionID: "q-ab"}); err != nil {
		t.Fatal(err)
	}
	live(pa.Name, ja.Issue.ID, "")
	live(pb.Name, jb.Issue.ID, "q-cd")
}
