package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const repoConfigToken = "opaque-daemon-fixture"

func useRepoConfigFixture(t *testing.T, e *promotionEnv, timeout time.Duration, handler http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repos/1b-coach/mr-1b/config" ||
			r.Header.Get("Authorization") != "Bearer "+repoConfigToken {
			t.Errorf("unexpected repo config request %s %s (check bearer header)", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	hc := server.Client()
	hc.Timeout = timeout
	client := daemonclient.New("owning-node", server.URL, repoConfigToken, hc)
	e.svc.opts.DefaultBranch = func(ctx context.Context, repo string) (string, error) {
		result, err := client.RepoConfig(ctx, repo)
		return result.Config.BaseBranch, err
	}
	return &attempts
}

func writeRepoConfig(w http.ResponseWriter, branch string) {
	fmt.Fprintf(w, `{"repo":"1b-coach/mr-1b","etag":"current","config":{"base_branch":%q}}`, branch)
}

func TestIntakeRepoConfigFailure(t *testing.T) {
	for _, tc := range []struct {
		name, cause string
		status      int
		body        string
		attempts    int32
	}{
		{"not found", "404", 404, "", 1},
		{"unavailable", "503", 503, "", 3},
		{"server error", "500", 500, "", 3},
		{"timeout", "deadline exceeded", 0, "", 3},
		{"legacy shorthand", "invalid branch name", 200, `{"config":{"base_branch":"@"}}`, 1},
		{"invalid branch", "invalid branch name", 200, `{"config":{"base_branch":"bad..opaque-daemon-fixture"}}`, 1},
		{"missing branch", "base_branch", 200, `{"config":{}}`, 1},
		{"malformed config", "decode response", 200, `{"config":{"base_branch":42}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			attempts := useRepoConfigFixture(t, e, 100*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 0 {
					<-r.Context().Done()
					return
				}
				w.WriteHeader(tc.status)
				if tc.status >= 400 {
					fmt.Fprintf(w, `{"error":{"code":"fixture","message":%q}}`,
						"repo config failure\n"+repoConfigToken+" password=another-secret "+strings.Repeat("x", 1000))
				} else {
					fmt.Fprint(w, tc.body)
				}
			})
			submitBranchTestTurn(t, e, "m1", "请新建 issue：修复登录跳转", attRequester, "text")
			if attempts.Load() != 0 {
				t.Fatal("inbound admission queried Daemon")
			}
			e.svc.processIntake(t.Context(), e.intake)
			item, err := e.db.OutboxItem(t.Context(), "notice:intake:"+e.intake.ID+":reply:m1")
			if err != nil {
				t.Fatal(err)
			}
			var payload store.OutboundPayload
			if err := json.Unmarshal(item.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			cause, prefix := strings.CutPrefix(payload.Text, "读取仓库默认分支失败（")
			cause, suffix := strings.CutSuffix(cause, "）。请联系管理员检查 Daemon 仓库配置，恢复后在当前话题继续提交需求。")
			if !prefix || !suffix || !strings.Contains(cause, tc.cause) || strings.ContainsAny(cause, "\r\n") ||
				utf8.RuneCountInString(cause) > 241 || strings.Contains(cause, repoConfigToken) ||
				strings.Contains(cause, "another-secret") || (tc.status >= 400 && !strings.Contains(cause, "[REDACTED]")) {
				t.Fatalf("unexpected recovery notice %q", payload.Text)
			}
			if attempts.Load() != tc.attempts || e.ag.callCount() != 0 || e.gh.attempts != 0 {
				t.Fatalf("GET attempts=%d, agent calls=%d, create attempts=%d", attempts.Load(), e.ag.callCount(), e.gh.attempts)
			}
		})
	}
}

func TestIntakeDaemonRepoConfigReadFailures(t *testing.T) {
	cases := []struct {
		code, reason string
		attempts     int32
	}{
		{"invalid_saved_repo_override", "saved repository override is invalid", 1},
		{"repo_config_storage_unavailable", "repository configuration storage is unavailable", 3},
	}
	var captured []string
	if path := os.Getenv("CLICKVIBE_TEST_REPO_CONFIG_RESPONSES"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		captured = strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(captured) != len(cases) {
			t.Fatalf("captured %d responses, want %d", len(captured), len(cases))
		}
	}
	for i, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			status := http.StatusInternalServerError
			body := fmt.Sprintf("{\"error\":{\"code\":%q,\"message\":%q}}\n", tc.code, tc.reason)
			if captured != nil {
				want := fmt.Sprintf("%d %q", status, body)
				if captured[i] != want {
					t.Fatalf("Daemon response = %s, want %s", captured[i], want)
				}
				code, quotedBody, _ := strings.Cut(captured[i], " ")
				status, _ = strconv.Atoi(code)
				body, _ = strconv.Unquote(quotedBody)
			}
			e := newPromotionEnv(t)
			e.svc.opts.Debounce = 0
			dir := t.TempDir()
			gitCalls := filepath.Join(dir, "git-calls")
			t.Setenv("CLICKVIBE_TEST_GIT_CALLS", gitCalls)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho git >> \"$CLICKVIBE_TEST_GIT_CALLS\"\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			attempts := useRepoConfigFixture(t, e, 0, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				fmt.Fprint(w, body)
			})
			submitBranchTestTurn(t, e, "m1", "请新建 issue：修复登录跳转", attRequester, "text")
			e.svc.processIntake(t.Context(), e.intake)
			item, err := e.db.OutboxItem(t.Context(), "notice:intake:"+e.intake.ID+":reply:m1")
			if err != nil {
				t.Fatal(err)
			}
			var payload store.OutboundPayload
			if err := json.Unmarshal(item.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("读取仓库默认分支失败（daemonclient: daemon status %d (%s): %s）。请联系管理员检查 Daemon 仓库配置，恢复后在当前话题继续提交需求。", status, tc.code, tc.reason)
			if payload.Text != want {
				t.Fatalf("recovery notice = %q, want %q", payload.Text, want)
			}
			if _, err := os.Stat(gitCalls); !os.IsNotExist(err) {
				t.Fatalf("Git ran or its call log was inaccessible: %v", err)
			}
			if attempts.Load() != tc.attempts || e.ag.callCount() != 0 || e.gh.attempts != 0 {
				t.Fatalf("GET attempts=%d, agent calls=%d, create attempts=%d", attempts.Load(), e.ag.callCount(), e.gh.attempts)
			}
		})
	}
}

func TestIntakeRepoConfigRuntimeDefault(t *testing.T) {
	e := newPromotionEnv(t)
	e.svc.opts.Debounce = 0
	var reads atomic.Int32
	attempts := useRepoConfigFixture(t, e, 0, func(w http.ResponseWriter, _ *http.Request) {
		switch reads.Add(1) {
		case 1:
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		case 2:
			writeRepoConfig(w, "v2")
		default:
			writeRepoConfig(w, "release/next")
		}
	})
	origin := initOrigin(t)
	pushBranchContent(t, origin, "release/next", "runtime override", true)
	dir := t.TempDir()
	agent := NewPiAgent(PiOptions{WorkCacheDir: t.TempDir()})
	agent.githubRepo = func(string) string { return origin }
	agent.bin = filepath.Join(dir, "fakepi")
	e.svc.opts.Agent = agent
	writeAgent := func(res Result, checkoutContent string) {
		t.Helper()
		body, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		fakePi(t, dir, fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, body))
		script := fmt.Sprintf("#!/bin/sh\n[ \"$(cat README.md)\" = %q ] || exit 1\nexec cat %q\n", checkoutContent, filepath.Join(dir, "stdout.bin"))
		if err := os.WriteFile(agent.bin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeAgent(branchTestScope(), "hello")
	submitBranchTestTurn(t, e, "m1", "修复登录跳转", attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	deliverBranchTestScope(t, e, "m1", "")
	if attempts.Load() != 2 || e.gh.attempts != 0 {
		t.Fatalf("discussion GET attempts=%d, create attempts=%d", attempts.Load(), e.gh.attempts)
	}
	writeAgent(completeResult("m2"), "runtime override")
	submitBranchTestTurn(t, e, "m2", confirmIssueText, attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	if attempts.Load() != 3 || e.gh.attempts != 1 || e.gh.createCount() != 1 ||
		strings.Contains(e.gh.created[0].Body, "Base Branch:") {
		t.Fatalf("summary GET attempts=%d, create attempts=%d, issues=%+v", attempts.Load(), e.gh.attempts, e.gh.created)
	}
}

func TestIntakeRepoConfigSkippedForConversation(t *testing.T) {
	e := newPromotionEnv(t)
	e.svc.opts.Debounce = 0
	e.ag.results = []Result{{Intent: IntentHold}}
	attempts := useRepoConfigFixture(t, e, 0, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	submitBranchTestTurn(t, e, "m1", "可以聊一下吗？", attRequester, "text")
	e.svc.processIntake(t.Context(), e.intake)
	if attempts.Load() != 0 || e.ag.callCount() != 1 || e.ag.calls[0].checkRepo || e.gh.attempts != 0 {
		t.Fatalf("conversation GET attempts=%d, agent calls=%+v, create attempts=%d", attempts.Load(), e.ag.calls, e.gh.attempts)
	}
}
