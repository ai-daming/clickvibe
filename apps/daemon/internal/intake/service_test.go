package intake

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func testResolve(_ context.Context, name string) (config.Repo, error) {
	return config.Repo{Repo: name, BaseBranch: "dev", Enabled: true}, nil
}

func openIntakeStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func seedFeishu(t *testing.T, s *Service, repo, conversation string, attachments []Attachment) Session {
	t.Helper()
	session, err := s.Start(t.Context(), "", "", Create{Repo: repo, Origin: &Origin{
		Connector: "feishu:bot", Conversation: conversation, Requester: "requester",
	}, Input: Input{ID: "original", Kind: "message", Text: "给任务列表加项目筛选", Attachments: attachments}})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func loadIntakeRecord(t *testing.T, db *store.Store, id string) (store.IntakeRow, record) {
	t.Helper()
	row, err := db.ReadIntake(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := unpack(row)
	if err != nil {
		t.Fatal(err)
	}
	return row, r
}

func TestIntakeApprovalSurvivesRestartWithPrivateAttachments(t *testing.T) {
	db, path := openIntakeStore(t)
	s := New(db, testResolve)
	encoded := base64.StdEncoding.EncodeToString([]byte("private evidence"))
	session := seedFeishu(t, s, "acme/app", "chat/root", []Attachment{{Name: "note.txt", ContentType: "text/plain", DataBase64: encoded}})
	if got := session.Messages[0].Attachments[0].DataBase64; got != "" {
		t.Fatalf("attachment bytes returned publicly: %q", got)
	}
	row, _ := loadIntakeRecord(t, db, session.ID)
	shown := nowMilli() - 50
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.Status, r.DeliveryID, r.OfferAt = statusAwaitingConfirmation, "confirm-offer", shown-10
		r.Messages = append(r.Messages, Message{ID: "confirm-offer", Role: "assistant", Text: "请确认建单"})
		row.NextAt = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, current := loadIntakeRecord(t, db, session.ID)
	confirm := Input{ID: "approval", Kind: "confirm", Actor: "requester", Revision: current.Revision, SentAt: shown + 1}
	if _, err := s.Add(t.Context(), "", session.ID, confirm); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("confirmation without delivery evidence = %v", err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "delivery", Kind: "delivered", Actor: "requester", DeliveryID: "confirm-offer", SentAt: shown}); err != nil {
		t.Fatal(err)
	}
	stale := confirm
	stale.SentAt = shown - 1
	if _, err := s.Add(t.Context(), "", session.ID, stale); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("confirmation sent before delivery = %v", err)
	}
	foreign := confirm
	foreign.Actor = "other"
	if _, err := s.Add(t.Context(), "", session.ID, foreign); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("confirmation from another actor = %v", err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, confirm); err != nil {
		t.Fatal(err)
	}
	row, r := loadIntakeRecord(t, db, session.ID)
	if r.ApprovedID != confirm.ID || r.ApprovedRevision != r.Revision || r.Pending != pendingSummary {
		t.Fatalf("authorization not durably recorded: %+v", r)
	}
	if err := s.failRead(t.Context(), row, "拉取仓库", context.DeadlineExceeded, true); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = New(reopened, testResolve)
	row, r = loadIntakeRecord(t, reopened, session.ID)
	if r.Status != statusRetrying || r.ApprovedID != confirm.ID || row.NextAt <= 0 || r.Messages[0].Attachments[0].DataBase64 != encoded {
		t.Fatalf("retry plan or private evidence lost: status=%s approved=%s due=%d", r.Status, r.ApprovedID, row.NextAt)
	}
	if _, err := s.Add(t.Context(), "", session.ID, confirm); err != nil {
		t.Fatalf("exact replay = %v", err)
	}
	changed := confirm
	changed.Text = "取消"
	if _, err := s.Add(t.Context(), "", session.ID, changed); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("mutated idempotent payload = %v", err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "scope-change", Kind: "message", Actor: "requester", Text: "换个范围", SentAt: shown + 2}); err != nil {
		t.Fatal(err)
	}
	_, r = loadIntakeRecord(t, reopened, session.ID)
	if r.ApprovedID != "" || r.Pending != pendingDiscussion || r.Revision <= session.Revision {
		t.Fatalf("prior authorization survived new scope: %+v", r)
	}
	if _, err := s.mutate(t.Context(), row, func(*store.IntakeRow, *record) error {
		t.Fatal("stale worker reached its publish boundary")
		return nil
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale write claim recognized as %v", err)
	}
}

func TestIntakeInitialExplicitScopeAndBranch(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	for _, tc := range []struct {
		id, text, branch string
		direct           bool
	}{
		{"direct", "请新建 Issue：新增项目下拉筛选", "dev", true},
		{"deferred", "请新建 Issue：新增项目下拉筛选，但先等等", "dev", false},
		{"quoted", "「请新建 Issue：新增项目下拉筛选」", "dev", false},
		{"branch", "/base-branch release\n新增项目下拉筛选", "release", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			started, err := s.Start(t.Context(), "web:1", tc.id, Create{Repo: "acme/app",
				Input: Input{ID: tc.id, Kind: "message", Text: tc.text}})
			if err != nil {
				t.Fatal(err)
			}
			_, r := loadIntakeRecord(t, db, started.ID)
			if r.Pending != pendingDiscussion || r.validApproval() {
				t.Fatalf("initial text alone must stay unauthorized: pending=%s approved=%t", r.Pending, r.validApproval())
			}
			if r.Branch != tc.branch {
				t.Fatalf("initial branch=%s, want %s", r.Branch, tc.branch)
			}
			wantPending, wantApproved := pendingDiscussion, false
			if tc.direct {
				driveDirectDiscussion(t, s, started.ID)
				_, r = loadIntakeRecord(t, db, started.ID)
				wantPending, wantApproved = pendingSummary, true
			}
			if r.Pending != wantPending || r.Branch != tc.branch || r.validApproval() != wantApproved {
				t.Fatalf("pending=%s, branch=%s, approved=%t", r.Pending, r.Branch, r.validApproval())
			}
		})
	}
}

func TestIntakePendingGateAndWriteUnknownDoNotCrossRepositories(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	row, _ := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.Writing, r.Status, row.NextAt = true, statusWriteUnknown, 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		repo string
		want bool
	}{{"acme/app", true}, {"acme/other", false}} {
		got, err := s.Pending(t.Context(), test.repo, test.repo+"#5")
		if err != nil || got != test.want {
			t.Fatalf("pending(%s) = %t, %v", test.repo, got, err)
		}
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{ID: "resume", Kind: "resume", Actor: "requester", Revision: session.Revision}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("resuming an uncertain write = %v", err)
	}
}

func TestIntakeReusedIssueBindingConflictAllowsOnlyNew(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	row, _ := loadIntakeRecord(t, db, session.ID)
	if _, err := s.mutate(t.Context(), row, func(row *store.IntakeRow, r *record) error {
		r.DuplicateNumber, r.DuplicateChoice, r.IssueReused = 42, "reuse", true
		finishIssue(row, r, 42, "https://github.com/acme/app/issues/42")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	conflict := Input{ID: "binding-conflict", Kind: "binding_conflict", Actor: "requester", Revision: session.Revision}
	stale, err := s.Add(t.Context(), "", session.ID, conflict)
	if err != nil || stale.Status != statusAwaitingDuplicate || stale.IssueKey != "" || stale.IssueReused || len(stale.Actions) != 2 || stale.Actions[0] != "new" {
		t.Fatalf("unexpected binding conflict state: %+v, %v", stale, err)
	}
	repeat, err := s.Add(t.Context(), "", session.ID, conflict)
	if err != nil || repeat.DeliveryID != stale.DeliveryID || repeat.Revision != stale.Revision {
		t.Fatalf("replayed conflict opened a new offer: %+v, %v", repeat, err)
	}
	_, r := loadIntakeRecord(t, db, session.ID)
	if _, err := s.Add(t.Context(), "", session.ID, Input{
		ID: "conflict-receipt", Kind: "delivered", Actor: "requester", DeliveryID: stale.DeliveryID, SentAt: r.OfferAt,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{
		ID: "again", Kind: "reuse", Actor: "requester", Revision: r.Revision, SentAt: r.OfferAt + 1,
	}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("existing binding permitted repeat reuse: %v", err)
	}
	if _, err := s.Add(t.Context(), "", session.ID, Input{
		ID: "create-instead", Kind: "new", Actor: "requester", Revision: r.Revision, SentAt: r.OfferAt + 1,
	}); err != nil {
		t.Fatalf("valid replacement create: %v", err)
	}
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Pending != pendingSummary || r.ApprovedID != "create-instead" || r.DuplicateChoice != "new" {
		t.Fatalf("replacement not authorized under the new scope: %+v", r)
	}
}
