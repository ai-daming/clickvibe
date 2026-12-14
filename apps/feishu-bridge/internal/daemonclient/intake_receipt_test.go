package daemonclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestArtifactReceiptFailedAndUnknownCarryNoDeliveredMessageID(t *testing.T) {
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		bodies = append(bodies, string(buf[:n]))
		_ = json.NewEncoder(w).Encode(IntakeSession{ID: "sess-1"})
	}))
	defer ts.Close()
	c := New("node-1", ts.URL, "token", nil)
	ctx := context.Background()
	if _, err := c.SubmitIntake(ctx, "sess-1", IntakeInput{ID: "r1", Kind: "artifact_receipt", ArtifactID: "m1", DeliveryState: "unknown", DeliveredMessageID: "om_x", Actor: "owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SubmitIntake(ctx, "sess-1", IntakeInput{ID: "r2", Kind: "artifact_receipt", ArtifactID: "m1", DeliveryState: "failed", DeliveredMessageID: "om_y", Actor: "owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SubmitIntake(ctx, "sess-1", IntakeInput{ID: "r3", Kind: "artifact_receipt", ArtifactID: "m1", DeliveryState: "delivered", DeliveredMessageID: "om_z", Actor: "owner"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bodies[0], "delivered_message_id") || strings.Contains(bodies[1], "delivered_message_id") {
		t.Fatalf("failed/unknown receipts leaked a delivered message id: %s | %s", bodies[0], bodies[1])
	}
	if !strings.Contains(bodies[2], `"delivered_message_id":"om_z"`) {
		t.Fatalf("verified delivery lost its message id: %s", bodies[2])
	}
}
