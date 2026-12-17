package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intake"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type boardDiscussion struct {
	intakeagent.Agent
	intake.IssueClient
	calls, creates atomic.Int32
	requests       chan intakeagent.Request
}

func (b *boardDiscussion) Intake(ctx context.Context, req intakeagent.Request) (intakeagent.Result, error) {
	b.calls.Add(1)
	select {
	case b.requests <- req:
	case <-ctx.Done():
		return intakeagent.Result{}, ctx.Err()
	}
	switch req.Turns[len(req.Turns)-1].Text {
	case "谁起的标签？":
		return intakeagent.Result{Reply: "Lead 派工时指定。示例 " + `{"name":"create_issue"}`}, nil
	case "改在哪里？":
		return intakeagent.Result{Reply: "boardDisplayName。"}, nil
	default:
		return intakeagent.Result{Intent: intakeagent.IntentSupplement, Reply: "那是稳定编号。", ScopeRestatement: "认证名字 → 任务标签 → 编号"}, nil
	}
}
func (b *boardDiscussion) CreateIntakeIssue(context.Context, config.Repo, string, string, ...string) (codehost.CreatedIssue, error) {
	b.creates.Add(1)
	return codehost.CreatedIssue{}, fmt.Errorf("no issue creation authorized")
}

// Exercise both HTTP callers, the persistent transcript, the actual work loop
// and role selection. Only the native inference and GitHub are replaced.
func TestBoardTopicThroughLeadHTTP(t *testing.T) {
	for _, channel := range []string{"web", "feishu"} {
		t.Run(channel, func(t *testing.T) {
			db := openStore(t, 100)
			now := time.Unix(1700000000, 0)
			service := intake.New(db, func(_ context.Context, name string) (config.Repo, error) {
				return config.Repo{Repo: name, BaseBranch: "dev", Enabled: true, Roles: config.Roles{Lead: config.Role{Backend: "pi", Model: "lead-model"}}}, nil
			})
			h := New(Options{Store: db, Token: "test-token", Intake: service, Now: func() time.Time { return now }})
			fake := &boardDiscussion{requests: make(chan intakeagent.Request, 8)}
			var cookie *http.Cookie
			var origin *intake.Origin
			var actor string
			headers := []string{"Authorization", "Bearer test-token"}
			if channel == "web" {
				cookie = authSessionCookie(t, authHTTP(h, "POST", "setup", authLoginBody, nil), false, now.Add(store.WebSessionTTL))
				headers = []string{"Sec-Fetch-Site", "same-origin", "Origin", "http://example.com", "Idempotency-Key", "web-topic"}
			} else {
				actor = "requester"
				origin = &intake.Origin{Connector: "feishu:bot", Conversation: "chat/root", Requester: actor}
			}
			call := func(method, path string, v any) intake.Session {
				t.Helper()
				var body string
				if v != nil {
					data, err := json.Marshal(v)
					if err != nil {
						t.Fatal(err)
					}
					body = string(data)
				}
				res := authHTTP(h, method, path, body, cookie, headers...)
				var x intake.Session
				if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &x) != nil {
					t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
				}
				return x
			}
			ctx, cancel := context.WithCancel(t.Context())
			stopped := make(chan struct{})
			defer func() { cancel(); <-stopped }()
			go func() {
				defer close(stopped)
				service.Run(ctx, intake.WorkerOptions{GitHub: fake, ResolveLead: func(repo config.Repo) (intakeagent.Agent, string, string, string, error) {
					lead := repo.Roles.Lead
					return fake, lead.Backend, lead.Provider, lead.Model, nil
				}})
			}()
			const api = "/api/v1/intakes"
			var path string
			for i, prompt := range []string{"留言板上 worker:W-ML6USJN5GDU73KJV 这样的根本不是名字啊", "谁起的标签？", "改在哪里？"} {
				in := intake.Input{ID: fmt.Sprintf("m%d", i), Kind: "message", Actor: actor, Text: prompt}
				if i == 0 {
					start := call("POST", api, intake.Create{Repo: "acme/app", Origin: origin, Input: in})
					path = api + "/" + start.ID
				} else {
					call("POST", path+"/inputs", in)
					call("POST", path+"/inputs", in)
				}
				deadline := time.Now().Add(6 * time.Second)
				var s intake.Session
				for {
					s = call("GET", path, nil)
					if len(s.Messages) >= (i+1)*2 || s.Error != "" || time.Now().After(deadline) {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if len(s.Messages) != (i+1)*2 || s.Error != "" || s.IssueKey != "" || s.Status != "awaiting_confirmation" {
					t.Fatalf("turn %d status=%q messages=%d issue=%s err=%s", i, s.Status, len(s.Messages), s.IssueKey, s.Error)
				}
				if i == 1 && !strings.Contains(s.Messages[3].Text, "create_issue") {
					t.Fatalf("lost example in %q", s.Messages[3].Text)
				}
				select {
				case req := <-fake.requests:
					if req.ConversationID != s.ID || req.Repo != "acme/app" || req.Turns[len(req.Turns)-1].Text != prompt {
						t.Fatalf("turn %d lost topic or message", i)
					}
				default:
					t.Fatal("Lead not called")
				}
			}
			_, n, err := db.Tasks(t.Context(), store.Filter{})
			if err != nil || n != 0 || fake.calls.Load() != 3 || fake.creates.Load() != 0 {
				t.Fatalf("calls=%d creates=%d tasks=%d err=%v", fake.calls.Load(), fake.creates.Load(), n, err)
			}
		})
	}
}
