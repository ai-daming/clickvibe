package connector

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testAppSecret = "s3cret-app"
	testToken     = "tok123"
)

func newPatchTestClient(t *testing.T, h http.Handler) *fsClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return newFSClient(FeishuConfig{BaseURL: srv.URL, AppID: "app", AppSecret: testAppSecret})
}

func cachePatchToken(c *fsClient) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = testToken
	c.tokenExp = time.Now().Add(time.Hour)
}

func TestPatchCardSuccess(t *testing.T) {
	card := map[string]any{"schema": "2.0", "config": map[string]bool{"update_multi": true},
		"body": map[string]any{"elements": []any{map[string]string{"tag": "markdown", "content": "已更新 ✓"}}}}
	want, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var tokReq, patchReq atomic.Int32
	c := newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fsTokenPath {
			tokReq.Add(1)
			fmt.Fprintf(w, `{"code":0,"msg":"ok","tenant_access_token":%q,"expire":7200}`, testToken)
			return
		}
		patchReq.Add(1)
		if r.Method != http.MethodPatch || r.URL.Path != "/open-apis/im/v1/messages/om_card" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken || r.Header.Get("Content-Type") != "application/json" {
			t.Error("incorrect credentials or content type")
		}
		var m map[string]string
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil || len(m) != 1 || m["content"] != string(want) {
			t.Errorf("unexpected card envelope %v (%v)", m, err)
		}
		fmt.Fprintf(w, `{"code":0,"msg":"ok"}`)
	}))
	for range 2 {
		if err := c.patchCard(t.Context(), "om_card", card); err != nil {
			t.Fatal(err)
		}
	}
	if tokReq.Load() != 1 || patchReq.Load() != 2 {
		t.Errorf("got %d token calls, %d patches", tokReq.Load(), patchReq.Load())
	}
}

func TestPatchCardInvalid(t *testing.T) {
	c := newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request to %s", r.URL.Path)
	}))
	card := map[string]any{"schema": "2.0", "data": "卡片"}
	bad := func() {}
	cases := []struct {
		id   string
		card any
	}{
		{"", card}, {".", card}, {"..", card}, {"om/1", card}, {"om#x", card},
		{"om?y", card}, {"om%2F", card}, {"om x", card}, {"om\nx", card},
		{strings.Repeat("a", 129), card}, {"om_ok", bad},
	}
	for _, tc := range cases {
		err := c.patchCard(t.Context(), tc.id, tc.card)
		if err == nil {
			t.Errorf("id %q: want error, got nil", tc.id)
			continue
		}
		if !strings.Contains(err.Error(), "feishu card patch") {
			t.Errorf("id %q: error %q missing phase", tc.id, err.Error())
		}
	}
}

func TestPatchCardFailure(t *testing.T) {
	card := map[string]any{"schema": "2.0"}
	long := strings.Repeat("长", 500)
	leak, _ := json.Marshal(testAppSecret + " " + testToken + "\n" + long)
	cases := []struct {
		name       string
		status     int
		body       string
		cacheToken bool
		netFail    bool
		wantPhase  string
		want       string
	}{
		{"http503", 503, "boom", true, false, "feishu card patch", "http 503"},
		{"redirect302", http.StatusFound, "", true, false, "feishu card patch", "http 302"},
		{"bizError", 200, `{"code":230001,"msg":` + string(leak) + `}`, true, false, "feishu card patch", "服务返回错误 230001"},
		{"noCode", 200, `{}`, true, false, "feishu card patch", "服务返回错误"},
		{"badJSON", 200, `not-json{`, true, false, "feishu card patch", "JSON"},
		{"netFail", 0, "", true, true, "feishu card patch", ""},
		{"tokenFail", 200, `{"code":500,"msg":` + string(leak) + `}`, false, false, "feishu token", "服务返回错误 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqs atomic.Int32
			c := newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqs.Add(1)
				if tc.netFail {
					panic(http.ErrAbortHandler)
				}
				if tc.status == http.StatusFound {
					w.Header().Set("Location", "/next")
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			if tc.cacheToken {
				cachePatchToken(c)
			}
			err := c.patchCard(t.Context(), "om_card", card)
			if err == nil {
				t.Fatalf("want error, got nil")
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantPhase) || !strings.Contains(msg, tc.want) {
				t.Errorf("missing phase or cause in %q", msg)
			}
			if strings.ContainsAny(msg, "\n\r") || strings.Contains(msg, testAppSecret) || strings.Contains(msg, testToken) || strings.Contains(msg, long) || len([]rune(msg)) > maxCauseRunes+60 {
				t.Error("unbounded or unredacted provider failure")
			}
			if got := reqs.Load(); got != 1 {
				t.Errorf("requests = %d, want 1", got)
			}
		})
	}
}
