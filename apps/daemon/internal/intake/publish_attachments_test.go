package intake

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const testAssetURL = "https://github.com/user-attachments/assets/9c429f1f-ef4b-4f82-91d8-d2c51c008633"

type intakePublishFixture struct {
	IssueClient
	issueCalls  int
	uploadCalls int
	uploadErr   error
	issueErr    error
	issueBody   string
}

func (g *intakePublishFixture) IntakeRepositoryID(context.Context, config.Repo) (int64, error) {
	return 123, nil
}

func (g *intakePublishFixture) UploadIntakeAttachment(_ context.Context, _ config.Repo, _ int64, name, _, _ string) (string, error) {
	g.uploadCalls++
	if name == "second.png" && g.uploadErr != nil {
		return "", g.uploadErr
	}
	return testAssetURL, nil
}

func (g *intakePublishFixture) CreateIntakeIssue(_ context.Context, _ config.Repo, _, body string, _ ...string) (github.CreatedIssue, error) {
	g.issueCalls++
	g.issueBody = body
	return github.CreatedIssue{Number: 42, URL: "https://github.com/acme/app/issues/42"}, g.issueErr
}

func approvedPublishSession(t *testing.T) (*Service, config.Repo, string) {
	t.Helper()
	db, _ := openIntakeStore(t)
	repo := config.Repo{Repo: "acme/app", BaseBranch: "dev", Enabled: true, GHConfigDir: t.TempDir()}
	s := New(db, func(context.Context, string) (config.Repo, error) { return repo, nil })
	session := seedFeishu(t, s, repo.Repo, "chat/root", nil)
	row, _ := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, authorizePublishFixture); err != nil {
		t.Fatal(err)
	}
	return s, repo, session.ID
}

func authorizePublishFixture(_ *store.IntakeRow, r *record) error {
	r.Messages = append(r.Messages, Message{ID: "confirm", Role: "user", Actor: r.Origin.Requester})
	r.ApprovedID, r.ApprovedRevision, r.Pending = "confirm", r.Revision, pendingSummary
	return nil
}

func TestIntakeAttachmentUnknownNeedsReconciliationAndDoesNotReplay(t *testing.T) {
	s, repo, id := approvedPublishSession(t)
	g := &intakePublishFixture{uploadErr: context.DeadlineExceeded}
	o := WorkerOptions{GitHub: g}
	files := []publishFile{
		{key: "original:0", name: "first.png", path: "fixture/first.png", mediaType: "image/png"},
		{key: "original:1", name: "second.png", path: "fixture/second.png", mediaType: "image/png"},
	}
	row, r := loadIntakeRecord(t, s.DB, id)
	if err := s.createIssue(t.Context(), o, row, r, repo, "title", "body", files); err != nil {
		t.Fatal(err)
	}
	row, r = loadIntakeRecord(t, s.DB, id)
	if r.Status != statusWriteUnknown || r.WritePhase != writeAttachment || r.Assets[files[0].key] != testAssetURL ||
		row.NextAt != 0 || g.uploadCalls != 2 || g.issueCalls != 0 {
		t.Fatalf("attachment journal=%s/%s next=%d assets=%v, upload=%d issue=%d", r.Status, r.WritePhase, row.NextAt, r.Assets, g.uploadCalls, g.issueCalls)
	}
	if pending, err := s.Pending(t.Context(), repo.Repo, repo.Repo+"#42"); err != nil || pending {
		t.Fatalf("upload-only uncertainty gated unrelated discovery: %t, %v", pending, err)
	}
	if _, err := s.Reconcile(t.Context(), id, Reconciliation{Revision: r.Revision, IssueNumber: 42}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("linked issue even though creation was never dispatched: %v", err)
	}
	reopened, err := s.Reconcile(t.Context(), id, Reconciliation{Revision: r.Revision, Reopen: true})
	if err != nil || reopened.Status != statusCollecting {
		t.Fatalf("reopen = %s, %v", reopened.Status, err)
	}
	row, r = loadIntakeRecord(t, s.DB, id)
	if r.ApprovedID != "" || r.Assets[files[0].key] != testAssetURL {
		t.Fatalf("reopen lost a verified asset or retained approval")
	}
	if _, ok := r.Assets[files[1].key]; !ok || r.Assets[files[1].key] != "" {
		t.Fatal("uncertain upload was rearmed")
	}
	row, err = s.mutate(t.Context(), row, authorizePublishFixture)
	if err != nil {
		t.Fatal(err)
	}
	r, err = unpack(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.createIssue(t.Context(), o, row, r, repo, "title", "body", files); err != nil {
		t.Fatal(err)
	}
	if g.uploadCalls != 2 || g.issueCalls != 1 || !strings.Contains(g.issueBody, "![first.png]("+testAssetURL+")") ||
		!strings.Contains(g.issueBody, "- `second.png`") {
		t.Fatalf("upload=%d issue=%d, body=%s", g.uploadCalls, g.issueCalls, g.issueBody)
	}
}

func TestIntakeUnknownIssueReadbackSettlesWithoutAnotherWrite(t *testing.T) {
	s, repo, id := approvedPublishSession(t)
	g := &intakePublishFixture{issueErr: context.DeadlineExceeded}
	o := WorkerOptions{GitHub: g}
	row, r := loadIntakeRecord(t, s.DB, id)
	if err := s.createIssue(t.Context(), o, row, r, repo, "title", "body", nil); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, s.DB, id)
	if r.Status != statusWriteUnknown || r.WritePhase != writeIssue {
		t.Fatalf("state=%s phase=%s", r.Status, r.WritePhase)
	}
	s.LookupIssue = func(_ context.Context, repo config.Repo, number int) (github.IntakeIssue, error) {
		if repo.Repo != "acme/app" || number != 42 {
			t.Fatalf("lookup %s#%d", repo.Repo, number)
		}
		return github.IntakeIssue{Number: 42, URL: "https://github.com/acme/app/issues/42"}, nil
	}
	sess, err := s.Reconcile(t.Context(), id, Reconciliation{Revision: r.Revision, IssueNumber: 42})
	if err != nil || sess.IssueKey != "acme/app#42" || sess.Status != statusCompleted || g.issueCalls != 1 {
		t.Fatalf("reconcile=%+v error=%v issue calls=%d", sess, err, g.issueCalls)
	}
}
