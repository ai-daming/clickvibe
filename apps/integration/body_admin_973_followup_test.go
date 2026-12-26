package integration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/host"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// Issue #973 follow-up acceptance through the real Server.Handler management
// authentication and the connector's managed body entry:
//
//   - the audit archive answers LogsQuery with the real actor (the configured
//     management username, deliberately not "admin"), entry, proposal token,
//     outcome and request ID for both an adopt and a reject;
//   - the adopted body is the exact live body, and a host edit receipt that
//     is lost is confirmed by read-back with exactly one write, while a
//     genuinely unresolved outcome stays unknown and recovers without a
//     second write on the next explicit confirmation;
//   - deterministic cross-entry contention turns into a known 409 refusal at
//     the Server's write-time recheck — the Feishu decision wins after the
//     Web entry observed the old proposal token (already handled and
//     replacement) — never an uncertain rewrite.

// raceDesk observes the connector's desk Item reads. The hook runs
// synchronously after the real item was read, so a competing decision can
// land in the deterministic window between the Web entry's pre-check read
// and its desk.Act write-time recheck; the hook decides which snapshot the
// Web entry gets to see.
type raceDesk struct {
	p.Desk
	mu   sync.Mutex
	hook func(seen p.Item) p.Item
}

func (d *raceDesk) setHook(h func(p.Item) p.Item) {
	d.mu.Lock()
	d.hook = h
	d.mu.Unlock()
}

func (d *raceDesk) Item(ctx context.Context, project, issue string) (p.Item, error) {
	it, err := d.Desk.Item(ctx, project, issue)
	if err != nil {
		return it, err
	}
	d.mu.Lock()
	h := d.hook
	d.mu.Unlock()
	if h != nil {
		it = h(it)
	}
	return it, err
}

// PreserveAudit keeps the audit-preservation capability of the wrapped
// Server visible through the wrapper: Create and the manual-operation
// audits resolve it by type assertion.
func (d *raceDesk) PreserveAudit(ctx context.Context, e p.Event) p.AuditWriteResult {
	return d.Desk.(p.AuditPreserver).PreserveAudit(ctx, e)
}

// feishuActFixture is a trusted Feishu action fixture: it issues exactly the
// desk.Act call the signed-card decision flow issues after its own proposer
// and binding checks. It does not exercise Feishu HTTP (the card entry is
// covered by connector TestFeishuBodyProposalCardFlow); the contention point
// under test — the Server's write-time recheck under its lock — is real in
// both cases.
func feishuActFixture(t *testing.T, desk *server.Server, action, project, issue, digest, text string) error {
	t.Helper()
	return desk.Act(t.Context(), p.Action{Project: project, Issue: issue,
		Action: action, Digest: digest, Source: "feishu", Actor: "feishu:ou_proposer", Text: text})
}

// receiptHost injects edit-receipt loss and read-back failure around the
// real local host's BodyEditor capability, counting actual writes.
type receiptHost struct {
	p.Host
	mu             sync.Mutex
	lose           bool // UpdateBody lands but reports the receipt lost
	failGet        int  // the next Get calls fail (read-back unreadable)
	failAfterWrite int  // Gets fail only after the next UpdateBody lands
	writeAtArm     int  // edits count when failAfterWrite was armed
	edits          int
}

func (h *receiptHost) UpdateBody(ctx context.Context, id, title, body string) (p.Issue, error) {
	h.mu.Lock()
	h.edits++
	lose := h.lose
	h.mu.Unlock()
	editor, ok := h.Host.(p.BodyEditor)
	if !ok {
		return p.Issue{}, errors.New("host cannot edit bodies")
	}
	is, err := editor.UpdateBody(ctx, id, title, body)
	if lose {
		return is, errors.New("host edit receipt lost")
	}
	return is, err
}

func (h *receiptHost) writes() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.edits
}

func (h *receiptHost) arm(lose bool, failGet int) {
	h.mu.Lock()
	h.lose, h.failGet = lose, failGet
	h.mu.Unlock()
}

// armAfterNextWrite arms read-back failures that ignore reads made before
// the next body write lands, so a pre-check Item read cannot consume them.
func (h *receiptHost) armAfterNextWrite(fails int) {
	h.mu.Lock()
	h.failAfterWrite, h.writeAtArm = fails, h.edits
	h.mu.Unlock()
}

func (h *receiptHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.mu.Lock()
	fail := h.failGet > 0 || (h.failAfterWrite > 0 && h.edits > h.writeAtArm)
	if fail {
		if h.failGet > 0 {
			h.failGet--
		} else {
			h.failAfterWrite--
		}
	}
	h.mu.Unlock()
	if fail {
		return p.Issue{}, errors.New("read-back failed")
	}
	return h.Host.Get(ctx, id)
}

func TestAdminBodyAuditRaceAndReceipt973Followup(t *testing.T) {
	pr := repo(t)
	archive := t.TempDir()
	base, e := host.Open(pr, t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	rh := &receiptHost{Host: base}
	desk, e := server.New(archive, []p.Project{pr}, map[string]p.Host{pr.Name: rh}, true)
	if e != nil {
		t.Fatal(e)
	}
	rd := &raceDesk{Desk: desk}
	// The management username is deliberately not "admin": the audited actor
	// must come from this configured credential, never a hard-coded name.
	ui, e := connector.New(rd, connector.Config{DataDir: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(desk.Handler("exec", "opsadmin", "pw", ui))
	t.Cleanup(srv.Close)
	console := func(method, path, payload string) (*http.Response, []byte) {
		t.Helper()
		req, e := http.NewRequest(method, srv.URL+path, strings.NewReader(payload))
		if e != nil {
			t.Fatal(e)
		}
		req.SetBasicAuth("opsadmin", "pw")
		req.Header.Set("Content-Type", "application/json")
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		var buf strings.Builder
		b := make([]byte, 4096)
		for {
			n, err := res.Body.Read(b)
			buf.Write(b[:n])
			if err != nil {
				break
			}
		}
		return res, []byte(buf.String())
	}
	ctx := t.Context()

	// ---- Audit facts through the real LogsQuery archive ----
	id, tok := feishuProposal973(t, desk, "审计核对", srv.URL)
	reqID := "req-audit-973f"
	res, raw := console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id+`","accept":true,"digest":"`+tok+`","request_id":"`+reqID+`"}`)
	if res.StatusCode != 200 {
		t.Fatalf("admin adopt: %d %s", res.StatusCode, raw)
	}
	got, e := base.Get(ctx, id)
	if e != nil || got.Title != "审计核对（修正）" || got.Body != "审计核对正文\n修正后的验收" {
		t.Fatalf("the live body must match the proposal exactly: %+v %v", got, e)
	}
	es, e := desk.LogsQuery(ctx, p.LogQuery{Project: "example", Issue: id, Kind: "adopt_body"})
	if e != nil {
		t.Fatal(e)
	}
	var applied *p.Event
	for i := range es {
		if es[i].Audit != nil && es[i].Audit.Outcome == "applied" {
			applied = &es[i]
			break
		}
	}
	if applied == nil {
		t.Fatalf("no applied adopt_body audit record: %+v", es)
	}
	if a := applied.Audit; a.Source != "web" || a.Entry != "web_body" || a.Outcome != "applied" ||
		a.Actor != "web:basic:opsadmin" || a.Version != tok || a.RequestID != reqID {
		t.Fatalf("adopt audit facts: %+v", a)
	}
	if applied.Text != tok {
		t.Fatalf("audit text must carry the proposal token: %q", applied.Text)
	}
	// A rejected decision names the same real actor, seen token and request;
	// its outcome is accepted because the rejection decision itself executed.
	id2, tok2 := feishuProposal973(t, desk, "拒绝审计", srv.URL)
	rejID := "req-audit-rej"
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id2+`","accept":false,"digest":"`+tok2+`","request_id":"`+rejID+`"}`)
	if res.StatusCode != 200 {
		t.Fatalf("admin reject: %d %s", res.StatusCode, raw)
	}
	es, e = desk.LogsQuery(ctx, p.LogQuery{Project: "example", Issue: id2, Kind: "reject_body", Result: "accepted"})
	if e != nil || len(es) != 1 {
		t.Fatalf("rejected reject_body audit: %d %+v %v", len(es), es, e)
	}
	if ra := es[0].Audit; ra.Source != "web" || ra.Entry != "web_body" || ra.Outcome != "accepted" ||
		ra.Actor != "web:basic:opsadmin" || ra.Version != tok2 || ra.RequestID != rejID {
		t.Fatalf("reject audit facts: %+v", ra)
	}
	if got, e := base.Get(ctx, id2); e != nil || got.Body != "拒绝审计正文" {
		t.Fatalf("a rejection must keep the original body: %+v %v", got, e)
	}

	// ---- Lost host edit receipt through the managed entry ----
	id3, tok3 := feishuProposal973(t, desk, "回执丢失", srv.URL)
	w0 := rh.writes()
	rh.arm(true, 0) // the edit lands, the receipt is lost
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id3+`","accept":true,"digest":"`+tok3+`"}`)
	if res.StatusCode != 200 {
		t.Fatalf("a landed write with a lost receipt must be confirmed: %d %s", res.StatusCode, raw)
	}
	if n := rh.writes() - w0; n != 1 {
		t.Fatalf("exactly one write expected, got %d", n)
	}
	if got, e := base.Get(ctx, id3); e != nil || got.Body != "回执丢失正文\n修正后的验收" {
		t.Fatalf("the live body must match the proposal exactly: %+v %v", got, e)
	}

	// Genuinely unresolved: the read-back right after the write fails too.
	id4, tok4 := feishuProposal973(t, desk, "待核实", srv.URL)
	w1 := rh.writes()
	rh.arm(true, 0)         // the edit lands, the receipt is lost
	rh.armAfterNextWrite(1) // the first post-write read-back fails
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id4+`","accept":true,"digest":"`+tok4+`"}`)
	if res.StatusCode != 500 {
		t.Fatalf("an unresolved outcome must stay uncertain, got %d %s", res.StatusCode, raw)
	}
	if it, e := desk.Item(ctx, "example", id4); e != nil || it.Proposal == nil {
		t.Fatalf("the applying proposal must survive: %+v %v", it.Proposal, e)
	}

	// A reject of the still-applying proposal is a known refusal, not an
	// obsolete-token conflict: the answer keeps the exact reason and a
	// distinguishable phase, and the same token stays the recovery handle.
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id4+`","accept":false,"digest":"`+tok4+`","request_id":"req-rj-applying"}`)
	if res.StatusCode != 409 {
		t.Fatalf("a rejected-while-applying must be a known 409, got %d %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), `"phase":"body-applying"`) || !strings.Contains(string(raw), "正文修改正在写入") {
		t.Fatalf("the applying 409 must carry its phase and the exact reason: %s", raw)
	}
	// The browser classifies this refusal from the header without reading
	// the error body (which may never complete).
	if res.Header.Get("X-Error-Phase") != "body-applying" {
		t.Fatalf("the applying 409 must carry X-Error-Phase, got %q", res.Header.Get("X-Error-Phase"))
	}
	if strings.Contains(string(raw), "body proposal conflict") {
		t.Fatalf("the English sentinel must not reach the console: %s", raw)
	}
	es, e = desk.LogsQuery(ctx, p.LogQuery{Project: "example", Issue: id4, Kind: "reject_body", Result: "rejected"})
	if e != nil || len(es) != 1 {
		t.Fatalf("the applying reject must be audited once: %d %+v %v", len(es), es, e)
	}

	// Same-token recovery: the explicit confirm reads back and finishes.
	rh.arm(false, 0)
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id4+`","accept":true,"digest":"`+tok4+`"}`)
	if res.StatusCode != 200 {
		t.Fatalf("recovery must confirm by read-back: %d %s", res.StatusCode, raw)
	}
	if n := rh.writes() - w1; n != 1 {
		t.Fatalf("recovery must not rewrite (one write per edit): %d", n)
	}
	if it, e := desk.Item(ctx, "example", id4); e != nil || it.Proposal != nil {
		t.Fatalf("the proposal must be consumed after recovery: %+v %v", it.Proposal, e)
	}

	// ---- Deterministic cross-entry contention at the write-time recheck ----
	// Already handled: the Feishu decision consumes the proposal after the
	// Web entry read the old token.
	id5, tok5 := feishuProposal973(t, desk, "已处理竞争", srv.URL)
	rd.setHook(func(seen p.Item) p.Item {
		if err := feishuActFixture(t, desk, "adopt_body", "example", id5, tok5, ""); err != nil {
			t.Errorf("feishu fixture adopt: %v", err)
		}
		// The Web entry keeps the pre-race snapshot: it observed the old token.
		return seen
	})
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id5+`","accept":true,"digest":"`+tok5+`"}`)
	rd.setHook(nil)
	if res.StatusCode != 409 {
		t.Fatalf("an already-handled write-time conflict must be a known 409, got %d %s", res.StatusCode, raw)
	}
	if got, e := base.Get(ctx, id5); e != nil || got.Body != "已处理竞争正文\n修正后的验收" {
		t.Fatalf("the Feishu adoption must stand: %+v %v", got, e)
	}
	// The refused Web attempt is audited as a rejected decision of its own.
	es, e = desk.LogsQuery(ctx, p.LogQuery{Project: "example", Issue: id5, Kind: "adopt_body", Result: "rejected"})
	if e != nil || len(es) != 1 {
		t.Fatalf("the refused web attempt must be audited once: %d %+v %v", len(es), es, e)
	}
	if ra := es[0].Audit; ra.Actor != "web:basic:opsadmin" || ra.Version != tok5 || ra.Outcome != "rejected" {
		t.Fatalf("contention refusal audit: %+v", ra)
	}

	// Replacement: the Feishu decision is rejected and a fresh proposal is
	// created before the Web entry re-checks its old token at write time.
	id6, tok6, claim6, digest6 := feishuProposalClaim973(t, desk, "替换竞争", srv.URL)
	rd.setHook(func(seen p.Item) p.Item {
		if err := feishuActFixture(t, desk, "reject_body", "example", id6, tok6, "先拒绝再替换"); err != nil {
			t.Errorf("feishu fixture reject: %v", err)
		}
		// The same Lead proposes a replacement on the unchanged body: a new
		// token now holds the open proposal.
		cli := node.NewClient(srv.URL, "exec", claim6, t.TempDir())
		if err := cli.Propose(ctx, p.Proposal{Title: "替换竞争（再修正）",
			Body: "替换竞争正文\n再修正后的验收", Reason: "二次修正", Digest: digest6}); err != nil {
			t.Errorf("replacement propose: %v", err)
		}
		return seen
	})
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id6+`","accept":true,"digest":"`+tok6+`"}`)
	rd.setHook(nil)
	if res.StatusCode != 409 {
		t.Fatalf("a replaced proposal must refuse the old token with a known 409, got %d %s", res.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "提案已更新") {
		t.Fatalf("the 409 must name the replacement: %s", raw)
	}
	// An obsolete 409 stays an ordinary conflict: no applying header, so
	// the UI locks the token as superseded.
	if res.Header.Get("X-Error-Phase") != "" {
		t.Fatalf("an obsolete 409 must not carry X-Error-Phase, got %q", res.Header.Get("X-Error-Phase"))
	}
	// The replacement stays open and decidable with its own token.
	it := pollItem(t, desk, "example", id6, func(it p.Item) bool { return it.Proposal != nil })
	newTok := it.Proposal.ID
	if newTok == "" || newTok == tok6 {
		t.Fatalf("a replacement token must be live: %q", newTok)
	}
	res, raw = console("POST", "/api/issues/body",
		`{"project":"example","issue":"`+id6+`","accept":true,"digest":"`+newTok+`"}`)
	if res.StatusCode != 200 {
		t.Fatalf("the replacement must be adoptable: %d %s", res.StatusCode, raw)
	}
	if got, e := base.Get(ctx, id6); e != nil || got.Body != "替换竞争正文\n再修正后的验收" {
		t.Fatalf("the replacement body must be live: %+v %v", got, e)
	}
}

// feishuProposalClaim973 is feishuProposal973 that also returns the active
// claim and its bound issue digest so a test can propose a replacement on
// the same claim.
func feishuProposalClaim973(t *testing.T, desk *server.Server, base, srvURL string) (string, string, string, string) {
	t.Helper()
	ctx := t.Context()
	i, err := desk.Create(ctx, "example", base, base+"正文", "feishu-973f-"+base)
	if err != nil {
		t.Fatal(err)
	}
	j, err := desk.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != i.ID {
		t.Fatal(err, j)
	}
	newBody := base + "正文\n修正后的验收"
	cli := node.NewClient(srvURL, "exec", j.Claim, t.TempDir())
	if err := cli.Propose(ctx, p.Proposal{Title: base + "（修正）", Body: newBody, Reason: "验收标准需要修正", Digest: j.Digest}); err != nil {
		t.Fatal(err)
	}
	it := pollItem(t, desk, "example", i.ID, func(it p.Item) bool { return it.Proposal != nil })
	if it.Proposal.ID == "" {
		t.Fatalf("open proposal must carry a token: %+v", it.Proposal)
	}
	return i.ID, it.Proposal.ID, j.Claim, j.Digest
}
