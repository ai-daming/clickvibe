package connector

import "bytes"

// Joint acceptance for #783 over the real wire: a real Server — with the
// hosted-CI merge gate, the persisted decision records and the settlement
// protocol all live — is wired to the real Feishu connector through
// connector.New, whose outbound HTTP traffic lands on the fake Feishu
// fixture. The flow under test is the production narrative of #667/#761:
//
//	ExecResult publishes → the hosted checks still run → the candidate
//	rests at Hold "blocked" with Pending "gate" → Feishu renders the plain
//	status line but no approval card and no @ → the checks pass and the due
//	reconciliation (resolvePending → approvalGate → awaitApproval) opens
//	Hold "approval" → the Server announces under the armed stable identifier
//	and the issue's dedicated auto topic (ensureAutoRoot, #1142) receives
//	the 等待批准合并 approval card with the approver @ round → repeated
//	reconciliation passes and a cold restart of both processes replay
//	nothing.
//
// The layered server-side and connector-side suites (approvalnotice_783,
// approval_notice) stay authoritative for their own classes; this file
// proves the two sides agree on the real interfaces between them.

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/server"
)

// jointPendingErr is the typed verdict a hosted merge gate reports while
// its checks still run: it holds the candidate out of the approval hold.
type jointPendingErr struct{}

func (jointPendingErr) Error() string {
	return "github verify merge state: 1 of 2 checks still pending"
}
func (jointPendingErr) CIState() string { return "pending" }

// jointHost is the deterministic platform behind the real Server: one open
// issue, one candidate PR, and a mutable hosted-CI verdict.
type jointHost struct {
	issues   []protocol.Issue
	base     string
	pr       protocol.PR
	verdict  error
	merges   int
	comments map[string][]protocol.Comment
}

// jointAutoRoot is the distinct message id the fake Feishu returns for the
// dedicated auto topic ensureAutoRoot opens: unlike the generic default it is
// unmistakable, so every assertion can prove the notice travelled on the
// issue's own topic and never on the original demand topic root1.
const jointAutoRoot = "om_auto_joint783"

func (h *jointHost) setVerdict(v error) { h.verdict = v }

func (h *jointHost) List(context.Context) ([]protocol.Issue, error) { return h.issues, nil }
func (h *jointHost) Get(_ context.Context, id string) (protocol.Issue, error) {
	for _, i := range h.issues {
		if i.ID == id {
			return i, nil
		}
	}
	return protocol.Issue{}, errors.New("missing issue " + id)
}
func (h *jointHost) Create(_ context.Context, title, body, requestID string) (protocol.Issue, error) {
	i := protocol.Issue{ID: requestID, Title: title, Body: body}
	h.issues = append(h.issues, i)
	return i, nil
}
func (h *jointHost) FindCreate(_ context.Context, requestID string) (protocol.Issue, bool, error) {
	for _, i := range h.issues {
		if i.ID == requestID {
			return i, true, nil
		}
	}
	return protocol.Issue{}, false, nil
}
func (h *jointHost) Comments(_ context.Context, id string) ([]protocol.Comment, error) {
	return h.comments[id], nil
}
func (h *jointHost) Comment(_ context.Context, id string, c protocol.Comment) error {
	if h.comments == nil {
		h.comments = map[string][]protocol.Comment{}
	}
	h.comments[id] = append(h.comments[id], c)
	return nil
}
func (h *jointHost) Base(context.Context) (string, error)                        { return h.base, nil }
func (h *jointHost) Lookup(context.Context, string, string) (protocol.PR, error) { return h.pr, nil }
func (h *jointHost) Publish(_ context.Context, _ protocol.Issue, branch, head, base, _ string) (protocol.PR, error) {
	h.pr = protocol.PR{ID: "pr-joint", Head: head, Base: base, Branch: branch}
	return h.pr, nil
}
func (h *jointHost) RecordReview(context.Context, protocol.PR, protocol.Review) error { return nil }
func (h *jointHost) Merge(context.Context, protocol.PR) error {
	h.merges++
	h.pr.Merged = true
	return nil
}
func (h *jointHost) Close(_ context.Context, id string) error {
	for i := range h.issues {
		if h.issues[i].ID == id {
			h.issues[i].Closed = true
		}
	}
	return nil
}
func (h *jointHost) CIVerdict(_ context.Context, _ protocol.PR) error { return h.verdict }

func jointGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Joint", "-c", "user.email=joint@example.org", "-c", "commit.gpgsign=false"}, args...)...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, e := c.Output()
	if e != nil {
		t.Fatal(args, e, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// jointSetup builds the real Server over a real local Git repository, one
// manual issue and the deterministic platform host.
func jointSetup(t *testing.T) (*server.Server, *jointHost, protocol.Project, string) {
	t.Helper()
	dir := t.TempDir()
	jointGit(t, dir, "init", "-b", "main")
	jointGit(t, dir, "commit", "--allow-empty", "-m", "base")
	base := jointGit(t, dir, "rev-parse", "HEAD")
	pr := protocol.Project{Name: "demo", Kind: "local", Path: dir, Base: "main", Manual: true}
	h := &jointHost{issues: []protocol.Issue{{ID: "7", Title: "修复审批", Body: "让审批通知及时送达"}}, base: base}
	archive := t.TempDir()
	s, err := server.New(archive, []protocol.Project{pr}, map[string]protocol.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h, pr, archive
}

// jointWire attaches the real Feishu connector to the Server and binds the
// original group topic "root1" to issue #7, exactly as newFeishuHub wires a
// production deployment.
func jointWire(t *testing.T, s *server.Server, dir string) (*fakeFeishu, *Handler) {
	t.Helper()
	f := newFakeFeishu("secret-joint")
	// A distinct id for the dedicated auto topic (#1142): the default
	// "om_root" would blur together with any other root id.
	f.setRootID(jointAutoRoot)
	cfg := Config{DataDir: dir, Feishu: FeishuConfig{
		AppID: "app", AppSecret: f.secret, VerificationToken: "token", BaseURL: f.server(t).URL,
		Project: "demo", AllowedUsers: []string{"uid"}, Approvers: []string{"ou_" + approverTail}}}
	h, err := New(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := h.eng
	// New starts the #958 recovery goroutine immediately; conversation
	// creation mutates the shared state map, so it runs under the engine
	// lock like every production caller of lockedConversation.
	e.mu.Lock()
	c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "grp", "root1", "uid"), "grp", "root1")
	c.IssueID = "7"
	if err := e.st.save(); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	e.mu.Unlock()
	return f, h
}

// jointClaimReady claims the issue and produces the reviewed candidate the
// Runner would hand back: a real commit bound to the claimed digest.
func jointClaimReady(t *testing.T, s *server.Server, pr protocol.Project) (protocol.Job, protocol.Result) {
	t.Helper()
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	tree := jointGit(t, pr.Path, "rev-parse", "HEAD^{tree}")
	head := jointGit(t, pr.Path, "commit-tree", tree, "-p", j.Base, "-m", "candidate")
	jointGit(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, head)
	return j, protocol.Result{Status: "ready", Summary: "done", Head: head,
		Review: protocol.Review{Decision: "approve", Message: "ok", Head: head, Base: j.Base, Digest: j.Digest}}
}

// jointDecisionRef locates the persisted decision record of the single
// issue through its Git ref, as the acceptance restart tests do.
func jointDecisionRef(t *testing.T, pr protocol.Project) string {
	t.Helper()
	ref := jointGit(t, pr.Path, "for-each-ref", "--format=%(refname)", "refs/clickvibe/decisions/")
	if ref == "" || strings.Contains(ref, "\n") {
		t.Fatalf("expected exactly one decision ref, got %q", ref)
	}
	return ref
}

// jointDecision reads the persisted decision the way an operator would.
type jointDecision struct {
	Hold     string `json:"hold"`
	Delivery *struct {
		Pending string `json:"pending"`
		PR      struct {
			Head string `json:"head"`
		} `json:"pr"`
	} `json:"delivery"`
	ApprovalNotice string `json:"approval_notice"`
}

func jointDecisionRead(t *testing.T, pr protocol.Project, ref string) jointDecision {
	t.Helper()
	var d jointDecision
	if err := json.Unmarshal([]byte(jointGit(t, pr.Path, "cat-file", "blob", ref)), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// jointAwaitDecision polls the persisted record until cond holds, so the
// asynchronous settlement goroutine has landed before the next assertion.
func jointAwaitDecision(t *testing.T, pr protocol.Project, ref string, cond func(jointDecision) bool, why string) jointDecision {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		d := jointDecisionRead(t, pr, ref)
		if cond(d) {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: persisted decision never settled: %+v", why, d)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// jointShiftWaitNext moves only wait.next of the persisted record into the
// past — the same clock-simulation the cold-restart acceptance tests use —
// so the due reconciliation pass runs without real sleeping.
func jointShiftWaitNext(t *testing.T, pr protocol.Project, ref string) {
	t.Helper()
	blob := jointGit(t, pr.Path, "cat-file", "blob", ref)
	const key = `"next":"`
	i := strings.Index(blob, key)
	if i < 0 {
		t.Fatal("decision carries no persisted wait", blob)
	}
	i += len(key)
	j := strings.IndexByte(blob[i:], '"')
	if j < 0 {
		t.Fatal("unterminated persisted next value", blob)
	}
	updated := blob[:i] + time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano) + blob[i+j:]
	c := exec.Command("git", "-C", pr.Path, "hash-object", "-w", "--stdin")
	c.Stdin = strings.NewReader(updated)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, e := c.Output()
	if e != nil {
		t.Fatal(e, stderr.String())
	}
	jointGit(t, pr.Path, "update-ref", ref, strings.TrimSpace(string(out)))
}

// jointAwaitCardUnknown polls the connector's persisted outbound claims
// until the approval card part of the notice records its unknown outcome —
// the write that lands after the delivery POST — so a restart that follows
// reads the finished delivery, never a half-recorded one.
func jointAwaitCardUnknown(t *testing.T, h *Handler, notice string) {
	t.Helper()
	key := fsDedupOut + "card/" + jointAutoRoot + "/" + notice
	deadline := time.Now().Add(15 * time.Second)
	for {
		h.eng.mu.Lock()
		rec, ok := h.eng.st.st.Events[key]
		h.eng.mu.Unlock()
		if ok && rec.Status == outboundUnknown {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the card claim never recorded its unknown outcome: %s", key)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// jointReconcile drives one due reconciliation pass on the real Server and
// expects no executable work out of it.
func jointReconcile(t *testing.T, s *server.Server, pr protocol.Project, ref string) {
	t.Helper()
	blob := jointGit(t, pr.Path, "cat-file", "blob", ref)
	if strings.Contains(blob, `"wait":{`) {
		jointShiftWaitNext(t, pr, ref)
	}
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim != "" {
		t.Fatalf("reconciliation pass: %+v %v", j, err)
	}
}

// jointQuiet fails when anything approval-shaped lands after the delivery:
// a text reply at all, or an interactive message carrying the approval
// card's title, its 批准当前候选 action, or the approver @. The silent
// in-place progress-card refresh of a reconciliation pass is the documented
// non-goal behaviour (#783) and is tolerated here, but only on the issue's
// own dedicated topic: nothing approval-shaped may land anywhere, least of
// all on the original demand topic root1 (#1142).
func jointQuiet(t *testing.T, f *fakeFeishu, why string) {
	t.Helper()
	deadline := time.After(600 * time.Millisecond)
	for {
		select {
		case r := <-f.replies:
			if r.rootID == "root1" {
				t.Fatalf("%s: an execution-period reply landed on the demand topic: %+v", why, r)
			}
			if r.rootID != jointAutoRoot {
				t.Fatalf("%s: a reply landed outside the dedicated topic %q: %+v", why, jointAutoRoot, r)
			}
			if r.kind != "interactive" {
				t.Fatalf("%s: an unexpected Feishu reply landed: %+v", why, r)
			}
			for _, forbidden := range []string{"等待批准合并", "批准当前候选", "ou_" + approverTail} {
				if strings.Contains(r.text, forbidden) {
					t.Fatalf("%s: an approval-shaped card landed: %+v", why, r)
				}
			}
		case c := <-f.cards:
			t.Fatalf("%s: an unexpected approval card landed: %+v", why, c)
		case <-deadline:
			return
		}
	}
}

// jointApprovalDelivered waits out the deferred status line the blocked
// publication announced and returns once the approval notice's own reply
// and card have landed on the issue's dedicated auto topic — never on the
// original demand topic root1 (#1142). One hub serializes its sends, so
// once both approval parts are seen every earlier status line has already
// passed through the replies channel.
func jointApprovalDelivered(t *testing.T, f *fakeFeishu, head string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case r := <-f.replies:
			if !strings.Contains(r.text, "等待批准合并") || !strings.Contains(r.text, head) {
				continue // a deferred status line of an earlier phase
			}
			if r.rootID == "root1" {
				t.Fatalf("the approval reply must never land on the demand topic: %+v", r)
			}
			if r.rootID != jointAutoRoot {
				t.Fatalf("approval reply must land on the dedicated topic %q: %+v", jointAutoRoot, r)
			}
			card := f.waitCard(t)
			if card.rootID == "root1" {
				t.Fatalf("the approval card must never land on the demand topic: %+v", card)
			}
			if card.rootID != jointAutoRoot || !strings.Contains(card.content, "ou_"+approverTail) {
				t.Fatalf("approval card must land on the dedicated topic %q and @ the approver: %+v", jointAutoRoot, card)
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for the approval notice delivery")
		}
	}
}

// The production narrative: publish into the pending hosted gate (no
// approval card, no @), pass the gate through the real reconciliation,
// receive the approval card and the approver @ on the original topic, and
// stay silent across repeated reconciliation passes.
func TestApprovalNoticeJoint783GateToCardOverRealServer(t *testing.T) {
	t.Parallel()
	s, h, pr, _ := jointSetup(t)
	connDir := t.TempDir()
	f, _ := jointWire(t, s, connDir)
	ctx := t.Context()

	j, r := jointClaimReady(t, s, pr)
	h.setVerdict(jointPendingErr{})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	ref := jointDecisionRef(t, pr)
	d := jointDecisionRead(t, pr, ref)
	if d.Hold != "blocked" || d.Delivery == nil || d.Delivery.Pending != "gate" || d.Delivery.PR.Head != r.Head {
		t.Fatalf("the pending hosted checks must hold the candidate: %+v", d)
	}
	if d.ApprovalNotice != "" {
		t.Fatalf("no approval notice may arm before the gate passes: %+v", d)
	}

	// While blocked, the topic sees at most the plain status line — never
	// an approval reply, an interactive card, or an approver @. The status
	// line itself travels on a deferred sink, so allow it a moment.
	var rep fsReplyReq
	statusSeen := false
	deadline := time.After(5 * time.Second)
	for !statusSeen {
		select {
		case r := <-f.replies:
			if r.rootID == "root1" {
				t.Fatalf("even the gated status line must not land on the demand topic: %+v", r)
			}
			if r.rootID != jointAutoRoot {
				t.Fatalf("the gated status line must travel on the dedicated topic %q: %+v", jointAutoRoot, r)
			}
			if strings.Contains(r.text, "等待批准合并") || strings.Contains(r.text, "ou_"+approverTail) {
				t.Fatalf("the gated status line must not carry approval content: %+v", r)
			}
			rep = r
			statusSeen = true
		case c := <-f.cards:
			t.Fatalf("a gated candidate must never get an approval card: %+v", c)
		case <-deadline:
			t.Fatal("timed out waiting for the gated status line")
		}
	}
	_ = rep

	// The hosted checks pass: the due reconciliation opens the approval
	// hold through approvalGate → awaitApproval on the real Server.
	h.setVerdict(nil)
	jointReconcile(t, s, pr, ref)
	d = jointAwaitDecision(t, pr, ref, func(d jointDecision) bool {
		return d.Hold == "approval" && d.Delivery != nil && d.Delivery.Pending == ""
	}, "the gate pass must open the approval hold")

	// The original topic receives the approval notice bound to this head
	// and the action card that @s the approver. The deferred status line of
	// the blocked publication may still be in flight, so wait out the
	// serialized send queue until both approval parts have landed.
	jointApprovalDelivered(t, f, r.Head)

	// Confirmed receipts settle the armed identifier exactly once.
	d = jointAwaitDecision(t, pr, ref, func(d jointDecision) bool { return d.ApprovalNotice == "" },
		"confirmed receipts must settle the approval notice")

	// Repeated reconciliation over the resting approval: no duplicate reply,
	// no duplicate card, no duplicate @.
	jointReconcile(t, s, pr, ref)
	jointReconcile(t, s, pr, ref)
	jointQuiet(t, f, "repeated reconciliation")
}

// The crash window and the restart: the approval card lands but its receipt
// is lost (unknown), so the identifier stays armed; a cold restart of both
// the Server and the connector replays the same identifier and the
// persisted outbound claims keep the topic free of any duplicate reply or
// duplicate @ — the fail-safe never re-mentions.
func TestApprovalNoticeJoint783RestartReplayNeverReAts(t *testing.T) {
	t.Parallel()
	s, h, pr, archive := jointSetup(t)
	connDir := t.TempDir()
	f, h1 := jointWire(t, s, connDir)
	ctx := t.Context()

	j, r := jointClaimReady(t, s, pr)
	h.setVerdict(jointPendingErr{})
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	ref := jointDecisionRef(t, pr)

	// The gate passes but the card's response is lost: the receipt is
	// unknown, so the identifier must stay armed.
	f.setDropCard(true)
	h.setVerdict(nil)
	jointReconcile(t, s, pr, ref)
	jointApprovalDelivered(t, f, r.Head)
	d := jointAwaitDecision(t, pr, ref, func(d jointDecision) bool {
		return d.Hold == "approval" && d.ApprovalNotice != ""
	}, "an unknown receipt must keep the identifier armed")
	// Wait out the delivery's own bookkeeping before freezing the state:
	// the persisted card claim must already carry its unknown outcome, or
	// the restarted engine below would read a bare claim and settle.
	jointAwaitCardUnknown(t, h1, d.ApprovalNotice)

	// Cold restart of both processes over the same persisted state.
	s2, err := server.New(archive, []protocol.Project{pr}, map[string]protocol.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := New(s2, Config{DataDir: connDir, Feishu: FeishuConfig{
		AppID: "app", AppSecret: f.secret, VerificationToken: "token", BaseURL: f.server(t).URL,
		Project: "demo", AllowedUsers: []string{"uid"}, Approvers: []string{"ou_" + approverTail}}})
	if err != nil {
		t.Fatal(err)
	}
	// The bound topic must have survived the restart via the persisted
	// connector store.
	h2.eng.mu.Lock()
	bound := false
	for _, c := range h2.eng.st.st.Convs {
		if c.Kind == "feishu" && c.Root == "root1" && c.Project == "demo" && c.IssueID == "7" {
			bound = true
		}
	}
	h2.eng.mu.Unlock()
	if !bound {
		t.Fatal("the restarted connector lost the original topic binding")
	}
	fresh := jointDecisionRead(t, pr, ref)
	if fresh.ApprovalNotice != d.ApprovalNotice {
		t.Fatalf("the armed identifier must survive the restart verbatim: %q != %q", fresh.ApprovalNotice, d.ApprovalNotice)
	}
	j, err = s2.Claim(ctx)
	if err != nil || j.Claim != "" {
		t.Fatalf("restart reconciliation pass: %+v %v", j, err)
	}
	jointQuiet(t, f, "restart replay with unknown receipt")

	// The unknown receipt stays unknown: the identifier remains armed, and
	// a further pass stays silent — no duplicate @ on any later run.
	j, err = s2.Claim(ctx)
	if err != nil || j.Claim != "" {
		t.Fatalf("second restart reconciliation pass: %+v %v", j, err)
	}
	jointQuiet(t, f, "second restart pass")
	d = jointDecisionRead(t, pr, ref)
	if d.ApprovalNotice == "" {
		t.Fatal("an unknown receipt must never settle the identifier")
	}
}
