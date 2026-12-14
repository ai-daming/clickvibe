package intake

import (
	"encoding/base64"
	"errors"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestIntakeConfirmationMaterialScope(t *testing.T) {
	db, _ := openIntakeStore(t)
	service := New(db, testResolve)
	initial := Input{ID: "web-original", Kind: "message", Text: "保留左栏", Attachments: []Attachment{{Name: "example.png", ContentType: "image/png", DataBase64: base64.StdEncoding.EncodeToString(publicationTestPNG(t))}}}
	started, err := service.Start(t.Context(), "web:1", "photo", Create{Repo: "acme/app", Input: initial})
	if err != nil {
		t.Fatal(err)
	}
	photo := legacyMaterialID(started.ID, initial.ID, 0)
	if got := started.Messages[0].Attachments[0]; got.ID != photo || got.DataBase64 != "" {
		t.Fatalf("no private reference: %q", got.ID)
	}
	_, rec := offerConfirmationPrompt(t, service, db, started.ID)
	input := Input{ID: "accept", Kind: "confirm", Revision: rec.Revision, PublishMaterialIDs: []string{"foreign"}}
	if _, err = service.Add(t.Context(), "web:1", started.ID, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign photo: %v", err)
	}
	input.Kind = "message"
	input.Text = "普通补充"
	input.PublishMaterialIDs = []string{photo}
	if _, err = service.Add(t.Context(), "web:1", started.ID, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("implicit publication: %v", err)
	}
	input.Kind = "confirm"
	input.Text = ""
	if _, err = service.Add(t.Context(), "web:1", started.ID, input); err != nil {
		t.Fatal(err)
	}
	_, stored := loadIntakeRecord(t, db, started.ID)
	if len(stored.PublishMaterialIDs) != 1 || stored.PublishMaterialIDs[0] != photo || !stored.validApproval() {
		t.Fatal("missing checked photo authorization")
	}
	input.PublishMaterialIDs = nil
	if _, err = service.Add(t.Context(), "web:1", started.ID, input); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("changed replay: %v", err)
	}
}

func TestArtifactDeliveryRequiredForCurrentOffer(t *testing.T) {
	db, _ := openIntakeStore(t)
	service := New(db, testResolve)
	session := seedFeishu(t, service, "acme/app", "chat/root", nil)
	revision := offerConfirmation(t, service, session, nowMilli()-5000)
	deliverConfirmation(t, service, session, nowMilli()-3000, "platform")
	row, rec := loadIntakeRecord(t, db, session.ID)
	in := Input{ID: "accept", Kind: "confirm", Revision: revision, SentAt: nowMilli(), Actor: rec.Origin.Requester}
	for _, state := range []string{"pending", "unknown", "failed"} {
		rec.Messages[len(rec.Messages)-1].Attachments = []Attachment{{ID: "exhibit", DeliveryState: state}}
		if err := applyDecision(&rec, &row, in, true); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("%s: %v", state, err)
		}
	}
	rec.Messages[len(rec.Messages)-1].Attachments[0].DeliveryState = "delivered"
	if err := applyDecision(&rec, &row, in, true); err != nil {
		t.Fatal(err)
	}
}
