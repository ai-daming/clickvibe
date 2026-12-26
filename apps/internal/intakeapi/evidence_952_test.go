package intakeapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type evidenceDesk struct {
	*fakeDesk
	raw json.RawMessage
	err error
}

func (d *evidenceDesk) IntakeIssueEvidence(_ context.Context, project, issue string) (json.RawMessage, error) {
	if project != "demo" || issue != "1" {
		return nil, errors.New("unknown project or issue")
	}
	if d.err != nil {
		return nil, d.err
	}
	return d.raw, nil
}

func newEvidenceServer(t *testing.T, d *evidenceDesk) (*Client, string) {
	t.Helper()
	reg := NewRegistry("tok")
	scope, release := reg.Register("demo", d, nil, nil)
	t.Cleanup(release)
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, "tok", scope), srv.URL
}

func TestItemEvidenceSidecarAndRestrictedScope(t *testing.T) {
	d := &evidenceDesk{fakeDesk: &fakeDesk{}, raw: json.RawMessage(`{
		"issue":"1","configured_checks":2,
		"delivery":{"pending":"","summary":"merged","evidence":"go test ./... passed","gate_passed":true,
			"review":{"decision":"approve","round":2,"reviewer":"review","evidence":"tests passed","acceptance":"met"}},
		"models":[{"model":"zai/glm-5.3","provider":"zai","source":"last-reported","role":"worker","agent":"dev","occurred_at":"2026-01-02T03:04:05Z"}],
		"gaps":[{"scope":"deployment","reason":"no deployment record"}]
	}`)}
	c, base := newEvidenceServer(t, d)
	ctx := context.Background()
	it, ev, err := c.ItemWithEvidence(ctx, "demo", "1")
	if err != nil || it.Issue.ID != "1" || it.Detail != "secret" {
		t.Fatalf("item read with evidence: %+v %+v %v", it, ev, err)
	}
	if ev == nil || ev.ConfiguredChecks != 2 || ev.Delivery == nil || ev.Delivery.Review == nil ||
		ev.Delivery.Review.Decision != "approve" || len(ev.Models) != 1 ||
		ev.Models[0].Source != p.ModelSourceReported || len(ev.Gaps) != 1 || ev.Gaps[0].Scope != "deployment" {
		t.Fatalf("unexpected evidence sidecar: %+v", ev)
	}
	// The old Item method still returns the same Item and ignores the sidecar.
	legacy, err := c.Item(ctx, "demo", "1")
	if err != nil || legacy.Issue.ID != "1" || legacy.Detail != "secret" {
		t.Fatalf("legacy item read: %+v %v", legacy, err)
	}
	// The single-item read keeps Detail; the list still clips it.
	items, err := c.Items(ctx, "demo")
	if err != nil || len(items) != 1 || items[0].Detail != "" {
		t.Fatalf("list must stay clipped: %+v %v", items, err)
	}
	// Unknown/cross-project reads stay errors through the same path.
	if _, _, err := c.ItemWithEvidence(ctx, "other", "1"); err == nil {
		t.Fatal("cross-project item read accepted")
	}
	if _, _, err := c.ItemWithEvidence(ctx, "demo", "missing"); err == nil {
		t.Fatal("unknown issue read accepted")
	}
	// A wrong project query on the wire is rejected before any desk read.
	req, _ := http.NewRequest("GET", base+Prefix+"item?project=other&issue=1", nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("X-Intake-Scope", c.scope)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("cross-project wire read status = %d, want 400", resp.StatusCode)
	}
}

func TestItemEvidenceFailureKeepsItemAndStateGap(t *testing.T) {
	d := &evidenceDesk{fakeDesk: &fakeDesk{}, raw: json.RawMessage(`{"gaps":[{"scope":"runtime.events","reason":"partial"}]}`),
		err: errors.New("archive path /private/secret/main.log unreadable")}
	c, _ := newEvidenceServer(t, d)
	it, ev, err := c.ItemWithEvidence(context.Background(), "demo", "1")
	if err != nil || it.Issue.ID != "1" || it.Detail != "secret" {
		t.Fatalf("item must stay readable on evidence failure: %+v %v", it, err)
	}
	if ev == nil || len(ev.Gaps) == 0 || ev.Gaps[0].Scope != "evidence" {
		t.Fatalf("evidence failure must surface a gap: %+v", ev)
	}
	raw, _ := json.Marshal(ev)
	if strings.Contains(string(raw), "private") || strings.Contains(string(raw), "secret") {
		t.Fatalf("raw failure detail leaked into the gap: %s", raw)
	}
}

func TestItemEvidenceInvalidJSONKeepsKnownPart(t *testing.T) {
	d := &evidenceDesk{fakeDesk: &fakeDesk{}, raw: json.RawMessage(`not json`)}
	c, _ := newEvidenceServer(t, d)
	it, ev, err := c.ItemWithEvidence(context.Background(), "demo", "1")
	if err != nil || it.Issue.ID != "1" || ev == nil || len(ev.Gaps) == 0 || ev.Gaps[0].Scope != "evidence" {
		t.Fatalf("invalid evidence must keep item and state a gap: %+v %+v %v", it, ev, err)
	}
}

// A Desk without the optional Server capability keeps the old item shape;
// Intake sees a readable item with no evidence sidecar (never invented).
func TestItemEvidenceAbsentCapability(t *testing.T) {
	_, c := newTestServer(t)
	it, ev, err := c.ItemWithEvidence(context.Background(), "demo", "1")
	if err != nil || it.Issue.ID != "1" || ev != nil {
		t.Fatalf("absent capability: item=%+v ev=%+v err=%v", it, ev, err)
	}
}
