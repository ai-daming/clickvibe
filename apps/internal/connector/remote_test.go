package connector

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestIntakeUnavailable(t *testing.T) {
	const token = "private-credential"
	for _, mode := range []string{"disabled", "offline", "timeout", "upstream", "malformed", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			stop := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("missing bearer")
				}
				switch mode {
				case "timeout":
					<-stop
				case "redirect":
					http.Redirect(w, r, "/private", 307)
				case "upstream":
					w.WriteHeader(500)
				}
				fmt.Fprint(w, token+" /home/bot/repo\nstack trace")
			}))
			defer srv.Close()
			defer close(stop)
			cfg := Config{Registry: intakeapi.NewRegistry(token), Token: token, Intake: Endpoint{URL: srv.URL, Timeout: 1}}
			want := "服务暂时不可用"
			if mode == "disabled" {
				cfg = Config{}
				want = "未启用"
			}
			if mode == "offline" {
				srv.Close()
			}
			desk := newMockDesk()
			e, err := newEngine(desk, cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.Talk(t.Context(), TalkInput{Project: "demo", User: "a", Text: "讨论"})
			if err == nil || !strings.Contains(err.Error(), want) || strings.ContainsAny(err.Error(), "/\n") || strings.Contains(err.Error(), token) {
				t.Fatal(err)
			}
			issue, err := e.DirectCreate(t.Context(), "demo", "direct", "body")
			if err != nil {
				t.Fatal(err)
			}
			turn, err := e.Talk(t.Context(), TalkInput{Project: "demo", User: "a", Issue: issue.ID, Text: "批准"})
			if err != nil || turn.Reply == "" || len(desk.acts) != 0 || len(desk.comments) != 1 || calls.Load() > 1 {
				t.Fatal(turn, err, calls.Load())
			}
		})
	}
}

func TestOfflineIntakeDoesNotBlockBoundTopic(t *testing.T) {
	ft := newFeishuTest(t, "", nil)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		http.Error(w, "Bearer hidden /private/test", 503)
	}))
	defer slow.Close()
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	ft.eng.cfg.Intake.URL = slow.URL
	ft.desk.addItem("demo", p.Item{Issue: p.Issue{ID: "77"}, Status: "paused"})
	ft.eng.mu.Lock()
	c := ft.eng.lockedConversation("", "demo", fsIdentity("group", "chat", "bound", "ou_a"), "chat", "bound")
	c.IssueID = "77"
	ft.eng.mu.Unlock()
	send := func(root string) {
		if code, _ := ft.postEvent(fsMsgBody("e-"+root, "m-"+root, root, "chat", "group", "user", fsOIDB, "继续")); code != 200 {
			t.Fatal(code)
		}
	}
	send("slow")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("no remote call")
	}
	// The bound topic's own round (#999) also waits on its own remote call
	// without a privileged fast path; neither conversation blocks the other.
	send("bound")
	if _, err := ft.eng.DirectCreate(t.Context(), "demo", "independent", "body"); err != nil {
		t.Fatal(err)
	}
	finish()
	seen := map[string]bool{}
	for len(seen) < 2 {
		got := ft.feishu.waitReply(t)
		if seen[got.rootID] || (got.rootID != "slow" && got.rootID != "bound") {
			continue
		}
		if !strings.Contains(got.text, "服务暂时不可用") || strings.Contains(got.text, "hidden") || strings.Contains(got.text, "/private") {
			t.Fatal(got)
		}
		seen[got.rootID] = true
	}
	if calls.Load() != 2 {
		t.Fatalf("each topic must reach Intake exactly once, got %d", calls.Load())
	}
}

// Drop the final discussion response after the create callback committed.
// A new Server must still have the binding and the exact confirmation receipt.
func TestLostResponseAndRestart(t *testing.T) {
	const token = "test-token"
	callbacks := intakeapi.NewRegistry(token)
	desk := httptest.NewServer(callbacks)
	defer desk.Close()
	service := intake.Handler(intake.Config{Model: draftScript(testDraftJSON), Server: desk.URL, DataDir: t.TempDir()}, token)
	var calls atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			service.ServeHTTP(w, r)
			return
		}
		sink := httptest.NewRecorder()
		service.ServeHTTP(sink, r)
		if sink.Code != 200 {
			t.Errorf("create status %d", sink.Code)
		}
		w.WriteHeader(504)
	}))
	defer remote.Close()
	cfg := Config{DataDir: t.TempDir(), Intake: Endpoint{URL: remote.URL}, Token: token, Registry: callbacks, Feishu: FeishuConfig{Project: "demo", AppID: "app", AppSecret: "secret", AllowedUsers: []string{"uid"}, VerificationToken: "verify"}}
	d := newMockDesk()
	open := func() *Engine {
		e, err := newEngine(d, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := open()
	user := fsIdentity("group", "g", "root", "uid")
	ref := FeishuRef{Chat: "g", Root: "root"}
	turn, err := e.TalkByFeishu(t.Context(), ref, user, "private")
	if err != nil {
		t.Fatal(err)
	}
	issue, err := e.Confirm(t.Context(), user, turn.ConversationID, 1, nil)
	if err != nil || issue.ID == "" {
		t.Fatal(issue, err)
	}
	e = open()
	repeat, err := e.Confirm(t.Context(), user, turn.ConversationID, 1, nil)
	if err != nil || repeat.ID != issue.ID {
		t.Fatal(repeat, err)
	}
	for range maxConvs + 5 {
		e.st.newConversation("web", "b", "demo", "")
	}
	e.st.evict()
	file, err := uploaded("only.txt", []byte("private material"))
	if err != nil {
		t.Fatal(err)
	}
	// The follow-up is a private Intake round (#999): the remote is made to
	// fail, so the round reports a bounded failure and the message with its
	// private attachment stays in the conversation, never on the desk.
	follow, err := e.TalkByFeishu(t.Context(), ref, user, "follow up", file)
	if err == nil || !strings.Contains(errMessage(err, nil), "暂时不可用") {
		t.Fatal(follow, err, calls.Load())
	}
	if calls.Load() != 3 || len(d.created) != 1 || len(d.comments) != 0 {
		t.Fatal(follow, err, calls.Load(), d.comments)
	}
	view, _ := e.Conversation(user, turn.ConversationID)
	a := view.Messages[len(view.Messages)-1].Attachments[0]
	if b, err := e.readFile(a); err != nil || string(b) != "private material" {
		t.Fatal(err)
	}
}

type lostCreateDesk struct {
	*mockDesk
	keys []string
}

func (d *lostCreateDesk) Create(ctx context.Context, project, title, body, key string) (p.Issue, error) {
	d.keys = append(d.keys, key)
	issue, err := d.mockDesk.Create(ctx, project, title, body, key)
	if len(d.keys) == 1 {
		return p.Issue{}, context.DeadlineExceeded
	}
	return issue, err
}
func TestUncertainCreateUsesSameRequestAfterRestart(t *testing.T) {
	d := &lostCreateDesk{mockDesk: newMockDesk()}
	dir := t.TempDir()
	e := mustEngine(t, d.mockDesk, discussionModel(t), dir)
	e.desk = d
	ref := FeishuRef{Chat: "group", Root: "topic"}
	user := fsIdentity("group", "group", "topic", "ou_a")
	_, err := e.TalkByFeishu(t.Context(), ref, user, "按这个方案开始吧")
	if err == nil {
		t.Fatal("unknown result reported as success")
	}
	v, ok := e.ConversationByFeishu("group", user)
	if !ok || v.IssueID != "" || len(d.created) != 1 {
		t.Fatal("premature binding", v)
	}
	e = mustEngine(t, d.mockDesk, draftScript("查询结果如下。"), dir)
	e.desk = d
	turn, err := e.TalkByFeishu(t.Context(), ref, user, "查一下结果")
	if err != nil || turn.Question == "" {
		t.Fatal(turn, err)
	}
	if len(d.keys) != 2 || d.keys[0] == "" || d.keys[0] != d.keys[1] || len(d.created) != 1 || len(d.comments) != 0 {
		t.Fatal(turn, err, d.keys, d.created, d.comments)
	}
}

func TestBoundHistoryDoesNotEvictNewDiscussion(t *testing.T) {
	e := mustEngine(t, newMockDesk(), draftScript(testDraftJSON), "")
	for i := range maxConvs {
		c := e.st.newConversation("web", "a", "demo", "")
		c.IssueID = fmt.Sprint(i + 1)
	}
	turn, err := e.Talk(t.Context(), TalkInput{Project: "demo", User: "a", Text: "new draft"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.Confirm(t.Context(), "a", turn.ConversationID, 1, nil); err != nil {
		t.Fatal(err)
	}
	if len(e.st.st.Convs) != maxConvs+1 {
		t.Fatal("lost binding")
	}
}
