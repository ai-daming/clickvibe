package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// legacyRecorderDesk implements only the old optional AuditRecorder, never
// AuditPreserver: the connector must refuse it instead of silently treating
// the audit as best-effort.
type legacyRecorderDesk struct {
	protocol.Desk
	calls int
}

func (d *legacyRecorderDesk) RecordAudit(context.Context, protocol.Event) error {
	d.calls++
	return nil
}

func TestNewRequiresAuditPreserver(t *testing.T) {
	legacy := &legacyRecorderDesk{Desk: newMockDesk()}
	h, err := New(legacy, Config{})
	if err == nil || h != nil {
		t.Fatalf("New accepted a Desk without PreserveAudit: h=%v err=%v", h, err)
	}
	if !strings.Contains(err.Error(), "审计") || legacy.calls != 0 {
		t.Fatalf("missing-preserver error = %v, legacy calls = %d", err, legacy.calls)
	}
}

type recordingPreserver struct {
	mu     sync.Mutex
	result protocol.AuditWriteResult
	events []protocol.Event
	ctxErr []error
	done   []bool
	dead   []bool
}

func (p *recordingPreserver) PreserveAudit(ctx context.Context, e protocol.Event) protocol.AuditWriteResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-ctx.Done():
		p.done = append(p.done, true)
	default:
		p.done = append(p.done, false)
	}
	_, dead := ctx.Deadline()
	p.dead = append(p.dead, dead)
	p.ctxErr = append(p.ctxErr, ctx.Err())
	p.events = append(p.events, e)
	res := p.result
	if res.EventID == "" {
		res.EventID = e.ID
	}
	return res
}

func TestPreserveAuditDetachesContextAndSurfacesGaps(t *testing.T) {
	cases := []struct {
		name     string
		outcome  protocol.AuditWriteOutcome
		diag     string
		wantLine string
	}{
		{"archived", protocol.AuditArchived, "", ""},
		{"pending", protocol.AuditPreservedPending, "token=topsecret\narchive unavailable", "归档未确认，事实已保全待补"},
		{"unpreserved", protocol.AuditUnpreserved, "secret=topsecret\nboth writes failed", "审计未落盘且未保全"},
		{"unknown outcome", protocol.AuditWriteOutcome("unexpected"), "topsecret", "审计未落盘且未保全"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &recordingPreserver{result: protocol.AuditWriteResult{
				Outcome: tc.outcome, EventID: "evt-visible-123456", Diagnostic: tc.diag,
			}}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var buf bytes.Buffer
			logf := func(format string, args ...any) { fmt.Fprintf(&buf, format, args...) }
			ev := protocol.Event{ID: "evt-visible-123456", Project: "demo", Kind: "channel",
				Audit: &protocol.Audit{Source: "feishu", Entry: "reply_segment", Outcome: "unconfirmed"}}
			preserveAudit(ctx, p, ev, []string{"topsecret"}, logf, "测试审计")

			if len(p.events) != 1 || p.events[0].ID != ev.ID || p.events[0].Audit == nil || p.events[0].Audit.Entry != "reply_segment" {
				t.Fatalf("preserved event lost facts: %+v", p.events)
			}
			if p.ctxErr[0] != nil || p.done[0] || p.dead[0] {
				t.Fatalf("audit write inherited request cancellation/deadline: err=%v done=%v deadline=%v", p.ctxErr[0], p.done[0], p.dead[0])
			}
			got := buf.String()
			if tc.wantLine == "" {
				if got != "" {
					t.Fatalf("archived audit logged unexpectedly: %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.wantLine) || !strings.Contains(got, "evt-visible") {
				t.Fatalf("gap not observable: %q", got)
			}
			if strings.Contains(got, "topsecret") || strings.ContainsAny(got, "\n\r") || len([]rune(got)) > 500 {
				t.Fatalf("gap diagnostic not bounded/redacted: %q", got)
			}
		})
	}

	// A defensive missing dependency is reported, never silently dropped.
	var buf bytes.Buffer
	preserveAudit(context.Background(), nil, protocol.Event{ID: "evt-missing"}, nil,
		func(format string, args ...any) { fmt.Fprintf(&buf, format, args...) }, "测试审计")
	if !strings.Contains(buf.String(), "审计入口未接入") {
		t.Fatalf("missing preserver was silent: %q", buf.String())
	}
}

type scriptedPreserver struct {
	*mockDesk
	mu     sync.Mutex
	result protocol.AuditWriteResult
	calls  []preservedCall
}

type preservedCall struct {
	Event    protocol.Event
	CtxErr   error
	Done     bool
	Deadline bool
}

func (p *scriptedPreserver) PreserveAudit(ctx context.Context, e protocol.Event) protocol.AuditWriteResult {
	c := preservedCall{Event: e, CtxErr: ctx.Err()}
	select {
	case <-ctx.Done():
		c.Done = true
	default:
	}
	_, c.Deadline = ctx.Deadline()
	p.mu.Lock()
	p.calls = append(p.calls, c)
	res := p.result
	p.mu.Unlock()
	if res.EventID == "" {
		res.EventID = e.ID
	}
	return res
}

func (p *scriptedPreserver) snapshotCalls() []preservedCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]preservedCall(nil), p.calls...)
}

func (p *scriptedPreserver) waitCall(t *testing.T, match func(protocol.Event) bool) preservedCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, c := range p.snapshotCalls() {
			if match(c.Event) {
				return c
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for audit call; got %+v", p.snapshotCalls())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A Web stale approval refused before desk.Act still leaves its human audit
// fact when the archive is unavailable and the Server preserves it pending:
// the business refusal is unchanged, the gap is logged redacted/bounded, and
// no action is performed.
func TestWebManualAuditFailureKeepsRefusalAndLogsGap(t *testing.T) {
	desk := &scriptedPreserver{mockDesk: newMockDesk(), result: protocol.AuditWriteResult{
		Outcome:    protocol.AuditPreservedPending,
		EventID:    "evt-web-manual",
		Diagnostic: "token=s3cret\narchive unavailable",
	}}
	desk.projects = []string{"demo"}
	head := "abc123def456"
	desk.addItem("demo", protocol.Item{
		Status: "approval",
		Issue:  protocol.Issue{ID: "d1", Title: "t"},
		PR:     protocol.PR{ID: "pr1", Branch: "cv/d1", Head: head, Base: "bas"},
	})
	h, err := New(desk, testConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	var logMu sync.Mutex
	var logs []string
	h.eng.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	body, _ := json.Marshal(map[string]any{"project": "demo", "issue": "d1",
		"action": "approve", "head": "old000aaa111", "request_id": "req-web-gap"})
	res, _ := c.do("POST", "/api/actions", "application/json", string(body), "alice")
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("stale head status = %d, want 409", res.StatusCode)
	}
	desk.mu.Lock()
	acts := append([]protocol.Action(nil), desk.acts...)
	desk.mu.Unlock()
	if len(acts) != 0 {
		t.Fatalf("stale approval must not act: %+v", acts)
	}
	call := desk.waitCall(t, func(e protocol.Event) bool {
		return e.Role == "human" && e.Kind == "approve"
	})
	if call.CtxErr != nil || call.Done || call.Deadline {
		t.Fatalf("manual audit inherited request context: %+v", call)
	}
	e := call.Event
	if e.Project != "demo" || e.Issue != "d1" || e.Candidate != "old000aaa111" || e.Audit == nil ||
		e.Audit.Source != "web" || e.Audit.Entry != "web_actions" || e.Audit.Actor != "web:basic:alice" ||
		e.Audit.RequestID != "req-web-gap" || e.Audit.Outcome != "rejected" {
		t.Fatalf("manual audit facts lost: %+v %+v", e, e.Audit)
	}
	logMu.Lock()
	defer logMu.Unlock()
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "归档未确认，事实已保全待补") || !strings.Contains(joined, "evt-web-manual") {
		t.Fatalf("pending audit gap not observable: %q", joined)
	}
	if strings.Contains(joined, "s3cret") || strings.Contains(joined, "token=s3cret") {
		t.Fatalf("pending audit log leaked secret: %q", joined)
	}
	for _, line := range logs {
		if strings.ContainsAny(line, "\n\r") || len([]rune(line)) > 500 {
			t.Fatalf("pending audit log not bounded/single-line: %q", line)
		}
	}
}

// A request canceled before its manual refusal is audited still preserves the
// human fact because the connector detaches the audit write from the request.
func TestCanceledManualRequestStillPreservesAudit(t *testing.T) {
	desk := &scriptedPreserver{mockDesk: newMockDesk(), result: protocol.AuditWriteResult{
		Outcome: protocol.AuditArchived, EventID: "evt-canceled-manual",
	}}
	desk.projects = []string{"demo"}
	cfg := testConfig(t, "")
	cfg.DataDir = t.TempDir()
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.DecideBodyWithRequest(ctx, "bob", "demo", "d1", true, "dg1", "", "req-canceled"); err == nil ||
		!strings.Contains(err.Error(), "仅原提出人") {
		t.Fatalf("non-proposer refusal = %v", err)
	}
	call := desk.waitCall(t, func(ev protocol.Event) bool { return ev.Role == "human" })
	if call.CtxErr != nil || call.Done || call.Deadline {
		t.Fatalf("canceled request audit inherited cancellation: %+v", call)
	}
	ev := call.Event
	if ev.Kind != "adopt_body" || ev.Candidate != "" || ev.Audit == nil ||
		ev.Audit.Source != "web" || ev.Audit.Entry != "web_body" || ev.Audit.Actor != "bob" ||
		ev.Audit.RequestID != "req-canceled" || ev.Audit.Outcome != "rejected" ||
		!strings.Contains(ev.Audit.Reason, "仅原提出人") {
		t.Fatalf("canceled manual audit lost facts: %+v %+v", ev, ev.Audit)
	}
}

// The Feishu reply lands on the platform while its HTTP response is lost and
// the audit archive is unavailable: the unconfirmed receipt fact is handed to
// PreserveAudit with a detached context, the pending gap is logged redacted,
// and the connector neither resends nor records a fabricated message id.
func TestFeishuChannelAuditFailurePreservesGapWithoutResend(t *testing.T) {
	fake := newFakeFeishu("fs-secret-xyz")
	desk := &scriptedPreserver{mockDesk: newMockDesk(), result: protocol.AuditWriteResult{
		Outcome:    protocol.AuditPreservedPending,
		EventID:    "evt-channel-pending",
		Diagnostic: "token=fs-secret-xyz\narchive unavailable",
	}}
	cfg := testIntake(t, draftScript("？"))
	cfg.DataDir = t.TempDir()
	cfg.Feishu = FeishuConfig{
		BaseURL:           fake.server(t).URL,
		AppID:             "cli_x",
		AppSecret:         fake.secret,
		VerificationToken: "vtok-1",
		Project:           "demo",
		AllowedUsers:      []string{"ou_a", "ou_b", "ou_app"},
		Approvers:         []string{"ou_app"},
	}
	eng, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	var logMu sync.Mutex
	var logs []string
	eng.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	hub := newFeishuHub(eng, cfg.Feishu)
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	fake.setDropReply(true)
	body := fsMsgBody("evt-drop", "om-drop", "", "oc-drop", "p2p", "user", fsOIDA, "你好")
	res, err := http.Post(srv.URL+"/feishu/webhook", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("post status = %d", res.StatusCode)
	}
	if rep := fake.waitReply(t); !strings.Contains(rep.text, "？") {
		t.Fatalf("reply did not land: %+v", rep)
	}
	call := desk.waitCall(t, func(ev protocol.Event) bool {
		return ev.Audit != nil && ev.Audit.Entry == "reply_segment" && ev.Audit.Outcome == "unconfirmed"
	})
	if call.CtxErr != nil || call.Done || call.Deadline {
		t.Fatalf("channel audit inherited a canceled/deadline context: %+v", call)
	}
	ev := call.Event
	if ev.Project != "demo" || ev.Audit.MessageID != "" || ev.Audit.Reason == "" ||
		ev.Audit.RequestID != "feishu-om-drop" || strings.Contains(ev.Audit.Reason, fake.secret) {
		t.Fatalf("unconfirmed audit lost facts or leaked: %+v %+v", ev, ev.Audit)
	}
	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "归档未确认，事实已保全待补") {
		t.Fatalf("channel pending audit gap not observable: %q", joined)
	}
	if strings.Contains(joined, fake.secret) {
		t.Fatalf("channel pending audit log leaked secret: %q", joined)
	}
	time.Sleep(150 * time.Millisecond)
	if n := fake.replyLandedCount(); n != 1 {
		t.Fatalf("audit failure triggered a duplicate send: landed=%d", n)
	}
	if got := desk.auditSnapshot(); len(got) != 0 {
		t.Fatalf("pending audit was silently treated as archived: %+v", got)
	}
}

// A Feishu card refusal before desk.Act still leaves its human audit fact when
// the archive is unavailable and PreserveAudit holds it pending: the stale
// click performs no action, the card still reports the refusal, and the gap
// is logged bounded and redacted.
func TestFeishuCardManualAuditFailureKeepsRefusalAndLogsGap(t *testing.T) {
	fake := newCardFake()
	h, baseDesk := newCardHub(t, fake, t.TempDir())
	desk := &scriptedPreserver{mockDesk: baseDesk, result: protocol.AuditWriteResult{
		Outcome:    protocol.AuditPreservedPending,
		EventID:    "evt-card-manual",
		Diagnostic: "token=card-secret\narchive unavailable",
	}}
	h.eng.desk = desk
	var logMu sync.Mutex
	var logs []string
	h.eng.logf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	item := cardItem(t, baseDesk, "demo", protocol.Item{
		Issue: protocol.Issue{ID: "d1"}, Status: "approval",
		PR: protocol.PR{Branch: "cv/d1", Head: "h1full", Base: "b1"},
	})
	bindConv(t, h, "oc_g", "om_root1", "ou_a", "d1", false)
	if _, err := h.sendActions(context.Background(), "om_root1", "k1", item); err != nil {
		t.Fatal(err)
	}
	buttons := cardButtons(t, waitChan(t, fake.cards).cardRaw)
	patchItem(t, baseDesk, "demo", "d1", func(it *protocol.Item) { it.PR.Head = "h2full" })
	if resp := h.handleCardAction(cardEvent(t, "ev-stale", "cli_card", "oc_g", "om_cstale", "ou_app",
		bindMap(t, buttons["approve"]), nil)); !wantToast(resp, "success", "已受理") {
		t.Fatalf("stale card accepted for checking: %+v", resp)
	}
	call := desk.waitCall(t, func(ev protocol.Event) bool {
		return ev.Role == "human" && ev.Kind == "approve"
	})
	if call.CtxErr != nil || call.Done || call.Deadline {
		t.Fatalf("card manual audit inherited a canceled/deadline context: %+v", call)
	}
	ev := call.Event
	if ev.Candidate != "h1full" || ev.Audit == nil ||
		ev.Audit.Source != "feishu" || ev.Audit.Entry != "feishu_card" ||
		ev.Audit.Actor != "feishu:ou_app" || ev.Audit.RequestID != "om_cstale" ||
		ev.Audit.MessageID != "om_cstale" || ev.Audit.Outcome != "rejected" ||
		!strings.Contains(ev.Audit.Reason, "候选已更新") || !strings.Contains(ev.Audit.Effect, "h2full") {
		t.Fatalf("stale card manual audit lost facts: %+v %+v", ev, ev.Audit)
	}
	assertActCount(t, baseDesk, 0)
	deadline := time.Now().Add(3 * time.Second)
	for {
		logMu.Lock()
		joined := strings.Join(logs, "\n")
		logMu.Unlock()
		if strings.Contains(joined, "归档未确认，事实已保全待补") {
			if !strings.Contains(joined, "evt-card-manual") || strings.Contains(joined, "card-secret") {
				t.Fatalf("card pending audit gap lost id or leaked secret: %q", joined)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("card pending audit gap not observable: %q", joined)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
