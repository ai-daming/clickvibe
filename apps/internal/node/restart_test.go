package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestRestartCommentsReadRetriesEOF(t *testing.T) {
	var dispatched int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt64(&dispatched, 1) == 1 {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}
		io.WriteString(w, `[{"id":"c2"}]`)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "claim", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	out, err := c.Comments(ctx)
	if err != nil {
		t.Fatalf("comments: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("comments: %+v", out)
	}
}

// Advance retry timers with virtual time. The unsafe-write and EOF tests
// still use real connections to exercise ambiguous transport failures.
type restartTransport func(*http.Request) (*http.Response, error)

func (rt restartTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

func TestRestartGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewClient("http://test.invalid", "fake", "id", "")
		for _, op := range []string{"tick", "base", "comments", "feedback", "comment", "board", "event", "claim", "claim/queue", "claim/work", "result"} {
			calls := 0
			c.http.Transport = restartTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != `{"id":"x"}` || r.URL.Path != "/api/v1/exec/"+op ||
					r.Header.Get("Authorization") != "Bearer fake" || r.Header.Get("X-ClickVibe-Claim") != "id" {
					t.Fatalf("%s unexpected retry request: %v %q %v", op, r, body, err)
				}
				calls++
				w := httptest.NewRecorder()
				if calls == 1 {
					w.Header().Set("X-ClickVibe-Restart", "1")
					w.WriteHeader(http.StatusServiceUnavailable)
				} else {
					io.WriteString(w, "{}")
				}
				return w.Result(), nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			err := c.post(ctx, op, map[string]string{"id": "x"}, nil)
			cancel()
			if err != nil || calls != 2 {
				t.Fatalf("%s: calls=%d err=%v", op, calls, err)
			}
		}
	})
}

func TestRestartUnsafe(t *testing.T) {
	for _, op := range []string{"claim", "claim/queue", "claim/work", "comment", "result"} {
		t.Run(op, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.ReadAll(r.Body)
				calls.Add(1)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				conn.Close()
			}))
			transport := srv.Client().Transport
			c := NewClient(srv.URL, "fake", "id", t.TempDir())
			c.http.Transport = transport
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := c.post(ctx, op, map[string]string{"a": "b"}, nil); err == nil {
				t.Fatal("want error")
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d", calls.Load())
			}
		})
	}
}

func TestRestartTerminal(t *testing.T) {
	for _, code := range []int{401, 409, 422, 500, 503} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				body, _ := io.ReadAll(r.Body)
				if string(body) != "null" {
					t.Errorf("body = %q", body)
				}
				w.WriteHeader(code)
				w.Write([]byte("superfake\n"))
			}))
			defer srv.Close()
			c := NewClient(srv.URL, "fake", "id", t.TempDir())
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := c.post(ctx, "result", nil, nil)
			if err == nil {
				t.Fatal("want error")
			}
			if n.Load() != 1 {
				t.Fatalf("attempts = %d", n.Load())
			}
			if code == 409 && !errors.Is(err, ErrRevoked) {
				t.Fatalf("err = %v, want ErrRevoked", err)
			}
			if strings.Contains(err.Error(), "fake") {
				t.Errorf("err not redacted: %v", err)
			}
		})
	}
}

func TestRestartCancel(t *testing.T) {
	var n atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("X-ClickVibe-Restart", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		cancel()
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "fake", "id", t.TempDir())
	err := c.post(ctx, "result", nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if n.Load() != 1 {
		t.Fatalf("attempts = %d", n.Load())
	}
}

func TestRestartLog(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= 2 {
			w.Header().Set("X-ClickVibe-Restart", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "fake", "id", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := c.Log(ctx, p.Event{ID: "1", Kind: "test"}); err != nil {
		t.Fatalf("Log: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after Log = %d", hits.Load())
	}
	if err := c.flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("hits after flush = %d", hits.Load())
	}
}

func TestRestartDialRefusedThenSuccess(t *testing.T) {
	for _, op := range []string{"base", "result"} {
		t.Run(op, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `"done"`)
			}))
			defer srv.Close()
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.DisableKeepAlives = true
			var refused atomic.Int64
			realDial := tr.DialContext
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if refused.Add(1) == 1 {
					return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
				}
				return realDial(ctx, network, addr)
			}
			c := NewClient(srv.URL, "tok", "claim", t.TempDir())
			c.http.Transport = tr
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var out string
			if err := c.post(ctx, op, nil, &out); err != nil {
				t.Fatalf("%s: %v", op, err)
			}
			if out != "done" {
				t.Fatalf("out %q", out)
			}
			if refused.Load() != 2 {
				t.Fatalf("dial attempts %d", refused.Load())
			}
		})
	}
}

func TestRestartFinishDenial(t *testing.T) {
	var denials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev p.Event
		if r.URL.Path == "/api/v1/exec/result" {
			t.Error("unarchived result sent")
		}
		if r.URL.Path == "/api/v1/exec/event" {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &ev)
			if ev.Kind == "decision" {
				denials.Add(1)
				http.Error(w, "invalid receipt", http.StatusUnprocessableEntity)
				return
			}
		}
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c := Config{Server: srv.URL, Runtime: t.TempDir()}
	j := p.Job{Claim: "id", Project: p.Project{Name: "project", Path: t.TempDir()}, Issue: p.Issue{ID: "test"}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := Execute(ctx, c, "tok", j, func(ctx context.Context, j p.Job, m p.Models, dir string, s p.Sink, _ ...team.RunOption) (p.Result, error) {
		return p.Result{Status: "no_changes"}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "archive pending") || !strings.Contains(err.Error(), "invalid receipt") {
		t.Fatalf("err = %v, want archive pending / invalid receipt", err)
	}
	if n := denials.Load(); n != 2 {
		t.Fatalf("denials = %d, want 2", n)
	}
}

func TestLeadQuestionCompatibleWithOldServer(t *testing.T) {
	// A Runner may be upgraded first. The old Server rejects unknown JSON fields.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cm struct {
			RequestID      string `json:"request_id"`
			Role, Text, At string
		}
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err := d.Decode(&cm); err != nil || cm.Role != "lead" || cm.Text != "which one?" || r.URL.Path != "/api/v1/exec/comment" {
			http.Error(w, "rejected by old Server", 422)
			return
		}
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "claim", t.TempDir())
	if err := c.Comment(t.Context(), p.Comment{Role: "lead", Text: "which one?", RequestID: "ask", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionRequestDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewClient("http://test.invalid", "fake", "", "")
		for op, want := range map[string]time.Duration{
			"claim": 120 * time.Second, "claim/queue": 120 * time.Second, "claim/work": 120 * time.Second,
			"tick":      30 * time.Second,
			"heartbeat": 30 * time.Second, "result": 31 * time.Minute,
		} {
			c.http.Transport = restartTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) != want {
					t.Errorf("%s deadline in %v, want %v", op, time.Until(deadline), want)
				}
				return httptest.NewRecorder().Result(), nil
			})
			if err := c.doOnce(t.Context(), op, nil, nil, false); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// The Node client transports the Team's explicit question choices untouched
// in the Lead comment body, alongside the existing needs_input signal, and
// reads the option fields back for the Team. Ordinary comments still omit
// the optional fields entirely.
func TestCommentOptionsTransport(t *testing.T) {
	var posted []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/comment":
			posted, _ = io.ReadAll(r.Body)
			if r.URL.Query().Get("needs_input") != "1" {
				t.Errorf("needs_input query = %q, want 1", r.URL.RawQuery)
			}
			io.WriteString(w, `{}`)
		case "/api/v1/exec/comments":
			io.WriteString(w, `[{"id":"q1","request_id":"ask-1","role":"lead","text":"采用哪种？","options":["允许自动切换","暂不切换"],"question_id":"ask-1"}]`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "tok", "claim", t.TempDir())
	err := c.Comment(t.Context(), p.Comment{
		Role: "lead", RequestID: "ask-1", Text: "采用哪种？", NeedsInput: true,
		Options: []string{"允许自动切换", "暂不切换"},
	})
	if err != nil {
		t.Fatalf("Comment: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(posted, &body); err != nil {
		t.Fatalf("posted body %q: %v", posted, err)
	}
	var options []string
	if err := json.Unmarshal(body["options"], &options); err != nil {
		t.Fatalf("options field missing or invalid in %s: %v", posted, err)
	}
	if len(options) != 2 || options[0] != "允许自动切换" || options[1] != "暂不切换" {
		t.Fatalf("posted options = %#v", options)
	}
	out, err := c.Comments(t.Context())
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	if len(out) != 1 || len(out[0].Options) != 2 || out[0].Options[0] != "允许自动切换" || out[0].Options[1] != "暂不切换" || out[0].QuestionID != "ask-1" {
		t.Fatalf("read comments = %+v", out)
	}
}
