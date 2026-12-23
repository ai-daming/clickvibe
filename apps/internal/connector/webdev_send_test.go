package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/host/comments"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// sendDesk mirrors the production comment contract on top of mockDesk:
// user comments travel through comments.Write (dedup by request ID, a
// different content under the same ID is a conflict), and the two knobs
// model a written-but-lost write response and an unreadable desk.
type sendDesk struct {
	*mockDesk
	lostErr error         // reported after a successful user-comment write
	readErr error         // fails every Discussion read
	entered chan struct{} // closed when a gated Comment call starts
	release chan struct{} // a gated Comment blocks until this closes
}

func (d *sendDesk) Comment(ctx context.Context, project, issue string, c p.Comment) error {
	if d.release != nil {
		if d.entered != nil {
			close(d.entered)
		}
		select {
		case <-d.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if d.lostErr == nil {
		return d.mockDesk.Comment(ctx, project, issue, c)
	}
	read := func() ([]p.Comment, error) {
		_, cs, err := d.mockDesk.Discussion(ctx, project, issue)
		return cs, err
	}
	write := func(body string) error {
		// Store the decoded original once: mockDesk holds plain comments,
		// so Discussion can hand them back without a second decode.
		decoded := comments.Decode(p.Comment{Role: c.Role, Text: body}, true)
		if decoded.RequestID == "" {
			decoded.RequestID = c.RequestID
		}
		return d.mockDesk.Comment(ctx, project, issue, decoded)
	}
	if err := comments.Write(c, read, write); err != nil {
		return err
	}
	// The write landed; the response never reached the caller.
	return d.lostErr
}

func (d *sendDesk) Discussion(ctx context.Context, project, issue string) (p.Item, []p.Comment, error) {
	if d.readErr != nil {
		return p.Item{}, nil, d.readErr
	}
	return d.mockDesk.Discussion(ctx, project, issue)
}

func newSendDesk() *sendDesk {
	d := &sendDesk{mockDesk: newMockDesk()}
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "542", Title: "other"}, Status: "running"})
	return d
}

func sendWebDev(t *testing.T, e *Engine, user, text, reqID string) (Turn, error) {
	t.Helper()
	return e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: user, Text: text, RequestID: reqID})
}

// localUserMessages counts locally stored user words across conversations:
// a text-only development send must never keep a local copy of the words —
// the discussion view reads the authoritative text from the host.
func localUserMessages(e *Engine) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, c := range e.st.st.Convs {
		for _, m := range c.Messages {
			if m.Role == "user" && m.Text != "" {
				n++
			}
		}
	}
	return n
}

// A comment written but whose response was lost is recognized by a retry
// carrying the same request id: exactly one comment exists, the retry
// returns the original result, and no desk write happens again.
func TestWebDevSendRequestIDVerifiesLostWrite(t *testing.T) {
	d := newSendDesk()
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk = d
	d.lostErr = errors.New("post https://gh.example: connection reset by peer, token s3cret")

	turn, err := sendWebDev(t, e, "alice", "补充说明", "req-1")
	if err != nil {
		t.Fatalf("the verified delivery must answer as success: %v", err)
	}
	if turn.Item == nil || turn.Item.Issue.ID != "541" {
		t.Fatalf("the verified turn must carry the item: %+v", turn)
	}
	if len(d.comments) != 1 || d.comments[0].Text != "补充说明" || d.comments[0].RequestID == "" {
		t.Fatalf("exactly one comment may exist after the verification: %+v", d.comments)
	}
	downstream := d.comments[0].RequestID
	if downstream == "req-1" {
		t.Fatal("the user request id must never travel as the desk comment id")
	}
	if n := localUserMessages(e); n != 0 {
		t.Fatalf("a text-only send must not store a local copy, got %d", n)
	}

	// The retry replays the stored result without writing again.
	turn2, err := sendWebDev(t, e, "alice", "补充说明", "req-1")
	if err != nil {
		t.Fatalf("committed retry must succeed: %v", err)
	}
	if turn2.Item == nil || turn2.Item.Issue.ID != "541" || turn2.ConversationID == "" {
		t.Fatalf("committed retry must return the original result: %+v", turn2)
	}
	if len(d.comments) != 1 || d.comments[0].RequestID != downstream {
		t.Fatalf("a committed retry must not write again: %+v", d.comments)
	}
	if n := localUserMessages(e); n != 0 {
		t.Fatalf("the replay must not add local content, got %d", n)
	}
}

// A lost response whose outcome cannot be verified is a distinct 503 with a
// redacted single-line cause; the pending state persists, and a later retry
// reconciles to the single comment — including after a restart.
func TestWebDevSendUnverifiableIs503ThenReconciles(t *testing.T) {
	d := newSendDesk()
	dir := t.TempDir()
	e := mustEngine(t, d.mockDesk, nil, dir)
	e.desk = d
	d.lostErr = errors.New("write failed with s3cret")
	d.readErr = errors.New("desk read s3cret failed")

	_, err := sendWebDev(t, e, "alice", "补充说明", "req-1")
	var pe *phaseErr
	if !errors.As(err, &pe) || pe.Status != 503 {
		t.Fatalf("an unverifiable outcome must be a 503, got %v", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") || strings.Contains(msg, "s3cret") || !strings.Contains(msg, "request_id") {
		t.Fatalf("the 503 must stay a bounded redacted line naming the retry contract: %q", msg)
	}
	if len(d.comments) != 1 {
		t.Fatalf("the written comment stays: %+v", d.comments)
	}
	// The pending record must have survived in the store of this directory.
	e2 := mustEngine(t, d.mockDesk, nil, dir)
	e2.desk = d
	e2.mu.Lock()
	pending := 0
	for _, rec := range e2.st.st.Sends {
		if rec.Status == sendPending {
			pending++
		}
	}
	e2.mu.Unlock()
	if pending != 1 {
		t.Fatalf("the pending send must persist across a restart, got %d", pending)
	}

	// Verification becomes possible: the retry reconciles, never rewrites.
	d.readErr = nil
	turn, err := sendWebDev(t, e2, "alice", "补充说明", "req-1")
	if err != nil {
		t.Fatalf("the reconciled retry must succeed: %v", err)
	}
	if turn.Item == nil || turn.Item.Issue.ID != "541" {
		t.Fatalf("the reconciled turn must carry the item: %+v", turn)
	}
	if len(d.comments) != 1 {
		t.Fatalf("reconciliation must not duplicate the comment: %+v", d.comments)
	}
	if n := localUserMessages(e2); n != 0 {
		t.Fatalf("a text-only reconciliation must not store local content, got %d", n)
	}
}

// The request id never lets different content, users, issues or projects
// reuse each other's results, while the same words without an id stay a
// genuinely new send.
func TestWebDevSendScopesAndConflicts(t *testing.T) {
	d := newSendDesk()
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk = d

	if _, err := sendWebDev(t, e, "alice", "补充说明", "req-1"); err != nil {
		t.Fatal(err)
	}
	// Same id, different content: refused without touching the desk.
	if _, err := sendWebDev(t, e, "alice", "改过的说明", "req-1"); err == nil {
		t.Fatal("the same request id with different content must conflict")
	}
	// Same words without an id: a genuinely new send — a second comment.
	if _, err := sendWebDev(t, e, "alice", "补充说明", ""); err != nil {
		t.Fatal(err)
	}
	// Same id+content from another user: an independent send.
	if _, err := sendWebDev(t, e, "bob", "补充说明", "req-1"); err != nil {
		t.Fatal(err)
	}
	if len(d.comments) != 3 {
		t.Fatalf("expected three comments, got %+v", d.comments)
	}
	ids := map[string]bool{}
	for _, c := range d.comments {
		if c.RequestID == "" || ids[c.RequestID] {
			t.Fatalf("every comment needs its own request id: %+v", d.comments)
		}
		ids[c.RequestID] = true
	}
	// The same id+content on another issue of the same user: independent.
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "542", User: "alice", Text: "补充说明", RequestID: "req-1"}); err != nil {
		t.Fatal(err)
	}
	if len(d.comments) != 4 {
		t.Fatalf("the other issue must keep its own scope, got %+v", d.comments)
	}
	// The committed conflicting retry answers 409 without writing.
	_, err := sendWebDev(t, e, "alice", "又一次不同的内容", "req-1")
	var pe *phaseErr
	if !errors.As(err, &pe) || pe.Status != 409 {
		t.Fatalf("the conflicting retry must be a 409 phase error, got %v", err)
	}
	if len(d.comments) != 4 {
		t.Fatalf("a conflict must not write: %+v", d.comments)
	}
}

// An overlapping retry while the first send is still in flight hits the
// conversation's busy gate; after the first finishes, the retry dedupes.
func TestWebDevSendOverlapBusyThenDedupe(t *testing.T) {
	d := newSendDesk()
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk = d
	d.release = make(chan struct{})
	d.entered = make(chan struct{})

	var wg sync.WaitGroup
	var first Turn
	var firstErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		first, firstErr = sendWebDev(t, e, "alice", "补充说明", "req-1")
	}()
	select {
	case <-d.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first send never reached the desk")
	}
	_, secondErr := sendWebDev(t, e, "alice", "补充说明", "req-1")
	if secondErr == nil {
		t.Fatal("an overlapping retry must hit the busy gate")
	}
	close(d.release)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("the first send must succeed: %v", firstErr)
	}
	if first.Item == nil {
		t.Fatalf("the first send must carry the item: %+v", first)
	}
	turn, err := sendWebDev(t, e, "alice", "补充说明", "req-1")
	if err != nil || turn.Item == nil {
		t.Fatalf("the sequential retry must replay: %v %+v", err, turn)
	}
	if len(d.comments) != 1 {
		t.Fatalf("the overlap and the retry must produce one comment: %+v", d.comments)
	}
}

// A pending (unverified) send keeps its uploaded attachments referenced, so
// reclamation can never drop the bytes a later reconciliation still needs.
func TestWebDevSendPendingAttachmentsStayReferenced(t *testing.T) {
	d := newSendDesk()
	dir := t.TempDir()
	e := mustEngine(t, d.mockDesk, nil, dir)
	e.desk = d
	d.lostErr = errors.New("write failed")
	d.readErr = errors.New("read failed")

	atts := []Attachment{{Name: "log.txt", Data: []byte("hello log")}}
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "带附件", RequestID: "att-1", Attachments: atts})
	var pe *phaseErr
	if !errors.As(err, &pe) || pe.Status != 503 {
		t.Fatalf("the unverifiable send must be a 503, got %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if atts[0].ID == "" {
		t.Fatal("the upload must have been registered before the desk write")
	}
	if !e.st.materialRefs()[atts[0].ID] {
		t.Fatalf("a pending send's attachment must stay referenced: %v", e.st.materialRefs())
	}
}

// The full attachment recovery path: the file landed, the response was
// lost, the first reconciliation failed (503), and only after a restart
// does the retry with the same id and the same bytes reconcile — reusing
// the original registration, one comment, one attachment message.
func TestWebDevSendAttachmentReuseAfterRestart(t *testing.T) {
	d := newSendDesk()
	dir := t.TempDir()
	e := mustEngine(t, d.mockDesk, nil, dir)
	e.desk = d
	d.lostErr = errors.New("write failed")
	d.readErr = errors.New("read failed")

	atts := []Attachment{{Name: "log.txt", Data: []byte("hello log")}}
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "带附件", RequestID: "att-9", Attachments: atts}); err == nil {
		t.Fatal("the first attempt must report the unverifiable 503")
	}
	origID, origRef := atts[0].ID, atts[0].Ref
	if origID == "" || origRef == "" {
		t.Fatalf("the upload must be registered: %+v", atts[0])
	}
	// The bytes are on disk under the original id.
	if b, rerr := os.ReadFile(filepath.Join(dir, "materials", origID)); rerr != nil || string(b) != "hello log" {
		t.Fatalf("the registered bytes must be reachable on disk: %v", rerr)
	}

	// Restart; verification becomes possible; retry with the same bytes.
	e2 := mustEngine(t, d.mockDesk, nil, dir)
	e2.desk = d
	d.readErr = nil
	retry := []Attachment{{Name: "log.txt", Data: []byte("hello log")}}
	turn, err := e2.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "带附件", RequestID: "att-9", Attachments: retry})
	if err != nil {
		t.Fatalf("the reconciled retry must succeed: %v", err)
	}
	if turn.Item == nil {
		t.Fatalf("the reconciled turn must carry the item: %+v", turn)
	}
	if len(d.comments) != 1 {
		t.Fatalf("exactly one comment may exist: %+v", d.comments)
	}
	// The retry must reuse the original registration: no second material.
	e2.mu.Lock()
	materials := len(e2.st.st.Materials)
	var carrier *message
	for _, c := range e2.st.st.Convs {
		for i := range c.Messages {
			m := &c.Messages[i]
			if m.RequestID != "" && len(m.Attachments) > 0 {
				if carrier != nil {
					t.Fatal("the attachment carrier must exist exactly once")
				}
				carrier = m
			}
		}
	}
	pendingOrCommitted := len(e2.st.st.Sends)
	e2.mu.Unlock()
	if materials != 1 || pendingOrCommitted != 1 {
		t.Fatalf("one material and one send record expected, got %d/%d", materials, pendingOrCommitted)
	}
	if carrier == nil || carrier.Attachments[0].ID != origID || carrier.Attachments[0].Ref != origRef {
		t.Fatalf("the carrier must hold the original attachment: %+v", carrier)
	}
	// The record no longer holds the attachment once committed.
	e2.mu.Lock()
	for _, rec := range e2.st.st.Sends {
		if rec.Status != sendCommitted || len(rec.Attachments) != 0 {
			t.Fatalf("a committed record must be compact: %+v", rec)
		}
	}
	e2.mu.Unlock()
	if refs := func() map[string]bool { e2.mu.Lock(); defer e2.mu.Unlock(); return e2.st.materialRefs() }(); !refs[origID] {
		t.Fatal("the carrier message must keep the attachment referenced")
	}
	// The registered bytes are still the originally stored file.
	if b, rerr := os.ReadFile(filepath.Join(dir, "materials", origID)); rerr != nil || string(b) != "hello log" {
		t.Fatalf("the original file must stay in place untouched: %v", rerr)
	}
}

// The HTTP JSON entry honours the same contract: identified retry dedupes,
// conflicting content is a 409, an old client without the id keeps making
// new sends, and neither the talk response nor the discussion view ever
// exposes a request id.
func TestWebDevSendHTTPJSON(t *testing.T) {
	var desk *mockDesk
	srv := newTestServer(t, func(m *mockDesk) {
		desk = m
		m.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	}, "")
	c := newClient(t, srv)
	talk := func(text, reqID string) (*http.Response, []byte) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"project": "demo", "issue": "541", "text": text, "request_id": reqID})
		return c.do("POST", "/api/conversations/talk", "application/json", string(body), "alice")
	}
	res, raw := talk("补充说明", "req-1")
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode, string(raw))
	}
	res, raw2 := talk("补充说明", "req-1")
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode, string(raw2))
	}
	if len(desk.comments) != 1 {
		t.Fatalf("the identified retry must dedupe: %+v", desk.comments)
	}
	if strings.Contains(string(raw), "request_id") || strings.Contains(string(raw2), "request_id") {
		t.Fatal("a talk response must never expose a request id")
	}
	// Conflicting content under the same id.
	res, _ = talk("不一样的内容", "req-1")
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("a conflicting retry must be 409, got %d", res.StatusCode)
	}
	if len(desk.comments) != 1 {
		t.Fatalf("a conflict must not write: %+v", desk.comments)
	}
	// An old client sends the same words without any id: a new comment.
	res, _ = talk("补充说明", "")
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	if len(desk.comments) != 2 {
		t.Fatalf("a request without an id is a new send: %+v", desk.comments)
	}
	// The discussion view merges the local attachment round but carries no
	// request id anywhere.
	res, raw = c.do("GET", "/api/issues/discussion?project=demo&issue=541", "", "", "alice")
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), "request_id") || strings.Contains(string(raw), "web-") {
		t.Fatalf("the discussion must not expose request ids: %s", string(raw))
	}
	if strings.Count(string(raw), "补充说明") != 2 {
		t.Fatalf("both sends must be visible exactly once each: %s", string(raw))
	}
}

// The multipart entry rides the payload's request id: the same bytes dedupe,
// the same name with different bytes conflicts, and a deduped retry never
// duplicates the local attachment carrier.
func TestWebDevSendHTTPMultipart(t *testing.T) {
	var desk *mockDesk
	srv := newTestServer(t, func(m *mockDesk) {
		desk = m
		m.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	}, "")
	c := newClient(t, srv)
	post := func(text, reqID, content string) (*http.Response, []byte) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		payload, _ := json.Marshal(map[string]string{"project": "demo", "issue": "541", "text": text, "request_id": reqID})
		if err := mw.WriteField("payload", string(payload)); err != nil {
			t.Fatal(err)
		}
		w, err := mw.CreateFormFile("files", "a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		return c.do("POST", "/api/conversations/talk", mw.FormDataContentType(), buf.String(), "alice")
	}
	if res, raw := post("带附件", "up-1", "AAA"); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, string(raw))
	}
	if res, raw := post("带附件", "up-1", "AAA"); res.StatusCode != 200 {
		t.Fatal(res.StatusCode, string(raw))
	}
	if len(desk.comments) != 1 {
		t.Fatalf("the same bytes under one id must dedupe: %+v", desk.comments)
	}
	if res, _ := post("带附件", "up-1", "BBB"); res.StatusCode != http.StatusConflict {
		t.Fatalf("the same name with different bytes must conflict, got %d", res.StatusCode)
	}
	if len(desk.comments) != 1 {
		t.Fatalf("a conflict must not write: %+v", desk.comments)
	}
	// A deduped retry must not duplicate the local carrier: the discussion
	// view still merges the one attachment round onto the one comment.
	res, raw := c.do("GET", "/api/issues/discussion?project=demo&issue=541", "", "", "alice")
	if res.StatusCode != 200 || strings.Count(string(raw), "a.txt") != 1 {
		t.Fatalf("the attachment must appear exactly once: %d %s", res.StatusCode, string(raw))
	}
	if strings.Contains(string(raw), "request_id") {
		t.Fatalf("the discussion must not expose request ids: %s", string(raw))
	}
}

// A send mixing an uploaded file with an external reference keeps both
// halves through a lost response, a failed reconciliation and a restart:
// the retry reuses the original registration and both references, with a
// single comment and a single carrier.
func TestWebDevSendMixedAttachmentsReuseAfterRestart(t *testing.T) {
	d := newSendDesk()
	dir := t.TempDir()
	e := mustEngine(t, d.mockDesk, nil, dir)
	e.desk = d
	d.lostErr = errors.New("write failed")
	d.readErr = errors.New("read failed")

	atts := []Attachment{
		{Name: "log.txt", Data: []byte("hello log")},
		{Name: "report", Ref: "https://example.test/report"},
	}
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "带附件", RequestID: "mix-1", Attachments: atts}); err == nil {
		t.Fatal("the first attempt must report the unverifiable 503")
	}
	origID, origRef := atts[0].ID, atts[0].Ref
	if origID == "" || origRef == "" {
		t.Fatalf("the upload must be registered: %+v", atts[0])
	}

	e2 := mustEngine(t, d.mockDesk, nil, dir)
	e2.desk = d
	d.readErr = nil
	retry := []Attachment{
		{Name: "log.txt", Data: []byte("hello log")},
		{Name: "report", Ref: "https://example.test/report"},
	}
	if _, err := e2.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "带附件", RequestID: "mix-1", Attachments: retry}); err != nil {
		t.Fatalf("the reconciled retry must succeed: %v", err)
	}
	if len(d.comments) != 1 {
		t.Fatalf("exactly one comment may exist: %+v", d.comments)
	}
	e2.mu.Lock()
	materials := len(e2.st.st.Materials)
	var carrier *message
	for _, c := range e2.st.st.Convs {
		for i := range c.Messages {
			m := &c.Messages[i]
			if m.RequestID != "" && len(m.Attachments) > 0 {
				if carrier != nil {
					t.Fatal("the attachment carrier must exist exactly once")
				}
				carrier = m
			}
		}
	}
	e2.mu.Unlock()
	if materials != 1 {
		t.Fatalf("only the original upload may be registered, got %d", materials)
	}
	if carrier == nil || len(carrier.Attachments) != 2 {
		t.Fatalf("the carrier must hold both halves: %+v", carrier)
	}
	if carrier.Attachments[0].ID != origID || carrier.Attachments[0].Ref != origRef {
		t.Fatalf("the upload must reuse the original registration: %+v", carrier.Attachments[0])
	}
	if carrier.Attachments[1].Ref != "https://example.test/report" {
		t.Fatalf("the external reference must survive: %+v", carrier.Attachments[1])
	}
}

// A retry of the same scope landing on a different conversation record is
// refused: the old attachments and result are never attached to a foreign
// conversation.
func TestWebDevSendForeignConversationConflict(t *testing.T) {
	d := newSendDesk()
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk = d
	atts := []Attachment{{Name: "f.txt", Data: []byte("x")}}
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "原文", RequestID: "fc-1", Attachments: atts}); err != nil {
		t.Fatal(err)
	}
	if len(d.comments) != 1 {
		t.Fatalf("the first send must deliver once: %+v", d.comments)
	}
	// Simulate the original conversation being gone: the retry creates a
	// fresh conversation under the same scope.
	e.mu.Lock()
	for cid, c := range e.st.st.Convs {
		if c.IssueID == "541" {
			delete(e.st.st.Convs, cid)
		}
	}
	e.mu.Unlock()
	retry := []Attachment{{Name: "f.txt", Data: []byte("x")}}
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "原文", RequestID: "fc-1", Attachments: retry})
	var pe *phaseErr
	if !errors.As(err, &pe) || pe.Status != 409 {
		t.Fatalf("a foreign conversation retry must be refused with 409, got %v", err)
	}
	if len(d.comments) != 1 {
		t.Fatalf("the refusal must not write: %+v", d.comments)
	}
	e.mu.Lock()
	for _, c := range e.st.st.Convs {
		for _, m := range c.Messages {
			if len(m.Attachments) > 0 {
				e.mu.Unlock()
				t.Fatal("the new conversation must not receive the old attachments")
			}
		}
	}
	e.mu.Unlock()
}
