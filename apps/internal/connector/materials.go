package connector

import (
	"bytes"
	"crypto/rand"
	"errors"
	"image"
	_ "image/gif"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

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
		default:
			// Content sniffing cannot see inside media containers, so a real
			// voice note or screen recording arrives as octet-stream or as
			// video/webm (Go sniffs any EBML container as video). Unmapped or
			// mislabelled files stay download-only.
			if ext == ".webm" && webmHasVideoTrack(data) >= 0 {
				// EBML 容器嗅探无法区分录屏与纯语音：读轨道类型，
				// 有视频轨按 video/webm 原位回放画面，纯语音轨
				// 按 audio/webm 回听原音。
				ct = "audio/webm"
				if webmHasVideoTrack(data) == 1 {
					ct = "video/webm"
				}
			} else if ct == "application/octet-stream" {
				if byExt, ok := mediaExtTypes[ext]; ok {
					ct = byExt
				}
			}
		}
	}
	return Attachment{Name: name, ContentType: ct, Data: data, Size: len(data)}, nil
}

// webmHasVideoTrack reports the WebM/EBML track kind declared in the bytes:
// 1 when a video track is present, 0 when only audio tracks are declared, and
// -1 when the bytes are not a recognisable WebM container. The TrackType
// element (id 0x83, one-byte size, value 1=video / 2=audio; the size byte may
// be the plain 0x01 or the VINT form 0x81 that Chrome writes) appears
// inside each track entry near the start of the file, so scanning the first
// megabyte for that id-value pair is enough for recordings and voice notes;
// anything unrecognised is left to the extension fallback (audio).
func webmHasVideoTrack(data []byte) int {
	if !bytes.HasPrefix(data, []byte{0x1A, 0x45, 0xDF, 0xA3}) { // EBML magic
		return -1
	}
	limit := len(data)
	if limit > 1<<20 {
		limit = 1 << 20
	}
	for i := 0; i+2 < limit; i++ {
		if data[i] == 0x83 && (data[i+1] == 0x01 || data[i+1] == 0x81) { // 尺寸字节兼容 0x01 与 Chrome 写出的 VINT 0x81
			switch data[i+2] {
			case 0x01:
				return 1
			case 0x02:
				return 0
			}
		}
	}
	return -1
}

// mediaExtTypes maps common audio/video file extensions to their media
// types for uploads whose bytes cannot be sniffed (see uploaded).
var mediaExtTypes = map[string]string{ // .webm 由 webmHasVideoTrack 区分，见 uploaded
	".wav": "audio/wav", ".mp3": "audio/mpeg",
	".m4a": "audio/mp4", ".ogg": "audio/ogg", ".oga": "audio/ogg",
	".opus": "audio/ogg", ".flac": "audio/flac", ".aac": "audio/aac",
	".mp4": "video/mp4", ".mov": "video/quicktime",
	".mkv": "video/x-matroska", ".avi": "video/x-msvideo",
}

// validMaterialID allows only a single safe path component, so a
// registered id can never traverse out of the materials directory.
func validMaterialID(id string) bool {
	return id != "" && id != "." && id != ".." && filepath.Base(id) == id
}

// openMaterialRoot opens <dataDir>/materials as a scoped root. A directory
// swapped for a symlink (or anything not a real directory) is refused
// before anything is read, written or deleted, so no operation can reach
// outside it. The diagnostic keeps the category only, never the path.
func openMaterialRoot(dataDir string) (*os.Root, error) {
	dir := filepath.Join(dataDir, "materials")
	info, err := os.Lstat(dir)
	if err != nil || !info.Mode().IsDir() {
		return nil, errors.New("材料目录不可用")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("材料目录不可用")
	}
	// 检查与打开之间目录可能被换根：核对打开后的真实身份。
	inside, err := root.Stat(".")
	if err != nil || !os.SameFile(info, inside) {
		root.Close()
		return nil, errors.New("材料目录不可用")
	}
	return root, nil
}

// materialRoot opens the materials root, creating the real directory when
// it does not exist yet. A symlink in its place is never followed.
func (e *Engine) materialRoot() (*os.Root, error) {
	root, err := openMaterialRoot(e.cfg.DataDir)
	if err == nil {
		return root, nil
	}
	if err := os.MkdirAll(filepath.Join(e.cfg.DataDir, "materials"), 0700); err != nil {
		return nil, errors.New("材料目录不可用")
	}
	return openMaterialRoot(e.cfg.DataDir)
}

// Store the bytes separately from the conversation journal. No user-supplied
// filename, reference or model argument is used to resolve a local path.
// Ownership is registered in the state and committed BEFORE any bytes are
// written, so a crash between the file write and the business save leaves
// the file owned by this store and reclaimable only through the normal
// reference-free confirmation window.
//
// saveFiles acquires e.mu itself and does registration and the byte write
// under that one lock, so a concurrent reclamation round can never see a
// half-admitted material: callers holding the lock (talkLocked,
// roundLocked and remote.go) call the split halves instead:
// registerMaterialsLocked first, then writeMaterialFiles on the same slice.
func (e *Engine) saveFiles(convID string, files []Attachment) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.registerMaterialsLocked(convID, files); err != nil {
		return err
	}
	return e.writeMaterialFiles(files)
}

// registerMaterialsLocked assigns ids and persists their ownership records
// before anything is on disk. Caller holds e.mu; a failed registration
// leaves no new ids and no records behind.
func (e *Engine) registerMaterialsLocked(convID string, files []Attachment) error {
	e.freshMats = map[string]bool{}
	fresh := e.freshMats
	for i := range files {
		a := &files[i]
		if a.ID != "" || a.Data == nil {
			continue
		}
		a.ID = rand.Text()
		a.Ref = "/api/conversations/" + convID + "/materials/" + a.ID
		e.st.st.Materials[a.ID] = materialRecord{RegisteredAt: e.st.now(), Conv: convID}
		fresh[a.ID] = true
	}
	if len(fresh) == 0 {
		return nil
	}
	if err := e.st.commit(); err != nil {
		// Roll the records AND the caller-side ids back: an attachment that
		// kept its id without a committed ownership record could never be
		// retried as a whole, and its bytes would be orphaned on disk.
		for i := range files {
			a := &files[i]
			if fresh[a.ID] {
				delete(e.st.st.Materials, a.ID)
				a.ID, a.Ref = "", ""
			}
		}
		e.freshMats = nil
		return causef("保存附件", e.secrets, err)
	}
	return nil
}

// writeMaterialFiles puts the owned bytes in place; it touches no state.
// Caller holds e.mu (or is otherwise single-synced against reclamation):
// the freshly registered records have no committed clear time, but the
// write still shares the one lock so no sweep interleaves with it. Every
// file operation goes through the scoped root; symlinks and other non
// regular files at a target id are refused, never followed or replaced.
// A write failure surfaces to the caller and the residue stays owned,
// never mistaken for a foreign file. A confirmed target collision is
// different: the fresh registrations of this round are undone and the
// caller-side ids cleared, so the retry re-registers and an existing
// same-named file is never scheduled for later reclamation.
func (e *Engine) writeMaterialFiles(files []Attachment) error {
	if e.cfg.DataDir == "" {
		// Memory mode keeps a.Data: it is the only copy of the bytes.
		return nil
	}
	need := false
	for i := range files {
		if files[i].ID != "" && files[i].Data != nil {
			need = true
		}
	}
	if !need {
		// 没有附件字节：不创建也不访问材料目录，普通文字不受目录损坏影响。
		return nil
	}
	root, err := e.materialRoot()
	if err != nil {
		// 材料根不可用：与半写失败同样处理，仍持有字节的附件回到待登记
		// 状态以便重试，本轮登记保留在账本等待正常回收或成功后复用。
		werr := causef("保存附件", e.secrets, err)
		for i := range files {
			if a := &files[i]; a.ID != "" && a.Data != nil {
				a.ID, a.Ref = "", ""
			}
		}
		return werr
	}
	defer root.Close()
	// collide 撤销本轮（freshMats 内）仍持有字节且已登记的附件：已确认的
	// 目标冲突绝不留下会在 7 天后误删既有同名文件的登记。已写成功的附件
	//（Data 已清空）保持有效登记；更早登记的既有材料一律不动。
	collide := func(reason error) error {
		werr := causef("保存附件", e.secrets, reason)
		undo := false
		for i := range files {
			a := &files[i]
			if a.ID == "" || a.Data == nil || !e.freshMats[a.ID] {
				continue
			}
			if _, ok := e.st.st.Materials[a.ID]; ok {
				delete(e.st.st.Materials, a.ID)
				undo = true
			}
			a.ID, a.Ref = "", ""
		}
		e.freshMats = nil
		if undo {
			if err := e.st.commit(); err != nil {
				return causef("保存附件", e.secrets, err)
			}
		}
		return werr
	}
	for i := range files {
		a := &files[i]
		if a.ID == "" || a.Data == nil {
			continue
		}
		if !validMaterialID(a.ID) {
			return failStatus(400, "附件", "材料标识无效")
		}
		// 只写本轮登记过的路径：外来传入的任意 ID 不落盘，不在未知路径写。
		if _, ok := e.st.st.Materials[a.ID]; !ok {
			return failStatus(400, "附件", "材料标识无效")
		}
		// 任何已存在的目标（同名普通文件、硬链或外来文件）都拒绝且绝不删除：
		// O_EXCL 创建，重试一律走新 ID。
		if _, err := root.Lstat(a.ID); err == nil {
			return collide(errors.New("目标已被占用，拒绝写入"))
		} else if !os.IsNotExist(err) {
			return causef("保存附件", e.secrets, err)
		}
		f, err := root.OpenFile(a.ID, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			_, err = f.Write(a.Data)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			if os.IsExist(err) {
				// 检查与创建之间的同名碰撞：与冲突同样撤销本轮登记。
				return collide(err)
			}
			// 写入或关闭失败：重置同一 slice 中所有仍有 Data 的附件 ID/Ref，
			// 下轮注册生成新 ID；登记保留在账本，半写文件满 7 天正常回收。
			werr := causef("保存附件", e.secrets, err)
			for j := range files {
				if b := &files[j]; b.ID != "" && b.Data != nil {
					b.ID, b.Ref = "", ""
				}
			}
			return werr
		}
		a.Data = nil
	}
	return nil
}

func (e *Engine) readFile(a Attachment) ([]byte, error) {
	if !validMaterialID(a.ID) {
		return nil, errors.New("当前会话没有此附件")
	}
	b := a.Data
	if e.cfg.DataDir != "" {
		// 只读已登记的本地材料，不在未知路径读；目录缺失时保持缺失，不创建。
		e.mu.Lock()
		_, registered := e.st.st.Materials[a.ID]
		e.mu.Unlock()
		if !registered {
			return nil, errors.New("当前会话没有此附件")
		}
		root, err := openMaterialRoot(e.cfg.DataDir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		if info, err := root.Lstat(a.ID); err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("读取附件失败")
		} else if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			// 硬链内容存在库外引用，不可下载。
			return nil, errors.New("读取附件失败")
		}
		// 非阻塞打开避免被 FIFO 等特例挂起；打开后核对文件身份防检查后换文件。
		f, err := root.OpenFile(a.ID, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, errors.New("读取附件失败")
		}
		opened, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, errors.New("读取附件失败")
		}
		if info, lerr := root.Lstat(a.ID); lerr != nil || !os.SameFile(info, opened) {
			f.Close()
			return nil, errors.New("读取附件失败")
		}
		b, err = io.ReadAll(io.LimitReader(f, int64(a.Size)+1))
		f.Close()
		if err != nil {
			return nil, errors.New("读取附件失败")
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
	// Inline serving covers images plus the previewable audio, video and
	// text kinds; everything else — and every explicit download — stays an
	// attachment. HTML runs behind a doubly isolated sandbox (frame sandbox
	// attribute on the console side, CSP sandbox with scripts only here),
	// so previews can be interactive without gaining same-origin access.
	mode, kind := "attachment", "application/octet-stream"
	html := false
	if r.URL.Query().Get("download") != "1" {
		if previewImage(a.ContentType) {
			mode, kind = "inline", a.ContentType
		} else if previewInline(a.ContentType) {
			mode, kind = "inline", a.ContentType
			html = strings.HasPrefix(strings.ToLower(a.ContentType), "text/html")
		}
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(mode, map[string]string{"filename": a.Name}))
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if html {
		// default-src 'none' keeps the network closed (no fetch/connect, no
		// external subresources). Inline scripts and styles are what make a
		// self-contained prototype interactive; CSP sandbox (plus the frame
		// sandbox attribute) already strips same-origin access, so inline
		// script permission cannot reach console data or cookies.
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; sandbox allow-scripts")
	} else {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	w.Write(b)
}
