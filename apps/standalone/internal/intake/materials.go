package intake

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Same file limits as the main Web composer and Feishu remote intake.
const (
	webMaterialBytes = 50 << 20
	fsMaterialBytes  = 20 << 20
)

// Keep external references as references. Only server-created IDs resolve
// to bytes. The HTTP request type deliberately accepts no ID or local path.
type Attachment struct {
	Name        string `json:"name"`
	Ref         string `json:"ref"`
	ID          string `json:"id,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int    `json:"size,omitempty"`
	Description string `json:"description,omitempty"`
	data        []byte
}

// Adapted from apps/daemon/internal/intake/service.go.
func validAttachmentName(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 255 && utf8.ValidString(name) &&
		!strings.ContainsFunc(name, unicode.IsControl) && !strings.ContainsAny(name, "/\\") &&
		name != "." && name != ".." && filepath.Base(name) == name
}

func previewImage(ct string) bool {
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func uploaded(name string, data []byte) (Attachment, error) {
	if !validAttachmentName(name) {
		return Attachment{}, failStatus(400, "附件", "文件名无效")
	}
	if len(data) == 0 {
		return Attachment{}, failStatus(400, "附件", "文件内容为空")
	}
	ct, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	ext := strings.ToLower(filepath.Ext(name))
	if previewImage(ct) {
		if ct != "image/webp" {
			cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 8192 || cfg.Height > 8192 || cfg.Width*cfg.Height > 1<<24 {
				return Attachment{}, failStatus(400, "图片", "图片损坏或尺寸超出限制")
			}
		}
	} else {
		switch ext {
		case ".png", ".gif", ".jpg", ".jpeg", ".webp":
			return Attachment{}, failStatus(400, "图片", "文件内容不是有效图片")
		case ".md":
			if ct == "text/plain" {
				ct = "text/markdown"
			}
		}
	}
	return Attachment{Name: name, ContentType: ct, data: data, Size: len(data)}, nil
}

// Store the bytes separately from the conversation journal. No user-supplied
// filename, reference or model argument is used to resolve a local path.
func (e *Engine) saveFiles(convID string, files []Attachment) error {
	for i := range files {
		a := &files[i]
		if a.ID != "" || a.data == nil {
			continue
		}
		a.ID = rand.Text()
		a.Ref = "/api/conversations/" + convID + "/materials/" + a.ID
		if e.cfg.DataDir == "" {
			continue
		}
		dir := filepath.Join(e.cfg.DataDir, "materials")
		if err := os.MkdirAll(dir, 0700); err != nil {
			return causef("保存附件", e.secrets, err)
		}
		if err := os.WriteFile(filepath.Join(dir, a.ID), a.data, 0600); err != nil {
			return causef("保存附件", e.secrets, err)
		}
		a.data = nil
	}
	return nil
}

func (e *Engine) readFile(a Attachment) ([]byte, error) {
	if a.ID == "" || filepath.Base(a.ID) != a.ID || a.ID == "." || a.ID == ".." {
		return nil, errors.New("当前会话没有此附件")
	}
	b := a.data
	if e.cfg.DataDir != "" {
		var err error
		b, err = os.ReadFile(filepath.Join(e.cfg.DataDir, "materials", a.ID))
		if err != nil {
			return nil, fmt.Errorf("读取附件失败: %w", errors.Unwrap(err))
		}
	}
	if len(b) == 0 || len(b) != a.Size {
		return nil, errors.New("附件不完整，请重新上传")
	}
	return b, nil
}

func materialIndex(msgs []message) map[string]Attachment {
	index := map[string]Attachment{}
	for _, m := range msgs {
		for _, a := range m.Attachments {
			if a.ID != "" {
				index[a.ID] = a
			}
		}
	}
	return index
}

func (h *Handler) material(w http.ResponseWriter, r *http.Request, user string) {
	conv, err := h.eng.Conversation(user, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	a, ok := materialIndex(conv.Messages)[r.PathValue("mid")]
	if !ok {
		writeErr(w, failStatus(404, "附件", "当前会话没有此附件"))
		return
	}
	b, err := h.eng.readFile(a)
	if err != nil {
		writeErr(w, causef("读取附件", h.eng.secrets, err))
		return
	}
	mode, kind := "attachment", "application/octet-stream"
	if previewImage(a.ContentType) && r.URL.Query().Get("download") != "1" {
		mode, kind = "inline", a.ContentType
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(mode, map[string]string{"filename": a.Name}))
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Write(b)
}
