package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type review784PostedEvent struct {
	body   []byte
	event  p.Event
	status int
}

type review784ResultPost struct {
	body   []byte
	result p.Result
	status int
}

// TestReviewerReReviewArchivesBothLaunchesAndDeliversReady reproduces #784
// end to end on the real Server, Runner and Team entry points: the default
// reviewer concludes a first round with changes, the same member is rebuilt
// for a second round after rework and approves. Both actual reviewer CLI
// launches must archive separately with their own summary and original
// content, the Runner must drain its pending queue, and the ready result
// must reach the Server and complete delivery. A replay of an archived launch
// event still dedupes under its authored ID, while a true same-ID conflict
// is refused without overwriting the archived evidence.
func TestReviewerReReviewArchivesBothLaunchesAndDeliversReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	pr := repo(t)
	archive := t.TempDir()
	desk, host := open(t, pr, archive)
	issue, err := desk.Create(ctx, pr.Name, "reviewer re-review archive", "create feature.txt", "review-784")
	if err != nil {
		t.Fatal(err)
	}

	baseHandler := desk.Handler("secret", "admin", "test", http.NotFoundHandler())
	var mu sync.Mutex
	var events []review784PostedEvent
	var results []review784ResultPost
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/exec/event":
			b, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				http.Error(w, "read event body", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
			rec := httptest.NewRecorder()
			baseHandler.ServeHTTP(rec, r)
			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			var ev p.Event
			if json.Unmarshal(b, &ev) == nil {
				mu.Lock()
				events = append(events, review784PostedEvent{body: append([]byte(nil), b...), event: ev, status: rec.Code})
				mu.Unlock()
			}
		case r.Method == http.MethodPost &&
			(r.URL.Path == "/api/v1/exec/result" || r.URL.Path == "/api/v1/exec/"+p.ExecBundlePath):
			// Since #756 a ready result travels as the multipart `result`
			// field of POST /api/v1/exec/git/bundle; capture both routes.
			b, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				http.Error(w, "read result body", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
			rec := httptest.NewRecorder()
			baseHandler.ServeHTTP(rec, r)
			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			var res p.Result
			if r.URL.Path == "/api/v1/exec/result" {
				if json.Unmarshal(b, &res) != nil {
					return
				}
			} else if parsed, ok := review784BundleResult(b, r.Header.Get("Content-Type")); !ok {
				return
			} else {
				res = parsed
			}
			mu.Lock()
			results = append(results, review784ResultPost{body: append([]byte(nil), b...), result: res, status: rec.Code})
			mu.Unlock()
		default:
			baseHandler.ServeHTTP(w, r)
		}
	})
	httpd := httptest.NewServer(proxy)
	defer httpd.Close()

	bin := t.TempDir()
	lead := fake(t, bin, "lead", `cat >/dev/null
call() { curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "$1" "$CLICKVIBE_MCP" >/dev/null || exit 23; }
step=$(cat "$TMPDIR/lead-step" 2>/dev/null || echo 0)
case "$step" in
0)
  echo 1 > "$TMPDIR/lead-step"
  call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"create the feature"}],"spec":"create feature.txt"}}}'
  ;;
1)
  echo 2 > "$TMPDIR/lead-step"
  call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"first review"}}}'
  ;;
2)
  echo 3 > "$TMPDIR/lead-step"
  call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"fix the feature"}]}}}'
  ;;
3)
  echo 4 > "$TMPDIR/lead-step"
  call '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"cv_review","arguments":{"summary":"second review"}}}'
  ;;
*)
  call '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"cv_needs_input","arguments":{"summary":"unexpected lead turn"}}}'
  ;;
esac
echo 'lead turn complete'
`)
	worker := fake(t, bin, "worker", `input=$(cat)
case "$input" in
*'fix the feature'*) printf 'version two\n' > feature.txt ;;
*) printf 'version one\n' > feature.txt ;;
esac
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"feature updated"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 'worker turn complete'
`)
	reviewer := fake(t, bin, "reviewer", `cat >/dev/null
turn=$(cat "$TMPDIR/reviewer-turn" 2>/dev/null || echo 0)
turn=$((turn+1))
echo "$turn" > "$TMPDIR/reviewer-turn"
if [ "$turn" = 1 ]; then
  echo 'REVIEWER-ROUND-1-RAW'
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_changes","arguments":{"summary":"first review needs rework"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 'REVIEWER-FINAL-1'
else
  echo 'REVIEWER-ROUND-2-RAW'
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"approved after rework"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  echo 'REVIEWER-FINAL-2'
fi
`)
	runtime := t.TempDir()
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	cfg := node.Config{Server: httpd.URL, Runtime: runtime, Capacity: 1, PollSeconds: 1, Models: models}
	capture := &reviewJobCapture{}
	if err := node.Serve(ctx, cfg, "secret", "", true, capture.run); err != nil {
		logs, _ := desk.Logs(ctx, pr.Name, issue.ID)
		dump, _ := json.Marshal(logs)
		if len(dump) > 3000 {
			dump = dump[len(dump)-3000:]
		}
		t.Fatalf("node.Serve: %v\nlogs: %s", err, dump)
	}
	if capture.count() != 1 {
		t.Fatalf("runner claimed %d jobs, want 1", capture.count())
	}
	claim := capture.last(t).Claim

	// Every archived event was accepted by the Server, the ready result
	// reached it and completed delivery, and no pending event or journal
	// spool stayed behind in the Runner's claim directory.
	mu.Lock()
	posted := append([]review784PostedEvent(nil), events...)
	resultPosts := append([]review784ResultPost(nil), results...)
	mu.Unlock()
	if len(resultPosts) != 1 || resultPosts[0].status != http.StatusOK || resultPosts[0].result.Status != "ready" {
		t.Fatalf("ready result was not accepted exactly once: %+v", resultPosts)
	}
	for _, pe := range posted {
		if pe.status != http.StatusOK {
			t.Fatalf("archive refused event %s (%s): HTTP %d", pe.event.ID, pe.event.Kind, pe.status)
		}
	}
	if pending, err := filepath.Glob(filepath.Join(runtime, claim, "pending-*")); err != nil || len(pending) != 0 {
		t.Fatalf("the Runner left pending events behind after a successful review: %v %v", pending, err)
	}
	if entries, err := os.ReadDir(filepath.Join(runtime, claim, p.JournalRoot)); err == nil && len(entries) != 0 {
		t.Fatalf("the Runner left unarchived launch spools behind: %v", entries)
	}
	if closed, err := host.Get(ctx, issue.ID); err != nil || !closed.Closed {
		t.Fatalf("ready delivery did not complete and close the issue: %+v %v", closed, err)
	}
	if got := git(t, pr.Path, "show", "main:feature.txt"); got != "version two" {
		t.Fatalf("main must hold the reworked candidate: %q", got)
	}

	// Both reviewer launches are recorded in the Server's archive under
	// distinct identities, with their own original content readable.
	logs, err := desk.Logs(ctx, pr.Name, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	summaries := map[int]struct {
		eventID string
		js      p.JournalSummary
	}{}
	var nodeFinish *p.Event
	for i := range logs {
		e := logs[i]
		if e.Kind == "decision" && e.Agent == "runner" && e.Role == "runner" {
			var res p.Result
			if json.Unmarshal([]byte(e.Text), &res) == nil && res.Status == "ready" {
				copy := e
				nodeFinish = &copy
			}
		}
		if e.Kind != p.JournalKind {
			continue
		}
		var js p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &js) != nil || js.Member != "review" || js.Kind != "" || js.Attempt != 1 {
			continue
		}
		if prev, dup := summaries[js.Launch]; dup {
			t.Fatalf("two reviewer summaries archived for launch %d: %+v vs %+v", js.Launch, prev.js, js)
		}
		summaries[js.Launch] = struct {
			eventID string
			js      p.JournalSummary
		}{e.ID, js}
	}
	if nodeFinish == nil {
		t.Fatal("the archived node.finish event with a ready result is missing")
	}
	if len(summaries) != 2 {
		t.Fatalf("two reviewer launches must be archived separately, got %d: %+v", len(summaries), summaries)
	}
	if summaries[1].eventID == summaries[2].eventID {
		t.Fatalf("reviewer launch summaries share the same archived ID %s", summaries[1].eventID)
	}
	if summaries[1].js.Instance == "" || summaries[1].js.Instance != summaries[2].js.Instance {
		t.Fatalf("both launches must belong to the same run instance: %q vs %q", summaries[1].js.Instance, summaries[2].js.Instance)
	}
	if summaries[1].js.Session != p.RunSession(claim) || summaries[1].js.Session != summaries[2].js.Session {
		t.Fatalf("both launches must carry this claim's session: %q %q want %q",
			summaries[1].js.Session, summaries[2].js.Session, p.RunSession(claim))
	}
	stdoutDigests := map[int]string{}
	for launch, marker := range map[int]string{1: "REVIEWER-ROUND-1-RAW", 2: "REVIEWER-ROUND-2-RAW"} {
		js := summaries[launch].js
		if js.Launch != launch || js.Outcome != "ok" {
			t.Fatalf("launch %d summary wrong: %+v", launch, js)
		}
		for _, entry := range js.Files {
			if entry.Rel != "bodies/stdout.raw" {
				continue
			}
			stdoutDigests[launch] = entry.Digest
			got := review784Download(t, httpd.URL, pr.Name, issue.ID, entry.Digest)
			other := "REVIEWER-ROUND-1-RAW"
			if launch == 1 {
				other = "REVIEWER-ROUND-2-RAW"
			}
			if !strings.Contains(string(got), marker) || strings.Contains(string(got), other) {
				t.Fatalf("launch %d archived stdout = %q, want only %q", launch, got, marker)
			}
		}
		if stdoutDigests[launch] == "" {
			t.Fatalf("launch %d summary names no stdout original: %+v", launch, js)
		}
	}
	if stdoutDigests[1] == stdoutDigests[2] {
		t.Fatalf("both reviewer launches archived the same stdout digest %q", stdoutDigests[1])
	}

	// The authored launch events captured from the Runner: find the first
	// launch's summary and its stdout original for replay and conflict tests.
	mu.Lock()
	posted = append([]review784PostedEvent(nil), events...)
	mu.Unlock()
	var summaryPost, originalPost *review784PostedEvent
	originalID := ""
	for i := range posted {
		pe := posted[i]
		if pe.event.Kind == p.JournalKind {
			var js p.JournalSummary
			if json.Unmarshal([]byte(pe.event.Text), &js) == nil && js.Member == "review" && js.Kind == "" && js.Attempt == 1 && js.Launch == 1 {
				copy := pe
				summaryPost = &copy
				for _, entry := range js.Files {
					if entry.Rel == "bodies/stdout.raw" {
						originalID = entry.Digest
					}
				}
			}
		}
	}
	if summaryPost == nil {
		t.Fatal("no authored launch-1 summary event was posted")
	}
	for i := range posted {
		pe := posted[i]
		if pe.event.Kind == p.OriginalKind && originalID != "" &&
			pe.event.To == originalID && pe.event.Text == p.OriginalRel(originalID) && pe.event.Agent == "review" {
			copy := pe
			originalPost = &copy
			break
		}
	}
	if originalPost == nil {
		t.Fatal("no authored launch-1 stdout original event was posted")
	}

	before, err := desk.Logs(ctx, pr.Name, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		pe       review784PostedEvent
		conflict func(p.Event) p.Event
	}{
		{
			name: "journal summary",
			pe:   *summaryPost,
			conflict: func(e p.Event) p.Event {
				e.Text += " rewritten in conflict"
				return e
			},
		},
		{
			name: "stdout original",
			pe:   *originalPost,
			conflict: func(e p.Event) p.Event {
				e.To = strings.Repeat("b", 64)
				e.Text = p.OriginalRel(e.To)
				return e
			},
		},
	} {
		t.Run("replay dedup "+tc.name, func(t *testing.T) {
			status, body := review784PostEvent(t, httpd.URL, claim, tc.pe.body)
			if status != http.StatusOK {
				t.Fatalf("identical replay refused: HTTP %d %s", status, body)
			}
			after, err := desk.Logs(ctx, pr.Name, issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != len(before) {
				t.Fatalf("replay added archive records: %d -> %d", len(before), len(after))
			}
		})
		t.Run("true conflict "+tc.name, func(t *testing.T) {
			b, err := json.Marshal(tc.conflict(tc.pe.event))
			if err != nil {
				t.Fatal(err)
			}
			status, body := review784PostEvent(t, httpd.URL, claim, b)
			if status != http.StatusUnprocessableEntity || !strings.Contains(body, "event ID conflict") {
				t.Fatalf("same-ID different-content event was not refused as conflict: HTTP %d %q", status, body)
			}
			after, err := desk.Logs(ctx, pr.Name, issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(after) != len(before) {
				t.Fatalf("conflicting event changed the archive: %d -> %d", len(before), len(after))
			}
		})
	}
	// The true conflicts never overwrote the original archived evidence.
	got := review784Download(t, httpd.URL, pr.Name, issue.ID, stdoutDigests[1])
	if !strings.Contains(string(got), "REVIEWER-ROUND-1-RAW") {
		t.Fatalf("launch-1 archived stdout changed after conflict: %q", got)
	}
}

// review784BundleResult decodes the `result` multipart field that carries
// the delivery result on the #756 Git bundle route.
func review784BundleResult(body []byte, contentType string) (p.Result, bool) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil || params["boundary"] == "" {
		return p.Result{}, false
	}
	form, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).ReadForm(8 << 20)
	if err != nil {
		return p.Result{}, false
	}
	defer form.RemoveAll()
	v, ok := form.Value["result"]
	if !ok || len(v) != 1 {
		return p.Result{}, false
	}
	var res p.Result
	if json.Unmarshal([]byte(v[0]), &res) != nil {
		return p.Result{}, false
	}
	return res, true
}

func review784PostEvent(t *testing.T, baseURL, claim string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/v1/exec/event", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("X-ClickVibe-Claim", claim)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func review784Download(t *testing.T, baseURL, project, issue, digest string) []byte {
	t.Helper()
	q := url.Values{"project": {project}, "issue": {issue}, "digest": {digest}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/logs/artifact?"+q.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("admin", "test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download original %s: HTTP %d %s", digest, resp.StatusCode, b)
	}
	return b
}
