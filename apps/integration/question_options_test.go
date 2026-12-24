package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Lead's explicit answer choices travel from the real Node/Team question
// path through the local host into the Web discussion view, and the Web
// /api/actions reply path binds a direct choice answer to the live question:
// one real user comment, no answer to a switched-out question, and a replay
// of an answered request that preserves a newer question.
func TestQuestionOptionsAcrossWebReply(t *testing.T) {
	ctx := t.Context()
	pr := repo(t)
	desk, _ := open(t, pr, t.TempDir())
	ui, err := connector.New(desk, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(desk.Handler("exec", "admin", "pw", ui))
	defer srv.Close()

	issue, err := desk.Create(ctx, pr.Name, "选择默认交互", "需要确认用户可见选项", "fixture-question-options")
	if err != nil {
		t.Fatal(err)
	}
	j, err := desk.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != issue.ID {
		t.Fatal(err, j)
	}
	cli := node.NewClient(srv.URL, "exec", j.Claim, t.TempDir())
	if err := cli.Log(ctx, p.Event{Agent: "team", Role: "system", Kind: "start", ID: "team.start"}); err != nil {
		t.Fatal(err)
	}
	waitItem := func(wantStatus, wantQuestion string) p.Item {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			it, err := desk.Item(ctx, pr.Name, issue.ID)
			if err != nil {
				t.Fatal(err)
			}
			if it.Status == wantStatus && it.QuestionID == wantQuestion {
				return it
			}
			if time.Now().After(deadline) {
				t.Fatalf("item status=%q question=%q, want %q/%q", it.Status, it.QuestionID, wantStatus, wantQuestion)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitItem("running", "")
	ask := func(id, text string, options []string) {
		t.Helper()
		if err := cli.Comment(ctx, p.Comment{Role: "lead", RequestID: id, Text: text, NeedsInput: true, Options: options}); err != nil {
			t.Fatalf("Lead question %s: %v", id, err)
		}
		waitItem("running", id)
	}
	userComments := func() []p.Comment {
		t.Helper()
		cs, err := cli.Comments(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []p.Comment
		for _, c := range cs {
			if c.Role == "user" {
				out = append(out, c)
			}
		}
		return out
	}
	web := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rd = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, srv.URL+path, rd)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("admin", "pw")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, data
	}
	readDiscussion := func() (p.Item, []p.Comment) {
		t.Helper()
		code, data := web(http.MethodGet, "/api/issues/discussion?project="+pr.Name+"&issue="+issue.ID, nil)
		if code != http.StatusOK {
			t.Fatalf("discussion HTTP %d: %s", code, data)
		}
		var view struct {
			Item     p.Item      `json:"item"`
			Messages []p.Comment `json:"messages"`
		}
		if err := json.Unmarshal(data, &view); err != nil {
			t.Fatal(err, string(data))
		}
		return view.Item, view.Messages
	}
	findQuestion := func(id string) p.Comment {
		t.Helper()
		_, msgs := readDiscussion()
		for _, m := range msgs {
			if m.Role == "lead" && m.RequestID == id {
				return m
			}
		}
		t.Fatalf("discussion has no question %q: %+v", id, msgs)
		return p.Comment{}
	}
	reply := func(questionID, text, requestID string) (int, []byte) {
		t.Helper()
		return web(http.MethodPost, "/api/actions", map[string]string{
			"project": pr.Name, "issue": issue.ID, "action": "reply",
			"expected_status": "running", "question_id": questionID,
			"text": text, "request_id": requestID,
		})
	}

	q1Options := []string{"允许自动切换", "暂不切换"}
	ask("ask-switch", "采用哪种切换方式？", q1Options)
	it, msgs := readDiscussion()
	if it.Status != "running" || it.QuestionID != "ask-switch" {
		t.Fatalf("discussion item: %+v", it)
	}
	if q1 := findQuestion("ask-switch"); q1.Text != "采用哪种切换方式？" || !reflect.DeepEqual(q1.Options, q1Options) {
		t.Fatalf("question message: %+v (messages %+v)", q1, msgs)
	}

	// Same status question switch: Q2 replaces Q1 as the live question.
	q2Options := []string{"跟随系统", "固定浅色"}
	ask("ask-theme", "默认使用哪个主题？", q2Options)
	it, _ = readDiscussion()
	if it.QuestionID != "ask-theme" {
		t.Fatalf("live question after switch: %+v", it)
	}
	if q2 := findQuestion("ask-theme"); q2.Text != "默认使用哪个主题？" || !reflect.DeepEqual(q2.Options, q2Options) {
		t.Fatalf("switched question message: %+v", q2)
	}

	// A fresh request answering the old question with its old choice must
	// be refused (409), write no comment and leave Q2 live.
	if code, data := reply("ask-switch", "允许自动切换", "web-old-choice"); code != http.StatusConflict {
		t.Fatalf("old question answer HTTP %d: %s", code, data)
	}
	if cs := userComments(); len(cs) != 0 {
		t.Fatalf("rejected old answer wrote comments: %+v", cs)
	}
	waitItem("running", "ask-theme")

	// Answering the current question with a matching explicit option writes
	// one real user reply under the request ID and clears the question.
	if code, data := reply("ask-theme", "固定浅色", "web-answer-theme"); code != http.StatusOK {
		t.Fatalf("current option answer HTTP %d: %s", code, data)
	}
	if cs := userComments(); len(cs) != 1 || cs[0].Text != "固定浅色" || cs[0].RequestID != "web-answer-theme" {
		t.Fatalf("accepted option answer comments: %+v", cs)
	}
	waitItem("running", "")

	// Lost response replay: a newer question is already live when the
	// original answered request is retried. The replay is idempotent, does
	// not write twice, and leaves the newer question live.
	q3Options := []string{"保留 7 天", "保留 30 天"}
	ask("ask-retention", "历史记录保留多久？", q3Options)
	if code, data := reply("ask-theme", "固定浅色", "web-answer-theme"); code != http.StatusOK {
		t.Fatalf("replay after lost receipt HTTP %d: %s", code, data)
	}
	if cs := userComments(); len(cs) != 1 {
		t.Fatalf("replay wrote again: %+v", cs)
	}
	it = waitItem("running", "ask-retention")
	if it.QuestionID != "ask-retention" {
		t.Fatalf("replay cleared the newer question: %+v", it)
	}
	if q3 := findQuestion("ask-retention"); q3.Text != "历史记录保留多久？" || !reflect.DeepEqual(q3.Options, q3Options) {
		t.Fatalf("newer question after replay: %+v", q3)
	}
}
