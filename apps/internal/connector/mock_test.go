package connector

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// mockDesk is an in-memory protocol.Desk faithful to the documented contract:
// Create deduplicates by request ID (a retry with the same ID never creates a
// second issue), Act validates the approve head, and every call is recorded
// for assertions.
type mockDesk struct {
	mu         sync.Mutex
	projects   []string
	items      map[string][]protocol.Item
	created    []protocol.Issue
	createReqs []string
	// createAttempts records EVERY Create call, including retries that the
	// request-id dedup resolves to an existing issue — so tests can
	// distinguish request attempts from actual issue creations.
	createAttempts []string
	acts           []protocol.Action
	// actAttempts records EVERY Act call, including ones refused by actErr
	// or desk validation — a refused reply still reached the desk with its
	// credential, so tests can assert the refused payload and that zero
	// successful writes happened.
	actAttempts []protocol.Action
	events      []protocol.Event
	posts       []protocol.Post
	comments    []protocol.Comment // keyed by project/issue prefix
	audits      []protocol.Event
	createErr   error
	itemErr     error
	actErr      error
	commentErr  error
	// commentAttempts records EVERY Comment call, including failed ones, so
	// tests can distinguish write attempts from landed comments.
	commentAttempts []protocol.Comment
	// commentFailAfterWrite makes Comment perform the write and then return
	// commentErr: a write whose receipt the caller never received.
	commentFailAfterWrite bool
	pinErr                error
	pinned                []string
	createHook            func()
	itemGate              chan struct{}           // when set, every Item call blocks until it closes
	actHook               func(a protocol.Action) // when set, runs inside Act after a successful write
	progressFn            func(project, issue string, summary protocol.ProgressSummary, started bool)
}

func (*mockDesk) IntakeSource(context.Context, string) (protocol.Source, error) {
	return &fakeShareSource{}, nil
}

func newMockDesk() *mockDesk {
	return &mockDesk{projects: []string{"demo"}, items: map[string][]protocol.Item{}}
}

func (m *mockDesk) Projects() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.projects...)
}

func (m *mockDesk) Items(_ context.Context, project string) ([]protocol.Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if project == "" {
		var out []protocol.Item
		for _, list := range m.items {
			out = append(out, list...)
		}
		return out, nil
	}
	return append([]protocol.Item(nil), m.items[project]...), nil
}

func (m *mockDesk) Create(_ context.Context, project, title, body, requestID string) (protocol.Issue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createAttempts = append(m.createAttempts, project+"/"+requestID)
	if m.createErr != nil {
		return protocol.Issue{}, m.createErr
	}
	for i, id := range m.createReqs {
		if id == project+"/"+requestID {
			return m.created[i], nil
		}
	}
	if m.createHook != nil {
		m.createHook()
	}
	issue := protocol.Issue{
		ID:    fmt.Sprintf("%s-%d", project, len(m.created)+1),
		Title: title,
		Body:  body,
		URL:   "https://example.test/" + project + "/issues/" + fmt.Sprint(len(m.created)+1),
	}
	m.created = append(m.created, issue)
	m.createReqs = append(m.createReqs, project+"/"+requestID)
	return issue, nil
}

// PinArtifact records the long-term keep marks the console's pin action
// requested, honouring the configured error for the failure paths.
func (m *mockDesk) PinArtifact(project, issue, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pinErr != nil {
		return m.pinErr
	}
	m.pinned = append(m.pinned, project+"/"+issue+"/"+digest)
	return nil
}

func (m *mockDesk) Act(_ context.Context, a protocol.Action) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.actAttempts = append(m.actAttempts, a)
	if m.actErr != nil {
		return m.actErr
	}
	if a.Action == "approve" {
		for _, it := range m.items[a.Project] {
			if it.Issue.ID == a.Issue {
				if it.Status != "approval" {
					return fmt.Errorf("approve requires approval status, got %s", it.Status)
				}
				if a.Head != it.PR.Head {
					return fmt.Errorf("approve head mismatch")
				}
			}
		}
	}
	if (a.Action == "reply" || a.Action == "partial") && strings.TrimSpace(a.Text) == "" {
		return fmt.Errorf("%s requires text", a.Action)
	}
	m.acts = append(m.acts, a)
	if m.actHook != nil {
		m.actHook(a)
	}
	return nil
}

func (m *mockDesk) Comments(_ context.Context, project, issue string) ([]protocol.Comment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := project + "/" + issue + "/"
	var out []protocol.Comment
	for _, c := range m.comments {
		if strings.HasPrefix(c.ID, prefix) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (m *mockDesk) Comment(_ context.Context, project, issue string, c protocol.Comment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.At.IsZero() {
		c.At = time.Now()
	}
	m.commentAttempts = append(m.commentAttempts, c)
	if m.commentErr != nil && !m.commentFailAfterWrite {
		return m.commentErr
	}
	c.ID = project + "/" + issue + "/" + fmt.Sprint(len(m.comments)+1)
	m.comments = append(m.comments, c)
	if m.commentFailAfterWrite {
		return m.commentErr
	}
	return nil
}

func (m *mockDesk) LogsQuery(_ context.Context, q protocol.LogQuery) ([]protocol.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []protocol.Event
	for _, e := range m.events {
		if (q.Project == "" || q.Project == e.Project) && (q.Issue == "" || q.Issue == e.Issue) && q.Match(e) {
			out = append(out, e)
		}
	}
	if q.Limit > 0 && q.Limit < len(out) {
		out = out[len(out)-q.Limit:]
	}
	return out, nil
}

func (m *mockDesk) Posts(_ context.Context, query string) ([]protocol.Post, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if query == "" {
		return append([]protocol.Post(nil), m.posts...), nil
	}
	var out []protocol.Post
	for _, p := range m.posts {
		if strings.Contains(p.Text, query) {
			out = append(out, p)
		}
	}
	return out, nil
}

// RecordAudit mimics the Server's trusted audit archive: the same event ID
// is an idempotent no-op and a differing payload under it is refused.
func (m *mockDesk) RecordAudit(_ context.Context, e protocol.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, old := range m.audits {
		if old.ID == e.ID {
			sameAudit := old.Project == e.Project && old.Issue == e.Issue &&
				old.Kind == e.Kind && old.Candidate == e.Candidate && old.Text == e.Text &&
				(old.Audit == nil) == (e.Audit == nil) &&
				(old.Audit == nil || *old.Audit == *e.Audit)
			if !sameAudit {
				return fmt.Errorf("event ID conflict")
			}
			return nil
		}
	}
	m.audits = append(m.audits, e)
	return nil
}

// PreserveAudit implements the required connector audit dependency with the
// Server's three outcomes: a conflict is unpreserved, everything else is
// archived or an idempotent replay.
func (m *mockDesk) PreserveAudit(ctx context.Context, e protocol.Event) protocol.AuditWriteResult {
	if err := m.RecordAudit(ctx, e); err != nil {
		return protocol.AuditWriteResult{Outcome: protocol.AuditUnpreserved, EventID: e.ID, Diagnostic: err.Error()}
	}
	return protocol.AuditWriteResult{Outcome: protocol.AuditArchived, EventID: e.ID}
}

// auditSnapshot returns the recorded channel audit events for assertions.
func (m *mockDesk) auditSnapshot() []protocol.Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]protocol.Event(nil), m.audits...)
}

func (m *mockDesk) addItem(project string, it protocol.Item) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.projects = appendUnique(m.projects, project)
	it.Project = project
	m.items[project] = append(m.items[project], it)
}

// setItemLocked replaces (or adds) one issue's item, for readback
// transitions that a real Server applies between Act and the caller's
// subsequent Item read. The caller must hold m.mu.
func (m *mockDesk) setItemLocked(project string, it protocol.Item) {
	list := m.items[project]
	for i := range list {
		if list[i].Issue.ID == it.Issue.ID {
			list[i] = it
			m.items[project] = list
			return
		}
	}
	it.Project = project
	m.items[project] = append(list, it)
}

func appendUnique(list []string, v string) []string {
	for _, s := range list {
		if s == v {
			return list
		}
	}
	return append(list, v)
}

func (m *mockDesk) Item(ctx context.Context, project, issue string) (protocol.Item, error) {
	m.mu.Lock()
	gate := m.itemGate
	m.mu.Unlock()
	if gate != nil {
		// Deterministic test hook: park the reader outside the mutex so a
		// test can hold it between the connector's initial section and a
		// later attention commit.
		<-gate
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.itemErr != nil {
		return protocol.Item{}, m.itemErr
	}
	for _, it := range m.items[project] {
		if it.Issue.ID == issue {
			return it, nil
		}
	}
	for _, i := range m.created {
		if i.ID == issue {
			return protocol.Item{Project: project, Issue: i, Status: "available"}, nil
		}
	}
	return protocol.Item{}, protocol.ErrIssueNotFound
}

func (*mockDesk) OnIssueMessage(func(protocol.Item, protocol.Comment)) {}

// OnProgress implements the frozen progress-tick interface the connector
// asserts on eng.desk; tests fire ticks through emitProgress exactly as the
// Server would: one synchronous, ordered call.
func (m *mockDesk) OnProgress(fn func(project, issue string, summary protocol.ProgressSummary, started bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.progressFn = fn
}

func (m *mockDesk) emitProgress(project, issue string, s protocol.ProgressSummary, started bool) {
	m.mu.Lock()
	fn := m.progressFn
	m.mu.Unlock()
	if fn != nil {
		fn(project, issue, s, started)
	}
}

func (m *mockDesk) Discussion(ctx context.Context, project, issue string) (protocol.Item, []protocol.Comment, error) {
	it, err := m.Item(ctx, project, issue)
	if err != nil {
		return it, nil, err
	}
	cs, err := m.Comments(ctx, project, issue)
	return it, cs, err
}
