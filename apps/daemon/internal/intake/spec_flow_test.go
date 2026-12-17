package intake

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type pilotHost struct {
	createGitHub
	current     issue.Issue
	changes     int
	loseReceipt bool
}

func (host *pilotHost) GetIntakeIssue(context.Context, config.Repo, int) (codehost.IntakeIssue, error) {
	return codehost.IntakeIssue{Number: 42, State: "open", URL: "https://github.com/acme/app/issues/42", Labels: host.current.Labels}, nil
}

func TestSpecPilotReuseDoesNotReplaceAnotherOrigin(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	ctx := t.Context()
	options := WorkerOptions{GitHub: host, Agent: agent}
	service.runDue(ctx, options)
	host.current.Labels = []string{issue.IgnoreLabel}
	other := startDirectCreate(t, service, "room/other")
	if _, err := service.mutate(ctx, mustRow(t, service.DB, other.ID), func(_ *store.IntakeRow, rec *record) error {
		rec.DuplicateChoice, rec.DuplicateNumber, rec.Pending = "reuse", 42, pendingReuse
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	service.runDue(ctx, options)
	row, got := loadIntakeRecord(t, service.DB, other.ID)
	if !got.BindingConflict || got.Status != statusAwaitingDuplicate || got.IssueKey != "" || row.NextAt != 0 {
		t.Fatalf("reuse remains dispatchable: %s %s %d", got.Status, got.IssueKey, row.NextAt)
	}
	for _, m := range got.Messages {
		if m.Role == intakeagent.RoleAssistant && strings.Contains(m.Text, issue.IgnoreLabel) {
			t.Fatal("sent an ignore receipt for a failed binding")
		}
	}
	job, err := service.DB.ReadSpec(ctx, session.Repo+"#42")
	if err != nil || job.IntakeID != session.ID {
		t.Fatalf("original association lost: %s %v", job.IntakeID, err)
	}
}

func TestSpecChangePreservesMetadataAndAcceptanceTicks(t *testing.T) {
	body := "## Goal\nold goal\n## Acceptance Criteria\n- [x] done\n- [ ] before\n## Dependencies\nDepends-on: #5"
	for _, change := range []intakeagent.SpecChangeProposal{
		{Before: "5", After: "9"}, {Before: "- [x] done", After: "- [ ] done"},
		{Before: "before", After: "after\nDepends-on: #6"}, {Before: "old goal", After: "new goal\n## Metadata"},
	} {
		if validSpecChange(&change, body) {
			t.Errorf("invalid proposal accepted: %+v", change)
		}
	}
	change := intakeagent.SpecChangeProposal{Before: "- [ ] before", After: "- [ ] after\n- [ ] another"}
	if !validSpecChange(&change, body) {
		t.Fatal("valid additional criterion rejected")
	}
}

func (host *pilotHost) GetIssue(context.Context, config.Repo, string) (issue.Issue, error) {
	return host.current, nil
}
func (host *pilotHost) Comments(context.Context, config.Repo, int) ([]codehost.Comment, error) {
	return []codehost.Comment{{ID: 13, Author: "requester", Body: "important exception"}}, nil
}
func (host *pilotHost) GetBranchSHA(context.Context, config.Repo, string) (string, bool, error) {
	return strings.Repeat("a", 40), true, nil
}
func (host *pilotHost) UpdateIssueBody(_ context.Context, _ config.Repo, _ int, body string) error {
	host.changes++
	host.current.Body = body
	if host.loseReceipt {
		return errors.New("lost acknowledgement")
	}
	return nil
}

type pilotAgent struct {
	createAgent
	requests []intakeagent.SpecRequest
	analyze  func(intakeagent.SpecRequest) intakeagent.SpecResult
}

func (agent *pilotAgent) Intake(ctx context.Context, input intakeagent.Request) (intakeagent.Result, error) {
	if input.Design == nil {
		return agent.createAgent.Intake(ctx, input)
	}
	request := *input.Design
	agent.requests = append(agent.requests, request)
	result := agent.analyze(request)
	result.BaseSHA = request.BaseSHA
	result.InputVersion = request.InputVersion
	return intakeagent.Result{Design: &result}, nil
}

func pilotFixture(t *testing.T) (*Service, Session, *pilotHost, *pilotAgent) {
	t.Helper()
	db, _ := openIntakeStore(t)
	service := New(db, func(ctx context.Context, name string) (config.Repo, error) {
		repo, err := testResolve(ctx, name)
		repo.RequireSpec = true
		return repo, err
	})
	session := startDirectCreate(t, service, "room/root")
	host := &pilotHost{current: issue.Issue{Repo: session.Repo, Number: 42, Title: "Issue", Body: strings.Repeat("正文", 700) + "\n## Acceptance Criteria\n- [ ] before", State: "open"}}
	agent := &pilotAgent{analyze: func(intakeagent.SpecRequest) intakeagent.SpecResult {
		return intakeagent.SpecResult{Status: "ready", Summary: "核对完成", Specification: "verify both entries"}
	}}
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(t.Context(), session.Repo, now); err != nil {
		t.Fatal(err)
	}
	host.postErr = func(int) error {
		if err := db.CommitDiscovery(t.Context(), session.Repo, now, []store.Task{{Repo: session.Repo, Title: "Issue", IssueNumber: 42, IssueKey: session.Repo + "#42", State: store.Queued, CreatedAt: now, SpecInput: &store.DiscoverySpec{Body: host.postBodies[0]}}}, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := db.Claim(t.Context(), 1, []string{session.Repo}); ok || err != nil {
			t.Fatalf("early dispatch %v %v", ok, err)
		}
		return nil
	}
	return service, session, host, agent
}

func TestSpecPilotCreateAndConcurrentSupplement(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	ctx := t.Context()
	scan := host.postErr
	supplement := Input{ID: "supplement", Kind: "message", Actor: "requester", Text: "保留右边的内容", ParentMessageID: "original"}
	host.postErr = func(attempt int) error {
		if err := scan(attempt); err != nil {
			return err
		}
		if _, err := service.Add(ctx, "", session.ID, supplement); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	options := WorkerOptions{GitHub: host, Agent: agent}
	service.runDue(ctx, options)
	if _, err := service.Add(ctx, "", session.ID, supplement); err != nil {
		t.Fatal(err)
	}
	agent.analyze = func(req intakeagent.SpecRequest) intakeagent.SpecResult {
		if !strings.Contains(req.IssueBody, "before") || len(req.Comments) != 1 || len(req.Request.Turns) < 2 {
			t.Fatalf("missing original evidence: %+v", req)
		}
		if len(agent.requests) == 1 {
			if _, err := service.Add(ctx, "", session.ID, Input{ID: "correction", Kind: "message", Actor: "requester", Text: "是左边"}); err != nil {
				t.Fatal(err)
			}
			return intakeagent.SpecResult{Status: "ready", Specification: "obsolete"}
		}
		return intakeagent.SpecResult{Status: "ready", Specification: "corrected", Summary: "按更正核验"}
	}
	service.runSpec(ctx, options)
	if _, ok, err := service.DB.Claim(ctx, 1, []string{session.Repo}); ok || err != nil {
		t.Fatalf("stale dispatch %v %v", ok, err)
	}
	service.runSpec(ctx, options)
	got, err := service.Get(ctx, "", session.ID)
	if err != nil || got.SpecStatus != "ready" || got.SpecSummary != "按更正核验" || host.posts != 1 || len(agent.requests) != 2 {
		t.Fatalf("result=%+v posts=%d analyses=%d err=%v", got, host.posts, len(agent.requests), err)
	}
	if _, ok, err := service.DB.Claim(ctx, 1, []string{session.Repo}); !ok || err != nil {
		t.Fatalf("missing admission %v %v", ok, err)
	}
}

func TestSpecPilotChangeNeedsAuthorizedReadback(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	ctx := t.Context()
	options := WorkerOptions{GitHub: host, Agent: agent}
	service.runDue(ctx, options)
	agent.analyze = func(req intakeagent.SpecRequest) intakeagent.SpecResult {
		if strings.Contains(req.IssueBody, "after") {
			return intakeagent.SpecResult{Status: "ready", Specification: "changed acceptance"}
		}
		return intakeagent.SpecResult{Status: "question", Question: "是否更新验收？", ChangeProposal: &intakeagent.SpecChangeProposal{Before: "- [ ] before", After: "- [ ] after", Reason: "需求发生变化"}}
	}
	service.runSpec(ctx, options)
	got, err := service.Get(ctx, "", session.ID)
	if err != nil || got.SpecStatus != "question" || host.changes != 0 || !strings.Contains(got.SpecQuestion, "before") {
		t.Fatalf("no actionable diff: %+v %v", got, err)
	}
	approval := Input{Actor: "other", Kind: "approve_issue_edit", ID: "approval", Revision: got.Revision, DeliveryID: got.DeliveryID, SentAt: nowMilli() + 1}
	if _, err := service.Add(ctx, "", session.ID, approval); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("foreign authorization: %v", err)
	}
	approval.Actor = "requester"
	if _, err := service.Add(ctx, "", session.ID, approval); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("undelivered authorization: %v", err)
	}
	if _, err := service.Add(ctx, "", session.ID, Input{ID: "receipt", Kind: "delivered", Actor: "requester", DeliveryID: got.DeliveryID, SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	approval.SentAt = nowMilli() + 2
	if _, err := service.Add(ctx, "", session.ID, approval); err != nil {
		t.Fatal(err)
	}
	host.current.Body = "preserve third-party edit\n" + host.current.Body
	host.loseReceipt = true
	service.runSpec(ctx, WorkerOptions{GitHub: host, ResolveLead: func(config.Repo) (intakeagent.Agent, string, string, string, error) {
		t.Error("authorized issue edit must not require model routing")
		return nil, "", "", "", errors.New("Lead offline")
	}})
	service.runSpec(ctx, options)
	if host.changes != 1 || !strings.Contains(host.current.Body, "preserve third-party edit") || !strings.Contains(host.current.Body, "- [ ] after") {
		t.Fatalf("changes=%d body=%v", host.changes, host.current.Body)
	}
	if _, ok, err := service.DB.Claim(ctx, 1, []string{session.Repo}); !ok || err != nil {
		t.Fatalf("missing readback admission %v %v", ok, err)
	}
}

func TestSpecPilotManualAnswerRechecksBeforeLead(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	ctx := t.Context()
	key := session.Repo + "#42"
	now := time.Now().UTC()
	manual := store.Task{Repo: session.Repo, IssueKey: key, IssueNumber: 42, Title: host.current.Title, State: store.Queued, CreatedAt: now, SpecInput: &store.DiscoverySpec{Body: host.current.Body}}
	if err := service.DB.CommitDiscovery(ctx, session.Repo, now, []store.Task{manual}, nil); err != nil {
		t.Fatal(err)
	}
	agent.analyze = func(req intakeagent.SpecRequest) intakeagent.SpecResult {
		if len(agent.requests) == 1 {
			return intakeagent.SpecResult{Status: "question", Question: "保留哪一侧？"}
		}
		if !strings.Contains(strings.Join(req.Decisions, " "), "保留左侧") || len(req.Request.Turns) != 0 {
			t.Fatalf("handwritten source mixed or reply lost: %+v", req)
		}
		return intakeagent.SpecResult{Status: "ready", Specification: "保留左侧"}
	}
	options := WorkerOptions{GitHub: host, Agent: agent}
	service.runSpec(ctx, options)
	if err := service.DB.Change(ctx, func(tx *store.Tx) error {
		task, err := tx.TaskForSpec(key)
		if err != nil || task.State != store.NeedsInput {
			return errors.New("missing manual specification question")
		}
		_, err = hitl.Apply(ctx, tx, task.ID, "reply", "web", []byte(`{"text":"保留左侧"}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := service.DB.Claim(ctx, 1, []string{session.Repo}); err != nil || ok {
		t.Fatalf("manual reply bypassed Spec: %v %v", ok, err)
	}
	service.runSpec(ctx, options)
	if _, ok, err := service.DB.Claim(ctx, 1, []string{session.Repo}); err != nil || !ok || len(agent.requests) != 2 {
		t.Fatalf("manual spec failed to resume: %v %v", ok, err)
	}
}

func TestSpecPilotAdmittedReplyOnlyOnce(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	service.ApplyTaskAction = hitl.Apply
	ctx := t.Context()
	options := WorkerOptions{GitHub: host, Agent: agent}
	service.runDue(ctx, options)
	service.runSpec(ctx, options)
	task, ok, err := service.DB.Claim(ctx, 1, []string{session.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	input := Input{ID: "follow-after-admit", Kind: "message", Actor: "other", Text: "不要动右边"}
	if _, err := service.Add(ctx, "", session.ID, input); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("foreign reply: %v", err)
	}
	input.Actor = "requester"
	for range 2 {
		view, err := service.Add(ctx, "", session.ID, input)
		if err != nil || view.SpecStatus != store.SpecAdmitted {
			t.Fatalf("reply: %s %v", view.SpecStatus, err)
		}
	}
	service.runSpec(ctx, options)
	messages, err := service.DB.ListActorMessages(ctx, task.ID, 20)
	if err != nil || len(messages) != 1 || len(agent.requests) != 1 || host.posts != 1 {
		t.Fatalf("mail=%d specs=%d creates=%d err=%v", len(messages), len(agent.requests), host.posts, err)
	}
}

func TestSpecPilotChangedSameLineRequiresFreshConsent(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	ctx := t.Context()
	options := WorkerOptions{GitHub: host, Agent: agent}
	service.runDue(ctx, options)
	agent.analyze = func(req intakeagent.SpecRequest) intakeagent.SpecResult {
		return intakeagent.SpecResult{Status: "question", Question: "是否更新验收？", ChangeProposal: &intakeagent.SpecChangeProposal{Before: "before", After: "after", Reason: "验收变化"}}
	}
	service.runSpec(ctx, options)
	view, err := service.Get(ctx, "", session.ID)
	if err != nil || view.SpecStatus != "question" {
		t.Fatalf("offer %v %v", view.SpecStatus, err)
	}
	if _, err = service.Add(ctx, "", session.ID, Input{ID: "receipt", Kind: "delivered", Actor: "requester", DeliveryID: view.DeliveryID, SentAt: nowMilli()}); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Add(ctx, "", session.ID, Input{ID: "edit", Kind: "approve_issue_edit", Actor: "requester", DeliveryID: view.DeliveryID, Revision: view.Revision, SentAt: nowMilli() + 1}); err != nil {
		t.Fatal(err)
	}
	host.current.Body += " (except archived items)"
	service.runSpec(ctx, options)
	view, err = service.Get(ctx, "", session.ID)
	if err != nil || host.changes != 0 || view.SpecStatus != "blocked" {
		t.Fatalf("changed criterion overwritten: writes=%d status=%s err=%v", host.changes, view.SpecStatus, err)
	}
}

func TestSpecPilotReferenceBindingIsAtomic(t *testing.T) {
	ctx := t.Context()
	db, _ := openIntakeStore(t)
	service := New(db, testResolve)
	scope := MaterialScope{Owner: "web:1"}
	upload := MaterialUpload{Name: "nine.md", ContentType: "text/markdown", OperationID: "upload-1", CreateKey: "draft", Repo: "acme/app", Data: []byte("只保留左侧")}
	view, err := service.UploadMaterial(ctx, scope, "", upload)
	if err != nil {
		t.Fatal(err)
	}
	request := Create{Repo: upload.Repo, Input: Input{ID: "first", Kind: "message", Attachments: []Attachment{{ID: view.ID, Name: upload.Name, ContentType: upload.ContentType}}}}
	if _, err := service.Start(ctx, "web:2", upload.CreateKey, request); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("other user referenced a private upload: %v", err)
	}
	session, err := service.Start(ctx, scope.Owner, upload.CreateKey, request)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := service.Add(ctx, scope.Owner, session.ID, Input{ID: "again", Kind: "message", Attachments: []Attachment{{ID: view.ID}}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := service.Add(ctx, scope.Owner, session.ID, Input{ID: "mixed", Kind: "message", Attachments: []Attachment{{ID: view.ID, Name: upload.Name, DataBase64: "YQ=="}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("inline/reference ambiguity accepted: %v", err)
	}
	_, data, err := service.ReadMaterial(ctx, scope, session.ID, view.ID)
	if err != nil || string(data) != string(upload.Data) {
		t.Fatalf("material not bound: %v", err)
	}
	current, err := service.Get(ctx, scope.Owner, session.ID)
	if err != nil || len(current.Messages) != 2 || current.Messages[0].Attachments[0].ID != view.ID || current.SpecRevision != 2 {
		t.Fatalf("reference replay changed transcript: %+v %v", current, err)
	}
	agent := &materialDiscussion{data: string(upload.Data)}
	options := WorkerOptions{Agent: agent, GitHub: &recoveryGitHub{}, AttachmentDir: t.TempDir()}
	service.runDue(ctx, options)
	first, err := service.Get(ctx, scope.Owner, session.ID)
	if err != nil || first.Status != statusAwaitingConfirmation || !agent.read {
		t.Fatalf("referenced file unavailable to discussion: %s %s %v", first.Status, first.Error, err)
	}
	if _, err := service.Add(ctx, scope.Owner, session.ID, Input{ID: "follow-up", Kind: "message", Text: "左侧是哪里？"}); err != nil {
		t.Fatal(err)
	}
	service.runDue(ctx, options)
	second, err := service.Get(ctx, scope.Owner, session.ID)
	if err != nil || second.Status != first.Status || second.DeliveryID != first.DeliveryID || second.ScopeRevision != first.ScopeRevision || second.UnanalyzedInputs != 0 {
		t.Fatalf("follow-up lost original offer: %s %s %v", second.Status, second.Error, err)
	}
}

type materialDiscussion struct {
	recoveryAgent
	data string
	read bool
}

func (agent *materialDiscussion) Intake(_ context.Context, request intakeagent.Request) (intakeagent.Result, error) {
	if agent.read {
		return intakeagent.Result{Intent: intakeagent.IntentSupplement, Reply: "左侧是列表。", ScopeUnchanged: true}, nil
	}
	data, err := os.ReadFile(request.Turns[0].Attachments[0].Path)
	if err != nil || string(data) != agent.data {
		return intakeagent.Result{}, errors.New("original not received")
	}
	agent.read = true
	return intakeagent.Result{Intent: intakeagent.IntentSupplement, Reply: "会保留左侧。", ScopeRestatement: agent.data}, nil
}
