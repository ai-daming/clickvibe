package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestHTTPExecutionBoundary(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	call := func(path, token, claim string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		if token == "admin" {
			r.SetBasicAuth("admin", "pass")
		} else {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-ClickVibe-Claim", claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := call("/", "private", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := call("/", "admin", ""); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if w := call("/feishu/webhook", "", ""); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if w := call("/api/v1/exec/claim", "admin", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	c := call("/api/v1/exec/claim", "private", "")
	var j p.Job
	if err := json.Unmarshal(c.Body.Bytes(), &j); err != nil || j.Claim == "" {
		t.Fatal(c.Code, err)
	}
	if w := call("/api/v1/exec/tick", "private", j.Claim); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := call("/api/v1/exec/base", "private", "bad"); w.Code != 409 {
		t.Fatal("invalid claim could refresh target", w.Code)
	}
	gitTest(t, pr.Path, "commit", "--allow-empty", "-m", "target advanced")
	f.base = gitTest(t, pr.Path, "rev-parse", "HEAD")
	w := call("/api/v1/exec/base", "private", j.Claim)
	var tip string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &tip) != nil || tip != f.base || tip == j.Base {
		t.Fatal("did not get the latest project target", w.Code, w.Body.String())
	}
	f.base = "not-a-revision"
	if w := call("/api/v1/exec/base", "private", j.Claim); w.Code != 422 {
		t.Fatal("invalid branch target must fail", w.Code)
	}
	if w := call("/api/v1/exec/tick", "private", "bad"); w.Code != 409 {
		t.Fatal(w.Code)
	}
}
func TestNoRepeatOnUnconfirmedMerge(t *testing.T) {
	s, f, _, _ := setup(t, false)
	j, r := ready(t, s)
	f.failMerge = true
	if err := s.Finish(t.Context(), j.Claim, r); err == nil {
		t.Fatal("unknown result must be visible")
	}
	for range 2 {
		next, _ := s.Claim(t.Context())
		if next.Claim != "" {
			t.Fatal("resubmitted unknown result")
		}
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("writes repeated: %+v", f)
	}
}
func TestArchiveRefusesIDConflict(t *testing.T) {
	s, _, _, _ := setup(t, false)
	j, _ := ready(t, s)
	ctx := t.Context()
	v := p.Event{ID: "one", Agent: "reviewer", Role: "reviewer", Kind: "talk", Text: "data"}
	if err := s.Log(ctx, j.Claim, v); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(ctx, j.Claim, v); err != nil {
		t.Fatal(err)
	}
	v.Text = "change"
	if err := s.Log(ctx, j.Claim, v); err == nil {
		t.Fatal("overwrote record")
	}
	if es, e := s.Logs(ctx, "demo", j.Issue.ID); e != nil || len(es) != 1 || es[0].Text != "data" {
		t.Fatal(e, es)
	}
}
