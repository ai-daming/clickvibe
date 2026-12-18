package intakeapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

type fakeDesk struct {
	p.Desk // anonymous embedding; only the methods below are used

	mu       sync.Mutex
	creates  int
	lastReq  string
	srcCalls atomic.Int64
	srcErr   error
}

func (f *fakeDesk) Projects() []string { return []string{"demo"} }
func (f *fakeDesk) Items(_ context.Context, project string) ([]p.Item, error) {
	if project != "demo" {
		return nil, errors.New("unknown project")
	}
	return []p.Item{{Project: "demo", Issue: p.Issue{ID: "1", Title: "t"}, Status: "available", Detail: "secret"}}, nil
}
func (f *fakeDesk) Item(_ context.Context, project, id string) (p.Item, error) {
	items, err := f.Items(context.Background(), project)
	if err != nil {
		return p.Item{}, err
	}
	if id != "1" {
		return p.Item{}, errors.New("unknown issue")
	}
	return items[0], nil
}
func (f *fakeDesk) Create(_ context.Context, project, title, body, requestID string) (p.Issue, error) {
	if project != "demo" {
		return p.Issue{}, errors.New("unknown project")
	}
	f.mu.Lock()
	f.creates++
	f.lastReq = requestID
	f.mu.Unlock()
	return p.Issue{ID: "9", Title: title, Body: body}, nil
}

func (f *fakeDesk) lastRequestID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastReq
}
func (f *fakeDesk) IntakeSource(_ context.Context, project string) (p.Source, error) {
	f.srcCalls.Add(1)
	if f.srcErr != nil {
		return nil, f.srcErr
	}
	if project != "demo" {
		return nil, errors.New("unknown project")
	}
	return fakeSource{}, nil
}

type fakeSource struct{}

func (fakeSource) Files(_ context.Context, _ string) (string, error)  { return "a.go\nb.go\n", nil }
func (fakeSource) Search(_ context.Context, _ string) (string, error) { return "hit\n", nil }
func (fakeSource) Read(_ context.Context, _ string, _ int) (string, error) {
	return "line1\nline2\n", nil
}

func newTestServer(t *testing.T) (*fakeDesk, *Client) {
	t.Helper()
	desk := &fakeDesk{}
	reg := NewRegistry("tok")
	scope, release := reg.Register("demo", desk,
		func(ctx context.Context, title, body, reqID string) (p.Issue, error) {
			return desk.Create(ctx, "demo", title, body, reqID)
		},
		func(string) ([]byte, error) { return []byte("MATERIAL"), nil })
	t.Cleanup(release)
	srv := httptest.NewServer(reg)
	t.Cleanup(srv.Close)
	return desk, NewClient(srv.URL, "tok", scope)
}

func TestAuth(t *testing.T) {
	desk := &fakeDesk{}
	reg := NewRegistry("tok")
	_, release := reg.Register("demo", desk, nil, nil)
	defer release()
	srv := httptest.NewServer(reg)
	defer srv.Close()

	c := NewClient(srv.URL, "wrong", "scope")
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("wrong token accepted")
	}
	c2 := NewClient(srv.URL, "tok", "bogus")
	if _, err := c2.Projects(context.Background()); err == nil {
		t.Fatal("wrong scope accepted")
	}
}

func TestAuthWrongTokenRightScope(t *testing.T) {
	desk := &fakeDesk{}
	reg := NewRegistry("tok")
	scope, release := reg.Register("demo", desk, nil, nil)
	defer release()
	srv := httptest.NewServer(reg)
	defer srv.Close()

	c := NewClient(srv.URL, "wrong", scope)
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("wrong token accepted with correct scope")
	}
}

func TestRequestIDPreserved(t *testing.T) {
	desk, c := newTestServer(t)
	iss, err := c.Create(context.Background(), "demo", "title", "body", "req-42")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if iss.ID == "" {
		t.Fatal("empty issue id")
	}
	if got := desk.lastRequestID(); got != "req-42" {
		t.Fatalf("request id = %q, want req-42", got)
	}
}

func TestCreateValidation(t *testing.T) {
	_, c := newTestServer(t)
	ctx := context.Background()
	cases := []struct {
		name               string
		title, body, reqID string
	}{
		{"empty request id", "t", "b", ""},
		{"empty title", "", "b", "r"},
		{"title too long", strings.Repeat("长", 301), "b", "r"},
		{"empty body", "t", "", "r"},
		{"body too long", "t", strings.Repeat("长", 64001), "r"},
	}
	for _, tc := range cases {
		if _, err := c.Create(ctx, "demo", tc.title, tc.body, tc.reqID); err == nil {
			t.Fatalf("%s accepted", tc.name)
		}
	}
}

func TestProjectsItemsItem(t *testing.T) {
	_, c := newTestServer(t)
	ctx := context.Background()
	ps, err := c.Projects(ctx)
	if err != nil || len(ps) != 1 || ps[0] != "demo" {
		t.Fatalf("Projects: %v %v", ps, err)
	}
	items, err := c.Items(ctx, "demo")
	if err != nil || len(items) != 1 || items[0].Detail != "" {
		t.Fatalf("Items: %v %v", items, err)
	}
	if _, err := c.Items(ctx, "nope"); err == nil {
		t.Fatal("unknown project accepted")
	}
	it, err := c.Item(ctx, "demo", "1")
	if err != nil || it.Issue.ID != "1" || it.Detail != "" {
		t.Fatalf("Item: %v %v", it, err)
	}
	if _, err := c.Item(ctx, "demo", "missing"); err == nil {
		t.Fatal("unknown issue accepted")
	}
}

func TestItemsBeyondTwoHundredNotTruncated(t *testing.T) {
	items := make([]p.Item, 250)
	full := &bigDesk{items: items}
	reg2 := NewRegistry("tok")
	scope2, release2 := reg2.Register("demo", full, nil, nil)
	defer release2()
	srv2 := httptest.NewServer(reg2)
	defer srv2.Close()
	got, err := NewClient(srv2.URL, "tok", scope2).Items(context.Background(), "demo")
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	if len(got) != 250 {
		t.Fatalf("len(items) = %d, want 250", len(got))
	}
}

type bigDesk struct {
	p.Desk
	items []p.Item
}

func (b *bigDesk) Projects() []string                                  { return []string{"demo"} }
func (b *bigDesk) Items(_ context.Context, _ string) ([]p.Item, error) { return b.items, nil }
func (b *bigDesk) Item(_ context.Context, _, id string) (p.Item, error) {
	for _, it := range b.items {
		if it.Issue.ID == id {
			return it, nil
		}
	}
	return p.Item{}, errors.New("unknown issue")
}
func (b *bigDesk) Create(_ context.Context, _, _, _, _ string) (p.Issue, error) {
	return p.Issue{}, errors.New("not implemented")
}

func TestCreateAndMaterial(t *testing.T) {
	desk, c := newTestServer(t)
	ctx := context.Background()
	iss, err := c.Create(ctx, "demo", "title", "body", "req-1")
	if err != nil || iss.ID != "9" {
		t.Fatalf("Create: %v %v", iss, err)
	}
	if _, err := c.Create(ctx, "other", "t", "b", "r"); err == nil {
		t.Fatal("cross-project create accepted")
	}
	mat, err := c.Material(ctx, "m1")
	if err != nil || string(mat) != "MATERIAL" {
		t.Fatalf("Material: %v %v", mat, err)
	}
	if desk.creates != 1 {
		t.Fatalf("creates = %d", desk.creates)
	}
}

func TestCreateBodyTooLong(t *testing.T) {
	_, c := newTestServer(t)
	if _, err := c.Create(context.Background(), "demo", "t", strings.Repeat("长", 64001), "r"); err == nil {
		t.Fatal("oversized body accepted")
	}
}

func TestSourceAndScopeReuse(t *testing.T) {
	desk, c := newTestServer(t)
	ctx := context.Background()
	src, err := c.IntakeSource(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := src.Files(ctx, ""); err != nil {
			t.Fatalf("Files %d: %v", i, err)
		}
	}
	if got := desk.srcCalls.Load(); got != 1 {
		t.Fatalf("IntakeSource called %d times, want 1", got)
	}
	if _, err := c.IntakeSource(ctx, "nope"); err == nil {
		t.Fatal("unknown project accepted")
	}
}

func TestSourceSnapshotErrorCachedOnce(t *testing.T) {
	desk := &fakeDesk{srcErr: errors.New("boom")}
	reg := NewRegistry("tok")
	scope, release := reg.Register("demo", desk, nil, nil)
	defer release()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	c := NewClient(srv.URL, "tok", scope)

	for i := 0; i < 3; i++ {
		if _, err := c.IntakeSource(context.Background(), "demo"); err == nil {
			t.Fatal("failing source accepted")
		}
	}
	if got := desk.srcCalls.Load(); got != 1 {
		t.Fatalf("IntakeSource called %d times, want 1 (error must be cached)", got)
	}
}

func TestRedirectRejected(t *testing.T) {
	var hit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL+Prefix+"projects", http.StatusFound)
	}))
	defer redirect.Close()
	c := NewClient(redirect.URL, "tok", "scope")
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("redirect followed")
	}
	if hit.Load() {
		t.Fatal("redirect target was contacted")
	}
}

func TestSlowCreateRejectedAfterRelease(t *testing.T) {
	desk := &fakeDesk{}
	reg := NewRegistry("tok")
	scope, release := reg.Register("demo", desk, nil, nil)

	// Feed the body slowly so the handler blocks in decodeStrict while the
	// scope is released underneath it.
	pr, pw := io.Pipe()
	req := httptest.NewRequest(http.MethodPost, Prefix+"create", pr)
	req.Header.Set("Authorization", authHeader+"tok")
	req.Header.Set(scopeHeader, scope)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan int, 1)
	go func() {
		reg.ServeHTTP(rec, req)
		done <- rec.Code
	}()
	// Write the first byte so the handler unblocks decoding, then release
	// the scope before the remaining fields arrive.
	io.WriteString(pw, "{")
	release()
	io.WriteString(pw, `"project":"demo","title":"t","body":"b","request_id":"r"}`)
	pw.Close()
	if code := <-done; code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", code, http.StatusForbidden)
	}
}

func TestDisabledRegistry(t *testing.T) {
	var reg *Registry
	req := httptest.NewRequest(http.MethodGet, Prefix+"projects", nil)
	req.Header.Set("Authorization", authHeader+"tok")
	rec := httptest.NewRecorder()
	reg.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestReleaseInvalidates(t *testing.T) {
	desk := &fakeDesk{}
	reg := NewRegistry("tok")
	scope, release := reg.Register("demo", desk, nil, nil)
	srv := httptest.NewServer(reg)
	defer srv.Close()
	c := NewClient(srv.URL, "tok", scope)
	release()
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("released scope still valid")
	}
	// A second registration gets a distinct scope.
	scope2, release2 := reg.Register("demo", desk, nil, nil)
	defer release2()
	if scope2 == scope {
		t.Fatal("scope reused")
	}
}

func TestRegisterEmptyProjectRejected(t *testing.T) {
	reg := NewRegistry("tok")
	scope, release := reg.Register("", &fakeDesk{}, nil, nil)
	defer release()
	if scope != "" {
		t.Fatal("empty project accepted")
	}
}

func TestConcurrentIsolation(t *testing.T) {
	desk := &fakeDesk{}
	reg := NewRegistry("tok")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		scope, release := reg.Register("demo", desk, nil, nil)
		srv := httptest.NewServer(reg)
		wg.Add(1)
		go func(scope string, release func()) {
			defer wg.Done()
			defer release()
			defer srv.Close()
			c := NewClient(srv.URL, "tok", scope)
			for j := 0; j < 5; j++ {
				if _, err := c.Projects(context.Background()); err != nil {
					t.Errorf("Projects: %v", err)
				}
				src, err := c.IntakeSource(context.Background(), "demo")
				if err != nil {
					t.Errorf("IntakeSource: %v", err)
					continue
				}
				if _, err := src.Files(context.Background(), ""); err != nil {
					t.Errorf("Files: %v", err)
				}
			}
		}(scope, release)
	}
	wg.Wait()
}

func TestEmptyTokenRejected(t *testing.T) {
	desk := &fakeDesk{}
	reg := NewRegistry("tok")
	if reg == nil {
		t.Fatal("nil registry")
	}
	if NewRegistry("") != nil {
		t.Fatal("empty token accepted")
	}
	_, release := reg.Register("demo", desk, nil, nil)
	defer release()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	resp, err := http.Get(srv.URL + Prefix + "projects")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}
