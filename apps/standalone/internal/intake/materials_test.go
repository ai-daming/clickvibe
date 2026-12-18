package intake

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// One chat turn can deliver both an unchanged original and a generated file.
// Only the native calls below have effects, even when stdout looks like an action.
func materialCLI(t *testing.T) []string {
	return []string{writeScript(t, "materials.sh", `set -eu
msg=$(cat)
id=$(printf '%s\n' "$msg" | sed -n 's/^> .*material_id=\([a-zA-Z0-9_-]*\).*/\1/p' | head -1)
[ -n "$id" ] || exit 15
call(){
 curl --noproxy '*' -fsS -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":'"$1"',"method":"tools/call","params":{"name":"'"$2"'","arguments":'"$3"'}}' "$CLICKVIBE_MCP"
}
call 1 cv_material '{"id":"'"$id"'"}' | grep -Eq '"type":"image"|teal-note' || exit 23
call 2 cv_attach '{"source_id":"'"$id"'"}' | grep -q 'isError' && exit 24
call 3 cv_attach '{"name":"说明.md","content":"# 范围"}' | grep -q 'isError' && exit 25
echo 已整理好材料
`)}
}

func samplePNG(t *testing.T) []byte {
	var b bytes.Buffer
	im := image.NewRGBA(image.Rect(0, 0, 12, 9))
	im.Set(2, 2, color.RGBA{0, 220, 220, 255})
	if err := png.Encode(&b, im); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func upload(t *testing.T, h http.Handler, payload, name string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	if err := m.WriteField("payload", payload); err != nil {
		t.Fatal(err)
	}
	w, err := m.CreateFormFile("files", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(data); err != nil {
		t.Fatal(err)
	}
	m.Close()
	req := httptest.NewRequest("POST", "/api/conversations/talk", &body)
	req.Header.Set("Content-Type", m.FormDataContentType())
	req.SetBasicAuth("alice", "pw")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	return res
}

func TestWebBidirectionalMaterials(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	cfg := Config{DataDir: dir, Model: materialCLI(t), ModelTimeout: 10}
	open := func() http.Handler {
		h, err := New(desk, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := open()
	pic := samplePNG(t)
	res := upload(t, h, `{"project":"demo"}`, "截图.png", pic)
	if res.Code != 200 {
		t.Fatalf("upload %d %s", res.Code, res.Body)
	}
	var turn struct {
		ConversationID string `json:"conversation_id"`
		Attachments    []struct{ Name, Ref, ID string }
	}
	if err := json.Unmarshal(res.Body.Bytes(), &turn); err != nil || len(turn.Attachments) != 2 {
		t.Fatalf("attachments %s %v", res.Body, err)
	}
	h = open()
	get := func(user, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.SetBasicAuth(user, "pw")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for i, a := range turn.Attachments {
		if !strings.HasPrefix(a.Ref, "/api/conversations/"+turn.ConversationID+"/materials/") || a.ID == "" {
			t.Fatal(a)
		}
		for _, u := range []string{"alice", "bob"} {
			r := get(u, a.Ref)
			if u != "alice" {
				if r.Code != 403 && r.Code != 404 {
					t.Fatalf("leak %d", r.Code)
				}
				continue
			}
			if r.Code != 200 || r.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatal(r.Code, r.Header())
			}
			if i == 0 && (!bytes.Equal(r.Body.Bytes(), pic) || r.Header().Get("Content-Type") != "image/png") {
				t.Fatal("original image not preserved")
			}
			if i == 1 && (r.Body.String() != "# 范围" || !strings.HasPrefix(r.Header().Get("Content-Disposition"), "attachment")) {
				t.Fatal("document mismatch", r.Body, r.Header())
			}
			if !strings.HasPrefix(get(u, a.Ref+"?download=1").Header().Get("Content-Disposition"), "attachment") {
				t.Fatal("download")
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "intake-state.json"))
	if err != nil || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(pic))) {
		t.Fatal("inline bytes in journal", err)
	}
	current := get("alice", "/api/conversations/"+turn.ConversationID)
	if current.Code != 200 || !strings.Contains(current.Body.String(), "截图.png") || !strings.Contains(current.Body.String(), "说明.md") {
		t.Fatal(current.Body)
	}
	other := upload(t, h, `{"project":"demo","text":"回传文件"}`, "笔记.txt", []byte("teal-note"))
	if other.Code != 200 {
		t.Fatal(other.Body)
	}
	if r := get("alice", strings.Replace(turn.Attachments[0].Ref, "/c1/", "/c2/", 1)); r.Code != 404 {
		t.Fatalf("cross conversation %d", r.Code)
	}
	if len(desk.created) != 0 {
		t.Fatal("upload created issue")
	}
}

func TestUploadRejectsInvalidFiles(t *testing.T) {
	h, err := New(newMockDesk(), Config{Model: materialCLI(t)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		payload, name string
		data          []byte
	}{
		{`{"project":"demo"}`, "empty", nil},
		{`{"project":"demo"}`, "../bad", []byte("x")},
		{`{"project":"demo"}`, "fake.png", []byte("bad image")},
		{`{"project":"demo"}{}`, "test.txt", []byte("a")},
	} {
		r := upload(t, h, tc.payload, tc.name, tc.data)
		if r.Code < 400 || r.Code >= 500 {
			t.Fatalf("%s %d %s", tc.name, r.Code, r.Body)
		}
	}
}

func TestMediaWebhookDownloadAndReply(t *testing.T) {
	data := samplePNG(t)
	var reply []string
	var kinds []string
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case fsTokenPath:
			w.Write([]byte(`{"code":0,"tenant_access_token":"fake","expire":3600}`))
		case "/open-apis/im/v1/messages/om-note/resources/img_key":
			if r.URL.Query().Get("type") != "image" {
				t.Error("type")
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write(data)
		case "/open-apis/im/v1/images", "/open-apis/im/v1/files":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			if r.FormValue("image_type") == "message" {
				w.Write([]byte(`{"code":0,"data":{"image_key":"img_sent"}}`))
			} else {
				w.Write([]byte(`{"code":0,"data":{"file_key":"file_sent"}}`))
			}
		case "/open-apis/im/v1/messages/om-topic/reply":
			var d struct {
				Kind    string `json:"msg_type"`
				Content string
				Thread  bool `json:"reply_in_thread"`
			}
			if err := json.NewDecoder(r.Body).Decode(&d); err != nil || !d.Thread {
				t.Error("wrong reply", err)
			}
			reply = append(reply, d.Content)
			kinds = append(kinds, d.Kind)
			w.Write([]byte(`{"code":0,"data":{"message_id":"om_reply"}}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()
	cfg := testConfig("fake")
	cfg.Model = materialCLI(t)
	cfg.Feishu.BaseURL = mock.URL
	cfg.DataDir = t.TempDir()
	desk := newMockDesk()
	e, err := newEngine(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := &feishuHub{eng: e, cfg: cfg.Feishu, cli: newFSClient(cfg.Feishu), queue: make(chan fsJob, 2)}
	var msg map[string]any
	json.Unmarshal([]byte(fsMsgBody("evt", "om-note", "om-topic", "oc-x", "group", "user", fsOIDA, "")), &msg)
	m := msg["event"].(map[string]any)["message"].(map[string]any)
	m["message_type"] = "image"
	m["content"] = `{"image_key":"img_key"}`
	raw, _ := json.Marshal(msg)
	post := func() {
		r := httptest.NewRequest("POST", "/feishu/webhook", bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
	cfg.Feishu.VerificationToken = "vtok-1"
	h.cfg = cfg.Feishu
	post()
	e, err = newEngine(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.eng = e
	h.queue = make(chan fsJob, 2)
	h.restore()
	post()
	if len(h.queue) != 1 {
		t.Fatal("lost or repeated queue item")
	}
	job := <-h.queue
	if err := h.begin(job); err != nil {
		t.Fatal(err)
	}
	h.process(job)
	if len(kinds) != 3 || !strings.Contains(strings.Join(kinds, ","), "image,file") || !strings.Contains(strings.Join(reply, ""), "file_sent") || len(desk.created) > 0 {
		t.Fatal(kinds, reply)
	}
	if _, err := e.Talk(context.Background(), TalkInput{ConversationID: "c1", Project: "demo", User: "alice", Text: "hello"}); err == nil {
		t.Fatal("Feishu material exposed on web")
	}
}

func TestMaterialToolsStayInConversation(t *testing.T) {
	e := mustEngine(t, newMockDesk(), materialCLI(t), t.TempDir())
	a, err := uploaded("data.bin", []byte{0, 1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	f := []Attachment{a}
	if err = e.saveFiles("c1", f); err != nil {
		t.Fatal(err)
	}
	m := materialTurn{engine: e, inputs: map[string]Attachment{f[0].ID: f[0]}, limit: 4}
	if !m.read(f[0].ID).IsError {
		t.Fatal("must not treat binary as text")
	}
	for _, args := range []string{`{"source_id":"../other"}`, `{"name":"../secret.md","content":"a"}`, `{"path":"/etc/hosts"}`, `{"name":"a.txt","content":"12345"}`} {
		if err = m.attach([]byte(args)); err == nil {
			t.Fatal("unexpected reply", args)
		}
	}
	original, _ := json.Marshal(map[string]string{"source_id": f[0].ID})
	for range 2 {
		if err = m.attach(original); err != nil {
			t.Fatal(err)
		}
	}
	if results := m.result(); len(results) != 1 || results[0].ID != f[0].ID {
		t.Fatal(results)
	}
	other := materialTurn{engine: e, limit: 10}
	if !other.read(f[0].ID).IsError || other.attach(original) == nil {
		t.Fatal("another conversation could read or send the original")
	}
}

func TestFeishuFailedUploadReportsOnlyOnce(t *testing.T) {
	var attempts, notices int
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case fsTokenPath:
			w.Write([]byte(`{"code":0,"tenant_access_token":"fake","expire":3600}`))
		case "/open-apis/im/v1/files":
			attempts++
			http.Error(w, "token=secret-cannot-leak", 503)
		case "/open-apis/im/v1/messages/om_topic/reply":
			var d struct{ Content string }
			if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
				t.Error(err)
			}
			if strings.Contains(d.Content, "未确认送达") {
				notices++
				if strings.Contains(d.Content, "secret-cannot-leak") || !strings.Contains(d.Content, "503") {
					t.Error(d.Content)
				}
			}
			w.Write([]byte(`{"code":0,"data":{"message_id":"om_reply"}}`))
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()
	cfg := testConfig("fake")
	cfg.Model = []string{writeScript(t, "note.sh", `cat >/dev/null
curl --noproxy '*' -fsS -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"cv_attach","arguments":{"name":"note.md","content":"hello"}}}' "$CLICKVIBE_MCP" >/dev/null`)}
	cfg.Feishu.BaseURL = mock.URL
	e, err := newEngine(newMockDesk(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := &feishuHub{eng: e, cfg: cfg.Feishu, cli: newFSClient(cfg.Feishu)}
	h.process(fsJob{Chat: "oc_a", Root: "om_topic", MsgID: "om_in", Who: "user", Text: "只发附件"})
	if attempts != 1 || notices != 1 {
		t.Fatal(attempts, notices)
	}
}
