package connector

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Web 采集与预览：录音、音频回放、沙箱 HTML、Markdown 与失败路径的服务端契约。
// 客户端行为由真实浏览器验证覆盖，这里锁定材料端点的 inline/CSP/download 事实。
func TestWebInlinePreviewMaterials(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	cfg := testIntake(t, draftScript("收到，材料已记录。"))
	cfg.DataDir = dir
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	html := "<!DOCTYPE html><html><body style='background:#123'>ok<script>document.title='interactive'</script></body></html>"
	md := "# 需求说明\n\n- 第一版\n- 第二版"
	webm := []byte{0x1A, 0x45, 0xDF, 0xA3, 0x83, 0x81, 0x02} // EBML 纯音频轨
	// 纯附件开场：一次提交三项材料，不输入文字。
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("payload", `{"project":"demo"}`); err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"页面.html", []byte(html)},
		{"说明.md", []byte(md)},
		{"语音.webm", webm},
	} {
		w, err := mw.CreateFormFile("files", f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	mw.Close()
	req, _ := http.NewRequest("POST", "/api/conversations/talk", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetBasicAuth("alice", "pw")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != 200 {
		t.Fatalf("upload %d %s", res.Code, res.Body)
	}
	list := apiConversations(t, h)
	conv, refs := latestConversationMaterials(t, list)
	if refs["页面.html"] == "" || refs["说明.md"] == "" || refs["语音.webm"] == "" {
		t.Fatalf("missing materials in %v (conv %v)", refs, conv)
	}
	if refs["语音.webm:ct"] != "audio/webm" {
		t.Fatalf("audio content type %q", refs["语音.webm:ct"])
	}
	get := func(path string) *http.Response {
		req, _ := http.NewRequest("GET", path, nil)
		req.SetBasicAuth("alice", "pw")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Result()
	}
	check := func(ref, wantCT, wantCSP string) {
		t.Helper()
		resp := get(ref)
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s -> %d", ref, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, wantCT) {
			t.Fatalf("%s content type %q want %q", ref, ct, wantCT)
		}
		if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
			t.Fatalf("%s disposition %q", ref, cd)
		}
		if csp := resp.Header.Get("Content-Security-Policy"); csp != wantCSP {
			t.Fatalf("%s csp %q want %q", ref, csp, wantCSP)
		}
		// 下载参数始终回到附件，不继承 inline。
		resp2 := get(ref + "?download=1")
		defer resp2.Body.Close()
		if cd := resp2.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
			t.Fatalf("%s download disposition %q", ref, cd)
		}
	}
	check(refs["页面.html"], "text/html", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; sandbox allow-scripts")
	check(refs["说明.md"], "text/markdown", "default-src 'none'; sandbox")
	check(refs["语音.webm"], "audio/webm", "default-src 'none'; sandbox")
	_ = conv
}

// 录屏 WebM：嗅探不出容器内部，但 EBML 轨道类型表明有视频轨时按 video/webm
// 供给，原位回放画面；纯语音轨仍是 audio/webm，回听不变。
func TestWebWebmRecordingVideoTrack(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	cfg := testIntake(t, draftScript("收到。"))
	cfg.DataDir = dir
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ebml := func(trackType byte) []byte {
		// 最小 EBML：EBML 头 + TrackType 元素（id 0x83, VINT size 0x81，与 Chrome 录音一致）。
		return append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x83, 0x81}, trackType)
	}
	res := upload(t, h, `{"project":"demo"}`, "录屏.webm", ebml(0x01))
	if res.Code != 200 {
		t.Fatalf("upload video %d %s", res.Code, res.Body)
	}
	_, refs := latestConversationMaterials(t, apiConversations(t, h))
	if refs["录屏.webm:ct"] != "video/webm" {
		t.Fatalf("video webm content type %q", refs["录屏.webm:ct"])
	}
	// 纯语音轨（TrackType=2）保持 audio/webm。
	res = upload(t, h, `{"project":"demo"}`, "语音轨.webm", ebml(0x02))
	if res.Code != 200 {
		t.Fatalf("upload audio %d %s", res.Code, res.Body)
	}
	_, refs = latestConversationMaterials(t, apiConversations(t, h))
	if refs["语音轨.webm:ct"] != "audio/webm" {
		t.Fatalf("audio webm content type %q", refs["语音轨.webm:ct"])
	}
}

// 无扩展名或未知类型保持下载-only：失败路径不会把未知内容当预览打开。
func TestWebUnknownMaterialStaysAttachment(t *testing.T) {
	dir := t.TempDir()
	desk := newMockDesk()
	cfg := testIntake(t, draftScript("收到。"))
	cfg.DataDir = dir
	h, err := New(desk, cfg)
	if err != nil {
		t.Fatal(err)
	}
	bin := []byte{0x00, 0x01, 0x02, 0x03, 0x00, 0xab, 0xcd, 0xef}
	res := upload(t, h, `{"project":"demo"}`, "打包.bin", bin)
	if res.Code != 200 {
		t.Fatalf("upload %d %s", res.Code, res.Body)
	}
	_, refs := latestConversationMaterials(t, apiConversations(t, h))
	if refs["打包.bin:ct"] != "application/octet-stream" {
		t.Fatalf("content type %q", refs["打包.bin:ct"])
	}
	req, _ := http.NewRequest("GET", refs["打包.bin"], nil)
	req.SetBasicAuth("alice", "pw")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	resp := w.Result()
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("unknown type served inline: %q", cd)
	}
}

// apiConversations 以 alice 身份读取会话列表并取第一个会话的快照，
// 返回快照原文。
func apiConversations(t *testing.T, h http.Handler) []byte {
	t.Helper()
	req, _ := http.NewRequest("GET", "/api/conversations", nil)
	req.SetBasicAuth("alice", "pw")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("conversations %d %s", w.Code, w.Body)
	}
	var list struct {
		Conversations []struct {
			ID string `json:"id"`
		} `json:"conversations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Conversations) == 0 {
		t.Fatalf("conversations %s %v", w.Body, err)
	}
	req, _ = http.NewRequest("GET", "/api/conversations/"+list.Conversations[0].ID, nil)
	req.SetBasicAuth("alice", "pw")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("conversation %d %s", w.Code, w.Body)
	}
	return w.Body.Bytes()
}

// latestConversationMaterials 从会话快照收集 附件名 -> 材料地址，
// 另附 附件名:ct -> 内容类型。
func latestConversationMaterials(t *testing.T, snapshot []byte) (string, map[string]string) {
	t.Helper()
	var c struct {
		ID       string `json:"id"`
		Messages []struct {
			Attachments []struct {
				Name        string `json:"name"`
				Ref         string `json:"ref"`
				ContentType string `json:"content_type"`
			} `json:"attachments"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(snapshot, &c); err != nil {
		t.Fatalf("snapshot %v", err)
	}
	refs := map[string]string{}
	for _, m := range c.Messages {
		for _, a := range m.Attachments {
			refs[a.Name] = a.Ref
			refs[a.Name+":ct"] = a.ContentType
		}
	}
	return c.ID, refs
}
