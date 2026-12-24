package connector

// The Feishu Reactions client call: the official POST
// /open-apis/im/v1/messages/{message_id}/reactions with a bounded
// envelope, and failures that render as bounded single-line phase errors
// without echoing credentials or raw provider bodies.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReactSuccess(t *testing.T) {
	t.Parallel()
	var tokReq, reactReq atomic.Int32
	c := newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fsTokenPath {
			tokReq.Add(1)
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, testToken)
			return
		}
		reactReq.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/open-apis/im/v1/messages/om_root/reactions" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken || r.Header.Get("Content-Type") != "application/json" {
			t.Error("incorrect credentials or content type")
		}
		var m struct {
			ReactionType struct {
				EmojiType string `json:"emoji_type"`
			} `json:"reaction_type"`
		}
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil || m.ReactionType.EmojiType != "DONE" {
			t.Errorf("unexpected reaction envelope %+v (%v)", m, err)
		}
		fmt.Fprintf(w, `{"code":0,"data":{"reaction":{"operator_type":"app","operator_id":"app"}}}`)
	}))
	for range 2 {
		if err := c.react(t.Context(), "feishu 完成 reaction", "om_root", "DONE"); err != nil {
			t.Fatal(err)
		}
	}
	if tokReq.Load() != 1 || reactReq.Load() != 2 {
		t.Errorf("got %d token calls, %d reactions", tokReq.Load(), reactReq.Load())
	}
}

func TestReactFailures(t *testing.T) {
	t.Parallel()
	leak, _ := json.Marshal(testAppSecret + " " + testToken)
	cases := []struct {
		name      string
		status    int
		body      string
		cacheTok  bool
		netFail   bool
		wantPhase string
		want      string
	}{
		{"http503", 503, "boom", true, false, "feishu 完成 reaction", "http 503"},
		{"http400", http.StatusBadRequest, "bad", true, false, "feishu 完成 reaction", "http 400"},
		{"bizError", 200, `{"code":230001,"msg":` + string(leak) + `}`, true, false, "feishu 完成 reaction", "服务返回错误 230001"},
		{"noCode", 200, `{}`, true, false, "feishu 完成 reaction", "服务返回错误"},
		{"badJSON", 200, `not-json{`, true, false, "feishu 完成 reaction", "JSON"},
		{"netFail", 0, "", true, true, "feishu 完成 reaction", ""},
		{"tokenFail", 200, `{"code":500,"msg":` + string(leak) + `}`, false, false, "feishu token", "服务返回错误 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reqs atomic.Int32
			c := newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == fsTokenPath && !tc.cacheTok {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"code":500,"msg":%s}`, string(leak))
					return
				}
				if r.URL.Path == fsTokenPath {
					fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, testToken)
					return
				}
				reqs.Add(1)
				if tc.netFail {
					// An unreachable provider: close without answering.
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, _ := hj.Hijack(); conn != nil {
							conn.Close()
						}
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			err := c.react(t.Context(), "feishu 完成 reaction", "om_root", "DONE")
			if err == nil {
				t.Fatal("want error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantPhase) {
				t.Fatalf("error %q missing phase %q", err.Error(), tc.wantPhase)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q missing cause %q", err.Error(), tc.want)
			}
			if strings.Contains(err.Error(), testAppSecret) || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "boom") {
				t.Fatalf("the error line must stay redacted: %q", err.Error())
			}
			// The explicit refusals (HTTP 4xx, a non-zero Feishu code) and the
			// token-phase failure prove the request never dispatched, so they
			// stay definite; 5xx, an uninterpretable body and a dropped
			// connection could hide a processed request and remain unknown.
			definite := tc.name == "http400" || tc.name == "bizError" || tc.name == "tokenFail"
			if !definite && !fsOutcomeUnknown(err) {
				t.Fatalf("a delivered-or-not reaction failure must count as outcome-unknown: %q", err.Error())
			}
			if definite && fsOutcomeUnknown(err) {
				t.Fatalf("an explicitly refused reaction must stay a definite non-send: %q", err.Error())
			}
			if tc.name == "bizError" && reqs.Load() != 1 {
				t.Fatalf("exactly one reaction attempt: %d", reqs.Load())
			}
		})
	}
}

// A malformed message id never reaches the network.
func TestReactInvalidMessageID(t *testing.T) {
	t.Parallel()
	c := newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fsTokenPath {
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, testToken)
			return
		}
		t.Errorf("unexpected HTTP request to %s", r.URL.Path)
	}))
	for _, id := range []string{"", ".", "..", "om/1", "om#x", "om?y", "om%2F", "om x", strings.Repeat("a", 129)} {
		if err := c.react(t.Context(), "feishu 完成 reaction", id, "DONE"); err == nil {
			t.Errorf("id %q: want error, got nil", id)
		}
	}
}
