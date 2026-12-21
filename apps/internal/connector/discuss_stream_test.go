package connector

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

func streamServer(t *testing.T, body string, ct string, status int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
}

func TestDiscussStreamForwardsEventsThenResult(t *testing.T) {
	lines := strings.Join([]string{
		`{"event":{"seq":1,"phase":"读取文件","summary":"读取文件：internal/service.go"}}`,
		`{"event":{"seq":2,"phase":"整理需求","summary":"整理草稿：修复登录超时"}}`,
		`{"result":{"question":"范围已经清楚"}}`,
		`{"event":{"seq":3,"phase":"迟到事件","summary":"不得出现"}}`,
		`not-json`,
	}, "\n")
	srv := streamServer(t, lines, "application/x-ndjson", 200)
	defer srv.Close()
	var got []dialog.Event
	cfg := Config{Intake: Endpoint{URL: srv.URL}, Token: "t"}
	res, err := cfg.discussStream(t.Context(), dialog.Request{}, func(ev dialog.Event) { got = append(got, ev) })
	if err != nil {
		t.Fatalf("discussStream: %v", err)
	}
	if res.Question != "范围已经清楚" || len(got) != 2 || got[0].Phase != dialog.PhaseReadFile || got[1].Seq != 2 {
		t.Fatalf("res=%+v events=%+v", res, got)
	}
}

func TestDiscussStreamPlainJSONStillWorks(t *testing.T) {
	srv := streamServer(t, `{"question":"好的"}`, "application/json", 200)
	defer srv.Close()
	var got []dialog.Event
	cfg := Config{Intake: Endpoint{URL: srv.URL}, Token: "t"}
	res, err := cfg.discussStream(t.Context(), dialog.Request{}, func(ev dialog.Event) { got = append(got, ev) })
	if err != nil || res.Question != "好的" || len(got) != 0 {
		t.Fatalf("res=%+v err=%v events=%+v", res, err, got)
	}
	// And the legacy entry point is unchanged.
	res, err = cfg.discuss(t.Context(), dialog.Request{})
	if err != nil || res.Question != "好的" {
		t.Fatalf("discuss: %+v %v", res, err)
	}
}

func TestDiscussStreamFailurePaths(t *testing.T) {
	for _, tc := range []struct{ name, body, ct string }{
		{"cut-before-terminal", `{"event":{"seq":1,"phase":"查看文件","summary":"列出项目文件"}}`, "application/x-ndjson"},
		{"error-frame", `{"error":"失败：model"}`, "application/x-ndjson"},
		{"malformed-frame", `{"event":{"seq":1},"result":{}}`, "application/x-ndjson"},
		{"not-json", `junk`, "application/x-ndjson"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamServer(t, tc.body, tc.ct, 200)
			defer srv.Close()
			cfg := Config{Intake: Endpoint{URL: srv.URL}, Token: "t"}
			var got []dialog.Event
			_, err := cfg.discussStream(context.Background(), dialog.Request{}, func(ev dialog.Event) { got = append(got, ev) })
			if err == nil || err != unavailable {
				t.Fatalf("expected unavailable, got %v (events %+v)", err, got)
			}
		})
	}
	// Non-200 stays a plain failure in both modes.
	srv := streamServer(t, "boom", "application/json", 502)
	defer srv.Close()
	cfg := Config{Intake: Endpoint{URL: srv.URL}, Token: "t"}
	if _, err := cfg.discussStream(t.Context(), dialog.Request{}, nil); err != unavailable {
		t.Fatalf("got %v", err)
	}
}

func TestDiscussRequestCarriesClientRef(t *testing.T) {
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q dialog.Request
		_ = json.NewDecoder(r.Body).Decode(&q)
		seen = q.ClientRef
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	cfg := Config{Intake: Endpoint{URL: srv.URL}, Token: "t"}
	if _, err := cfg.discuss(t.Context(), dialog.Request{ClientRef: "round-42"}); err != nil || seen != "round-42" {
		t.Fatalf("client_ref=%q err=%v", seen, err)
	}
}
