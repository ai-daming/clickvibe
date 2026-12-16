package intake

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
)

func TestNativeLeadDiscussion(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "board/owner", nil)
	g := &recoveryGitHub{}
	agent := &recoveryAgent{results: []intakeagent.Result{{
		Reply: "可以显示任务标签",
		NativeLead: &leadsession.Ref{
			Key:     strings.Repeat("a", 64),
			ID:      "native-1",
			BaseSHA: strings.Repeat("c", 40),
			Repo:    "acme/app",
			Branch:  "dev",
			Backend: "pi",
			Model:   "configured",
		},
	}}}
	opts := WorkerOptions{Agent: agent, GitHub: g, AgentBackend: "pi", AgentModel: "configured", AgentProvider: "route1"}
	s.runDue(t.Context(), opts)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.NativeLead == nil {
		t.Fatalf("native lead not persisted: status=%s err=%q", r.Status, r.Error)
	}
	ref := *r.NativeLead
	repo, err := testResolve(t.Context(), "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	want := leadsession.Ref{
		Key:         strings.Repeat("a", 64),
		ID:          "native-1",
		BaseSHA:     strings.Repeat("c", 40),
		Repo:        "acme/app",
		Branch:      "dev",
		Backend:     "pi",
		Model:       "configured",
		Provider:    "route1",
		Fingerprint: leadsession.Fingerprint(repo.Roles.Lead, repo.ModelConnections),
	}
	if ref != want {
		t.Fatalf("native lead = %+v, want %+v", ref, want)
	}
	data, err := json.Marshal(r.snapshot().Session)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "native_lead") || strings.Contains(string(data), "native-1") {
		t.Fatalf("public session exposes native lead: %s", data)
	}
}

func TestNativeLeadWebApproval(t *testing.T) {
	for _, tc := range []struct {
		name   string
		button bool
	}{
		{name: "chat"},
		{name: "button", button: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openIntakeStore(t)
			s := New(db, testResolve)
			sess, err := s.Start(t.Context(), "web:1", "case", Create{Repo: "acme/app", Input: Input{ID: "question", Kind: "message", Text: "留言板昵称显示标签"}})
			if err != nil {
				t.Fatal(err)
			}
			g := &recoveryGitHub{}
			first := leadsession.Ref{
				Key:     strings.Repeat("a", 64),
				ID:      "native-1",
				BaseSHA: strings.Repeat("c", 40),
				Repo:    "acme/app",
				Branch:  "dev",
				Backend: "pi",
				Model:   "configured",
			}
			second := first
			second.BaseSHA = ""
			agent := &recoveryAgent{results: []intakeagent.Result{
				{Intent: intakeagent.IntentSupplement, Reply: "已查证", ScopeRestatement: "认证名优先，未起名则用任务标签", NativeLead: &first},
				{Intent: intakeagent.IntentComplete, Draft: summaryDraft(), NativeLead: &second},
			}}
			opts := WorkerOptions{Agent: agent, GitHub: g, AgentBackend: "pi", AgentProvider: "route1", AgentModel: "configured"}
			s.runDue(t.Context(), opts)
			v, err := s.Get(t.Context(), "web:1", sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			msg := Input{Kind: "message", ID: "ok", Text: "没错，就这样", ParentMessageID: v.Messages[1].ID}
			if tc.button {
				msg = Input{Kind: "confirm", ID: "ok", Revision: v.Revision}
			}
			if _, err := s.Add(t.Context(), "web:1", sess.ID, msg); err != nil {
				t.Fatal(err)
			}
			s.runDue(t.Context(), opts)
			s.runDue(t.Context(), opts)
			_, r := loadIntakeRecord(t, db, sess.ID)
			if r.Status != statusCompleted || g.posts != 1 || r.NativeLead == nil || r.NativeLead.BaseSHA != first.BaseSHA {
				t.Fatalf("approval result: status=%s posts=%d native=%+v", r.Status, g.posts, r.NativeLead)
			}
		})
	}
}

func TestNativeLeadDoesNotReuseSHAForDifferentID(t *testing.T) {
	repo, err := testResolve(t.Context(), "acme/app")
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("a", 64)
	sha := strings.Repeat("c", 40)
	r := record{NativeLead: &leadsession.Ref{
		Key:         key,
		ID:          "native-1",
		BaseSHA:     sha,
		Repo:        "acme/app",
		Branch:      "dev",
		Fingerprint: leadsession.Fingerprint(repo.Roles.Lead, repo.ModelConnections),
	}}
	r.rememberNativeLead(&leadsession.Ref{Key: key, ID: "native-2", Repo: "acme/app", Branch: "dev"}, repo, WorkerOptions{})
	if r.NativeLead == nil || r.NativeLead.BaseSHA != "" {
		t.Fatalf("different id reused base SHA: %+v", r.NativeLead)
	}
}

func TestNativeLeadLegacyRecordDecodes(t *testing.T) {
	var r record
	legacy := `{"id":"legacy","status":"collecting","messages":[]}`
	if err := json.Unmarshal([]byte(legacy), &r); err != nil {
		t.Fatal(err)
	}
	if r.NativeLead != nil {
		t.Fatalf("legacy record decoded native lead: %+v", r.NativeLead)
	}
}

func TestLeadDesignSharesBoundTopic(t *testing.T) {
	svc, session, host, agent := pilotFixture(t)
	options := WorkerOptions{GitHub: host, Agent: agent}
	svc.runDue(t.Context(), options)
	row, rec := loadIntakeRecord(t, svc.DB, session.ID)
	repo, err := svc.Resolve(t.Context(), session.Repo)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.SpecEnabled || rec.IssueKey == "" {
		t.Fatalf("expected a bound topic for design, got %q", rec.IssueKey)
	}
	req, cleanup, err := svc.prepareModelRequest(t.Context(), options, row, rec, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if req.ConversationID != session.ID || req.LoadOpenIssues == nil {
		t.Fatalf("lost topic or changed repository scope on entering design: topic=%q, issue reader=%t", req.ConversationID, req.LoadOpenIssues != nil)
	}
}
