package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// artifactCall records one observed HTTP request against the mock server.
type artifactCall struct {
	method, path, query, auth, contentType, body string
}

// newArtifactServer serves the tenant token endpoint plus a generic ack
// endpoint: ack receives the per-process call counter and the request path
// and answers every non-token request with the returned status and body.
// Every request line, credential and body is captured for strict
// assertions. No real network is involved.
func newArtifactServer(t *testing.T, ack func(call int, path string) (int, string)) (*httptest.Server, *Client, func() []artifactCall) {
	t.Helper()
	const token = "t-artifact"
	var mu sync.Mutex
	var calls []artifactCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		mu.Lock()
		calls = append(calls, artifactCall{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type"),
			body: string(raw),
		})
		n := len(calls)
		mu.Unlock()
		if r.URL.Path == tokenPath {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":7200}`, token)
			return
		}
		status, payload := ack(n, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(srv.Close)
	client := New(Options{AppID: "cli_artifact", AppSecret: "s", Domain: srv.URL, HTTPClient: srv.Client()})
	return srv, client, func() []artifactCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]artifactCall(nil), calls...)
	}
}

func TestArtifactUploadImage(t *testing.T) {
	const wantKey = "img_v2_artifact01"
	_, client, calls := newArtifactServer(t, func(int, string) (int, string) {
		return http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"image_key":%q}}`, wantKey)
	})
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	kind, key, err := client.UploadArtifact(context.Background(), "shot.png", "image/png", png)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if kind != "image" || key != wantKey {
		t.Fatalf("kind/key = %q/%q, want image/%s", kind, key, wantKey)
	}
	got := calls()
	if len(got) != 2 { // token + upload
		t.Fatalf("calls = %d, want 2", len(got))
	}
	up := got[1]
	if up.method != http.MethodPost || up.path != "/open-apis/im/v1/images" {
		t.Fatalf("upload endpoint %s %s", up.method, up.path)
	}
	if up.auth != "Bearer t-artifact" {
		t.Fatal("missing bearer credential")
	}
	if !strings.HasPrefix(up.contentType, "multipart/form-data") {
		t.Fatalf("content type %q", up.contentType)
	}
	req := &http.Request{
		Header: http.Header{"Content-Type": []string{up.contentType}},
		Body:   io.NopCloser(strings.NewReader(up.body)),
	}
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	if req.FormValue("image_type") != "message" {
		t.Fatalf("image_type %q", req.FormValue("image_type"))
	}
	file, header, err := req.FormFile("image")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if header.Filename != "shot.png" {
		t.Fatalf("filename %q", header.Filename)
	}
	data, err := io.ReadAll(file)
	if err != nil || string(data) != string(png) {
		t.Fatalf("image bytes mismatch (err=%v)", err)
	}
}

func TestArtifactUploadFile(t *testing.T) {
	const wantKey = "file_v2_artifact01"
	_, client, calls := newArtifactServer(t, func(int, string) (int, string) {
		return http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"file_key":%q}}`, wantKey)
	})
	html := []byte("<html><body>prototype</body></html>")
	kind, key, err := client.UploadArtifact(context.Background(), "page.html", "text/html", html)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if kind != "file" || key != wantKey {
		t.Fatalf("kind/key = %q/%q, want file/%s", kind, key, wantKey)
	}
	up := calls()[1]
	if up.method != http.MethodPost || up.path != "/open-apis/im/v1/files" {
		t.Fatalf("upload endpoint %s %s", up.method, up.path)
	}
	req := &http.Request{
		Header: http.Header{"Content-Type": []string{up.contentType}},
		Body:   io.NopCloser(strings.NewReader(up.body)),
	}
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	if req.FormValue("file_type") != "stream" || req.FormValue("file_name") != "page.html" {
		t.Fatalf("form fields %q/%q", req.FormValue("file_type"), req.FormValue("file_name"))
	}
	file, _, err := req.FormFile("file")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil || string(data) != string(html) {
		t.Fatalf("file bytes mismatch (err=%v)", err)
	}
}

func TestArtifactUploadAckClassification(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		wantRejected bool
		wantErr      string
	}{
		{name: "explicit business refusal is rejected", status: http.StatusOK, body: `{"code":99991672,"msg":"private"}`, wantRejected: true},
		{name: "http 400 is rejected", status: http.StatusBadRequest, body: `{"code":230002,"msg":"private"}`, wantRejected: true},
		{name: "http 500 stays unknown", status: http.StatusInternalServerError, body: `{"code":99991679,"msg":"private"}`, wantErr: "not confirmed status=500"},
		{name: "malformed ack stays unknown", status: http.StatusOK, body: `{"msg":"no code"}`, wantErr: "not confirmed status=200"},
		{name: "unparseable 502 stays unknown", status: http.StatusBadGateway, body: `<html/>`, wantErr: "not confirmed status=502"},
		{name: "success without key stays unknown", status: http.StatusOK, body: `{"code":0,"data":{}}`, wantErr: "no resource key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client, _ := newArtifactServer(t, func(int, string) (int, string) {
				return tc.status, tc.body
			})
			_, _, err := client.UploadArtifact(context.Background(), "shot.png", "image/png", png)
			if err == nil {
				t.Fatal("want error")
			}
			if tc.wantRejected && !errors.Is(err, ErrArtifactRejected) {
				t.Fatalf("err = %v, want ErrArtifactRejected", err)
			}
			if !tc.wantRejected && errors.Is(err, ErrArtifactRejected) {
				t.Fatalf("err = %v, must not claim rejection", err)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "<html") {
				t.Fatalf("err echoes remote text: %v", err)
			}
		})
	}
}

func TestArtifactReply(t *testing.T) {
	const root = "om_artifact_root01"
	for _, tc := range []struct {
		name         string
		kind, value  string
		status       int
		body         string
		gateErr      bool
		wantRejected bool
		wantErr      string
		checkBody    func(*testing.T, string)
		want         SentMessage
	}{
		{
			name: "text reply escapes at markup and records receipt", kind: "text", value: "版本一 <a> 试这个",
			status: http.StatusOK,
			body:   `{"code":0,"data":{"message_id":"om_artifact_reply1","root_id":"om_artifact_root01","thread_id":"omt_artifact","create_time":"1700000123456"}}`,
			checkBody: func(t *testing.T, body string) {
				t.Helper()
				var raw map[string]any
				if err := json.Unmarshal([]byte(body), &raw); err != nil {
					t.Fatal(err)
				}
				if raw["msg_type"] != "text" || raw["reply_in_thread"] != true {
					t.Fatalf("msg_type/reply_in_thread = %v/%v", raw["msg_type"], raw["reply_in_thread"])
				}
				var decoded struct {
					Text string `json:"text"`
				}
				// The old SendText rendering: "<" escaped, ">" left as-is.
				if json.Unmarshal([]byte(raw["content"].(string)), &decoded) != nil || decoded.Text != "版本一 ＜a> 试这个" {
					t.Fatalf("content %v", raw["content"])
				}
				var envelope struct {
					UUID string `json:"uuid"`
				}
				if json.Unmarshal([]byte(body), &envelope) != nil || envelope.UUID == "" {
					t.Fatal("missing uuid")
				}
			},
			want: SentMessage{MessageID: "om_artifact_reply1", RootID: root, ThreadID: "omt_artifact", SentAtMS: 1700000123456},
		},
		{
			name: "image reply carries the resource key", kind: "image", value: "img_v2_artifact01",
			status: http.StatusOK,
			body:   `{"code":0,"data":{"message_id":"om_artifact_reply2","root_id":"om_artifact_root01","thread_id":"omt_artifact"}}`,
			checkBody: func(t *testing.T, body string) {
				t.Helper()
				var raw map[string]any
				if json.Unmarshal([]byte(body), &raw) != nil {
					t.Fatal("bad reply body")
				}
				if raw["msg_type"] != "image" {
					t.Fatalf("msg_type %v", raw["msg_type"])
				}
				var decoded struct {
					ImageKey string `json:"image_key"`
				}
				if json.Unmarshal([]byte(raw["content"].(string)), &decoded) != nil || decoded.ImageKey != "img_v2_artifact01" {
					t.Fatalf("content %v", raw["content"])
				}
			},
			want: SentMessage{MessageID: "om_artifact_reply2", RootID: root, ThreadID: "omt_artifact"},
		},
		{
			name: "file reply carries the resource key", kind: "file", value: "file_v2_artifact01",
			status: http.StatusOK,
			body:   `{"code":0,"data":{"message_id":"om_artifact_reply3","root_id":"om_artifact_root01","thread_id":"omt_artifact"}}`,
			want:   SentMessage{MessageID: "om_artifact_reply3", RootID: root, ThreadID: "omt_artifact"},
		},
		{
			name: "explicit 400 refusal is rejected", kind: "text", value: "hi",
			status: http.StatusBadRequest, body: `{"code":230020,"msg":"private"}`, wantRejected: true, wantErr: "rejected status=400 code=230020",
		},
		{
			name: "explicit business refusal is rejected", kind: "text", value: "hi",
			status: http.StatusOK, body: `{"code":99991672,"msg":"private"}`, wantRejected: true, wantErr: "rejected status=200 code=99991672",
		},
		{
			name: "5xx stays unknown", kind: "text", value: "hi",
			status: http.StatusBadGateway, body: `{"code":99991679,"msg":"private"}`, wantErr: "reply not confirmed status=502 code=99991679",
		},
		{
			name: "malformed ack stays unknown", kind: "text", value: "hi",
			status: http.StatusOK, body: `{"msg":"no code field"}`, wantErr: "reply not confirmed status=200 code=unknown",
		},
		{
			name: "code=0 without message id stays unknown", kind: "text", value: "hi",
			status: http.StatusOK, body: `{"code":0,"data":{}}`, wantErr: "missing message id",
		},
		{
			name: "mismatched root stays unknown", kind: "text", value: "hi",
			status: http.StatusOK, body: `{"code":0,"data":{"message_id":"om_artifact_reply4","root_id":"om_other_root","thread_id":"omt_artifact"}}`,
			wantErr: "root mismatch",
		},
		{
			name: "gate failure sends nothing", kind: "text", value: "hi", gateErr: true, wantErr: "before dispatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client, calls := newArtifactServer(t, func(int, string) (int, string) {
				return tc.status, tc.body
			})
			gates := 0
			gate := func(context.Context) error {
				gates++
				if tc.gateErr {
					return errors.New("blocked before dispatch")
				}
				return nil
			}
			sent, err := client.ReplyArtifact(context.Background(), root, "artifact:octo/demo#1:v1", tc.kind, tc.value, gate)
			got := calls()
			if tc.gateErr {
				if len(got) != 1 { // token fetch only, no dispatch
					t.Fatalf("calls = %d, want no dispatch", len(got))
				}
				if gates != 1 {
					t.Fatalf("gates = %d", gates)
				}
				return
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("reply: %v", err)
				}
				if sent != tc.want {
					t.Fatalf("receipt %+v, want %+v", sent, tc.want)
				}
			} else if err == nil {
				t.Fatal("want error")
			}
			if tc.wantRejected && !errors.Is(err, ErrArtifactRejected) {
				t.Fatalf("err = %v, want ErrArtifactRejected", err)
			}
			if !tc.wantRejected && tc.wantErr != "" && errors.Is(err, ErrArtifactRejected) {
				t.Fatalf("err = %v, must not claim rejection", err)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Fatalf("err echoes remote text: %v", err)
			}
			if len(got) != 2 { // token + exactly one dispatch
				t.Fatalf("calls = %d, want exactly one dispatch", len(got))
			}
			rep := got[1]
			if rep.method != http.MethodPost || rep.path != "/open-apis/im/v1/messages/"+root+"/reply" {
				t.Fatalf("reply endpoint %s %s", rep.method, rep.path)
			}
			if rep.auth != "Bearer t-artifact" {
				t.Fatal("missing bearer credential")
			}
			if tc.checkBody != nil {
				tc.checkBody(t, rep.body)
			}
		})
	}
}

// artifactListItem builds one thread-list item exactly as Feishu returns it.
func artifactListItem(messageID, threadID, senderType, senderID, msgType, content, createMS string, deleted, updated bool) string {
	idTypes := map[string]string{"app": "app_id", "user": "open_id"}
	return fmt.Sprintf(`{"message_id":%q,"root_id":"om_artifact_root01","thread_id":%q,`+
		`"chat_id":"oc_artifact_chat","msg_type":%q,"create_time":%q,"deleted":%t,"updated":%t,`+
		`"sender":{"id":%q,"id_type":%q,"sender_type":%q},`+
		`"body":{"content":%q}}`,
		messageID, threadID, msgType, createMS, deleted, updated,
		senderID, idTypes[senderType], senderType, content)
}

const artifactListAck = `{"code":0,"data":{"has_more":%t,"items":[%s]}}`

func TestArtifactFindReply(t *testing.T) {
	const (
		chat   = "oc_artifact_chat"
		root   = "om_artifact_root01"
		thread = "omt_artifact"
	)
	hit := artifactListItem("om_artifact_hit1", thread, "app", "cli_artifact", "image", `{"image_key":"img_v2_artifact01"}`, "1700000123456", false, false)
	rootHit := `{"code":0,"data":{"items":[` + artifactListItem(root, thread, "user", "ou_someone", "text", `{"text":"画一下"}`, "1700000000000", false, false) + `]}}`
	rootNoThread := `{"code":0,"data":{"items":[` + artifactListItem(root, "", "user", "ou_someone", "text", `{"text":"画一下"}`, "1700000000000", false, false) + `]}}`
	for _, tc := range []struct {
		name             string
		thread           string
		kind, value      string
		sinceMS          int64
		rootAck, listAck string
		wantFound        bool
		wantList         bool
	}{
		{
			name: "exact bot image hit in known thread", thread: thread,
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, false, hit), wantFound: true, wantList: true,
		},
		{
			name: "thread discovered from the root message", thread: "",
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			rootAck: rootHit, listAck: fmt.Sprintf(artifactListAck, false, hit), wantFound: true, wantList: true,
		},
		{
			name: "root without thread id gives no evidence", thread: "",
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			rootAck: rootNoThread, listAck: fmt.Sprintf(artifactListAck, false, hit),
		},
		{
			name: "other bot identity never matches", thread: thread,
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, false, artifactListItem("om_artifact_hit1", thread, "app", "cli_other", "image", `{"image_key":"img_v2_artifact01"}`, "1700000123456", false, false)), wantList: true,
		},
		{
			name: "user message never matches", thread: thread,
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, false, artifactListItem("om_artifact_hit1", thread, "user", "ou_someone", "image", `{"image_key":"img_v2_artifact01"}`, "1700000123456", false, false)), wantList: true,
		},
		{
			name: "deleted message never matches", thread: thread,
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, false, artifactListItem("om_artifact_hit1", thread, "app", "cli_artifact", "image", `{"image_key":"img_v2_artifact01"}`, "1700000123456", true, false)), wantList: true,
		},
		{
			name: "earlier than since never matches", thread: thread,
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000200000,
			listAck: fmt.Sprintf(artifactListAck, false, hit), wantList: true,
		},
		{
			name: "similar text is never a hit", thread: thread,
			kind: "text", value: "版本一在这里", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, false, artifactListItem("om_artifact_hit1", thread, "app", "cli_artifact", "text", `{"text":"版本一大概在这里"}`, "1700000123456", false, false)), wantList: true,
		},
		{
			name: "exact rendered text hits", thread: thread,
			kind: "text", value: "版本一在这里", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, false, artifactListItem("om_artifact_hit1", thread, "app", "cli_artifact", "text", fmt.Sprintf(`{"text":%q}`, textWithMentions("版本一在这里", nil)), "1700000123456", false, false)), wantFound: true, wantList: true,
		},
		{
			name: "two identical candidates stay inconclusive", thread: thread,
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, false, hit+","+artifactListItem("om_artifact_hit2", thread, "app", "cli_artifact", "image", `{"image_key":"img_v2_artifact01"}`, "1700000123457", false, false)), wantList: true,
		},
		{
			name: "incomplete pagination stays inconclusive", thread: thread,
			kind: "image", value: "img_v2_artifact01", sinceMS: 1700000000000,
			listAck: fmt.Sprintf(artifactListAck, true, hit), wantList: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client, calls := newArtifactServer(t, func(call int, path string) (int, string) {
				if tc.thread == "" && strings.HasPrefix(path, "/open-apis/im/v1/messages/om_") {
					return http.StatusOK, tc.rootAck
				}
				return http.StatusOK, tc.listAck
			})
			sent, found, err := client.FindArtifactReply(context.Background(), chat, root, tc.thread, tc.kind, tc.value, tc.sinceMS)
			if err != nil {
				t.Fatalf("find: %v", err)
			}
			if found != tc.wantFound {
				t.Fatalf("found = %v (receipt %+v), want %v", found, sent, tc.wantFound)
			}
			if found {
				if sent.MessageID != "om_artifact_hit1" || sent.RootID != root || sent.ThreadID != thread || sent.SentAtMS != 1700000123456 {
					t.Fatalf("receipt %+v", sent)
				}
			}
			got := calls()
			var list artifactCall
			for _, c := range got {
				if c.method == http.MethodGet && c.path == "/open-apis/im/v1/messages" {
					list = c
				}
			}
			if tc.wantList {
				if list.path == "" {
					t.Fatal("no list read observed")
				}
				for _, want := range []string{"container_id_type=thread", "container_id=" + thread, "page_size=50", "sort_type=ByCreateTimeDesc"} {
					if !strings.Contains(list.query, want) {
						t.Fatalf("list query %q missing %q", list.query, want)
					}
				}
			} else if list.path != "" {
				t.Fatal("unexpected list read")
			}
		})
	}
}
