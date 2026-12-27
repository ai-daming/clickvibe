package server

// HTTP surface for the usage query (#645): the aggregate and per-request
// drill-down are served over the console's existing Basic authentication.
// A wrong or missing credential never reaches the aggregation; an invalid
// query answers a bounded 400 diagnostic; a valid query answers the same
// report the in-process path serves.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func usageHTTPEnv(t *testing.T) (srv *httptest.Server, key string) {
	t.Helper()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)

	u1 := factPtr()
	u1.NativeSessionID = "team-sess-http"
	u1.RequestID = "treq-http-1"
	body, err := json.Marshal(p.JournalUsage{
		Facts:  []usage.Fact{u1},
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	adir := s.artifactDir("demo", j.Issue.ID)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum, _ := json.Marshal(p.JournalSummary{
		Version: 1, Session: "team-sess-http", Member: "w1", Role: "worker",
		Launch: 1, Attempt: 1, Instance: "inst-1", CLI: "codex", Model: "gpt-x",
		StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
		Outcome: "ok",
		Files:   []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(body))}},
	})
	e := p.Event{ID: "journal-http", Agent: "w", Role: "worker", Kind: p.JournalKind, Text: string(sum)}
	if err := s.Log(t.Context(), j.Claim, e); err != nil {
		t.Fatal(err)
	}
	s.EnableConsoleLogin()
	srv = httptest.NewServer(s.Handler("exec-secret", "admin", "pw", http.NotFoundHandler()))
	t.Cleanup(srv.Close)
	return srv, u1.Key()
}

func TestUsageQueryHTTPAuthAndReport(t *testing.T) {
	t.Parallel()
	srv, key := usageHTTPEnv(t)
	client := srv.Client()

	// Missing and wrong credentials both hit the console Basic challenge.
	for _, creds := range [][2]string{{"", ""}, {"admin", "wrong"}, {"who", "pw"}} {
		req, err := http.NewRequest("GET", srv.URL+"/api/usage?project=demo", nil)
		if err != nil {
			t.Fatal(err)
		}
		if creds[0] != "" {
			req.SetBasicAuth(creds[0], creds[1])
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("creds %v: status %d, want 401", creds, res.StatusCode)
		}
	}

	req, err := http.NewRequest("GET", srv.URL+"/api/usage?project=demo&date=2026-03-01&time_zone=Asia%2FShanghai&state=reported&limit=10", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "pw")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", res.StatusCode)
	}
	var rep p.UsageReport
	if err := json.NewDecoder(res.Body).Decode(&rep); err != nil {
		t.Fatal(err)
	}
	if rep.TimeZone != "Asia/Shanghai" {
		t.Fatalf("time zone %q", rep.TimeZone)
	}
	if len(rep.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", rep.Gaps)
	}
	found := false
	for _, d := range rep.Details {
		if d.Channel == "team" && d.RecordKey == "team-sess-http" && d.Fact.Key() == key {
			found = true
		}
	}
	if !found {
		t.Fatalf("drill-down lost the team request: %+v", rep.Details)
	}

	// An invalid query answers a bounded diagnostic with 400.
	bad, err := http.NewRequest("GET", srv.URL+"/api/usage?date=not-a-date", nil)
	if err != nil {
		t.Fatal(err)
	}
	bad.SetBasicAuth("admin", "pw")
	res2, err := client.Do(bad)
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if res2.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad query: status %d, want 400", res2.StatusCode)
	}
	if strings.Contains(res2.Header.Get("Content-Type"), "json") {
		t.Fatalf("bad query must not answer a partial report")
	}
}
