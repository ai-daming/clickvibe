package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	waitCause870  = "HTTP 503: routing directory build-edge-17 returned no workspace"
	waitSecret870 = "ghp_test_only_870"
)

func waitChannels870(t *testing.T, s *Server) (http.Handler, <-chan string) {
	t.Helper()
	replies := make(chan string, 16)
	var msgSeq atomic.Int64
	var rootMu sync.Mutex
	autoRoots := map[string]bool{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			fmt.Fprint(w, `{"code":0,"tenant_access_token":"test-token","expire":7200}`)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/messages" {
			// #1142: each top-level post anchors a fresh dedicated auto topic
			// with its own message id — never reuse the demand topic's id.
			id := fmt.Sprintf("om_auto_%d", msgSeq.Add(1))
			rootMu.Lock()
			autoRoots[id] = true
			rootMu.Unlock()
			fmt.Fprintf(w, `{"code":0,"data":{"message_id":%q}}`, id)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reply") {
			var payload struct {
				Content string
				Type    string `json:"msg_type"`
				Thread  bool   `json:"reply_in_thread"`
			}
			var content struct{ Text string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.Unmarshal([]byte(payload.Content), &content)
			root := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/open-apis/im/v1/messages/"), "/reply")
			rootMu.Lock()
			auto := autoRoots[root]
			rootMu.Unlock()
			switch {
			case root == "om_topic":
				// Inbound routing is unchanged by #1142: the demand topic only
				// answers its own private Intake kept-input receipt, plus the
				// one web-fold receipt that closes out an action card already
				// living in this topic (legacy binding degrade).
				intakeKept := strings.Contains(content.Text, "讨论未启用")
				webFold := strings.Contains(content.Text, "已由 Web Console 处理")
				if !payload.Thread || (!intakeKept && !webFold) {
					t.Errorf("execution notification fell back to the demand topic: type=%s content=%s in-thread=%t", payload.Type, payload.Content, payload.Thread)
				}
			case !auto || !payload.Thread:
				t.Errorf("notification escaped the dedicated auto topic: %s, in-thread=%t", r.URL.Path, payload.Thread)
			}
			if payload.Type == "text" {
				if err := json.Unmarshal([]byte(payload.Content), &content); err != nil {
					t.Error(err)
				} else {
					replies <- content.Text
				}
			}
		}
		fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_notice"}}`)
	}))
	t.Cleanup(provider.Close)
	dir := t.TempDir()
	// Restore an established topic, then let the real connector deliver to it.
	writeWorkFile(t, dir, "connector-state.json", `{"next_conv":1,"convs":{
		"c1":{"id":"c1","kind":"feishu","user":"feishu:group:oc_group:om_topic:ou_alice","project":"demo","chat":"oc_group","root":"om_topic","bot":"app","issue_id":"opaque"}
	}}`)
	ui, err := connector.New(s, connector.Config{DataDir: dir, Feishu: connector.FeishuConfig{
		BaseURL: provider.URL, AppID: "app", AppSecret: "secret", VerificationToken: "verify",
		Project: "demo", AllowedUsers: []string{"ou_alice"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { drainReworkNotices761(t, s) })
	// drainReworkNotices761 waits only on the Server's own notification and
	// progress queues; the audit event waitForFeishuStatusAudit870 waits on
	// proves only that the provider confirmed the reply. The hub worker's
	// post-send reference-ledger store save lands after both, so wait for
	// the hub's real end-of-work before the TempDir removal below races a
	// staged .tmpwrite in the connector data directory. No new webhook
	// events can arrive after the test body ends, so one drained
	// observation is a stable end signal.
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for !ui.FeishuDrained() {
			if time.Now().After(deadline) {
				t.Fatal("connector did not drain before cleanup")
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	return s.Handler("runner-token", "admin", "pass", ui), replies
}

func webWait870(t *testing.T, web http.Handler) p.Item {
	t.Helper()
	rec := webRework761(t, web, http.MethodGet, "/api/issues/discussion?project=demo&issue=opaque", nil)
	var view connector.ConvView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.Item == nil {
		t.Fatalf("decode Console issue detail: %v %s", err, rec.Body)
	}
	return *view.Item
}

func feishuWait870(t *testing.T, replies <-chan string) string {
	t.Helper()
	select {
	case text := <-replies:
		return text
	case <-time.After(5 * time.Second):
		t.Fatal("Feishu did not receive a reply in the original topic")
		return ""
	}
}

func queryFeishuWait870(t *testing.T, web http.Handler) {
	t.Helper()
	body := `{"schema":"2.0","header":{"token":"verify","event_type":"im.message.receive_v1","event_id":"event-status"},"event":{
		"sender":{"sender_type":"user","sender_id":{"open_id":"ou_alice"}},
		"message":{"message_id":"om_status","root_id":"om_topic","chat_id":"oc_group","chat_type":"group","message_type":"text","content":"{\"text\":\"现在是什么状态？\"}"}
	}}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/feishu/webhook", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	web.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Feishu webhook: %d %s", rec.Code, rec.Body)
	}
}

func waitForFeishuStatusAudit870(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		events, err := s.Logs(t.Context(), "demo", "opaque")
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			a := event.Audit
			if a != nil && a.Entry == "card_send" && a.RequestID == "feishu-om_status/actions" &&
				(a.Outcome == "skipped" || a.Outcome == "sent") {
				return
			}
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatal("Feishu did not finish processing the status query")
		}
	}
}

func waitClock870(s *Server) (time.Time, func(time.Time)) {
	start := time.Date(2026, 12, 22, 6, 5, 9, 0, time.UTC)
	var clock atomic.Int64
	set := func(now time.Time) { clock.Store(now.UnixNano()) }
	set(start)
	s.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	return start, set
}

func assertWaitText870(t *testing.T, source, text string, want, absent []string) {
	t.Helper()
	for _, part := range want {
		if !strings.Contains(text, part) {
			t.Errorf("%s must show %q: %q", source, part, text)
		}
	}
	for _, part := range absent {
		if strings.Contains(text, part) {
			t.Errorf("%s must omit %q: %q", source, part, text)
		}
	}
}

func resultWait870() p.Result {
	return p.Result{Status: "wait", Summary: "已保存工作记录。",
		Wait: &p.WaitFailure{Stage: p.WaitStageModelService, Reason: p.DiagnosticTail(
			strings.Repeat("重连日志 ", 150) + "Authorization: Bearer " + waitSecret870 + "\n" + waitCause870)},
	}
}

// The hosted #874 candidate failed when the manual-approval test cleaned up
// its server root while an approval notice was still settling: TempDir
// RemoveAll saw the directory change underneath it. The shared drain must
// wait for every owed notice key, not only a single fixture issue.
func TestDrainReworkNoticesWaitsForEveryOwedNotice(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"approval:demo/opaque", "demo/opaque"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			s, _, _, _ := setup(t, false)
			unmark := markPending(s, key)
			time.AfterFunc(80*time.Millisecond, unmark)
			drainReworkNotices761(t, s)
			if pendingMarked(s, key) {
				t.Fatalf("drain returned while %s was still settling", key)
			}
		})
	}
}

func TestWaitChannels870AdmissionAndSchedule(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"eligible", "excluded", "unknown"} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			web, replies := waitChannels870(t, s)
			now, setTime := waitClock870(s)
			j := waitClaim(t, s)
			switch name {
			case "excluded":
				f.issues[0].Labels = []string{"draft"}
			case "unknown":
				f.failGet = 1
			}
			result := resultWait870()
			result.RetryAt = now.Add(90 * time.Second)
			if err := s.Finish(t.Context(), j.Claim, result); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
			if d.Wait == nil || !d.Wait.Next.Equal(result.RetryAt.Add(retryAtBuffer)) {
				t.Fatalf("Server did not persist the adjusted provider retry time: %+v", d.Wait)
			}
			item, notice := webWait870(t, web), feishuWait870(t, replies)
			next := d.Wait.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")
			assertWaitText870(t, "Console", item.Detail, []string{"模型", waitCause870}, []string{waitSecret870, next})
			assertWaitText870(t, "Feishu", notice, []string{"模型", waitCause870}, []string{waitSecret870})
			if name == "excluded" {
				if item.WaitNext != nil || item.WaitKind != "" {
					t.Errorf("Console advertised a schedule while excluded: %+v", item)
				}
				assertWaitText870(t, "Console", item.Detail, []string{"draft", "不符合领取条件"}, []string{"无需人工介入"})
				assertWaitText870(t, "Feishu", notice, []string{"draft", "不符合领取条件"}, []string{next, "无需人工介入"})
			} else {
				// A fresh Console read succeeds after the transient lookup error.
				if item.WaitNext == nil || !item.WaitNext.Equal(d.Wait.Next) || item.WaitKind == "" {
					t.Errorf("Console does not carry the persisted schedule: %+v", item)
				}
				if name == "unknown" {
					assertWaitText870(t, "Feishu", notice, []string{"无法确认"}, []string{"不会自动重新领取", "无需人工介入"})
				} else if strings.Count(notice, next) != 1 {
					t.Errorf("Feishu must show the actual schedule once: %q", notice)
				}
			}
			setTime(d.Wait.Next.Add(-time.Nanosecond))
			if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
				t.Fatalf("claim before backoff expires: %+v %v", job, err)
			}
			setTime(d.Wait.Next)
			if name == "excluded" {
				if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
					t.Fatalf("excluded issue reclaimed at the due time: %+v %v", job, err)
				}
				f.issues[0].Labels = nil
			}
			if job := waitClaim(t, s); job.Issue.ID != j.Issue.ID {
				t.Fatalf("wrong issue reclaimed: %+v", job)
			}
		})
	}
}

func TestWaitChannels870HostedChecks(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"automatic merge", "manual approval", "gate read fault"} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, name != "automatic merge")
			const owed = "必需检查 channel-smoke 尚未上报"
			var passCI func()
			if name == "automatic merge" {
				h := &pendingCIGate{gated: &gated{fixture: f, state: "pending"},
					err: pendingCIError{job: "channel-smoke", text: owed}}
				s.hosts[pr.Name] = h
				passCI = func() { h.state = "" }
			} else {
				h := gate(t, s, f)
				h.pendingText = owed
				passCI = func() { h.verdict = "" }
				if name == "gate read fault" {
					h.transientN = 1
				}
			}
			web, replies := waitChannels870(t, s)
			_, setTime := waitClock870(s)
			j, r := ready(t, s)
			if err := s.Finish(t.Context(), j.Claim, r); err != nil {
				t.Fatal(err)
			}
			d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
			if d.Wait == nil || d.Wait.Kind != "checks" {
				t.Fatalf("expected a persisted wait at the CI gate: %+v", d.Wait)
			}
			item, notice := webWait870(t, web), feishuWait870(t, replies)
			next := d.Wait.Next.In(p.DisplayZone).Format("2006-01-02 15:04:05 -07:00")
			if item.WaitNext == nil || !item.WaitNext.Equal(d.Wait.Next) || strings.Count(notice, next) != 1 {
				t.Errorf("channels must expose the persisted schedule once: item=%+v Feishu=%q", item, notice)
			}
			switch name {
			case "gate read fault":
				if item.WaitKind == "checks" || !d.Wait.Fault {
					t.Errorf("Console would label a gate read fault as pending CI: item=%+v wait=%+v", item, d.Wait)
				}
				assertWaitText870(t, "Feishu", notice, []string{"重试"}, []string{"查询状态", "通过后"})
			default:
				follow, other := "自动合入", "人工审批"
				if name == "manual approval" {
					follow, other = other, follow
				}
				if item.WaitKind != "checks" || d.Wait.Fault {
					t.Errorf("pending CI lost its query meaning: item=%+v wait=%+v", item, d.Wait)
				}
				assertWaitText870(t, "Console", item.Detail, []string{owed, follow}, []string{other, next})
				assertWaitText870(t, "Feishu", notice, []string{owed, follow, "查询"}, []string{other})
				if strings.Count(notice, follow) != 1 {
					t.Errorf("Feishu must explain the CI outcome once: %q", notice)
				}
				passCI()
				setTime(d.Wait.Next)
				if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
					t.Fatalf("CI poll unexpectedly dispatched a Runner claim: %+v %v", job, err)
				}
				item = webWait870(t, web)
				if name == "manual approval" {
					if item.Status != "approval" || f.merges != 0 {
						t.Fatalf("CI pass did not stop at human approval: item=%+v merges=%d", item, f.merges)
					}
				} else if item.Status != "closed" || f.merges != 1 {
					t.Fatalf("CI pass did not merge automatically once: item=%+v merges=%d", item, f.merges)
				}
			}
		})
	}
}

func TestWaitChannels870Pause(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"human", "exhausted"} {
		t.Run(name, func(t *testing.T) {
			s, _, pr, _ := setup(t, false)
			web, replies := waitChannels870(t, s)
			_, setTime := waitClock870(s)
			attempts := 1
			if name == "exhausted" {
				attempts = maxWaitCount + 1
			}
			var notice string
			for attempt := 1; attempt <= attempts; attempt++ {
				j := waitClaim(t, s)
				if err := s.Finish(t.Context(), j.Claim, resultWait870()); err != nil {
					t.Fatal(err)
				}
				notice = feishuWait870(t, replies)
				if attempt < attempts {
					d := readDecisionOr(t, t.Context(), pr, j.Issue.ID)
					if d.Wait == nil {
						t.Fatalf("retry %d did not leave a wait: %+v", attempt, d)
					}
					setTime(d.Wait.Next)
				}
			}
			var receipt string
			if name == "human" {
				webRework761(t, web, http.MethodPost, "/api/actions", p.Action{
					Project: "demo", Issue: "opaque", Action: "pause", Text: "等我确认配额",
				})
				receipt = feishuWait870(t, replies)
				assertWaitText870(t, "Feishu action receipt", receipt, []string{"Web Console", "暂停"}, nil)
				// An on-demand chat re-render is gone since #999: a plain
				// query is a private Intake round now, so the paused Feishu
				// surface is the action receipt; the cause template stays on
				// the Console and on the pre-pause wait notice.
				notice = receipt
			}
			item := webWait870(t, web)
			if item.Status != "paused" || item.WaitNext != nil || item.WaitKind != "" {
				t.Errorf("paused Console item still offers automatic continuation: %+v", item)
			}
			assertWaitText870(t, "Console", item.Detail, []string{"模型", waitCause870},
				[]string{"无需人工介入", "自动继续", "将于", waitSecret870})
			if name == "human" {
				assertWaitText870(t, "Feishu receipt", notice, []string{"暂停"},
					[]string{waitSecret870, "将于", "无需人工介入"})
			} else {
				assertWaitText870(t, "Feishu", notice, []string{"模型", waitCause870, "暂停"},
					[]string{"无需人工介入", "自动继续", "将于", waitSecret870})
			}
			setTime(s.now().Add(time.Hour))
			if job, err := s.Claim(t.Context()); err != nil || job.Claim != "" {
				t.Fatalf("paused issue reclaimed without a human action: %+v %v", job, err)
			}
		})
	}
}
