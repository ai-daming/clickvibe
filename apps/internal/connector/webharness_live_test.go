package connector

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestWebHarnessLive 是 #558 Web 端真实浏览器验收的本地夹具：真实
// Handler + 真实 intake + 计数草稿脚本，以 BasicAuth 在指定地址提供服务，
// 预置两个会话（未确认的纯附件会话与已建单会话）。默认跳过；仅当
// CV_WEB_HARNESS_ADDR 设置时启用，CV_WEB_HARNESS_READY 写就绪标记，
// CV_WEB_HARNESS_STOP 文件出现即退出。
func TestWebHarnessLive(t *testing.T) {
	addr := os.Getenv("CV_WEB_HARNESS_ADDR")
	if addr == "" {
		t.Skip("CV_WEB_HARNESS_ADDR not set")
	}
	ready := os.Getenv("CV_WEB_HARNESS_READY")
	stop := os.Getenv("CV_WEB_HARNESS_STOP")
	dir := t.TempDir()
	os.Setenv("DATA_DIR", dir) // 草稿计数脚本使用
	desk := newMockDesk()
	// 计数草稿脚本：每轮提交第 n 版草稿，便于验证两版区分与引用。
	script := writeScript(t, "harness-draft.sh", `set -eu
cat >/dev/null
n=$(cat "$DATA_DIR/draftcount" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$DATA_DIR/draftcount"
curl --noproxy '*' -fsS -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
curl --noproxy '*' -fsS -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_draft","arguments":{"title":"需求草稿 第'"$n"'版","body":"## Problem & Evidence\n- 第'"$n"'版草稿正文\n\n## Goal\n- 验证版本区分与引用\n\n## Non-goals\n- 无\n\n## Acceptance Criteria\n- [ ] 两版内容可区分\n\n## Dependencies\n- None\n\nArchitecture impact: none"}}}' "$CLICKVIBE_MCP" >/dev/null
echo 草稿已交给你确认。
`)
	cfg2 := testIntake(t, []string{script})
	cfg2.DataDir = dir
	h, err := New(desk, cfg2)
	if err != nil {
		t.Fatal(err)
	}

	auth := func(next http.Handler) http.Handler {
		users := map[string]string{"alice": "pw1", "bob": "pw2"}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, p, ok := r.BasicAuth()
			if !ok || users[u] == "" || users[u] != p {
				w.Header().Set("WWW-Authenticate", `Basic realm="cv"`)
				w.WriteHeader(401)
				return
			}
			next.ServeHTTP(w, r)
		})
	}

	// ---- 预置数据（经真实 HTTP API）----
	do := func(method, path, ct string, body bytes.Buffer, user string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, &body)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		req.SetBasicAuth(user, "pw1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("seed %s %s -> %d %s", method, path, w.Code, w.Body)
		}
		return w
	}
	// 会话 A：纯附件开场（图片/音频/HTML/Markdown），两版草稿，不确认。
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	if err := m.WriteField("payload", `{"project":"demo"}`); err != nil {
		t.Fatal(err)
	}
	var pb bytes.Buffer
	im := image.NewRGBA(image.Rect(0, 0, 80, 60))
	im.Set(10, 10, color.RGBA{0, 220, 220, 255})
	if err := png.Encode(&pb, im); err != nil {
		t.Fatal(err)
	}
	files := []struct {
		name string
		data []byte
	}{
		{"标注图.png", pb.Bytes()},
		{"语音.webm", append([]byte("RIFF"), make([]byte, 512)...)},
		{"原型.html", []byte("<!DOCTYPE html><html><head><style>body{background:#123;color:#fff;font:20px sans-serif}</style></head><body><h1>交互原型</h1><button onclick=\"this.textContent='已点击'\">点我</button></body></html>")},
		{"说明.md", []byte("# 需求说明\n\n这是**第一版**说明。\n\n- 要点一\n- 要点二\n")},
	}
	for _, f := range files {
		w, err := m.CreateFormFile("files", f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()
	do("POST", "/api/conversations/talk", m.FormDataContentType(), b, "alice")
	do("POST", "/api/conversations/talk", "application/json", *bytes.NewBufferString(`{"project":"demo","text":"补充：这是第二版要求"}`), "alice")
	// 会话 B：文字开场，草稿确认建单，进入开发对话。
	do("POST", "/api/conversations/talk", "application/json", *bytes.NewBufferString(`{"project":"demo","text":"另一个需求，确认后建单"}`), "alice")
	var list struct {
		Conversations []struct {
			ID     string `json:"id"`
			Drafts []struct {
				Version int `json:"version"`
			} `json:"drafts"`
		} `json:"conversations"`
	}
	res := do("GET", "/api/conversations", "", *bytes.NewBufferString(""), "alice")
	if err := json.Unmarshal(res.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	// 最新会话是 B，确认它的最新草稿。
	c := list.Conversations[0]
	if len(c.Drafts) == 0 {
		t.Fatalf("no draft on %s", c.ID)
	}
	do("POST", "/api/conversations/confirm", "application/json", *bytes.NewBufferString(`{"conversation_id":"` + c.ID + `","version":` + strconv.Itoa(c.Drafts[len(c.Drafts)-1].Version) + `,"ack":[]}`), "alice")

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: auth(h)}
	go srv.Serve(ln)
	if ready != "" {
		os.WriteFile(ready, []byte("ok"), 0o644)
	}
	for {
		if _, err := os.Stat(stop); err == nil {
			os.Remove(stop)
			srv.Close()
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}
