package connector

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const fsMediaSecret = "topsecret-value"

// fsMediaTestServer spins up a fake Feishu endpoint: the token path is always
// served, everything else is delegated to the per-test handler.
func fsMediaTestServer(t *testing.T, handle func(http.ResponseWriter, *http.Request) bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fsTokenPath {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"tok-`+fsMediaSecret+`","expire":3600}`)
			return
		}
		if !handle(w, r) {
			http.NotFound(w, r)
		}
	}))
}

func fsMediaClient(base string) *fsClient {
	return newFSClient(FeishuConfig{BaseURL: base, AppID: "cli_a", AppSecret: fsMediaSecret})
}

const fsMediaPNG = "\x89PNG\r\n\x1a\n" + "fakepngbytes"

func TestFSMediaContentTextAndPost(t *testing.T) {
	text, res := fsContent("text", `{"text":"hello"}`)
	if text != "hello" || len(res) != 0 {
		t.Fatalf("text: got %q %v", text, res)
	}
	// post with zh_cn locale only, dedup of repeated image key, at stripped.
	post := `{"zh_cn":{"title":"标题","content":[[
		{"tag":"text","text":"你好 <at user_id=\"u1\"></at> 前缀@_user_1"},
		{"tag":"a","text":"链接","href":"https://x"},
		{"tag":"code_block","text":"code"},
		{"tag":"md","text":"md文"},
		{"tag":"img","image_key":"img_v2_a"},
		{"tag":"img","image_key":"img_v2_a"},
		{"tag":"file","file_key":"file_v2_a","file_name":"a.pdf"},
		{"tag":"media","file_key":"file_v2_m","file_name":"rec.mp4"},
		{"tag":"audio","file_key":"file_v2_au"}
	]]}}`
	text, res = fsContent("post", post)
	if !strings.HasPrefix(text, "标题\n") || strings.Contains(text, "@_user_1") {
		t.Fatalf("post text: %q", text)
	}
	if len(res) != 4 {
		t.Fatalf("post resources: %d %+v", len(res), res)
	}
	kinds := map[string]bool{}
	for _, r := range res {
		kinds[r.Kind] = true
	}
	if !kinds["image"] || !kinds["file"] || !kinds["media"] || !kinds["audio"] {
		t.Fatalf("missing kinds: %+v", res)
	}
	// en_us preferred over zh_cn.
	text2, _ := fsContent("post", `{"zh_cn":{"title":"中","content":[[{"tag":"text","text":"中"}]]},"en_us":{"title":"EN","content":[[{"tag":"text","text":"en"}]]}}`)
	if !strings.HasPrefix(text2, "EN") {
		t.Fatalf("locale pref: %q", text2)
	}
	// invalid JSON / non-post kinds yield nothing.
	if txt, rs := fsContent("image", `{bad`); txt != "" || rs != nil {
		t.Fatalf("bad content: %q %v", txt, rs)
	}
	if txt, _ := fsContent("unknown", "{}"); txt != "" {
		t.Fatalf("unknown kind: %q", txt)
	}
}

func TestFSMediaDownloadImageAndAudio(t *testing.T) {
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/om_x/resources/") {
			return false
		}
		if r.URL.Query().Get("type") == "image" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte(fsMediaPNG))
			return true
		}
		w.Header().Set("Content-Type", "audio/mpeg; charset=x")
		w.Write([]byte("audio-bytes"))
		return true
	})
	defer srv.Close()
	c := fsMediaClient(srv.URL)
	name, mimeType, data, err := c.download(context.Background(), "om_x", fsResource{Kind: "image", Key: "img_v2_a"}, 10<<20)
	if err != nil {
		t.Fatalf("image download: %v", err)
	}
	if name != "image.png" || mimeType != "image/png" || string(data) != fsMediaPNG {
		t.Fatalf("image: %q %q %q", name, mimeType, data)
	}
	name, mimeType, data, err = c.download(context.Background(), "om_x", fsResource{Kind: "audio", Key: "file_v2_a", Name: "../song.mp3\r\n"}, 10<<20)
	if err != nil {
		t.Fatalf("audio download: %v", err)
	}
	if name != "song.mp3" || !strings.HasPrefix(mimeType, "audio/mpeg") || string(data) != "audio-bytes" {
		t.Fatalf("audio: %q %q %q", name, mimeType, data)
	}
	// audio must hit type=file endpoint (verified above by branch); now image kind
	// with fake image bytes must fail.
	srv2 := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Write([]byte("not-an-image"))
		return true
	})
	defer srv2.Close()
	if _, _, _, err := fsMediaClient(srv2.URL).download(context.Background(), "om_x", fsResource{Kind: "image", Key: "img_v2_a"}, 10<<20); err == nil {
		t.Fatal("expected non-image bytes as image kind to fail")
	}
}

func TestFSMediaDownloadLimitsAndErrors(t *testing.T) {
	c := fsMediaClient("http://127.0.0.1:0")
	if _, _, _, err := c.download(context.Background(), "om_x", fsResource{Kind: "image", Key: "k"}, 0); err == nil {
		t.Fatal("limit 0 must fail")
	}
	if _, _, _, err := c.download(context.Background(), "bad id", fsResource{Kind: "image", Key: "k"}, 10); err == nil {
		t.Fatal("bad message id must fail")
	}
	if _, _, _, err := c.download(context.Background(), "om_x", fsResource{Kind: "image", Key: "bad/key"}, 10); err == nil {
		t.Fatal("bad resource key must fail")
	}
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.Write([]byte("0123456789"))
		return true
	})
	defer srv.Close()
	c2 := fsMediaClient(srv.URL)
	if _, _, _, err := c2.download(context.Background(), "om_x", fsResource{Kind: "file", Key: "file_a"}, 4); err == nil {
		t.Fatal("over-limit must fail")
	}
	if _, _, data, err := c2.download(context.Background(), "om_x", fsResource{Kind: "file", Key: "file_a", Name: "n.bin"}, 10); err != nil || string(data) != "0123456789" {
		t.Fatalf("within limit: %v %q", err, data)
	}
}

func TestFSMediaDownloadNoRedirectAndErrors(t *testing.T) {
	for _, code := range []int{301, 307} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == fsTokenPath {
				w.Write([]byte(`{"code":0,"tenant_access_token":"t","expire":3600}`))
				return
			}
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(code)
		}))
		err := func() error {
			defer srv.Close()
			_, _, _, err := fsMediaClient(srv.URL).download(context.Background(), "om_x", fsResource{Kind: "file", Key: "file_a"}, 100)
			return err
		}()
		if err == nil {
			t.Fatalf("redirect %d must not be followed", code)
		}
	}
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	defer srv.Close()
	if _, _, _, err := fsMediaClient(srv.URL).download(context.Background(), "om_x", fsResource{Kind: "file", Key: "file_a"}, 100); err == nil {
		t.Fatal("non-200 must fail")
	}
	srv2 := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		return false // 404 from NotFound
	})
	defer srv2.Close()
	if _, _, _, err := fsMediaClient(srv2.URL).download(context.Background(), "om_x", fsResource{Kind: "file", Key: "file_a"}, 100); err == nil {
		t.Fatal("not found must fail")
	}
}

func TestFSMediaSendMediaImage(t *testing.T) {
	var gotUUID string
	var threadOK, contentOK, multipartOK bool
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/images":
			err := r.ParseMultipartForm(1 << 20)
			mw := r.MultipartForm
			if err != nil {
				return false
			}
			if r.FormValue("image_type") != "message" {
				return false
			}
			f := mw.File["image"]
			if len(f) != 1 || f[0].Filename != "pic.png" {
				return false
			}
			fh, err := f[0].Open()
			if err != nil {
				return false
			}
			defer fh.Close()
			b, _ := io.ReadAll(fh)
			if string(b) != fsMediaPNG {
				return false
			}
			multipartOK = true
			w.Write([]byte(`{"code":0,"data":{"image_key":"img_v2_up"}}`))
			return true
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") && strings.HasSuffix(r.URL.Path, "/reply"):
			var body struct {
				MsgType       string `json:"msg_type"`
				Content       string `json:"content"`
				ReplyInThread bool   `json:"reply_in_thread"`
				UUID          string `json:"uuid"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			gotUUID = body.UUID
			threadOK = body.ReplyInThread && body.MsgType == "image"
			var inner map[string]string
			contentOK = json.Unmarshal([]byte(body.Content), &inner) == nil && inner["image_key"] == "img_v2_up"
			w.Write([]byte(`{"code":0}`))
			return true
		}
		return false
	})
	defer srv.Close()
	c := fsMediaClient(srv.URL)
	if err := c.sendMedia(context.Background(), "om_root", "k1", "pic.png", "application/octet-stream", []byte(fsMediaPNG)); err != nil {
		t.Fatalf("sendMedia image: %v", err)
	}
	if !multipartOK || !threadOK || !contentOK {
		t.Fatalf("multipart=%v thread=%v content=%v", multipartOK, threadOK, contentOK)
	}
	if gotUUID != replyUUID("k1") {
		t.Fatalf("uuid %q", gotUUID)
	}
}

func TestFSMediaSendMediaFile(t *testing.T) {
	var sawFile bool
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/files" {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				return false
			}
			mw := r.MultipartForm
			if r.FormValue("file_type") != "stream" || r.FormValue("file_name") != "doc.bin" {
				return false
			}
			if len(mw.File["file"]) != 1 {
				return false
			}
			sawFile = true
			w.Write([]byte(`{"code":0,"data":{"file_key":"file_v2_up"}}`))
			return true
		}
		if strings.HasSuffix(r.URL.Path, "/reply") {
			var body struct {
				MsgType string `json:"msg_type"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.MsgType != "file" {
				return false
			}
			w.Write([]byte(`{"code":0}`))
			return true
		}
		return false
	})
	defer srv.Close()
	if err := fsMediaClient(srv.URL).sendMedia(context.Background(), "om_root", "k2", "/tmp/../doc.bin", "image/png", []byte("plain-bytes-not-image")); err != nil {
		t.Fatalf("sendMedia file: %v", err)
	}
	if !sawFile {
		t.Fatal("mislabeled png bytes must upload as file")
	}
}

func TestFSMediaSendMediaFailurePhases(t *testing.T) {
	// upload 200 but code != 0.
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/images") || strings.HasSuffix(r.URL.Path, "/files") {
			w.Write([]byte(`{"code":9999,"msg":"` + fsMediaSecret + `"}`))
			return true
		}
		return false
	})
	err := fsMediaClient(srv.URL).sendMedia(context.Background(), "om", "k", "n", "text/plain", []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "上传") || strings.Contains(err.Error(), fsMediaSecret) {
		t.Fatalf("upload code!=0: %v", err)
	}
	srv.Close()

	// upload 200 but key field missing.
	srv = fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/images") {
			w.Write([]byte(`{"code":0,"data":{}}`))
			return true
		}
		return false
	})
	if err := fsMediaClient(srv.URL).sendMedia(context.Background(), "om", "k", "n", "text/plain", []byte(fsMediaPNG)); err == nil {
		t.Fatal("missing image_key must fail")
	}
	srv.Close()

	// reply returns code != 0.
	srv = fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/images") {
			w.Write([]byte(`{"code":0,"data":{"image_key":"img_x"}}`))
			return true
		}
		if strings.HasSuffix(r.URL.Path, "/reply") {
			w.Write([]byte(`{"code":230001,"msg":"bad"}`))
			return true
		}
		return false
	})
	if err := fsMediaClient(srv.URL).sendMedia(context.Background(), "om", "k", "n", "text/plain", []byte(fsMediaPNG)); err == nil {
		t.Fatal("reply code!=0 must fail")
	}
	srv.Close()

	// empty payload / oversize rejected without any HTTP.
	srv = fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool { return false })
	defer srv.Close()
	c := fsMediaClient(srv.URL)
	if err := c.sendMedia(context.Background(), "om", "k", "n", "text/plain", nil); err == nil {
		t.Fatal("empty payload must fail")
	}
	if err := c.sendMedia(context.Background(), "om", "k", "n", "text/plain", make([]byte, (30<<20)+1)); err == nil {
		t.Fatal("oversize must fail")
	}
}

func TestFSMediaNoRetryAndNoLeak(t *testing.T) {
	var uploads, replies int32
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/images") {
			atomic.AddInt32(&uploads, 1)
			w.Write([]byte(`{"code":500,"msg":"` + fsMediaSecret + `"}`))
			return true
		}
		if strings.HasSuffix(r.URL.Path, "/reply") {
			atomic.AddInt32(&replies, 1)
		}
		return true
	})
	defer srv.Close()
	err := fsMediaClient(srv.URL).sendMedia(context.Background(), "om", "k", "n", "text/plain", []byte(fsMediaPNG))
	if err == nil {
		t.Fatal("expected failure")
	}
	if atomic.LoadInt32(&uploads) != 1 || atomic.LoadInt32(&replies) != 0 {
		t.Fatalf("no retry allowed: uploads=%d replies=%d", uploads, replies)
	}
	if strings.Contains(err.Error(), fsMediaSecret) || strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "\n") {
		t.Fatalf("sensitive leak / multiline: %q", err.Error())
	}
}

func TestFSMediaStandaloneInbound(t *testing.T) {
	cases := []struct {
		kind, content, wantKind, wantKey string
	}{
		{"image", `{"image_key":"img_k"}`, "image", "img_k"},
		{"file", `{"file_key":"f_k","file_name":"a.pdf"}`, "file", "f_k"},
		{"audio", `{"file_key":"a_k","duration":100}`, "audio", "a_k"},
		{"media", `{"file_key":"m_k","image_key":"cover_k"}`, "media", "m_k"},
	}
	for _, tc := range cases {
		_, res := fsContent(tc.kind, tc.content)
		if len(res) != 1 {
			t.Fatalf("%s: want 1 resource, got %d", tc.kind, len(res))
		}
		if res[0].Kind != tc.wantKind || res[0].Key != tc.wantKey {
			t.Errorf("%s: got kind=%q key=%q, want kind=%q key=%q", tc.kind, res[0].Kind, res[0].Key, tc.wantKind, tc.wantKey)
		}
		if tc.kind == "media" && res[0].Key == "cover_k" {
			t.Errorf("media: image_key is cover, must not become attachment")
		}
	}
}

func TestFSMediaWriteRedirect(t *testing.T) {
	var calls, target int32
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/target") {
			atomic.AddInt32(&target, 1)
			w.WriteHeader(http.StatusOK)
			return true
		}
		atomic.AddInt32(&calls, 1)
		if r.URL.Path == "/open-apis/im/v1/files" {
			w.Write([]byte(`{"code":0,"data":{"file_key":"file_ok"}}`))
			return true
		}
		w.Header().Set("Location", "/target")
		w.WriteHeader(http.StatusTemporaryRedirect)
		return true
	})
	defer srv.Close()
	c := fsMediaClient(srv.URL)

	if err := c.sendMedia(context.Background(), "om_root", "issue:42/root:1", "image.png", "image/png", []byte(fsMediaPNG)); err == nil {
		t.Fatal("must not follow upload redirect")
	}
	if atomic.LoadInt32(&calls) != 1 || atomic.LoadInt32(&target) != 0 {
		t.Fatalf("redirect followed: calls=%d target=%d", calls, target)
	}

	// 逻辑去重键允许 : 和 /
	if err := c.sendMedia(context.Background(), "om_root", "issue:42/root:1", "a.pdf", "application/pdf", []byte("x")); err == nil || atomic.LoadInt32(&calls) != 3 || atomic.LoadInt32(&target) != 0 {
		t.Fatalf("reply redirect: calls=%d, target=%d, err=%v", calls, target, err)
	}
	// 实际消息 ID / 资源路径必须是安全段
	for _, bad := range []string{"om_x/../y", "om_x/y", `om_\x`} {
		if _, _, _, err := c.download(context.Background(), bad, fsResource{Kind: "file", Key: "k", Name: "n"}, 64); err == nil {
			t.Errorf("download msgID %q must be rejected", bad)
		}
	}
}

func TestFSMediaDownloadEnvelope(t *testing.T) {
	srv := fsMediaTestServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/k2") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Disposition", "attachment; filename=note.json")
			w.Write([]byte(`{"code":9999,"msg":"payload"}`))
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"code":9999,"msg":"` + fsMediaSecret + `"}`))
		return true
	})
	defer srv.Close()
	c := fsMediaClient(srv.URL)

	_, _, _, err := c.download(context.Background(), "om_env", fsResource{Kind: "file", Key: "k1", Name: "err.json"}, 1024)
	if err == nil {
		t.Fatalf("envelope error body must be rejected")
	}
	if strings.Contains(err.Error(), fsMediaSecret) {
		t.Errorf("error must be sanitized, leaked secret")
	}

	_, _, _, err = c.download(context.Background(), "om_file", fsResource{Kind: "file", Key: "k2", Name: "note.json"}, 1024)
	if err != nil {
		t.Errorf("real JSON attachment with Content-Disposition must not be rejected: %v", err)
	}
}
